package jobs

import (
	"context"
	"fmt"
	"math"
	"time"

	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/score"
	"copytrade/internal/store"
)

// Thresholds are explained in docs/qualification.md.
const (
	driftRecent    = 7 * 24 * time.Hour
	driftMinClosed = 10 // closed copies on each side
	driftMinDays   = 5  // trading days on each side

	liveWindow  = 14 * 24 * time.Hour // real copies judged while live, same as the executor
	benchWindow = 90 * 24 * time.Hour // and how long a losing real record keeps a bench wallet out
)

// drift says how a wallet stopped being the one its record describes, or "". It
// compares the last 7 days with the rest of the 30-day window.
func drift(ctx context.Context, st store.Store, w model.Wallet, book score.Book, c config.Config, now time.Time) (string, error) {
	split, start := now.Add(-driftRecent), now.AddDate(0, 0, -30)
	if why := roiDrift(book.Between(c.RotationDelayS, split, now), book.Between(c.RotationDelayS, start, split.Add(-1)), c.CopySizeUSD); why != "" {
		return why, nil
	}
	since := now.Add(-benchWindow)
	if w.Status == model.StatusLive { // this stint only, so "Make live" gives a clean start
		since = now.Add(-liveWindow)
		if w.StatusAt.After(since) {
			since = w.StatusAt
		}
	}
	ps, err := st.ListLivePositions(ctx, store.LiveFilter{Mode: "live", Wallet: w.Address, Since: since})
	if err != nil {
		return "", err
	}
	return liveLoss(ps, c.LiveMinCopies), nil
}

// roiDrift: losing lately, by more than day-to-day noise explains.
func roiDrift(recent, prior score.Book, sizeUSD float64) string {
	if closedIn(recent) < driftMinClosed || closedIn(prior) < driftMinClosed {
		return ""
	}
	r, rse, rd := score.ROI(recent.Positions, recent.Outcomes, sizeUSD)
	p, pse, pd := score.ROI(prior.Positions, prior.Outcomes, sizeUSD)
	if rd < driftMinDays || pd < driftMinDays || r >= 0 || r >= p-score.Z*math.Hypot(rse, pse) {
		return ""
	}
	return fmt.Sprintf("last 7d %+.1f%% per trade, %+.1f%% before", r, p)
}

func closedIn(b score.Book) int {
	n := 0
	for _, o := range b.Outcomes {
		if o.Closed {
			n++
		}
	}
	return n
}

// liveLoss: real copies lost money, whatever the paper ones say.
func liveLoss(ps []model.LivePosition, minCopies int) string {
	n, pnl := 0, 0.0
	for _, p := range ps {
		if p.Status == model.PosOpen {
			continue
		}
		n++
		pnl += (p.ProceedsSol - p.CostSol) * p.SolUSD
	}
	if n < max(minCopies, 1) || pnl >= 0 {
		return ""
	}
	return fmt.Sprintf("real copies %+.2f USD over %d closed", pnl, n)
}
