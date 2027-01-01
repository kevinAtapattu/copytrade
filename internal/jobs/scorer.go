// Package jobs holds the periodic jobs (scoring + rotation, discovery) so the
// services and the replay driver run identical code.
package jobs

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/rotation"
	"copytrade/internal/score"
	"copytrade/internal/sim"
	"copytrade/internal/source"
	"copytrade/internal/store"
)

// ScoreAndRotate computes a score snapshot, then applies promotion/demotion rules.
func ScoreAndRotate(ctx context.Context, st store.Store, b bus.Bus, c config.Config, now time.Time) ([]model.Score, []rotation.Change, error) {
	sc := score.Scorer{Store: st, P: score.Params{SizeUSD: c.CopySizeUSD, BankrollUSD: c.BankrollUSD, Fees: sim.FeesFrom(c)}}
	cost, err := loadCopyCosts(ctx, st, c, now)
	if err != nil {
		return nil, nil, err
	}
	sc.History = func(ctx context.Context, wallet string, now time.Time) (score.History, error) {
		return traderHistory(ctx, st, cost, wallet, now)
	}
	scores, err := sc.Run(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	wallets, err := st.ListWallets(ctx)
	if err != nil {
		return scores, nil, err
	}
	rules, ix := rotation.FromConfig(c), rotation.Index(scores)
	rules.Quiet = source.QuietWallets(ctx, st)
	holds, err := advanceHoldouts(ctx, &sc, c, rules, wallets, ix, now)
	if err != nil {
		return scores, nil, err
	}
	if err := rotation.SaveHoldouts(ctx, st, holds); err != nil {
		return scores, nil, err
	}
	done, err := rotation.Apply(ctx, st, rules.Decide(wallets, ix, holds, now), now)
	EmitRotations(ctx, b, "scorer", done, now)
	return scores, done, err
}

// advanceHoldouts moves every wallet's forward test one step and checks it for drift.
func advanceHoldouts(ctx context.Context, sc *score.Scorer, c config.Config, rules rotation.Rules, wallets []model.Wallet, ix rotation.ScoreIndex, now time.Time) (map[string]rotation.Holdout, error) {
	old, err := rotation.LoadHoldouts(ctx, sc.Store)
	if err != nil {
		return nil, err
	}
	holds := map[string]rotation.Holdout{}
	for _, w := range wallets {
		if w.Status == model.StatusDropped {
			continue
		}
		h := old[w.Address]
		// Demoted by us or by the executor: the old pass no longer counts.
		if w.Status != model.StatusLive && strings.HasPrefix(w.Reason, "demoted:") && h.StartedAt.Before(w.StatusAt) && h.FailedAt.Before(w.StatusAt) {
			h = h.Fail(w.Reason, w.StatusAt)
		}
		s14, _ := ix.Get(w.Address, rules.DelayS, 14)
		s30, _ := ix.Get(w.Address, rules.DelayS, 30)
		var fwd model.Score
		why := ""
		if w.Status == model.StatusLive || h.Running() || h.Passed() || rules.ScreenBlock(s14, s30) == "" {
			book, err := sc.Load(ctx, w.Address, now)
			if err != nil {
				return nil, err
			}
			if why, err = drift(ctx, sc.Store, w, book, c, now); err != nil {
				return nil, err
			}
			if h.Running() {
				f := book.Between(rules.DelayS, h.StartedAt, now)
				fwd = score.Compute(w.Address, rules.DelayS, 14, now, f.Positions, f.Outcomes, sc.P)
			}
		}
		next := rules.Advance(h, s14, s30, fwd, why, now)
		if next == (rotation.Holdout{}) {
			continue
		}
		if next != old[w.Address] {
			slog.Info("holdout", "wallet", w.Address, "started", next.StartedAt, "passed", next.Passed(), "reason", next.Reason, "drift", next.Drift)
		}
		holds[w.Address] = next
	}
	return holds, nil
}

// EmitRotations publishes rotation events (dashboard + Telegram).
func EmitRotations(ctx context.Context, b bus.Bus, svc string, cs []rotation.Change, now time.Time) {
	for _, ch := range cs {
		slog.Info("rotation", "wallet", ch.Wallet, "from", ch.From, "to", ch.To, "reason", ch.Reason)
		ev := model.Event{Kind: "rotation", At: now, Service: svc,
			Message: short(ch.Wallet) + " " + ch.From + " -> " + ch.To + ": " + ch.Reason, Data: ch}
		if err := bus.PublishJSON(ctx, b, bus.StreamEvents, ev); err != nil {
			slog.Warn("emit rotation", "err", err)
		}
	}
}

func short(a string) string {
	if len(a) <= 10 {
		return a
	}
	return a[:4] + ".." + a[len(a)-4:]
}

// EmitError publishes an error event (alerts).
func EmitError(ctx context.Context, b bus.Bus, svc string, err error) {
	_ = bus.PublishJSON(ctx, b, bus.StreamEvents, model.Event{Kind: "error", At: time.Now(), Service: svc, Message: err.Error()})
}
