package score

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

// record is two sales a day for n days up to yesterday, each making sol plus or minus 0.1.
func record(n int, sol float64) History {
	h := History{From: now.AddDate(0, 0, -40)}
	for d := 1; d <= n; d++ {
		for k := range 2 {
			h.Sales = append(h.Sales, HistoryEntry{Mint: fmt.Sprint(d, "-", k), At: now.AddDate(0, 0, -d), Sol: sol + 0.1*float64(d%2*2-1)})
		}
	}
	return h
}

func withHistory(h History, copyScore float64, closed int) model.Score {
	s := model.Score{WindowDays: 14, ComputedAt: now, CopyScore: copyScore, ClosedCount: closed}
	ApplyHistory(&s, h)
	return s
}

func TestHistoryBlend(t *testing.T) {
	// 10 steady days: 3 * 10/17.
	s := withHistory(record(10, 1), 0, 0)
	if s.HistoryScore != 1.76 || s.Score != 1.76 || s.CopyScore != 0 || s.HistoryPartial || s.HistoryDays != 10 || s.HistoryWins != 20 {
		t.Fatalf("no copies: %+v", s)
	}
	if s := withHistory(record(10, 1), 4, 20); s.Score != 4.88 || s.CopyScore != 4 {
		t.Fatalf("20 closed copies halve it: %+v", s)
	}
	if s := withHistory(record(10, -1), 0, 0); s.HistoryScore != -2.94 || s.HistoryLosses != 20 {
		t.Fatalf("losing trader: %+v", s)
	}
	if s := withHistory(History{}, 4, 20); s.Score != 4 || s.HistoryScore != 0 || !s.HistoryPartial {
		t.Fatalf("missing history must be neutral: %+v", s)
	}
}

func TestHistoryDistrust(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(h *History)
		want float64
	}{
		"partial counts half": {func(h *History) { h.From = now.AddDate(0, 0, -13) }, 0.88},
		"too few days":        {func(h *History) { h.Sales = h.Sales[:8] }, 0},
		"stale": {func(h *History) {
			for i := range h.Sales {
				h.Sales[i].At = h.Sales[i].At.AddDate(0, 0, -7)
			}
		}, 0},
		"mostly gaps": {func(h *History) {
			for range 21 {
				h.Sales = append(h.Sales, HistoryEntry{At: now, Gap: true})
			}
		}, 0},
		"some gaps": {func(h *History) {
			for range 20 {
				h.Sales = append(h.Sales, HistoryEntry{At: now, Gap: true})
			}
		}, 0.88},
		"one coin made it all": {func(h *History) {
			for i := range h.Sales {
				h.Sales[i].Sol = -0.1
			}
			h.Sales[3].Sol = 50
		}, 0},
		"one day made it all": {func(h *History) {
			for i := range h.Sales {
				h.Sales[i].Sol = -0.1
			}
			h.Sales[2].Sol, h.Sales[3].Sol = 50, 50
		}, 0},
		"losers left unsold": {func(h *History) {
			h.Costs = []HistoryEntry{{Mint: "BAG", At: now, Sol: 30}}
		}, 0},
	} {
		h := record(10, 1)
		c.edit(&h)
		if s := withHistory(h, 0, 0); s.HistoryScore != c.want {
			t.Errorf("%s: got %v want %v", name, s.HistoryScore, c.want)
		}
	}
}

func TestRunReportsHistoryErrors(t *testing.T) {
	st := store.NewMemory()
	st.AddWallet(context.Background(), model.Wallet{Address: "W", Status: model.StatusBench})
	sc := Scorer{Store: st, History: func(context.Context, string, time.Time) (History, error) { return History{}, errors.New("db down") }}
	if _, err := sc.Run(context.Background(), now); err == nil {
		t.Fatal("a failed lookup must not pass as missing history")
	}
}
