package screen

import (
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mr-tron/base58"
)

type candidate struct {
	Address, Source string
	priority        float64
}

// ReadCandidates lists each address once, best priority first. Sources are joined.
func ReadCandidates(files []string) ([]candidate, error) {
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

// writeRows ranks rows and writes them as the CSV cmd/screen documents.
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
