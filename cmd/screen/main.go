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
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mr-tron/base58"

	"copytrade/internal/compare"
	"copytrade/internal/config"
	"copytrade/internal/jobs"
	"copytrade/internal/store"
)

const workers = 6 // wallets scanned at once: big pages take seconds to arrive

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
	cands, err := readCandidates(flag.Args())
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}
	c := config.Load()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	params, err := costs(ctx, c, *premium)
	if err != nil {
		log.Fatal(err)
	}

	s := &screener{dir: *dir, url: c.SolanaRPCURL, perWallet: *walletCredits, params: params,
		base: &pacer{http.DefaultTransport, time.NewTicker(time.Duration(float64(time.Second) / *rps))}, purse: newPurse(*maxCredits)}
	fmt.Printf("%d candidates, at most %d credits, %d per wallet, premium %.1f%% for wallets we never copied\n",
		len(cands), *maxCredits, *walletCredits, params("").Premium*100)
	rows := make([]row, len(cands))
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range next {
				r, err := s.wallet(ctx, cands[i])
				if err != nil {
					log.Fatal("cache: ", err)
				}
				rows[i] = r
				fmt.Printf("%d/%d %s %s, %.1f days, %d copies, %d credits\n", i+1, len(cands), r.Address, r.stage, r.Days, r.Copies, r.credits)
			}
		})
	}
	for i := range cands {
		next <- i
	}
	close(next)
	wg.Wait()
	if err := writeRows(*out, rows); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d credits spent, ranking in %s\n", *maxCredits-s.purse.left, *out)
}

// costs is what a copy costs us by wallet, measured as the scorer does.
func costs(ctx context.Context, c config.Config, premium float64) (func(string) compare.CopyOnlyParams, error) {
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
	return jobs.CopyParams(dbCtx, pg, c, time.Now())
}

type candidate struct {
	Address, Source string
	priority        float64
}

// readCandidates lists each address once, best priority first. Sources are joined.
func readCandidates(files []string) ([]candidate, error) {
	var out []candidate
	at := map[string]int{}
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		r := csv.NewReader(f)
		r.FieldsPerRecord = -1
		recs, err := r.ReadAll()
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if len(recs) == 0 || !slices.Contains(recs[0], "address") {
			return nil, fmt.Errorf("%s: no address column in the header", name)
		}
		for n, rec := range recs[1:] {
			get := func(col string) string {
				if i := slices.Index(recs[0], col); i >= 0 && i < len(rec) {
					return strings.TrimSpace(rec[i])
				}
				return ""
			}
			c := candidate{get("address"), get("source"), math.Inf(1)}
			if b, err := base58.Decode(c.Address); err != nil || len(b) != 32 {
				log.Printf("%s row %d: skipped, not an address: %q", name, n+2, c.Address)
				continue
			}
			if p := get("priority"); p != "" {
				if c.priority, err = strconv.ParseFloat(p, 64); err != nil {
					return nil, fmt.Errorf("%s row %d: priority %q is not a number", name, n+2, p)
				}
			}
			i, ok := at[c.Address]
			if !ok {
				at[c.Address] = len(out)
				out = append(out, c)
				continue
			}
			out[i].priority = min(out[i].priority, c.priority)
			if c.Source != "" && !slices.Contains(strings.Split(out[i].Source, "+"), c.Source) {
				out[i].Source = strings.TrimPrefix(out[i].Source+"+"+c.Source, "+")
			}
		}
	}
	slices.SortStableFunc(out, func(a, b candidate) int {
		switch {
		case a.priority < b.priority:
			return -1
		case a.priority > b.priority:
			return 1
		}
		return 0
	})
	return out, nil
}

var header = strings.Split("address,source,stage,verdict,days_covered,copies,coins,pnl,pnl_ex_best,pnl_ex_best3,roi,"+
	"late_copies,late_pnl,late_pnl_ex_best,early_copies,early_pnl,early_pnl_ex_best,pnl_premium5,pnl_premium20,premium,"+
	"median_hold_s,fast_share,launch_share,green_days,active_days,left_out,best_coin_share,trades_per_day,last_trade,credits", ",")

func writeRows(name string, rows []row) error {
	rank(rows)
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write(header) // errors stay until Flush
	for _, r := range rows {
		usd := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
		frac := func(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }
		rec := []string{r.Address, r.Source, r.stage, r.Verdict, usd(r.Days), strconv.Itoa(r.Copies), strconv.Itoa(r.Coins),
			usd(r.PnlUSD), usd(r.PnlExBestUSD), usd(r.exBest3), frac(r.ROI),
			strconv.Itoa(r.late.Copies), usd(r.late.PnlUSD), usd(r.late.PnlExBestUSD), "", "", "",
			usd(r.at5), usd(r.at20), frac(r.Premium), usd(r.HoldS), frac(r.FastShare), frac(r.LaunchShare),
			strconv.Itoa(r.greenDays), strconv.Itoa(r.activeDays), strconv.Itoa(r.LeftOut), "", usd(r.perDay), "", strconv.Itoa(r.credits)}
		if r.early != nil { // blank: that part of the window was not read
			rec[14], rec[15], rec[16] = strconv.Itoa(r.early.Copies), usd(r.early.PnlUSD), usd(r.early.PnlExBestUSD)
		}
		if r.PnlUSD > 0 { // a share of a loss means nothing
			rec[26] = frac((r.PnlUSD - r.PnlExBestUSD) / r.PnlUSD)
		}
		if !r.last.IsZero() {
			rec[28] = r.last.UTC().Format(time.RFC3339)
		}
		_ = w.Write(rec)
	}
	w.Flush()
	return errors.Join(w.Error(), f.Close())
}
