package rotation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

// Thresholds are explained in docs/qualification.md.
const (
	promoteMinDistinct = 7   // days with a closed copy in the 14d window
	screenMinDistinct  = 5   // same, to start a holdout
	maxStaleShare      = 0.1 // of the window's copies
	shrinkTrades       = 20  // closed trades at which a bench score counts half
	historyBlock       = -2  // own-record score that rules a wallet out

	holdoutDays        = 7
	holdoutMaxDays     = 30 // the scorer only loads 30 days of copies
	holdoutMinClosed   = 5
	holdoutMinDistinct = 3
	holdoutRetry       = 14 * 24 * time.Hour // a new try is screened on a fresh 14d window
)

// SettingHoldouts stores every wallet's Holdout as one JSON object. Only the scorer writes it.
const SettingHoldouts = "wallet_holdouts"

// Holdout is a wallet's forward test: once its record looks good, only copies opened
// after StartedAt decide whether it may go live.
type Holdout struct {
	StartedAt time.Time `json:"started_at,omitzero"`
	PassedAt  time.Time `json:"passed_at,omitzero"`
	FailedAt  time.Time `json:"failed_at,omitzero"`
	Reason    string    `json:"reason,omitempty"`
	Drift     string    `json:"drift,omitempty"` // as of the last run
}

func (h Holdout) Passed() bool { return !h.PassedAt.IsZero() && h.FailedAt.IsZero() }

// Running: started, no verdict yet.
func (h Holdout) Running() bool {
	return !h.StartedAt.IsZero() && h.PassedAt.IsZero() && h.FailedAt.IsZero()
}

// Fail ends the holdout. The wallet can start a new one after holdoutRetry.
func (h Holdout) Fail(reason string, now time.Time) Holdout {
	h.FailedAt, h.Reason = now, reason
	return h
}

// ScreenBlock returns why a wallet can't start a holdout, or "". Same rules as
// PromoteBlock on half the history, so the test can fill the other half.
func (r Rules) ScreenBlock(s14, s30 model.Score) string {
	return r.block(s14, s30, r.PromoteMinDays/2, screenMinDistinct)
}

// Advance moves a wallet's holdout one step. fwd covers only copies opened after StartedAt.
func (r Rules) Advance(h Holdout, s14, s30, fwd model.Score, drift string, now time.Time) Holdout {
	h.Drift = drift
	switch {
	case drift != "":
		if h.Running() || h.Passed() {
			return h.Fail("drift: "+drift, now)
		}
	case h.Running():
		return h.judge(fwd, now)
	case h.Passed():
	case h.FailedAt.IsZero() || now.Sub(h.FailedAt) >= holdoutRetry:
		if r.ScreenBlock(s14, s30) == "" {
			return Holdout{StartedAt: now}
		}
	}
	return h
}

// judge gives one verdict, the first time there is enough to judge. Looking again
// until the numbers turn good would let luck through.
func (h Holdout) judge(fwd model.Score, now time.Time) Holdout {
	days := now.Sub(h.StartedAt).Hours() / 24
	enough := days >= holdoutDays && fwd.ClosedCount >= holdoutMinClosed && fwd.DistinctDays >= holdoutMinDistinct && !tooStale(fwd)
	switch {
	case !enough && days >= holdoutMaxDays:
		return h.Fail(fmt.Sprintf("holdout: only %d usable closed trades on %d days", fwd.ClosedCount, fwd.DistinctDays), now)
	case !enough:
		return h
	case fwd.PnlUSD <= 0 || fwd.PnlExBestUSD <= 0:
		return h.Fail(fmt.Sprintf("holdout: %+.2f USD (%+.2f ex-best) over %d trades", fwd.PnlUSD, fwd.PnlExBestUSD, fwd.Positions), now)
	}
	h.PassedAt = now
	h.Reason = fmt.Sprintf("holdout: %+.2f USD (%+.2f ex-best) over %d trades", fwd.PnlUSD, fwd.PnlExBestUSD, fwd.Positions)
	return h
}

func tooStale(s model.Score) bool {
	return float64(s.StaleMarks) > maxStaleShare*float64(s.Positions)
}

// LoadHoldouts reads the stored holdouts. An unreadable value starts everyone over:
// that only delays promotions, while an error would also stop demotions.
func LoadHoldouts(ctx context.Context, st store.Store) (map[string]Holdout, error) {
	holds := map[string]Holdout{}
	v, ok, err := st.GetSetting(ctx, SettingHoldouts)
	if err != nil || !ok {
		return holds, err
	}
	if err := json.Unmarshal([]byte(v), &holds); err != nil || holds == nil {
		slog.Error("stored holdouts unreadable, starting over", "err", err)
		return map[string]Holdout{}, nil
	}
	return holds, nil
}

func SaveHoldouts(ctx context.Context, st store.Store, holds map[string]Holdout) error {
	b, err := json.Marshal(holds)
	if err != nil {
		return err
	}
	return st.SetSetting(ctx, SettingHoldouts, string(b))
}
