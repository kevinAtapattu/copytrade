package ingest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

func openCopy(st store.Store, wallet, mint, status string) {
	st.UpsertLivePosition(context.Background(), model.LivePosition{ID: wallet + mint, Mode: "live", Wallet: wallet, Mint: mint, Status: status, OpenedAt: t0})
}

// A token we hold keeps its price reads past MaxWatch and after the wallet exits, and
// one opened too long ago for RestoreWatches is picked up again on a restart.
func TestHeldTokenMarkedPastMaxWatch(t *testing.T) {
	in, src, st, _ := setup(t)
	ctx := context.Background()
	now := t0.Add(48 * time.Hour)
	in.Now = func() time.Time { return now }
	openCopy(st, "W2", "M", model.PosOpen)
	in.ReloadWallets(ctx)
	if len(src.subT) != 1 || src.subT[0][0] != "M" {
		t.Fatalf("held token not subscribed: %v", src.subT)
	}
	in.Tick(now.Add(72 * time.Hour))
	if len(src.unsubT) != 0 {
		t.Fatal("held token dropped")
	}
	openCopy(st, "W2", "M", model.PosClosed)
	in.ReloadWallets(ctx)
	in.Tick(now.Add(72 * time.Hour))
	if len(src.unsubT) != 1 || in.IsWatching("M") {
		t.Fatal("token still read after the copy closed")
	}
}

// Both budgets (messages and price reads) cut every token except the ones we hold.
func TestBudgetsKeepHeldTokens(t *testing.T) {
	for _, budget := range []string{"messages", "reads"} {
		in, src, st, _ := setup(t)
		ctx := context.Background()
		capped := false
		in.Capped = func() bool { return capped }
		openCopy(st, "W2", "HELD", model.PosOpen)
		if err := st.UpsertLivePosition(ctx, model.LivePosition{ID: "paper", Mode: "paper", Wallet: "W1", Mint: "M", Status: model.PosOpen, OpenedAt: t0}); err != nil {
			t.Fatal(err)
		}
		in.ReloadWallets(ctx)
		if budget == "messages" {
			in.Guard = Guard{DailyBudget: 1}
			in.InitBudget(ctx, t0.Add(-time.Hour))
		}
		in.HandleTrade(ctx, tr("a", "W1", "buy", 100, 0))
		capped = budget == "reads"
		in.Tick(t0.Add(time.Minute))
		if !in.marked["HELD"] || in.marked["M"] {
			t.Fatalf("%s: marked %v, unsub %v", budget, in.marked, src.unsubT)
		}
		capped = false
		in.Tick(t0.Add(24 * time.Hour))
		if !in.marked["HELD"] || budget == "messages" && !in.marked["M"] {
			t.Fatalf("%s: after the reset marked %v", budget, in.marked)
		}
	}
}

// The spam guard must not cut off a wallet whose copy we still have to exit.
func TestSpamGuardSparesCopiedWallet(t *testing.T) {
	in, src, st, pub := setup(t)
	ctx := context.Background()
	in.Guard = Guard{WalletMaxPerDay: 1}
	openCopy(st, "W2", "M", model.PosOpen)
	in.ReloadWallets(ctx)
	in.HandleTrade(ctx, tr("a", "W2", "buy", 100, 0))
	in.HandleTrade(ctx, tr("b", "W2", "sell", 0, time.Minute))
	if len(src.unsubA) != 0 || !(*pub)[1].IsTarget {
		t.Fatalf("copied wallet's exit lost: unsub %v, %+v", src.unsubA, (*pub)[1])
	}
}

type brokenPositions struct{ store.Store }

func (brokenPositions) ListLivePositions(context.Context, store.LiveFilter) ([]model.LivePosition, error) {
	return nil, errors.New("db down")
}

// Not being able to read the open copies is not the same as having none.
func TestStoreErrorKeepsCopies(t *testing.T) {
	in, src, st, _ := setup(t)
	ctx := context.Background()
	openCopy(st, "W3", "M", model.PosOpen) // W3 is dropped, tracked only for its copy
	in.ReloadWallets(ctx)
	in.Store = brokenPositions{st}
	in.ReloadWallets(ctx)
	in.Tick(t0.Add(1000 * time.Hour))
	if len(src.unsubA) != 0 || len(src.unsubT) != 0 {
		t.Fatalf("dropped an open copy: wallets %v tokens %v", src.unsubA, src.unsubT)
	}
}

func TestStaleAlerts(t *testing.T) {
	in, _, st, _ := setup(t)
	ctx := context.Background()
	b := bus.NewMemory()
	var got []string
	b.Register(bus.StreamEvents, func(_ context.Context, p []byte) error {
		var ev model.Event
		_ = jsonUnmarshal(p, &ev)
		got = append(got, ev.Message)
		return nil
	})
	in.Bus, in.StaleAfter = b, 5*time.Minute
	openCopy(st, "W2", "M", model.PosOpen)
	in.ReloadWallets(ctx)
	price := func(at time.Duration, pool string) {
		st.UpsertTokenFromTrade(ctx, model.Trade{Mint: "M", VSol: 31, VTokens: 1e9, Pool: pool, ReceivedAt: t0.Add(at)})
	}
	count := func(prefix string) (n int) {
		for _, m := range got {
			if strings.HasPrefix(m, prefix) {
				n++
			}
		}
		return
	}
	step := func(at time.Duration, prices, feeds int) {
		t.Helper()
		in.CheckLive(ctx, t0.Add(at))
		if count("stale price") != prices || count("stale wallet feed") != feeds {
			t.Fatalf("at %s: %q", at, got)
		}
	}
	price(0, "pump")
	step(time.Minute, 0, 0) // fresh; the fake feed is never connected
	step(6*time.Minute, 1, 1)
	step(7*time.Minute, 1, 1) // not repeated within the hour
	price(8*time.Minute, "pump")
	step(9*time.Minute, 1, 1)
	price(10*time.Minute, "nonsol") // fresh but unpriceable
	step(11*time.Minute, 2, 1)
	openCopy(st, "W2", "M", model.PosClosed)
	in.ReloadWallets(ctx)
	step(10*time.Hour, 2, 1)
}
