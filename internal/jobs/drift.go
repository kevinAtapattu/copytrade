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

	nonsolMinCoins = 5    // coins bought on each side
	nonsolShare    = 0.5  // recent share of coins not priced in SOL...
	nonsolRise     = 0.25 // ...and how far it must have risen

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
	trades, err := st.ListTargetTrades(ctx, store.TradeFilter{Wallet: w.Address, Since: start})
	if err != nil {
		return "", err
	}
	if why := nonsolDrift(trades, split); why != "" {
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

// nonsolDrift: the wallet moved to coins we can't copy, so its SOL score covers less
// of what it does. Counts coins, not buys, so adding to one bag is not a trend.
func nonsolDrift(trades []model.Trade, split time.Time) string {
	recent, prior := map[string]bool{}, map[string]bool{} // mint -> bought off SOL
	for _, t := range trades {
		if t.Side != model.SideBuy {
			continue
		}
		m := prior
		if !t.ReceivedAt.Before(split) {
			m = recent
		}
		m[t.Mint] = m[t.Mint] || !model.Priced(t.Pool)
	}
	if len(recent) < nonsolMinCoins || len(prior) < nonsolMinCoins {
		return ""
	}
	r, p := share(recent), share(prior)
	if r < nonsolShare || r-p < nonsolRise {
		return ""
	}
	return fmt.Sprintf("%.0f%% of coins bought in the last 7d are not priced in SOL, %.0f%% before", r*100, p*100)
}

func share(m map[string]bool) float64 {
	n := 0
	for _, off := range m {
		if off {
			n++
		}
	}
	return float64(n) / float64(len(m))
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
