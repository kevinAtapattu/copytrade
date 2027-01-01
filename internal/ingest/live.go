package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
)

// staleRepeat is how often a stale alert that is still true is sent again.
const staleRepeat = time.Hour

// CheckLive alerts when an open copy is flying blind: its token has had no usable
// price for StaleAfter (the stop loss can't fire), or the wallet feed is down (their
// partial sells are missed; full exits are still found by the exit check).
func (in *Ingestor) CheckLive(ctx context.Context, now time.Time) {
	if in.StaleAfter <= 0 {
		return
	}
	in.mu.Lock()
	mints, copied := keys(in.held), len(in.copied)
	in.mu.Unlock()
	stale := map[string]bool{}
	alert := func(key, mint, msg string) {
		stale[key] = true
		if t, ok := in.alerted[key]; ok && now.Sub(t) < staleRepeat {
			return
		}
		if in.alerted == nil {
			in.alerted = map[string]time.Time{}
		}
		in.alerted[key] = now
		slog.Warn(msg)
		_ = bus.PublishJSON(ctx, in.Bus, bus.StreamEvents, model.Event{Kind: "info", At: now, Service: "ingest", Message: msg,
			Data: map[string]any{"mint": mint}})
	}
	for _, m := range mints {
		tok, ok, err := in.Store.GetToken(ctx, m)
		switch {
		case err != nil:
			slog.Warn("stale price check", "mint", m, "err", err)
			stale[m] = true // unknown: neither alert nor clear
		case !ok || now.Sub(tok.LastTradeAt) > in.StaleAfter:
			alert(m, m, fmt.Sprintf("stale price: no price for %s in over %s and we hold a copy. Its stop loss can't fire.", m, in.StaleAfter))
		case !model.Priced(tok.Pool):
			alert(m, m, fmt.Sprintf("stale price: %s trades where we can't price it (%s) and we hold a copy. Its stop loss can't fire.", m, tok.Pool))
		}
	}
	if copied == 0 || in.Src.Stats().Connected {
		in.downSince = time.Time{}
	} else if in.downSince.IsZero() {
		in.downSince = now
	} else if now.Sub(in.downSince) >= in.StaleAfter {
		alert("feed", "", fmt.Sprintf("stale wallet feed: down for over %s while copies of %d wallets are open. Partial sells are missed; full exits rely on the balance check.",
			in.StaleAfter, copied))
	} else {
		stale["feed"] = true
	}
	for k := range in.alerted {
		if !stale[k] {
			delete(in.alerted, k)
		}
	}
}
