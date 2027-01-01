package jobs

import (
	"context"
	"math"
	"time"

	"copytrade/internal/compare"
	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/score"
	"copytrade/internal/store"
)

const (
	// scanMaxAge is how old a chain scan can be and still vouch for the record: trades
	// after it come from the live stream alone, which misses some.
	scanMaxAge = 7 * 24 * time.Hour
	// storeMaxRows is the most rows a store list returns.
	storeMaxRows = 100000
)

// traderHistory reads what a trader made at their own size, from the trades we tracked
// and the ones a scan backfilled. Stores without scans give the tracked trades only.
// shortcut: reads every stored trade of a wallet each run, cache it if runs get slow.
func traderHistory(ctx context.Context, st store.Store, cost copyCosts, wallet string, now time.Time) (score.History, error) {
	var h score.History
	trades, err := st.ListTargetTrades(ctx, store.TradeFilter{Wallet: wallet})
	if err != nil {
		return h, err
	}
	truncated := len(trades) >= storeMaxRows
	if l, ok := st.(interface {
		ListHistoryTrades(context.Context, string) ([]model.Trade, error)
	}); ok {
		old, err := l.ListHistoryTrades(ctx, wallet)
		if err != nil {
			return h, err
		}
		trades = compare.MergeTrades(trades, old)
	} else {
		trades = compare.MergeTrades(trades, nil)
	}
	var read time.Time // how far back the latest scan got, whole or not
	if l, ok := st.(interface {
		LatestCoverage(context.Context, string) (*store.HistoryCoverage, error)
	}); ok {
		c, err := l.LatestCoverage(ctx, wallet)
		if err != nil {
			return h, err
		}
		if c != nil && c.CoveredFrom != nil {
			read = *c.CoveredFrom
		}
		// A transfers-only scan counts too: every buy or sell moves a token of the wallet.
		if c != nil && c.Complete && c.CoveredFrom != nil && !truncated && now.Sub(c.RunAt) <= scanMaxAge {
			h.From = *c.CoveredFrom
		}
	}

	past := trades[:0]
	for _, t := range trades {
		if !t.ReceivedAt.After(now) {
			past = append(past, t)
		}
	}
	for _, x := range compare.Realized(past) {
		h.Sales = append(h.Sales, score.HistoryEntry{Mint: x.Mint, At: x.At, Sol: x.PnlSol, Gap: x.Gap != ""})
	}
	h.Costs = historyCosts(past, cost.Fees)
	h.Copy = cost.estimate(past, read, wallet, now)
	if h.Copy != nil {
		h.Copy.Partial = h.From.IsZero()
	}
	return h, nil
}

// historyCosts lists venue fees, and the price of coins bought but never sold: a wallet
// that only sells its winners would look good without them.
func historyCosts(trades []model.Trade, fees curve.Fees) []score.HistoryEntry {
	usable := func(v float64) bool { return v > 0 && !math.IsInf(v, 0) }
	bought, sold := map[string]float64{}, map[string]float64{}
	for _, t := range trades {
		if !usable(t.TokenAmount) {
			continue
		}
		if t.Side == model.SideBuy {
			bought[t.Mint] += t.TokenAmount
		} else {
			sold[t.Mint] += t.TokenAmount
		}
	}
	var out []score.HistoryEntry
	for _, t := range trades {
		if !model.Priced(t.Pool) || !usable(t.SolAmount) {
			continue
		}
		pct := fees.PumpPct
		if t.Pool == model.PoolPumpSwap {
			pct = fees.AMMPct
		}
		cost := t.SolAmount * pct / 100
		if in := bought[t.Mint]; t.Side == model.SideBuy && in > 0 {
			cost += t.SolAmount * max(1-sold[t.Mint]/in, 0)
		}
		out = append(out, score.HistoryEntry{Mint: t.Mint, At: t.ReceivedAt, Sol: cost})
	}
	return out
}
