package quote

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"copytrade/internal/jupiter"
	"copytrade/internal/model"
	"copytrade/internal/solana"
	"copytrade/internal/store"
)

// market swaps at 4 raw units per lamport and keeps cost of each swap.
type market struct {
	cost  float64
	err   error
	calls int
}

func (m *market) Quote(_ context.Context, in, _ string, amount uint64) (jupiter.Quote, error) {
	m.calls++
	out := float64(amount) * 4
	if in != solana.WSOL {
		out = float64(amount) / 4
	}
	return jupiter.Quote{OutAmount: uint64(out * (1 - m.cost))}, m.err
}
func (m *market) Symbol(context.Context, string) (string, error) { return "NVDAx", nil }

func TestRates(t *testing.T) {
	ctx, now, st := context.Background(), time.Now(), store.NewMemory()
	m := &market{cost: 0.01}
	r := New(ctx, m, st)
	r.Now = func() time.Time { return now }
	if v, ok := r.Rate(ctx, ""); v != 1 || !ok || m.calls != 0 {
		t.Fatal("SOL needs no rate:", v, ok, m.calls)
	}
	if v, ok := r.Rate(ctx, "Q"); !ok || math.Abs(v-0.25) > 1e-6 || m.calls != 2 {
		t.Fatal(v, ok, m.calls)
	}
	if r.Rate(ctx, "Q"); m.calls != 2 {
		t.Fatal("a fresh rate was fetched again")
	}
	if qs, _ := st.ListQuoteTokens(ctx); len(qs) != 1 || qs[0].Symbol != "NVDAx" {
		t.Fatalf("stored %+v", qs)
	}
	// Jupiter down: the last rate holds for a day, and we ask again only after a pause.
	m.err, now = errors.New("down"), now.Add(time.Hour)
	for range 2 {
		if v, ok := r.Rate(ctx, "Q"); !ok || v == 0 || m.calls != 3 {
			t.Fatal(v, ok, m.calls)
		}
	}
	now = now.Add(25 * time.Hour)
	if _, ok := r.Rate(ctx, "Q"); ok {
		t.Fatal("a day-old rate was used")
	}
	m.err, m.cost = nil, 0.05
	if _, ok := r.Rate(ctx, "dear"); ok {
		t.Fatal("a token that costs 5% to swap into was priced")
	}
}

type fixed float64

func (f fixed) Rate(context.Context, string) (float64, bool) { return float64(f), f > 0 }

func TestInSOL(t *testing.T) {
	ctx := context.Background()
	raw := model.Trade{Pool: "pump", SolAmount: 8, VSol: 400, VTokens: 1e9, MarketCapSol: 400, QuoteMint: "Q"}
	got := raw
	InSOL(ctx, fixed(0.25), &got)
	if got.SolAmount != 2 || got.VSol != 100 || got.MarketCapSol != 100 || got.Pool != "pump" || !got.State().Routed {
		t.Fatalf("%+v", got)
	}
	got = raw
	if InSOL(ctx, fixed(0), &got); got.Pool != model.PoolUnpriced || got.SolAmount != 8 || got.QuoteMint != "Q" {
		t.Fatalf("no rate: %+v", got)
	}
	raw.QuoteMint = ""
	got = raw
	if InSOL(ctx, nil, &got); got != raw {
		t.Fatalf("SOL coin changed: %+v", got)
	}
}
