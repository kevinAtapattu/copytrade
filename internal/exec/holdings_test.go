package exec

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
	"copytrade/internal/price"
	"copytrade/internal/store"
)

// fakeWallet is our own wallet on chain: mint -> balance.
type fakeWallet struct {
	bal map[string]float64
	err error
}

func (f *fakeWallet) OwnerTokenBalance(_ context.Context, _, mint string) (float64, bool, error) {
	v, ok := f.bal[mint]
	return v, ok, f.err
}

// Every standard account shows a balance, so each mint is confirmed by OwnerTokenBalance.
func (f *fakeWallet) GetMultipleAccounts(_ context.Context, addrs []string) ([][]byte, error) {
	out := make([][]byte, len(addrs))
	for i := range out {
		out[i] = make([]byte, 165)
		out[i][64] = 1
	}
	return out, f.err
}

// holdingsSetup has two copies of M (100 + 50 tokens) open.
func holdingsSetup(t *testing.T) (h *Holdings, w *fakeWallet, st *store.Memory, paused *string, events *[]string) {
	ctx := context.Background()
	st = store.NewMemory()
	for w, n := range map[string]float64{"A": 100, "B": 50} {
		st.UpsertLivePosition(ctx, model.LivePosition{ID: w, Mode: "live", Wallet: w, Mint: "M", Status: model.PosOpen, TokensHeld: n, OpenedAt: t0})
	}
	b := bus.NewMemory()
	events, paused = new([]string), new(string)
	b.Register(bus.StreamEvents, func(_ context.Context, p []byte) error {
		*events = append(*events, string(p))
		return nil
	})
	ex := New(&Live{}, st, b, price.Fixed(150), Risk{})
	if err := ex.Load(ctx, t0); err != nil {
		t.Fatal(err)
	}
	w = &fakeWallet{bal: map[string]float64{"M": 150}}
	return NewHoldings(ex, "ME", w, func(why string) { *paused = why }), w, st, paused, events
}

func TestHoldingsFirstCheck(t *testing.T) {
	ctx := context.Background()
	h, w, _, paused, _ := holdingsSetup(t)
	if *paused == "" {
		t.Fatal("buys allowed before the first check")
	}
	w.err = errors.New("rpc down")
	if err := h.Check(ctx, t0); err == nil || *paused == "" {
		t.Fatalf("a failed first check must keep buys paused: %v", err)
	}
	w.err = nil
	if err := h.Check(ctx, t0); err != nil || *paused != "" {
		t.Fatalf("wallet matches both copies together, still paused: %q %v", *paused, err)
	}
	h, w, st, paused, _ := holdingsSetup(t)
	w.bal["M"] = 100
	h.Check(ctx, t0)
	if !strings.Contains(*paused, "wallet has 100.00, open copies say 150.00") {
		t.Fatalf("mismatch at startup must pause at once: %q", *paused)
	}
	if ps, _ := st.ListLivePositions(ctx, store.LiveFilter{OpenOnly: true}); len(ps) != 2 || h.expected()["M"] != 150 {
		t.Fatalf("the check changed the open copies: %+v", ps)
	}
}

func TestHoldingsMismatchMustLastThenClears(t *testing.T) {
	h, w, st, paused, events := holdingsSetup(t)
	ctx := context.Background()
	check := func(at time.Duration) string {
		t.Helper()
		if err := h.Check(ctx, t0.Add(at)); err != nil {
			t.Fatal(err)
		}
		return *paused
	}
	if why := check(0); why != "" {
		t.Fatal(why)
	}
	// A buy that landed but couldn't be read: tokens with no open copy.
	st.InsertLiveFill(ctx, model.LiveFill{ID: "f", Mode: "live", Mint: "GHOST", Side: "buy", Status: "failed", Signature: "sig", SentAt: t0})
	w.bal["GHOST"], w.bal["AIRDROP"] = 500, 1e6
	if why := check(time.Minute); why != "" {
		t.Fatalf("blocked while an order could still be settling: %s", why)
	}
	if why := check(5 * time.Minute); !strings.Contains(why, "GHOST") || strings.Contains(why, "AIRDROP") {
		t.Fatalf("lasting mismatch: %q", why)
	}
	check(10 * time.Minute)
	if len(*events) != 1 {
		t.Fatalf("want one alert, got %v", *events)
	}
	// An RPC error must not clear it.
	w.err = &url.Error{Op: "Post", URL: "https://rpc/?api-key=SECRET", Err: errors.New("refused")}
	if err := h.Check(ctx, t0.Add(11*time.Minute)); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error %v", err)
	}
	if *paused == "" {
		t.Fatal("RPC error cleared the mismatch")
	}
	w.err = nil
	delete(w.bal, "GHOST")
	if why := check(12 * time.Minute); why != "" || len(*events) != 2 {
		t.Fatalf("fixed by hand, still blocked: %q %v", why, *events)
	}
	w.err = errors.New("rpc down")
	h.Check(ctx, t0.Add(13*time.Minute))
	if *paused != "" {
		t.Fatalf("one failed check paused buys: %q", *paused)
	}
	h.Check(ctx, t0.Add(12*time.Minute+holdingsMaxAge+time.Second))
	if *paused == "" {
		t.Fatal("buys allowed though checks keep failing")
	}
}
