package jobs

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

func paperBuys(st store.Store, wallet string, n int, moved float64, at time.Time) {
	for i := range n {
		st.InsertSimTrade(context.Background(), model.SimTrade{ID: fmt.Sprint(wallet, i), TargetSig: fmt.Sprint(i), Wallet: wallet, DelayS: 2, Side: model.SideBuy,
			TargetAt: at, FillAt: at, TargetPrice: 1, SpotPrice: 1 + moved, SolUSD: 80})
	}
}

func TestCopyPremium(t *testing.T) {
	ctx, now := context.Background(), t0.AddDate(0, 0, 20)
	st := newWallet(model.StatusBench)
	for _, w := range []string{"X", "Y", "Z"} {
		st.AddWallet(ctx, model.Wallet{Address: w, Status: model.StatusBench})
	}
	st.AddWallet(ctx, model.Wallet{Address: "gone", Status: model.StatusDropped})
	paperBuys(st, "X", 200, 0.10, t0)
	paperBuys(st, "Y", 200, 0.20, t0)
	paperBuys(st, "Z", 200, 0.50, t0)
	paperBuys(st, "W", 1, 2, t0)
	paperBuys(st, "gone", 200, 0, t0)
	c, err := loadCopyCosts(ctx, st, testCfg, now)
	if err != nil || math.Abs(c.typical-0.20) > 1e-9 || c.SolUSD != 80 {
		t.Fatalf("typical %v at $%v: %v", c.typical, c.SolUSD, err)
	}
	if v := c.premium["Z"]; v < 0.45 || v > 0.5 {
		t.Errorf("200 copies should speak for themselves: %v", v)
	}
	if v := c.premium["W"]; v < 0.2 || v > 0.26 {
		t.Errorf("one copy should stay near the typical: %v", v)
	}
}

// Without a scan the record only reaches back to the first trade, and says so.
func TestCopyEstimateDays(t *testing.T) {
	now := t0.AddDate(0, 0, 40)
	cost := copyCosts{}
	cost.SizeUSD, cost.SolUSD = 25, 100
	if e := cost.estimate(flips(28, 40, 1.5), time.Time{}, "W", now); math.Abs(e.Days-11.75) > 1e-9 {
		t.Errorf("no scan: %+v", e)
	}
	if e := cost.estimate(flips(0, 40, 1.5), t0, "W", now); e.Days != 30 {
		t.Errorf("full scan: %+v", e)
	}
}

// The trader's own profit lifts a score only when a copy would have shared it.
func TestUncopyableProfitDoesNotLift(t *testing.T) {
	ctx, now, from := context.Background(), t0.AddDate(0, 0, 20), t0.AddDate(0, 0, -40)
	cfg := testCfg
	cfg.SolUSDFallback = 100
	for _, c := range []struct {
		name  string
		out   float64
		exit  float64 // SOL reserve they leave after selling
		check func(s model.Score) bool
	}{
		{"we'd win too", 1.5, 150, func(s model.Score) bool { return s.HistoryScore > 0 && s.Score > s.CopyScore }},
		{"they win, we'd lose", 1.5, 90, func(s model.Score) bool { return s.HistoryScore == 0 && s.Score == s.CopyScore }},
		{"they lose", 0.5, 50, func(s model.Score) bool { return s.HistoryScore < 0 && s.Score < s.CopyScore }},
	} {
		ts := flips(-10, 20, c.out)
		for i := range ts {
			ts[i].VSol, ts[i].VTokens = 100, 4e8
			if ts[i].Side == model.SideSell {
				ts[i].VSol = c.exit
			}
		}
		st := scannedStore{newWallet(model.StatusBench), ts, &store.HistoryCoverage{RunAt: now, CoveredFrom: &from, Complete: true}}
		ss, _, err := ScoreAndRotate(ctx, st, bus.NewMemory(), cfg, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ss {
			if !c.check(s) {
				t.Errorf("%s: %+v, estimate %+v", c.name, s, s.CopyOnly)
			}
			if (s.CopyOnly != nil) != (s.DelayS == 2 && s.WindowDays == 30) {
				t.Errorf("%s: estimate on the %dd +%ds row", c.name, s.WindowDays, s.DelayS)
			}
		}
	}
}
