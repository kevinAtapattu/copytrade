package score

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

func TestDayEvidence(t *testing.T) {
	// Two copies on one day (+5 each), then -2.5 and -2.5 on two other days.
	s := run([]model.SimPosition{closed(5.1, 60, 0.25, 0.30), closed(5.2, 60, 0.25, 0.30),
		closed(3.1, 60, 0.25, 0.225), closed(2.1, 60, 0.25, 0.225)})
	if s.DistinctDays != 3 || math.Abs(s.PnlExBestDayUSD+5) > 1e-9 {
		t.Fatalf("days %d ex best day %v", s.DistinctDays, s.PnlExBestDayUSD)
	}
	// Ex-best-trade is flat at 0 here, so only the day rule sees the full dependence.
	// Mean 1.25/trade = 5%. Day residuals 7.5, -3.75, -3.75: se = sqrt(84.375*3/2)/100.
	want := 5 - Z*100*math.Sqrt(84.375*1.5)/100
	if math.Abs(s.LowerROI-want) > 1e-9 {
		t.Fatalf("lower roi %v want %v", s.LowerROI, want)
	}
}

func TestLowerROIRewardsSteadiness(t *testing.T) {
	var steady, wild []model.SimPosition
	for i := range 10 {
		p := 0.27 // +2
		steady = append(steady, closed(float64(i)+1.5, 60, 0.25, p+float64(i%2)*0.01))
		wild = append(wild, closed(float64(i)+1.5, 60, 0.25, []float64{0.05, 0.55}[i%2]))
	}
	a, b := run(steady), run(wild)
	if b.PnlUSD <= a.PnlUSD || a.LowerROI <= 0 || b.LowerROI >= 0 {
		t.Fatalf("steady %+.2f low %.2f, wild %+.2f low %.2f", a.PnlUSD, a.LowerROI, b.PnlUSD, b.LowerROI)
	}
}

func TestLoadDistrustsStaleGains(t *testing.T) {
	ctx, st := context.Background(), store.NewMemory()
	for mint, tok := range map[string]struct {
		age  time.Duration
		pool string
	}{"FRESH": {time.Minute, "pump"}, "OLD": {time.Hour, "pump"}, "FROZEN": {time.Minute, "nonsol"}} {
		at := now.Add(-tok.age)
		st.UpsertTokenFromTrade(ctx, model.Trade{Mint: mint, VSol: 60, VTokens: 5e8, Pool: "pump", ReceivedAt: at})
		if tok.pool != "pump" {
			st.UpsertTokenFromTrade(ctx, model.Trade{Mint: mint, Pool: tok.pool, ReceivedAt: at})
		}
	}
	add := func(id, mint string, cost, got float64) {
		st.UpsertSimPosition(ctx, model.SimPosition{ID: id, Wallet: "W", Mint: mint, DelayS: 2, OpenedAt: now.Add(-2 * time.Hour),
			Status: model.PosOpen, CostSol: cost, ProceedsSol: got, TokensHeld: 1e7, SolUSD: 100})
	}
	add("1", "FRESH", 0.2, 0)  // worth ~1.18 SOL
	add("2", "OLD", 0.2, 0)    // same, but unproven
	add("3", "FROZEN", 0.2, 0) // same
	add("4", "OLD", 0.2, 0.25) // 0.05 already banked
	add("5", "OLD", 2, 0)      // losing even at the old price
	add("6", "GONE", 0.2, 0)   // never priced
	b, err := (&Scorer{Store: st, P: Params{Fees: curve.Fees{}}}).Load(ctx, "W", now)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		pnl   float64
		stale bool
	}{{97.6, false}, {0, true}, {0, true}, {5, true}, {-82.4, true}, {-20, true}} {
		if o := b.Outcomes[i]; math.Abs(o.PnlUSD-want.pnl) > 0.1 || o.Stale != want.stale {
			t.Errorf("copy %d: got %+v want %+v", i+1, o, want)
		}
	}
}

type brokenTokens struct{ *store.Memory }

func (brokenTokens) GetTokens(context.Context, []string) (map[string]model.Token, error) {
	return nil, errors.New("db down")
}

func TestRunReportsTokenErrors(t *testing.T) {
	st := brokenTokens{store.NewMemory()}
	st.AddWallet(context.Background(), model.Wallet{Address: "W", Status: model.StatusBench})
	if _, err := (&Scorer{Store: st}).Run(context.Background(), now); err == nil {
		t.Fatal("a failed lookup must not be scored as worthless coins")
	}
}
