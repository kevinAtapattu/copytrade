package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

func TestGate(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	est, reads, fail := model.CopyOnly{}, 0, error(nil)
	g := &Gate{Store: store.NewMemory(), Daily: 1000, RetryAfter: 30 * 24 * time.Hour,
		Read: func(context.Context, string, int) (model.CopyOnly, string, int, error) {
			reads++
			return est, "", 300, fail
		}}
	est = model.CopyOnly{Verdict: model.VerdictPromising, Days: 30}
	if why, err := g.Check(ctx, "good", now); why != "" || err != nil {
		t.Fatal(why, err)
	}
	fail = errors.New("rpc down")
	if _, err := g.Check(ctx, "loser", now); err == nil {
		t.Fatal("an unread wallet was let in")
	}
	fail, est.Verdict = nil, model.VerdictLoses
	for range 2 { // the second answer is remembered
		if why, err := g.Check(ctx, "loser", now); why == "" || err != nil {
			t.Fatal(why, err)
		}
	}
	if reads != 3 {
		t.Fatalf("%d reads", reads)
	}
	if _, err := g.Check(ctx, "other", now); !errors.Is(err, ErrBudget) {
		t.Fatal("over the daily credits:", err)
	}
	later := now.Add(31 * 24 * time.Hour)
	est = model.CopyOnly{Verdict: model.VerdictPromising, Days: 5}
	if why, err := g.Check(ctx, "loser", later); reads != 4 || why == "" || err != nil {
		t.Fatal("not read again after 31 days, or let in on 5 days:", reads, why, err)
	}
}
