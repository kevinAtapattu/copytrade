// Package exec copies live wallets: paper by default, real transactions only
// when LIVE_TRADING=true.
package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/mr-tron/base58"

	"copytrade/internal/config"
	"copytrade/internal/curve"
	"copytrade/internal/jupiter"
	"copytrade/internal/solana"
)

// Result is one executed trade.
type Result struct {
	Signature string
	SolAmount float64 // buy: SOL spent (all-in); sell: SOL received (net)
	Tokens    float64
	FeesSol   float64
	FilledAt  time.Time
	Attempts  int
}

// Order is what the executor wants done.
type Order struct {
	Mint    string
	Side    string  // buy | sell
	SolIn   float64 // buys
	Tokens  float64 // sells: token amount we expect to sell
	SellPct float64 // sells: percent of our balance (0-100); 0 sells exactly Tokens
	State   curve.State
	At      time.Time // event time (paper fills use this)
	// Deadline (buys): give up if the buy can't land by then. Zero = no limit.
	Deadline time.Time
	// RefPrice (buys) is the SOL per token they paid, for MaxPremiumPct. 0 uses State.
	RefPrice float64
	// ID and Key are required when Live has a Journal. ID names this order and is
	// sent at most once; only one order per Key can be unresolved at a time.
	ID, Key string
	// Meta is saved with the order, for whatever the caller needs after a crash.
	Meta json.RawMessage
	// Abort (buys) is asked right before each new tx is sent. An error stops the
	// order with nothing more sent. nil = never.
	Abort func() error
}

type Trader interface {
	Execute(ctx context.Context, o Order) (Result, error)
	Mode() string
}

// Paper fills against the current curve state with the same fees a live trade pays.
type Paper struct {
	Fees curve.Fees
}

func (p Paper) Mode() string { return "paper" }

func (p Paper) Execute(_ context.Context, o Order) (Result, error) {
	var f curve.Fill
	var err error
	if o.Side == "buy" {
		f, err = curve.Buy(o.State, o.SolIn, p.Fees)
	} else {
		f, err = curve.Sell(o.State, o.Tokens, p.Fees)
	}
	if err != nil {
		return Result{Attempts: 1}, err
	}
	return Result{SolAmount: f.SolAmount, Tokens: f.Tokens, FeesSol: f.PumpFeeSol + f.BotFeeSol + f.NetworkSol,
		FilledAt: o.At, Attempts: 1}, nil
}

// Live builds the tx with PumpPortal's local trade API, signs it locally, sends it
// through our RPC (or Jito), waits for confirmation, and reads the real fill.
// Two kinds of order are built with Jupiter instead, see jupiter().
type Live struct {
	Key         solana.Keypair
	RPC         *solana.RPC
	TradeURL    string
	SlippagePct float64
	PriorityFee float64
	JitoTipSol  float64
	JitoURL     string
	Jupiter     *jupiter.Jupiter // nil = PumpPortal for everything, and no coins priced in another token
	MaxAttempts int
	HTTP        *http.Client
	ConfirmWait time.Duration
	// MaxPremiumPct skips a buy that would pay more than this much over RefPrice. 0 = off.
	MaxPremiumPct float64
	Journal       *Journal // nil = orders don't survive a crash and aren't deduplicated
}

// NewLive sets up the live trader from config, without a Journal.
func NewLive(c config.Config, key solana.Keypair) *Live {
	l := &Live{Key: key, RPC: solana.NewRPC(c.SolanaRPCURL), TradeURL: c.PumpPortalTradeURL, SlippagePct: c.ExecSlippagePct,
		MaxPremiumPct: c.ExecMaxPremiumPct, PriorityFee: c.ExecPriorityFee, JitoTipSol: c.JitoTipSol, JitoURL: c.JitoURL,
		MaxAttempts: c.ExecMaxAttempts, HTTP: &http.Client{Timeout: 15 * time.Second}, ConfirmWait: 30 * time.Second}
	if c.JupiterURL != "" {
		l.Jupiter = jupiter.NewJupiter(c.JupiterURL)
		l.Jupiter.SlippageBps, l.Jupiter.HTTP = int(c.ExecSlippagePct*100), l.HTTP
		l.Jupiter.Gap = 0 // orders don't queue behind each other
	}
	return l
}

func (l *Live) Mode() string { return "live" }

type tradeReq struct {
	PublicKey        string  `json:"publicKey"`
	Action           string  `json:"action"`
	Mint             string  `json:"mint"`
	Amount           any     `json:"amount"`
	DenominatedInSol string  `json:"denominatedInSol"`
	Slippage         float64 `json:"slippage"`
	PriorityFee      float64 `json:"priorityFee"`
	Pool             string  `json:"pool"`
}

func (l *Live) request(o Order) tradeReq {
	r := tradeReq{PublicKey: l.Key.PublicBase58(), Action: o.Side, Mint: o.Mint, Slippage: l.SlippagePct,
		PriorityFee: l.PriorityFee, Pool: "auto"} // auto: still works after the token migrates off the curve
	if o.State.AMM {
		// The trade we follow was on PumpSwap. Right after a token migrates, "auto"
		// still builds a bonding-curve tx that fails with 6005 (curve complete), so
		// name the pool (seen Nov 18: a copy-sell failed 3 times this way).
		r.Pool = "pump-amm"
	}
	if o.Side == "buy" {
		r.Amount, r.DenominatedInSol = round(o.SolIn, 6), "true"
	} else if o.SellPct <= 0 {
		// Exact count, rounded down to pump.fun's 6 decimals so we never ask for more than we hold.
		r.Amount, r.DenominatedInSol = strconv.FormatFloat(math.Floor(o.Tokens*1e6)/1e6, 'f', 6, 64), "false"
	} else {
		pct := o.SellPct
		if pct >= 99.9 {
			pct = 100
		}
		r.Amount, r.DenominatedInSol = strconv.FormatFloat(pct, 'f', 2, 64)+"%", "false"
	}
	if l.JitoTipSol > 0 {
		r.PriorityFee = l.JitoTipSol // for bundles the first tx's priorityFee is the Jito tip
	}
	return r
}

// build asks for a fresh transaction (fresh blockhash every call) for owner, and
// says whether to send it as a Jito bundle. PumpPortal can't build a bundle sell
// for a token still on the bonding curve (400 "isCashbackCoin", seen Nov 2026), so
// a bundle it won't build falls back to a normal tx sent through our RPC.
func (l *Live) build(ctx context.Context, o Order, owner string) (*solana.Tx, bool, error) {
	if l.jupiter(o) {
		tx, err := l.buildJupiter(ctx, o, owner)
		return tx, false, err
	}
	req := l.request(o)
	req.PublicKey = owner
	if l.JitoTipSol > 0 {
		body, _ := json.Marshal([]tradeReq{req})
		data, err := l.call(ctx, body)
		if err == nil {
			var txs []string
			if err := json.Unmarshal(data, &txs); err != nil || len(txs) == 0 {
				return nil, false, fmt.Errorf("trade-local bundle response: %v", err)
			}
			raw, err := base58.Decode(txs[0])
			if err != nil {
				return nil, false, err
			}
			tx, err := solana.ParseTx(raw)
			return tx, true, err
		}
		slog.Warn("jito bundle not built, sending a normal tx", "side", o.Side, "mint", o.Mint, "err", err)
		req.PriorityFee = l.PriorityFee
	}
	body, _ := json.Marshal(req)
	data, err := l.call(ctx, body)
	if err != nil {
		return nil, false, fmt.Errorf("trade-local %w", err)
	}
	tx, err := solana.ParseTx(data)
	return tx, false, err
}

// jupiter says whether o is built with Jupiter. PumpPortal prices buys on graduated
// (PumpSwap) tokens without the pool's virtual SOL reserve, so on a fresh pool its max
// spend is far too low and the buy fails on-chain (see docs/DECISIONS.md). And it can't
// be trusted to trade SOL for a coin priced in another token.
func (l *Live) jupiter(o Order) bool {
	return o.State.Routed || o.Side == "buy" && o.State.AMM && l.Jupiter != nil
}

// buildJupiter gets a quote for o between SOL and the coin and the swap tx for it.
// Jupiter is sent through our RPC even when Jito is on (its tx carries no tip).
func (l *Live) buildJupiter(ctx context.Context, o Order, owner string) (*solana.Tx, error) {
	if l.Jupiter == nil {
		return nil, &fatalErr{errors.New("coin is priced in another token than SOL, which needs JUPITER_URL")}
	}
	in, out, amount := solana.WSOL, o.Mint, uint64(o.SolIn*solana.LamportsPerSol)
	if o.Side == "sell" {
		in, out = o.Mint, solana.WSOL
		bal, _, err := l.RPC.OwnerTokenBalance(ctx, owner, o.Mint)
		if err != nil {
			return nil, fmt.Errorf("token balance: %w", hideURL(err))
		}
		amount = uint64(math.Round(bal * 1e6)) // pump.fun tokens have 6 decimals
		if o.SellPct < 99.9 {
			amount = min(amount, uint64(o.Tokens*1e6))
		}
		if amount == 0 {
			return nil, errors.New("no tokens in the wallet to sell")
		}
	}
	quote, err := l.Jupiter.Quote(ctx, in, out, amount)
	if err != nil {
		return nil, err
	}
	if o.Side == "buy" && l.MaxPremiumPct > 0 {
		if err := l.checkPremium(o, float64(quote.OutAmount)/1e6); err != nil {
			return nil, err
		}
	}
	raw, err := l.Jupiter.Swap(ctx, quote, owner, int64(l.PriorityFee*solana.LamportsPerSol))
	if err != nil {
		return nil, err
	}
	return solana.ParseTx(raw)
}

// call asks PumpPortal to build a tx.
func (l *Live) call(ctx context.Context, body []byte) ([]byte, error) {
	hr, _ := http.NewRequestWithContext(ctx, http.MethodPost, l.TradeURL, bytes.NewReader(body))
	hr.Header.Set("Content-Type", "application/json")
	resp, err := l.HTTP.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %.200s", resp.Status, data)
	}
	return data, nil
}

// checkPremium refuses a buy whose SolIn now gets so few tokens that it pays more
// than MaxPremiumPct over what they paid.
func (l *Live) checkPremium(o Order, tokens float64) error {
	ref := o.RefPrice
	if ref <= 0 {
		ref = o.State.Price()
	}
	if ref <= 0 || !(tokens > 0) {
		return &fatalErr{errors.New("buy not sent: can't compare its price with theirs")}
	}
	if p := curve.PremiumPct(o.SolIn, tokens, ref); p > l.MaxPremiumPct {
		return &fatalErr{fmt.Errorf("buy not sent: price is %.1f%% over theirs (limit %.0f%%)", p, l.MaxPremiumPct)}
	}
	return nil
}

// checkCurvePremium is checkPremium against the bonding curve as it is now.
// Jupiter buys are checked on their quote instead.
func (l *Live) checkCurvePremium(ctx context.Context, o Order) error {
	if o.State.AMM {
		return &fatalErr{errors.New("buy not sent: no PumpSwap price to check without Jupiter")}
	}
	addr, err := curve.DeriveBondingCurve(o.Mint)
	if err != nil {
		return err
	}
	datas, err := l.RPC.GetMultipleAccounts(ctx, []string{addr})
	if err != nil {
		return fmt.Errorf("buy not sent, curve price: %w", err)
	}
	acc, err := curve.ParseAccount(datas[0])
	if err != nil {
		return fmt.Errorf("buy not sent, curve price: %w", err)
	}
	if acc.Complete || acc.QuoteMint != "" {
		return &fatalErr{errors.New("buy not sent: no longer on a SOL bonding curve")}
	}
	tokens, _, err := acc.State.BuyOut(o.SolIn)
	if err != nil {
		return fmt.Errorf("buy not sent, curve price: %w", err)
	}
	return l.checkPremium(o, tokens)
}

// refused means the node turned the tx down before passing it on (bad params or
// signature). Any other error, "already processed" or "node is behind" included,
// can come from a tx that still lands.
func refused(err error) bool {
	var rej *solana.RPCError
	return errors.As(err, &rej) && (rej.Code == -32602 || rej.Code == -32003)
}

// send hands the signed tx to the network and returns the Jito bundle id, if any.
// A bundle's tx also goes through our RPC: it is the same signed tx, so it lands
// at most once, and it can still land when Jito drops the bundle or the leader
// doesn't run Jito. It fails only when every route refused it.
func (l *Live) send(ctx context.Context, tx *solana.Tx, jito bool) (string, error) {
	if !jito {
		_, err := l.RPC.SendTransaction(ctx, tx.Raw)
		return "", err
	}
	var id string
	var jitoErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		id, jitoErr = solana.SendJitoBundle(ctx, l.HTTP, l.JitoURL, []string{base58.Encode(tx.Raw)})
	}()
	_, rpcErr := l.RPC.SendTransaction(ctx, tx.Raw)
	<-done
	if jitoErr != nil {
		slog.Warn("jito bundle not accepted, sent through RPC only", "err", jitoErr)
		if refused(rpcErr) && !refused(jitoErr) {
			return "", fmt.Errorf("jito may have the tx: %v (rpc: %v)", jitoErr, rpcErr) // not wrapped: not a refusal
		}
		return "", rpcErr
	}
	return id, nil
}

// Execute retries with a freshly built tx. A retry is only sent once the previous
// tx has failed on-chain or can no longer land, so we never double-fill. An
// ErrUncertain error means the tx may have traded: see Resolve.
func (l *Live) Execute(ctx context.Context, o Order) (Result, error) {
	if l.Journal == nil {
		return l.execute(ctx, o)
	}
	if err := l.Journal.claim(o.ID, o.Key, false); err != nil {
		return Result{}, err
	}
	defer l.Journal.release(o.ID)
	res, err := l.execute(ctx, o)
	l.Journal.settle(ctx, o.ID, res, err)
	return res, err
}

// Resolve finds out what happened to an unfinished journaled order. It never
// sends anything. No error: it traded, and Result is the fill. ErrUncertain: still
// unknown, ask again later. ErrUnresolved: it is running now. Any other error: it
// never traded. It can take a few minutes.
func (l *Live) Resolve(ctx context.Context, id string) (Result, error) {
	e, ok := l.Journal.get(id)
	if !ok {
		return Result{}, fmt.Errorf("order %s is not in the journal", id)
	}
	if e.State != EntryPending {
		return e.Result, nil
	}
	if err := l.Journal.claim(id, e.Key, true); err != nil {
		return Result{}, err
	}
	defer l.Journal.release(id)
	res := Result{Signature: e.Signature}
	landed, err := l.confirm(ctx, e.Signature, e.Blockhash, time.Millisecond, nil)
	switch {
	case err == nil && landed:
		res, err = l.fill(ctx, e.Signature, e.Mint, e.Side)
	case err == nil:
		err = errors.New("never landed")
	}
	l.Journal.settle(ctx, id, res, err)
	return res, err
}

func (l *Live) execute(ctx context.Context, o Order) (Result, error) {
	var lastErr error
	var lastSig string // kept on failure so the order can be looked up on-chain
	attempts := max(l.MaxAttempts, 1)
	for i := 1; i <= attempts; i++ {
		if late := tooLate(o, time.Now()); late != nil {
			if i == 1 {
				return Result{}, late
			}
			return Result{Attempts: i - 1, Signature: lastSig}, fmt.Errorf("%w (after: %v)", late, lastErr)
		}
		res, err := l.once(ctx, o)
		res.Attempts = i
		if err == nil {
			return res, nil
		}
		lastErr = err
		if res.Signature != "" {
			lastSig = res.Signature
		}
		var fatal *fatalErr
		if errors.As(err, &fatal) || ctx.Err() != nil {
			break
		}
	}
	return Result{Attempts: attempts, Signature: lastSig}, lastErr
}

// fatalErr ends an order without another attempt.
type fatalErr struct{ error }

func (e *fatalErr) Unwrap() error { return e.error }

// ErrTooLate means a buy was given up because it could no longer land in time.
var ErrTooLate = errors.New("too late")

func tooLate(o Order, now time.Time) error {
	if o.Deadline.IsZero() || now.Before(o.Deadline) {
		return nil
	}
	return fmt.Errorf("%w: %.1fs after their trade, cancelled", ErrTooLate, now.Sub(o.At).Seconds())
}

// blocksLeft is how many ~0.4s blocks remain before the deadline (0 = no deadline).
func blocksLeft(o Order, now time.Time) int {
	if o.Deadline.IsZero() {
		return 0
	}
	return int(o.Deadline.Sub(now) / (400 * time.Millisecond))
}

func (l *Live) once(ctx context.Context, o Order) (Result, error) {
	// With a deadline, fetch an older blockhash (while PumpPortal builds the tx) so
	// the tx expires at the deadline: it lands in time or never, not a minute late.
	var bh string
	var bhErr error
	bhDone := make(chan struct{})
	if n := blocksLeft(o, time.Now()); n > 0 && n < solana.MaxBlockhashAge-10 {
		go func() {
			defer close(bhDone)
			bh, bhErr = l.RPC.BlockhashExpiringIn(ctx, n)
		}()
	} else {
		close(bhDone)
	}
	premium := make(chan error, 1)
	if o.Side == "buy" && l.MaxPremiumPct > 0 && !l.jupiter(o) {
		go func() { premium <- l.checkCurvePremium(ctx, o) }()
	} else {
		premium <- nil
	}
	tx, jito, err := l.build(ctx, o, l.Key.PublicBase58())
	<-bhDone
	premiumErr := <-premium
	if err != nil {
		return Result{}, err
	}
	if bhErr != nil {
		// Without it the tx could land up to a minute late: don't send at all.
		return Result{}, fmt.Errorf("no short-lived blockhash, buy not sent so it can't land late: %w", bhErr)
	}
	if premiumErr != nil {
		return Result{}, premiumErr
	}
	if err := l.checkTx(tx, o, l.Key.PublicBase58()); err != nil {
		return Result{}, &fatalErr{fmt.Errorf("built tx refused, not signed: %w", err)}
	}
	if bh != "" {
		if err := tx.SetBlockhash(bh); err != nil {
			return Result{}, err
		}
	}
	if late := tooLate(o, time.Now()); late != nil {
		return Result{}, &fatalErr{late}
	}
	if err := tx.Sign(l.Key); err != nil {
		return Result{}, &fatalErr{err}
	}
	sig := tx.Signature()
	if l.Journal != nil {
		if err := l.Journal.begin(ctx, Entry{ID: o.ID, Key: o.Key, Mint: o.Mint, Side: o.Side, Meta: o.Meta, Signature: sig,
			Blockhash: tx.BlockhashBase58(), SentAt: time.Now()}); err != nil {
			return Result{}, &fatalErr{err}
		}
	}
	if o.Side == "buy" && o.Abort != nil {
		if err := o.Abort(); err != nil {
			return Result{}, &fatalErr{fmt.Errorf("buy not sent: %w", err)}
		}
	}
	bundle, err := l.send(ctx, tx, jito)
	if err != nil {
		if refused(err) {
			return Result{Signature: sig}, err // safe to rebuild now
		}
		// Anything else: the tx may still have been forwarded. Wait until it
		// lands or its blockhash expires before allowing a retry.
		slog.Warn("send failed, waiting for landing or expiry before retry", "sig", sig, "err", err)
	}
	wait := l.ConfirmWait
	if bh != "" {
		wait = time.Until(o.Deadline) + 2*time.Second // the tx can't land after its blockhash expires
	}
	// Our RPC passes a tx on once (maxRetries 0), so re-send it every second until
	// it lands or expires. Same signature: it can't fill twice.
	resend := func() { _, _ = l.RPC.SendTransaction(ctx, tx.Raw) }
	landed, err := l.confirm(ctx, sig, tx.BlockhashBase58(), wait, resend)
	if err != nil {
		return Result{Signature: sig}, err
	}
	if !landed {
		msg := "not confirmed before blockhash expired"
		if bundle != "" {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			st, err := solana.JitoBundleStatus(cctx, l.HTTP, l.JitoURL, bundle)
			cancel()
			if err != nil {
				st = "unknown: " + err.Error()
			}
			msg += fmt.Sprintf(" (jito bundle %s: %s)", bundle, st)
		}
		return Result{Signature: sig}, errors.New(msg)
	}
	return l.fill(ctx, sig, o.Mint, o.Side)
}

var fillWait = 20 * time.Second // how long a confirmed tx may take to be readable

// fill reads what a confirmed tx did to our balances.
func (l *Live) fill(ctx context.Context, sig, mint, side string) (Result, error) {
	r := Result{Signature: sig, FilledAt: time.Now()}
	for deadline := time.Now().Add(fillWait); ; {
		bc, err := l.RPC.GetBalanceChange(ctx, sig, l.Key.PublicBase58(), mint)
		if err == nil {
			r.FeesSol = bc.FeeSol
			if side == "buy" {
				r.SolAmount, r.Tokens = -bc.SolDelta, bc.TokenDelta
			} else {
				r.SolAmount, r.Tokens = bc.SolDelta, -bc.TokenDelta
			}
			return r, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			// Landed but unreadable: do not retry (that would double the trade).
			return r, &fatalErr{fmt.Errorf("%w: confirmed but could not read fill: %w", ErrUncertain, err)}
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// DryRun builds the exact transaction Execute would send for o and simulates it
// instead of sending it, so nothing is spent. With as == "" it is built for and
// signed by our key (checks signing; fails on funds if the key has no SOL). With
// another funded wallet's address it is built for that wallet and left unsigned,
// which checks the trade itself would go through. A buy with a Deadline gets the
// short-lived blockhash Execute would give it.
func (l *Live) DryRun(ctx context.Context, o Order, as string) (solana.SimResult, error) {
	owner := as
	if owner == "" {
		owner = l.Key.PublicBase58()
	}
	tx, _, err := l.build(ctx, o, owner)
	if err != nil {
		return solana.SimResult{}, err
	}
	if err := l.checkTx(tx, o, owner); err != nil {
		return solana.SimResult{}, fmt.Errorf("built tx refused: %w", err)
	}
	if n := blocksLeft(o, time.Now()); n > 0 && as == "" { // a deadline: use the expiring blockhash, as Execute does
		bh, err := l.RPC.BlockhashExpiringIn(ctx, n)
		if err != nil {
			return solana.SimResult{}, err
		}
		if err := tx.SetBlockhash(bh); err != nil {
			return solana.SimResult{}, err
		}
	}
	if as == "" {
		if err := tx.Sign(l.Key); err != nil {
			return solana.SimResult{}, err
		}
	}
	return l.RPC.SimulateTransaction(ctx, tx.Raw, as == "")
}

// confirm polls until the tx is confirmed (true), failed on-chain (error), or can
// no longer land and never did (false). If it can't tell, the error is ErrUncertain.
func (l *Live) confirm(ctx context.Context, sig, blockhash string, wait time.Duration, resend func()) (bool, error) {
	if wait <= 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	lastSend := time.Now()
	var known uint64 // a finalized block from this slot on knows our blockhash
	for {
		st, err := l.RPC.SignatureStatus(ctx, sig, false)
		if err == nil {
			if known == 0 && st.Slot > 0 {
				known = st.Slot + 10 // the builder's node can be a few slots ahead of ours
			}
			if settled(st) {
				return landed(st)
			}
		}
		if (err != nil || !st.Found) && resend != nil && time.Since(lastSend) >= time.Second && time.Now().Before(deadline) {
			resend()
			lastSend = time.Now()
		}
		if err == nil && !st.Found && time.Now().After(deadline) {
			// It never landed only if the blockhash is dead on the finalized chain and a
			// node at least that far along, searching its history, doesn't know the tx.
			expired, slot, err := l.RPC.BlockhashExpired(ctx, blockhash)
			if err == nil && expired && slot >= known {
				if st, err := l.RPC.SignatureStatus(ctx, sig, true); err == nil && st.Slot >= slot {
					if !st.Found {
						return false, nil
					}
					if settled(st) {
						return landed(st)
					}
				}
			}
		}
		if time.Now().After(deadline.Add(2 * time.Minute)) {
			return false, &fatalErr{fmt.Errorf("%w: confirmation timed out; not retrying to avoid a double fill", ErrUncertain)}
		}
		select {
		case <-ctx.Done():
			return false, &fatalErr{fmt.Errorf("%w: confirmation timed out: %w", ErrUncertain, ctx.Err())}
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// settled: the status, success or failure, is past being dropped with a fork.
func settled(st solana.SigStatus) bool {
	return st.Found && (st.ConfirmationStatus == "confirmed" || st.ConfirmationStatus == "finalized")
}

func landed(st solana.SigStatus) (bool, error) {
	if st.Err != "" {
		return false, fmt.Errorf("tx failed on-chain: %s", st.Err)
	}
	return true, nil
}

func round(f float64, d int) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'f', d, 64), 64)
	return v
}
