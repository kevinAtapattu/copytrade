// Command wallethistory backfills live, bench and archived watchlist wallets'
// recent pump.fun and PumpSwap trades from the chain into history_trades, and
// records how far back it got in history_coverage. It only reads the chain and never writes the
// tables the simulator, scorer or executor use. Trades already stored are
// skipped, so a capped run can be repeated to get further.
//
//	go run ./cmd/wallethistory [-days 30] [-max-calls 10000] [-max-pages 10] [-rps 2] [-wallet ADDR]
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
	"copytrade/internal/model"
	"copytrade/internal/solana"
	"copytrade/internal/wallethistory"
)

func main() {
	days := flag.Float64("days", 30, "how far back to read")
	maxCalls := flag.Int("max-calls", 10000, "RPC requests for the whole run, retries included, shared evenly between wallets")
	maxPages := flag.Int("max-pages", 10, "signature pages of 1000 per wallet")
	rps := flag.Float64("rps", 2, "RPC calls per second")
	only := flag.String("wallet", "", "scan one of the listed wallets instead of all")
	flag.Parse()
	if !(*days > 0 && *days <= 365) || *maxCalls <= 0 || *maxPages <= 0 || !(*rps > 0 && *rps <= 10) {
		log.Fatal("-days must be in (0, 365], -rps in (0, 10], -max-calls and -max-pages above 0")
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
	if _, err := db.Exec(dbCtx, wallethistory.CoverageSchema); err != nil {
		log.Fatal("create history_coverage: ", err)
	}
	st := wallethistory.Store{DB: db}
	wallets, err := st.Wallets(dbCtx)
	if err != nil {
		log.Fatal("list wallets: ", err)
	}
	if *only != "" {
		wallets = slices.DeleteFunc(wallets, func(w wallethistory.Wallet) bool { return w.Address != *only })
	}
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
	scan := &wallethistory.Scanner{Chain: rpc, MaxPages: *maxPages,
		Save: func(ts []model.Trade) error { return st.SaveTrades(dbCtx, ts) }}

	since := time.Now().UTC().Add(-time.Duration(*days * 24 * float64(time.Hour)))
	fmt.Printf("%d wallets (live %d, bench %d, archived %d), back to %s, at most %d RPC calls\n",
		len(wallets), groups["live"], groups["bench"], groups["archived"], since.Format(time.RFC3339), *maxCalls)
	complete, trades := 0, 0
	var missing []string
	for i, w := range wallets {
		if ctx.Err() != nil {
			missing = append(missing, w.Address+" not scanned: interrupted")
			continue
		}
		known, err := st.Known(dbCtx, w.Address, since)
		if err != nil {
			log.Fatal("stored trades (history_trades needs migration 005): ", err)
		}
		// What quiet wallets leave unused goes to the ones after them.
		start := budget.Used
		budget.Limit = start + (*maxCalls-start)/(len(wallets)-i)
		cov, err := scan.Scan(ctx, w.Address, since, known)
		if err != nil {
			log.Fatal("save trades: ", err)
		}
		cov.RPCCalls = budget.Used - start
		if err := st.SaveCoverage(dbCtx, cov); err != nil {
			log.Fatal("save coverage: ", err)
		}
		trades += cov.Trades
		state, from := "partial", "nothing"
		if cov.Complete {
			complete++
			state = "complete"
		}
		if cov.CoveredFrom != nil {
			from = cov.CoveredFrom.Format(time.RFC3339)
		}
		fmt.Printf("%s %s %s from=%s new_trades=%d known_txs=%d signatures=%d tx_errors=%d calls=%d stop=%q\n",
			w.Address, w.Group, state, from, cov.Trades, len(known), cov.Signatures, cov.TxErrors, cov.RPCCalls, cov.StopReason)
		switch {
		case cov.StopReason != "":
			missing = append(missing, fmt.Sprintf("%s stopped early, covered from %s: %s", w.Address, from, cov.StopReason))
		case cov.TxErrors > 0:
			missing = append(missing, fmt.Sprintf("%s has gaps: %d unreadable txs", w.Address, cov.TxErrors))
		case cov.Trades+len(known) == 0:
			missing = append(missing, w.Address+" fully scanned, no trades found")
		}
	}
	fmt.Printf("complete %d/%d wallets, %d new trades, %d/%d RPC calls\n", complete, len(wallets), trades, budget.Used, *maxCalls)
	if len(missing) > 0 {
		fmt.Printf("missing or empty (%d):\n  %s\n", len(missing), strings.Join(missing, "\n  "))
	}
}
