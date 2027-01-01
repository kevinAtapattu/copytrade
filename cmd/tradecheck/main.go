// Command tradecheck verifies the live trading path without spending anything.
// It asks PumpPortal or Jupiter for the exact buy and sell transactions the executor
// would send, signs them like the executor does, and has the RPC node simulate them
// against current chain state. Nothing is ever sent.
//
// It runs each check on a token still on the bonding curve and on one that
// graduated to PumpSwap, each priced in SOL and in another token, picked from tokens
// a tracked wallet holds right now:
//   - our buy, signed by our key (with no TRADER_PRIVATE_KEY, a throwaway key that
//     is never saved or funded, so that check stops at "no SOL")
//   - the same buy built for the tracked wallet, which has SOL, so it must succeed
//   - a 100% sell built for that wallet, which holds the token, so it must succeed
//   - a sell of an exact token count (half its buy), the form used when two copies share a token
//   - reading a real fill: the wallet's own buy tx, read the way the executor reads ours
//
// Then the late-buy cancel: a buy signed with the short-lived blockhash a buy gets
// for EXEC_BUY_MAX_LAG must be accepted, and that blockhash must really stop
// working at the deadline.
package main

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"copytrade/internal/config"
	"copytrade/internal/curve"
	"copytrade/internal/exec"
	"copytrade/internal/model"
	"copytrade/internal/solana"
)

var failed bool

func check(name string, ok bool, detail string) {
	mark := "PASS"
	if !ok {
		mark, failed = "FAIL", true
	}
	fmt.Printf("[%s] %s: %s\n", mark, name, detail)
}

type pick struct {
	wallet, mint, pool, buySig string
	buySol, buyTokens, solUSD  float64
}

func main() {
	c := config.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	key, funded := c.TraderPrivateKey != "", true
	var kp solana.Keypair
	if key {
		var err error
		if kp, err = solana.ParseKeypair(c.TraderPrivateKey); err != nil {
			check("trading key", false, err.Error())
			os.Exit(1)
		}
	} else {
		pub, priv, _ := ed25519.GenerateKey(nil)
		kp, funded = solana.Keypair{Private: priv, Public: pub}, false
	}
	fmt.Printf("LIVE_TRADING=%v, size $%.0f, slippage %.0f%%, key: %s\n\n", c.LiveTrading, c.ExecSizeUSD, c.ExecSlippagePct,
		map[bool]string{true: "TRADER_PRIVATE_KEY " + kp.PublicBase58(), false: "none set, using a throwaway key (never saved or funded)"}[key])

	l := exec.NewLive(c, kp)
	l.MaxPremiumPct = 0 // no trade of theirs to compare with
	rpc := l.RPC
	rpc.RPS = 2

	db, err := pgx.Connect(ctx, c.DatabaseURL)
	if err != nil {
		check("database", false, err.Error())
		os.Exit(1)
	}
	defer db.Close(ctx)
	for _, kind := range []struct {
		pool   string
		routed bool
	}{{"pump", false}, {model.PoolPumpSwap, false}, {"pump", true}, {model.PoolPumpSwap, true}} {
		p, err := find(ctx, db, rpc, kind.pool, kind.routed)
		pool := kind.pool
		if kind.routed {
			pool += ", priced in another token"
		}
		if err != nil {
			check(pool+": pick a held token", false, err.Error())
			continue
		}
		fmt.Printf("%s: %s, held by %s\n", pool, p.mint, p.wallet)
		// Set the way the executor sets it from the trade stream; it picks the builder.
		st := curve.State{AMM: kind.pool == model.PoolPumpSwap, Routed: kind.routed}
		buy := exec.Order{Mint: p.mint, Side: model.SideBuy, SolIn: c.ExecSizeUSD / p.solUSD, State: st}
		sell := exec.Order{Mint: p.mint, Side: model.SideSell, SellPct: 100, State: st}

		r, err := l.DryRun(ctx, buy, "")
		switch {
		case err != nil:
			check(pool+": our buy, built and signed", false, err.Error())
		case !funded:
			// The signature is checked before the fee payer, so a no-SOL error means it passed.
			check(pool+": our buy, built and signed", noFunds(r.Err), "signature valid; stops at no SOL, as expected for an unfunded key ("+r.Err+")")
		default:
			check(pool+": our buy, built and signed", r.Err == "", result(r))
		}
		r, err = l.DryRun(ctx, buy, p.wallet)
		check(pool+fmt.Sprintf(": $%.0f buy as a funded wallet", c.ExecSizeUSD), err == nil && r.Err == "", result2(r, err))
		r, err = l.DryRun(ctx, sell, p.wallet)
		check(pool+": sell 100% as a holder", err == nil && r.Err == "", result2(r, err))
		// When two copies share a token we sell one copy's exact token count.
		half := exec.Order{Mint: p.mint, Side: model.SideSell, Tokens: p.buyTokens / 2, State: st}
		r, err = l.DryRun(ctx, half, p.wallet)
		check(pool+fmt.Sprintf(": sell exactly %.0f tokens as a holder", half.Tokens), err == nil && r.Err == "", result2(r, err))

		bc, err := rpc.GetBalanceChange(ctx, p.buySig, p.wallet, p.mint)
		// On-chain SOL out includes the wallet's own priority and bot fees, which the stream leaves out.
		ok := err == nil && math.Abs(-bc.SolDelta-p.buySol) <= p.buySol*0.15 && bc.TokenDelta > 0
		check(pool+": read a real fill", ok, fmt.Sprintf("their buy %s: %.4f SOL out, %.0f tokens in (recorded %.4f SOL) %v",
			p.buySig[:8], -bc.SolDelta, bc.TokenDelta, p.buySol, errStr(err)))
		fmt.Println()
	}
	expiry(ctx, db, l, rpc, c, funded)

	calls, _ := rpc.Calls()
	fmt.Printf("RPC calls used: %d. Nothing was sent.\n", calls)
	if failed {
		os.Exit(1)
	}
}

// expiry checks the late-buy cancel against the real chain.
func expiry(ctx context.Context, db *pgx.Conn, l *exec.Live, rpc *solana.RPC, c config.Config, funded bool) {
	fmt.Printf("late-buy cancel (EXEC_BUY_MAX_LAG=%s):\n", c.ExecBuyMaxLag)
	p, err := find(ctx, db, rpc, "pump", false)
	if err != nil {
		check("late buy: pick a token", false, err.Error())
		return
	}
	now := time.Now()
	buy := exec.Order{Mint: p.mint, Side: model.SideBuy, SolIn: c.ExecSizeUSD / p.solUSD, At: now, Deadline: now.Add(c.ExecBuyMaxLag)}
	r, err := l.DryRun(ctx, buy, "")
	accepted := err == nil && (r.Err == "" || (!funded && noFunds(r.Err)))
	detail := result2(r, err)
	if accepted && !funded {
		detail = "accepted; stops at no SOL, as expected for an unfunded key"
	}
	check("late buy: tx with the short-lived blockhash is accepted", accepted, detail)

	const blocks = 8 // ~3s
	bh, err := rpc.BlockhashExpiringIn(ctx, blocks)
	if err != nil {
		check("late buy: short-lived blockhash", false, err.Error())
		return
	}
	start := time.Now()
	valid, err := rpc.IsBlockhashValid(ctx, bh)
	check("late buy: blockhash usable now", err == nil && valid, fmt.Sprintf("valid=%v %s", valid, errStr(err)))
	var gone time.Duration
	for time.Since(start) < 20*time.Second {
		time.Sleep(500 * time.Millisecond)
		if v, err := rpc.IsBlockhashValid(ctx, bh); err == nil && !v {
			gone = time.Since(start)
			break
		}
	}
	check("late buy: blockhash expires on time", gone > time.Second && gone < 8*time.Second,
		fmt.Sprintf("asked for ~%.1fs of life, stopped working after %.1fs", float64(blocks)*0.4, gone.Seconds()))
	fmt.Println()
}

// find picks a recent open paper copy whose wallet still holds the token (so it
// can stand in as a seller) and whose buy was paid in SOL, like ours. Some wallets
// buy with USDC through a router; their SOL barely moves.
func find(ctx context.Context, db *pgx.Conn, rpc *solana.RPC, pool string, routed bool) (pick, error) {
	rows, err := db.Query(ctx, `select distinct on (p.opened_at, p.wallet, p.mint) p.wallet, p.mint, t.pool, b.signature, b.sol_amount, b.token_amount, p.sol_usd
		from sim_positions p join tokens t on t.mint = p.mint
		join lateral (select signature, sol_amount, token_amount from target_trades where wallet = p.wallet and mint = p.mint and side = 'buy'
			and signature not like '%:%' order by received_at desc limit 1) b on true
		where p.status = 'open' and p.delay_s = 2 and t.pool = $1 and (t.quote_mint <> '') = $2
		order by p.opened_at desc limit 10`, pool, routed)
	if err != nil {
		return pick{}, err
	}
	var ps []pick
	for rows.Next() {
		var p pick
		if err := rows.Scan(&p.wallet, &p.mint, &p.pool, &p.buySig, &p.buySol, &p.buyTokens, &p.solUSD); err != nil {
			return pick{}, err
		}
		ps = append(ps, p)
	}
	rows.Close()
	for _, p := range ps {
		if bal, _, err := rpc.OwnerTokenBalance(ctx, p.wallet, p.mint); err != nil || bal < 1 {
			continue
		}
		if bc, err := rpc.GetBalanceChange(ctx, p.buySig, p.wallet, p.mint); err != nil || -bc.SolDelta < p.buySol/2 {
			continue
		}
		return p, nil
	}
	return pick{}, fmt.Errorf("none of %d open copies on %s has a holder that paid in SOL", len(ps), pool)
}

func noFunds(e string) bool {
	return strings.Contains(e, "AccountNotFound") || strings.Contains(e, "InsufficientFunds")
}

func result(r solana.SimResult) string {
	if r.Err == "" {
		return fmt.Sprintf("would succeed (%d compute units)", r.Units)
	}
	return "would fail: " + r.Err + lastLogs(r.Logs)
}

func result2(r solana.SimResult, err error) string {
	if err != nil {
		return err.Error()
	}
	return result(r)
}

func lastLogs(logs []string) string {
	if len(logs) > 4 {
		logs = logs[len(logs)-4:]
	}
	if len(logs) == 0 {
		return ""
	}
	return "\n    " + strings.Join(logs, "\n    ")
}

func errStr(err error) string {
	if err != nil {
		return err.Error()
	}
	return ""
}
