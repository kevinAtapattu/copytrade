// Command screen looks for wallets worth copying in lists of candidate addresses. It
// reads up to 30 days of each from the chain, dropping plainly useless ones after the
// first few hundred transactions, and ranks the rest by the same "if you copied only
// them" estimate as the Wallets page (docs/qualification.md).
//
// Each candidate file is a CSV with the header address,source,priority,note; priority 1
// is scanned first, blank last. What was read is kept in -cache, one file per wallet, so
// a rerun spends nothing on finished wallets and -max-credits 0 only writes the ranking
// again. Delete a wallet's file to scan it from scratch. Needs Helius. The database is
// only read, for the entry premium and SOL price; -premium does without it.
//
// The ranking uses copies opened before the last 10 days. Those opened since are in the
// late columns, to confirm a pick with and not to pick by.
//
//	go run ./cmd/screen [-max-credits 20000] [-wallet-credits 250] [-rps 2] [-premium 0.12] [-cache DIR] [-out FILE] candidates.csv...
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"copytrade/internal/compare"
	"copytrade/internal/config"
	"copytrade/internal/jobs"
	"copytrade/internal/jupiter"
	"copytrade/internal/quote"
	"copytrade/internal/screen"
	"copytrade/internal/store"
)

func main() {
	maxCredits := flag.Int("max-credits", 20000, "Helius credits this run may spend")
	walletCredits := flag.Int("wallet-credits", 250, "Helius credits per wallet, earlier runs included; 100 transactions cost about 10")
	rps := flag.Float64("rps", 2, "requests per second, all wallets together")
	premium := flag.Float64("premium", -1, "how far above their price we buy, 0.12 = 12%; below 0 takes what the scorer uses from the database")
	dir := flag.String("cache", "screen-cache", "directory for what was read")
	out := flag.String("out", "screen.csv", "where to write the ranking")
	flag.Parse()
	if flag.NArg() == 0 || *maxCredits < 0 || *walletCredits <= 0 || !(*rps > 0 && *rps <= 10) || !(*premium <= 2) {
		log.Fatal("give candidate CSVs; -rps must be in (0, 10], -wallet-credits above 0, -max-credits 0 or more, -premium at most 2")
	}
	cands, err := screen.ReadCandidates(flag.Args())
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}
	c := config.Load()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	rates := store.NewMemory() // the database is only read
	params, err := costs(ctx, c, *premium, rates)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("%d candidates, at most %d credits, %d per wallet, premium %.1f%% for wallets we never copied\n",
		len(cands), *maxCredits, *walletCredits, params("").Premium*100)
	spent, err := screen.Run(ctx, c.SolanaRPCURL, cands, *dir, *out, *maxCredits, *walletCredits, *rps,
		quote.New(ctx, jupiter.NewJupiter(c.JupiterURL), rates), params)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d credits spent, ranking in %s\n", spent, *out)
}

// costs is what a copy costs us by wallet, measured as the scorer does. It copies the
// stored rates of quote tokens to rates.
func costs(ctx context.Context, c config.Config, premium float64, rates *store.Memory) (func(string) compare.CopyOnlyParams, error) {
	if premium >= 0 {
		params, err := jobs.CopyParams(ctx, store.NewMemory(), c, time.Now())
		return func(w string) compare.CopyOnlyParams {
			p := params(w)
			p.Premium = premium
			return p
		}, err
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL is not a URL") // err would quote it
	}
	q := u.Query()
	q.Set("default_transaction_read_only", "on")
	u.RawQuery = q.Encode()
	dbCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pg, err := store.OpenPostgres(dbCtx, u.String())
	if err != nil {
		return nil, errors.New("database connection failed: check DATABASE_URL, or pass -premium")
	}
	defer pg.Close()
	qs, err := pg.ListQuoteTokens(dbCtx)
	if err != nil {
		return nil, errors.New("reading quote_tokens failed: run cmd/migrate")
	}
	for _, q := range qs {
		_ = rates.SaveQuoteToken(ctx, q)
	}
	return jobs.CopyParams(dbCtx, pg, c, time.Now())
}
