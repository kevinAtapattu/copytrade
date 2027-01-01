// Command wallethistory backfills live, bench and archived watchlist wallets'
// recent pump.fun and PumpSwap trades from the chain into history_trades, and
// records how far back it got in history_coverage. It only reads the chain and never writes the
// tables the simulator, scorer or executor use. Transactions a run has read are
// skipped by the next, so a capped run can be repeated to get further.
//
// -bulk needs Helius: it reads up to 1000 full transactions per request, and continues
// where the wallet's last bulk scan stopped. Coverage of a -transfers-only scan is
// limited to transactions that moved a token of the wallet.
//
//	go run ./cmd/wallethistory [-days 30] [-max-calls 10000] [-max-pages 10] [-rps 2] [-wallet ADDR] [-groups live,bench]
//	go run ./cmd/wallethistory -bulk [-transfers-only] [-max-credits 20000] [-resume=false] [-days, -max-pages, -rps, -wallet, -groups as above]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"copytrade/internal/config"
	"copytrade/internal/jupiter"
	"copytrade/internal/model"
	"copytrade/internal/quote"
	"copytrade/internal/solana"
	"copytrade/internal/store"
	"copytrade/internal/wallethistory"
)

func main() {
	days := flag.Float64("days", 30, "how far back to read")
	maxCalls := flag.Int("max-calls", 10000, "RPC requests for the whole run, retries included, shared evenly between wallets (not with -bulk)")
	maxPages := flag.Int("max-pages", 10, "pages of up to 1000 signatures, or transactions with -bulk, per wallet")
	rps := flag.Float64("rps", 2, "RPC calls per second")
	only := flag.String("wallet", "", "scan one of the listed wallets instead of all")
	groupList := flag.String("groups", "live,bench,archived", "wallet groups to scan")
	bulk := flag.Bool("bulk", false, "read full transactions in bulk with Helius's getTransactionsForAddress")
	transfersOnly := flag.Bool("transfers-only", false, "with -bulk: only transactions that moved a token of the wallet, for wallets full of bot spam")
	maxCredits := flag.Int("max-credits", 20000, "with -bulk: Helius credits for the whole run, shared evenly between wallets")
	resume := flag.Bool("resume", true, "with -bulk: continue from the last bulk scan; false reads the whole window again")
	flag.Parse()
	if !(*days > 0 && *days <= 365) || *maxCalls <= 0 || *maxPages <= 0 || !(*rps > 0 && *rps <= 10) {
		log.Fatal("-days must be in (0, 365], -rps in (0, 10], -max-calls and -max-pages above 0")
	}
	if *maxCredits <= 0 || *transfersOnly && !*bulk {
		log.Fatal("-max-credits must be above 0, and -transfers-only needs -bulk")
	}
	wanted := strings.Split(*groupList, ",")
	for _, g := range wanted {
		if g != "live" && g != "bench" && g != "archived" {
			log.Fatal("-groups takes live, bench and archived, separated by commas")
		}
	}
	c := config.Load()
	// Ctrl-C stops the RPC reads; database writes finish on dbCtx.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	dbCtx := context.Background()

	db, err := pgx.Connect(ctx, c.DatabaseURL)
	if err != nil {
		log.Fatal("database connection failed, check DATABASE_URL") // err can quote the URL
	}
	defer db.Close(dbCtx)
	st := wallethistory.Store{DB: db}
	wallets, err := st.Wallets(dbCtx)
	if err != nil {
		log.Fatal("list wallets: ", err)
	}
	wallets = slices.DeleteFunc(wallets, func(w wallethistory.Wallet) bool {
		return !slices.Contains(wanted, w.Group) || *only != "" && w.Address != *only
	})
	if len(wallets) == 0 {
		log.Fatal("no matching live, bench or archived watchlist wallets")
	}
	groups := map[string]int{}
	for _, w := range wallets {
		groups[w.Group]++
	}

	budget := &wallethistory.Budget{Base: http.DefaultTransport}
	rpc := solana.NewRPC(c.SolanaRPCURL)
	rpc.RPS = *rps
	rpc.Client.Transport = budget
	pg, err := store.OpenPostgres(ctx, c.DatabaseURL)
	if err != nil {
		log.Fatal("database connection failed, check DATABASE_URL")
	}
	defer pg.Close()
	scan := &wallethistory.Scanner{Chain: rpc, MaxPages: *maxPages,
		Quotes: quote.New(ctx, jupiter.NewJupiter(c.JupiterURL), pg)}
	limit, unit := *maxCalls, "RPC calls"
	if *bulk {
		limit, unit = *maxCredits, "credits"
		rpc.Client.Timeout = 2 * time.Minute // a page of 1000 full transactions is many MB
	}

	since := time.Now().UTC().Add(-time.Duration(*days * 24 * float64(time.Hour)))
	fmt.Printf("%d wallets (live %d, bench %d, archived %d), back to %s, at most %d %s\n",
		len(wallets), groups["live"], groups["bench"], groups["archived"], since.Format(time.RFC3339), limit, unit)
	complete, trades := 0, 0
	var missing []string
	for i, w := range wallets {
		if ctx.Err() != nil {
			missing = append(missing, w.Address+" not scanned: interrupted")
			continue
		}
		known, err := st.Known(dbCtx, w.Address)
		if err != nil {
			log.Fatal("scanned transactions (history_scanned needs migration 007): ", err)
		}
		knownTxs := len(known) // a bulk scan adds to it
		// What quiet wallets leave unused goes to the ones after them.
		start, used := budget.Spent(), budget.Used
		budget.Limit = start + (limit-start)/(len(wallets)-i)
		scan.Save = func(sig string, ts []model.Trade) error { return st.SaveTx(dbCtx, w.Address, sig, ts) }
		var cov wallethistory.Coverage
		if *bulk {
			var cur wallethistory.Cursor
			if *resume {
				if cur, err = st.Cursor(dbCtx, w.Address, *transfersOnly); err != nil {
					log.Fatal("read resume cursor: ", err)
				}
			}
			b := wallethistory.Bulk{Scanner: scan, RPC: rpc, Budget: budget, TransfersOnly: *transfersOnly,
				SaveCursor: func(c wallethistory.Cursor) error { return st.SaveCursor(dbCtx, w.Address, *transfersOnly, c) }}
			cov, err = b.Scan(ctx, w.Address, since, known, cur)
		} else {
			cov, err = scan.Scan(ctx, w.Address, since, known)
		}
		if err != nil {
			log.Fatal("save trades: ", err)
		}
		cov.RPCCalls = budget.Used - used
		if err := st.SaveCoverage(dbCtx, cov); err != nil {
			log.Fatal("save coverage: ", err)
		}
		trades += cov.Trades
		state, from := "partial", "nothing"
		if cov.Complete {
			complete++
			state = "complete"
		}
		if *transfersOnly {
			state += " (transfers only)"
		}
		if cov.CoveredFrom != nil {
			from = cov.CoveredFrom.Format(time.RFC3339)
		}
		fmt.Printf("%s %s %s from=%s to=%s trades_read=%d known_txs=%d signatures=%d tx_errors=%d calls=%d credits=%d stop=%q\n",
			w.Address, w.Group, state, from, cov.RunAt.Format(time.RFC3339), cov.Trades, knownTxs, cov.Signatures, cov.TxErrors, cov.RPCCalls, budget.Spent()-start, cov.StopReason)
		switch {
		case cov.StopReason != "":
			missing = append(missing, fmt.Sprintf("%s stopped early, covered from %s: %s", w.Address, from, cov.StopReason))
		case cov.TxErrors > 0:
			missing = append(missing, fmt.Sprintf("%s has gaps: %d unreadable txs", w.Address, cov.TxErrors))
		case cov.Trades+knownTxs == 0:
			missing = append(missing, w.Address+" fully scanned, no trades found")
		}
	}
	fmt.Printf("complete %d/%d wallets, %d trades read, %d/%d %s\n", complete, len(wallets), trades, budget.Spent(), limit, unit)
	if len(missing) > 0 {
		fmt.Printf("missing or empty (%d):\n  %s\n", len(missing), strings.Join(missing, "\n  "))
	}
}
