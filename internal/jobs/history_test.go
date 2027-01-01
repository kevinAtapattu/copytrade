package jobs

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/compare"
	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

// scannedStore is a memory store that also holds a chain scan.
type scannedStore struct {
	*store.Memory
	old []model.Trade
	cov *store.HistoryCoverage
}

func (s scannedStore) ListHistoryTrades(context.Context, string) ([]model.Trade, error) {
	return s.old, nil
}

func (s scannedStore) LatestCoverage(context.Context, string) (*store.HistoryCoverage, error) {
	return s.cov, nil
}

// flips is two round trips a day for days [from, to), 1 SOL in and out SOL back.
func flips(from, to int, out float64) (ts []model.Trade) {
	for d := from; d < to; d++ {
		for k := range 2 {
			id, at := fmt.Sprint(d, "-", k), t0.AddDate(0, 0, d).Add(time.Duration(6+k)*time.Hour)
			ts = append(ts,
				model.Trade{Signature: "b" + id, Trader: "W", Mint: id, Side: model.SideBuy, SolAmount: 1, TokenAmount: 100, NewTokenBalance: 100, Pool: "pump", ReceivedAt: at},
				model.Trade{Signature: "s" + id, Trader: "W", Mint: id, Side: model.SideSell, SolAmount: out, TokenAmount: 100, Pool: "pump", ReceivedAt: at.Add(time.Minute)})
		}
	}
	return ts
}

func TestTraderHistory(t *testing.T) {
	ctx, now := context.Background(), t0.AddDate(0, 0, 20)
	from := t0
	cov := store.HistoryCoverage{RunAt: now.Add(-time.Hour), CoveredFrom: &from, Complete: true, TransfersOnly: true}
	st := scannedStore{newWallet(model.StatusBench), flips(0, 30, 1.5), &cov} // the last 10 days are still to come
	for _, tr := range flips(0, 5, 1.5) {
		st.InsertTargetTrade(ctx, tr) // tracked and scanned: counts once
	}
	h, err := traderHistory(ctx, st, copyCosts{CopyOnlyParams: compare.CopyOnlyParams{Fees: curve.Fees{PumpPct: 1}}}, "W", now)
	if err != nil || len(h.Sales) != 40 || !h.From.Equal(from) {
		t.Fatalf("sales %d from %v: %v", len(h.Sales), h.From, err)
	}
	cost := 0.0
	for _, c := range h.Costs {
		cost += c.Sol
	}
	if math.Abs(cost-40*0.025) > 1e-9 {
		t.Fatalf("fees %v", cost)
	}
	for name, c := range map[string]store.HistoryCoverage{
		"errors":   {RunAt: cov.RunAt, CoveredFrom: &from},
		"old scan": {RunAt: now.AddDate(0, 0, -8), CoveredFrom: &from, Complete: true},
	} {
		st.cov = &c
		h, _ := traderHistory(ctx, st, copyCosts{CopyOnlyParams: compare.CopyOnlyParams{SizeUSD: 25, SolUSD: 100}}, "W", now)
		if !h.Copy.Partial || h.Copy.Days != 20 {
			t.Errorf("%s: estimate should start where the scan stopped and say it is partial: %+v", name, h.Copy)
		}
		if !h.From.IsZero() {
			t.Errorf("%s: should not vouch for the record", name)
		}
	}
}

func TestHistoryCostsCountUnsoldCoins(t *testing.T) {
	c := historyCosts([]model.Trade{{Mint: "A", Side: model.SideBuy, SolAmount: 4, TokenAmount: 100}, {Mint: "A", Side: model.SideSell, SolAmount: 9, TokenAmount: 25},
		{Mint: "B", Side: model.SideBuy, SolAmount: 500, TokenAmount: 100, Pool: "nonsol"}}, curve.Fees{})
	if len(c) != 2 || c[0].Sol != 3 || c[1].Sol != 0 {
		t.Fatalf("want 3 SOL unsold: %+v", c)
	}
}

// A great record of their own ranks a wallet but never starts a holdout. A losing one
// stops a wallet whose paper copies look good.
func TestHistoryAloneNeverPromotes(t *testing.T) {
	ctx, from := context.Background(), t0.AddDate(0, 0, -40)
	for _, c := range []struct {
		out    float64
		copies bool
		want   string
	}{{1.5, false, model.StatusBench}, {1.5, true, model.StatusLive}, {0.5, true, model.StatusBench}} {
		mem := newWallet(model.StatusBench)
		if c.copies {
			copies(mem, 0, 20, 2)
		}
		var w model.Wallet
		for d := 1; d <= 17; d++ {
			now := t0.AddDate(0, 0, d)
			st := scannedStore{mem, flips(-30, 20, c.out), &store.HistoryCoverage{RunAt: now, CoveredFrom: &from, Complete: true}}
			if _, _, err := ScoreAndRotate(ctx, st, bus.NewMemory(), testCfg, now); err != nil {
				t.Fatal(err)
			}
			w, _, _ = mem.GetWallet(ctx, "W")
		}
		ss, _ := mem.LatestScores(ctx)
		for _, s := range ss {
			if (s.HistoryScore > 0) != (c.out > 1) || (s.Score > s.CopyScore) != (c.out > 1) {
				t.Errorf("out %v: %+v", c.out, s)
			}
		}
		if w.Status != c.want {
			t.Errorf("out %v copies %v: %s, want %s", c.out, c.copies, w.Status, c.want)
		}
	}
}
