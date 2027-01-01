package exec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/ingest"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

const (
	// holdingsLookback is how far back we look for tokens we traded and may still hold.
	holdingsLookback = 30 * 24 * time.Hour
	// holdingsSettle is how long a mismatch must last before it counts: longer than an
	// order can take to land and be recorded. The first check has no orders running, so
	// there it counts at once.
	holdingsSettle = 4 * time.Minute
	// holdingsMaxAge pauses buys when no check has succeeded for this long.
	holdingsMaxAge = 15 * time.Minute
)

// Holdings compares the tokens our own wallet holds with the executor's open copies.
// On a mismatch nobody has explained, or while it can't check, it pauses buys. It
// never sells and never edits a position.
type Holdings struct {
	ex    *Executor
	rpc   ingest.BalanceReader
	owner string
	pause func(why string) // pauses buys; "" resumes them

	first  map[string]time.Time // mint -> mismatched since
	why    string               // mismatch found ("" = none)
	lastOK time.Time
}

// NewHoldings pauses buys until the first Check succeeds. Call it after ex.Load.
func NewHoldings(ex *Executor, owner string, rpc ingest.BalanceReader, pause func(why string)) *Holdings {
	pause("wallet holdings not checked yet")
	return &Holdings{ex: ex, rpc: rpc, owner: owner, pause: pause, first: map[string]time.Time{}}
}

// expected is how many of each token the open copies say we hold.
func (h *Holdings) expected() map[string]float64 {
	h.ex.mu.Lock()
	defer h.ex.mu.Unlock()
	out := map[string]float64{}
	for _, p := range h.ex.positions {
		out[p.Mint] += p.TokensHeld
	}
	return out
}

// Check runs one pass. Cost: one getTokenAccountsByOwner per token we hold or should
// hold, plus one getMultipleAccounts per 50 other tokens traded in the last 30 days.
// An error leaves the last result standing. Call it from one goroutine.
func (h *Holdings) Check(ctx context.Context, now time.Time) error {
	err := h.check(ctx, now)
	if err != nil && h.why == "" && !h.lastOK.IsZero() && now.Sub(h.lastOK) > holdingsMaxAge {
		h.pause("wallet holdings not checked since " + h.lastOK.UTC().Format("15:04 UTC"))
	}
	return err
}

func (h *Holdings) check(ctx context.Context, now time.Time) error {
	mode := h.ex.Trader.Mode()
	want := h.expected()
	// Tokens with no open copy: a buy that landed but couldn't be read, a sell that left
	// some behind, or an open copy the executor didn't load. Tokens we never traded
	// (airdrops) are ignored.
	others := map[string]bool{}
	fills, err := h.ex.Store.ListLiveFills(ctx, store.LiveFilter{Mode: mode, Since: now.Add(-holdingsLookback)})
	if err != nil {
		return err
	}
	for _, f := range fills {
		if f.Signature != "" { // no signature: nothing was sent
			others[f.Mint] = true
		}
	}
	open, err := h.ex.Store.ListLivePositions(ctx, store.LiveFilter{Mode: mode, OpenOnly: true})
	if err != nil {
		return err
	}
	for _, p := range open {
		others[p.Mint] = true
	}
	for m := range h.first { // a known mismatch stays checked past the lookback
		others[m] = true
	}
	var mints []string
	var pairs []ingest.Pair
	for m := range want {
		mints = append(mints, m)
	}
	for m := range others {
		if _, ok := want[m]; !ok {
			pairs = append(pairs, ingest.Pair{Wallet: h.owner, Mint: m})
		}
	}
	for i := 0; i < len(pairs); i += 50 {
		batch := pairs[i:min(i+50, len(pairs))]
		held, err := ingest.HoldsAny(ctx, h.rpc, batch)
		if err != nil {
			return hideURL(err)
		}
		for k, p := range batch {
			if held[k] {
				mints = append(mints, p.Mint)
			}
		}
	}
	sort.Strings(mints)
	first := map[string]time.Time{}
	var bad []string
	for _, m := range mints {
		got, _, err := h.rpc.OwnerTokenBalance(ctx, h.owner, m)
		if err != nil {
			return hideURL(err)
		}
		tol := ingest.Dust
		if want[m] > 0 {
			tol = min(tol, want[m]/100)
		}
		if math.Abs(got-want[m]) <= tol {
			continue
		}
		since, seen := h.first[m]
		if !seen {
			since = now
		}
		first[m] = since
		if h.lastOK.IsZero() {
			first[m] = now.Add(-holdingsSettle) // nothing was in flight: counts from here on
		}
		if now.Sub(first[m]) >= holdingsSettle {
			bad = append(bad, fmt.Sprintf("%s: wallet has %.2f, open copies say %.2f", m, got, want[m]))
		}
	}
	h.first = first
	why := ""
	if len(bad) > 0 {
		why = "holdings mismatch: " + strings.Join(bad, "; ")
	}
	was := h.why
	h.why, h.lastOK = why, now
	h.pause(why)
	msg := ""
	switch {
	case why != "" && why != was:
		msg = why + ". New buys paused, nothing was sold; sells continue. Check the wallet by hand."
	case why == "" && was != "":
		msg = "wallet matches the open copies again: buys resumed"
	}
	if msg != "" {
		msg = "[" + strings.ToUpper(mode) + "] " + msg
		slog.Warn(msg)
		_ = bus.PublishJSON(ctx, h.ex.Bus, bus.StreamEvents, model.Event{Kind: "info", At: now, Service: "executor", Message: msg})
	}
	return nil
}

// hideURL drops the request URL from an RPC transport error: it holds the API key.
func hideURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
