package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

const (
	keyScreened = "screened_wallets" // settings: wallets the gate turned away
	// gateCredits is the most one wallet may cost. 300 transactions, about 31 credits,
	// are enough to turn away most of the useless ones.
	gateCredits = 400
	gateMinDays = 14 // a faster trader runs out of credits before this
)

// Gate keeps wallets off the bench that would have lost us money. A nil Gate lets all in.
type Gate struct {
	Store store.Store
	// Read estimates copying only this wallet, for at most the given credits.
	Read       func(ctx context.Context, wallet string, credits int) (est model.CopyOnly, dropped string, spent int, err error)
	Daily      int // credits a UTC day
	RetryAfter time.Duration

	mu    sync.Mutex
	day   string
	spent int
}

type screened struct {
	At  time.Time `json:"at"`
	Why string    `json:"why"`
}

// Check says why wallet should not join the bench, "" if it may. ErrBudget means no
// credits are left today; after any error the wallet is asked about again next time.
func (g *Gate) Check(ctx context.Context, wallet string, now time.Time) (why string, err error) {
	if g == nil {
		return "", nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[string]screened{}
	v, ok, err := g.Store.GetSetting(ctx, keyScreened)
	if err != nil {
		return "", err
	}
	if ok {
		if err := json.Unmarshal([]byte(v), &seen); err != nil {
			return "", fmt.Errorf("setting %s: %w", keyScreened, err)
		}
	}
	for w, s := range seen {
		if now.Sub(s.At) >= g.RetryAfter {
			delete(seen, w)
		}
	}
	if s, ok := seen[wallet]; ok {
		return s.Why, nil
	}
	if day := now.UTC().Format(time.DateOnly); day != g.day {
		g.day, g.spent = day, 0
	}
	if g.spent+gateCredits > g.Daily {
		return "", fmt.Errorf("%w (%d screening credits)", ErrBudget, g.Daily)
	}
	est, dropped, spent, err := g.Read(ctx, wallet, gateCredits)
	g.spent += spent
	if err != nil {
		return "", err
	}
	switch {
	case dropped != "":
		why = dropped
	case est.Days < gateMinDays:
		why = fmt.Sprintf("only %.0f days could be read", est.Days)
	case est.Verdict != model.VerdictPromising:
		why = fmt.Sprintf("%s: %+.0f USD over %d copies, %+.0f without the best coin", est.Verdict, est.PnlUSD, est.Copies, est.PnlExBestUSD)
	}
	slog.Info("screened wallet", "wallet", wallet, "turned_away", why, "credits", spent)
	if why == "" {
		return "", nil
	}
	seen[wallet] = screened{now, why}
	b, err := json.Marshal(seen)
	if err != nil {
		return "", err
	}
	return why, g.Store.SetSetting(ctx, keyScreened, string(b))
}
