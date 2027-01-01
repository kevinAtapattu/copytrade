package jobs

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/rotation"
	"copytrade/internal/score"
	"copytrade/internal/store"
)

var (
	t0      = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	testCfg = config.Config{CopySizeUSD: 25, BankrollUSD: 500, RotationDelayS: 2, LiveMax: 3, MaxDrawdown: 0.25,
		PromoteMinDays: 14, PromoteMinTrades: 10, LiveMinCopies: 10}
)

// copies adds two closed copies a day for days [from, to), each making usd plus or minus 0.5.
func copies(st store.Store, from, to int, usd float64) {
	for d := from; d < to; d++ {
		for k := range 2 {
			at := t0.AddDate(0, 0, d).Add(time.Duration(6+k) * time.Hour)
			end := at.Add(time.Minute)
			pnl := usd + 0.5*float64(d%2*2-1)
			st.UpsertSimPosition(context.Background(), model.SimPosition{ID: fmt.Sprint(d, "-", k), Wallet: "W", Mint: fmt.Sprint(d, k),
				DelayS: 2, OpenedAt: at, ClosedAt: &end, Status: model.PosClosed, CostSol: 0.25, ProceedsSol: 0.25 + pnl/100, SolUSD: 100})
		}
	}
}

// scoreDays runs the scorer once a day and returns the wallet after the last run.
func scoreDays(t *testing.T, st store.Store, from, to int) model.Wallet {
	t.Helper()
	for d := from; d <= to; d++ {
		if _, _, err := ScoreAndRotate(context.Background(), st, bus.NewMemory(), testCfg, t0.AddDate(0, 0, d)); err != nil {
			t.Fatal(err)
		}
	}
	w, _, _ := st.GetWallet(context.Background(), "W")
	return w
}

func newWallet(status string) *store.Memory {
	st := store.NewMemory()
	st.AddWallet(context.Background(), model.Wallet{Address: "W", Status: status, AddedAt: t0})
	return st
}

func TestHoldoutGatesPromotion(t *testing.T) {
	st := newWallet(model.StatusBench)
	copies(st, 0, 20, 2)
	if w := scoreDays(t, st, 1, 14); w.Status != model.StatusBench {
		t.Fatalf("live before the holdout ended: %+v", w)
	}
	if w := scoreDays(t, st, 15, 17); w.Status != model.StatusLive {
		hs, _ := rotation.LoadHoldouts(context.Background(), st)
		t.Fatalf("steady wallet not promoted: %+v %+v", w, hs)
	}

	// Good enough overall, but the forward copies lose.
	st = newWallet(model.StatusBench)
	copies(st, 0, 8, 8)
	copies(st, 8, 20, -0.6)
	if w := scoreDays(t, st, 1, 17); w.Status != model.StatusBench {
		t.Fatalf("promoted on old profit: %+v", w)
	}
}

// The executor demotes on real losses. Paper profit alone must not bring the wallet back.
func TestRealLossesBlockRepromotion(t *testing.T) {
	ctx := context.Background()
	st := newWallet(model.StatusBench)
	copies(st, 0, 120, 2)
	if w := scoreDays(t, st, 1, 17); w.Status != model.StatusLive {
		t.Fatalf("setup: %+v", w)
	}
	for i := range 10 {
		at := t0.AddDate(0, 0, 18).Add(time.Duration(i) * time.Minute)
		st.UpsertLivePosition(ctx, model.LivePosition{ID: fmt.Sprint(i), Mode: "live", Wallet: "W", OpenedAt: at, ClosedAt: &at,
			Status: model.PosClosed, CostSol: 0.25, ProceedsSol: 0.24, SolUSD: 100})
	}
	st.SetWalletStatus(ctx, "W", model.StatusBench, "demoted: real copies lost money", t0.AddDate(0, 0, 18).Add(time.Hour))
	if w := scoreDays(t, st, 19, 107); w.Status != model.StatusBench {
		t.Fatalf("re-promoted on paper profit: %+v", w)
	}
	if w := scoreDays(t, st, 108, 118); w.Status != model.StatusLive {
		t.Fatalf("old real losses should expire, after a new holdout: %+v", w)
	}
}

// Any demotion cancels the old pass, so the wallet is not back after the 24h cooldown.
func TestDemotionRestartsHoldout(t *testing.T) {
	st := newWallet(model.StatusBench)
	copies(st, 0, 60, 2)
	scoreDays(t, st, 1, 17)
	st.SetWalletStatus(context.Background(), "W", model.StatusBench, "demoted: test", t0.AddDate(0, 0, 18))
	if w := scoreDays(t, st, 19, 38); w.Status != model.StatusBench {
		t.Fatalf("back without a new holdout: %+v", w)
	}
	if w := scoreDays(t, st, 39, 41); w.Status != model.StatusLive {
		t.Fatalf("should return after 14 days plus a 7 day holdout: %+v", w)
	}
}

func TestNonsolDrift(t *testing.T) {
	split := t0
	buys := func(n, off int, at time.Time) (ts []model.Trade) {
		for i := range n {
			pool := "pump"
			if i < off {
				pool = "nonsol"
			}
			ts = append(ts, model.Trade{Side: model.SideBuy, Mint: fmt.Sprint(at.Unix(), i), Pool: pool, ReceivedAt: at})
		}
		return ts
	}
	before, after := split.Add(-time.Hour), split.Add(time.Hour)
	for _, c := range []struct {
		name          string
		prior, recent []model.Trade
		want          bool
	}{
		{"moved off SOL", buys(10, 1, before), buys(10, 7, after), true},
		{"always mixed", buys(10, 5, before), buys(10, 6, after), false},
		{"too few coins", buys(10, 0, before), buys(4, 4, after), false},
		{"one coin bought often", buys(10, 0, before), append(buys(5, 1, after), buys(1, 1, after)...), false},
	} {
		if got := nonsolDrift(append(c.prior, c.recent...), split); (got != "") != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func TestPaperDrift(t *testing.T) {
	ctx := context.Background()
	for usd, want := range map[float64]bool{-3: true, 1.5: false} {
		st := newWallet(model.StatusLive)
		copies(st, 0, 20, 3)
		copies(st, 20, 27, usd)
		sc := score.Scorer{Store: st, P: score.Params{SizeUSD: 25}}
		now := t0.AddDate(0, 0, 27)
		book, err := sc.Load(ctx, "W", now)
		if err != nil {
			t.Fatal(err)
		}
		why, err := drift(ctx, st, model.Wallet{Address: "W", Status: model.StatusLive}, book, testCfg, now)
		if err != nil || strings.Contains(why, "last 7d") != want {
			t.Errorf("recent %+.1f USD: %q %v", usd, why, err)
		}
	}
}
