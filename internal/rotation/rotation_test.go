package rotation

import (
	"context"
	"strings"
	"testing"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

var now = time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)

var rules = Rules{DelayS: 2, LiveMax: 2, BenchMax: 3, MaxDrawdown: 0.25, PromoteMinDays: 14, PromoteMinTrades: 10,
	DropInactiveDays: 7, DropBadPnlUSD: -50, DropBadMinTrades: 15, ManualHold: 24 * time.Hour, Cooldown: 24 * time.Hour}

func good(w string, score float64) []model.Score {
	return []model.Score{
		{Wallet: w, DelayS: 2, WindowDays: 14, Positions: 20, ClosedCount: 20, DistinctDays: 10, PnlUSD: 80, PnlExBestUSD: 50, PnlExBestDayUSD: 40, Score: score, CopyScore: score, MaxDrawdown: 0.05, ActiveDays: 14},
		{Wallet: w, DelayS: 2, WindowDays: 30, Positions: 30, PnlUSD: 90, PnlExBestUSD: 60, Score: score, CopyScore: score, LowerROI: score, MaxDrawdown: 0.05, ActiveDays: 20},
	}
}

func wallet(a, status string) model.Wallet {
	last := now.Add(-time.Hour)
	return model.Wallet{Address: a, Status: status, AddedAt: now.AddDate(0, 0, -30), LastTradeAt: &last}
}

func TestDemote(t *testing.T) {
	cases := map[string]model.Score{
		"pnl":   {Positions: 5, PnlUSD: -1, CopyScore: 1},
		"dd":    {Positions: 5, PnlUSD: 10, CopyScore: 1, MaxDrawdown: 0.25},
		"score": {Positions: 5, PnlUSD: 10, CopyScore: -0.5},
	}
	for name, s := range cases {
		if rules.DemoteReason(s) == "" {
			t.Errorf("%s: expected demotion", name)
		}
	}
	if r := rules.DemoteReason(model.Score{Positions: 5, PnlUSD: 10, CopyScore: 2, MaxDrawdown: 0.1}); r != "" {
		t.Errorf("healthy wallet demoted: %s", r)
	}
	if r := rules.DemoteReason(model.Score{}); r != "" {
		t.Errorf("no data should not demote: %s", r)
	}
}

func TestPromoteBlocks(t *testing.T) {
	g := good("A", 5)
	if b := rules.PromoteBlock(g[0], g[1]); b != "" {
		t.Fatalf("good wallet blocked: %s", b)
	}
	lucky := g[0]
	lucky.PnlExBestUSD, lucky.LuckyTrade = -10, true
	if b := rules.PromoteBlock(lucky, g[1]); !strings.Contains(b, "one trade") {
		t.Fatalf("lucky not blocked: %q", b)
	}
	young := g[1]
	young.ActiveDays = 9
	if b := rules.PromoteBlock(g[0], young); !strings.Contains(b, "days of history") {
		t.Fatalf("young not blocked: %q", b)
	}
	few := g[0]
	few.ClosedCount = 4 // open copies are not evidence
	if b := rules.PromoteBlock(few, g[1]); !strings.Contains(b, "trades") {
		t.Fatalf("few trades not blocked: %q", b)
	}
	neg30 := g[1]
	neg30.PnlUSD = -1
	if b := rules.PromoteBlock(g[0], neg30); b == "" {
		t.Fatal("negative 30d should block")
	}
}

func TestPromoteBlocksWeakEvidence(t *testing.T) {
	for want, edit := range map[string]func(s14, s30 *model.Score){
		"only 6 days": func(s14, _ *model.Score) { s14.DistinctDays = 6 },
		"one day":     func(s14, _ *model.Score) { s14.PnlExBestDayUSD = -1 },
		"chance":      func(_, s30 *model.Score) { s30.LowerROI = -0.1 },
		"fresh price": func(s14, _ *model.Score) { s14.StaleMarks = 3 },
	} {
		g := good("A", 5)
		edit(&g[0], &g[1])
		if b := rules.PromoteBlock(g[0], g[1]); !strings.Contains(b, want) {
			t.Errorf("want %q, got %q", want, b)
		}
	}
}

// A trader losing their own money is ruled out, but only on a complete record, and a
// good record never stands in for paper results.
func TestHistoryOnlyBlocks(t *testing.T) {
	g := good("A", 5)
	g[1].HistoryScore, g[1].HistoryPnLSol = -3, -12
	if b := rules.PromoteBlock(g[0], g[1]); b != "trader lost 12.00 SOL of their own in 30d" {
		t.Fatalf("losing trader not blocked: %q", b)
	}
	g[1].HistoryPartial = true
	if b := rules.PromoteBlock(g[0], g[1]); b != "" {
		t.Fatalf("blocked on a partial record: %q", b)
	}
	g[0].CopyScore, g[0].Score, g[0].HistoryScore = -1, 2, 3
	if rules.PromoteBlock(g[0], g[1]) == "" || rules.DemoteReason(g[0]) == "" {
		t.Fatal("history hid a negative paper score")
	}
}

func TestPruneRanksByHistory(t *testing.T) {
	r := rules
	r.BenchMax = 2
	var ws []model.Wallet
	for _, a := range []string{"LOSER", "UNKNOWN", "EARNER"} {
		ws = append(ws, wallet(a, model.StatusBench))
	}
	ss := []model.Score{{Wallet: "LOSER", DelayS: 2, WindowDays: 14, Score: -2, HistoryScore: -2},
		{Wallet: "EARNER", DelayS: 2, WindowDays: 14, Score: 1, HistoryScore: 1}}
	if ch := r.Prune(ws, Index(ss), now); len(ch) != 1 || ch[0].Wallet != "LOSER" {
		t.Fatalf("expected LOSER dropped: %+v", ch)
	}
	r.BenchMax = 1
	if ch := r.Prune(ws, Index(ss), now); len(ch) != 2 || ch[0].Wallet == "EARNER" || ch[1].Wallet == "EARNER" {
		t.Fatalf("expected only EARNER kept: %+v", ch)
	}
}

func TestDecideNeedsHoldoutAndHeedsDrift(t *testing.T) {
	ws := []model.Wallet{wallet("L", model.StatusLive), wallet("B", model.StatusBench)}
	ix := Index(append(good("L", 3), good("B", 9)...))
	if ch := rules.Decide(ws, ix, nil, now); len(ch) != 0 {
		t.Fatalf("no holdout: no promotion, and a live wallet stays: %+v", ch)
	}
	ch := rules.Decide(ws, ix, map[string]Holdout{"L": {Drift: "moved"}}, now)
	if len(ch) != 1 || ch[0].Wallet != "L" || ch[0].Reason != "demoted: drift: moved" {
		t.Fatalf("drift should demote: %+v", ch)
	}
}

func TestQuietWalletsAreNotPromoted(t *testing.T) {
	ws, ix := []model.Wallet{wallet("B", model.StatusBench)}, Index(good("B", 9))
	r := rules
	if ch := r.Decide(ws, ix, passed("B"), now); len(ch) != 1 {
		t.Fatalf("want a promotion: %+v", ch)
	}
	r.Quiet = map[string]bool{"B": true}
	if ch := r.Decide(ws, ix, passed("B"), now); len(ch) != 0 {
		t.Fatalf("promoted though we miss its trades: %+v", ch)
	}
}

// passed gives wallets a passed holdout.
func passed(ws ...string) map[string]Holdout {
	out := map[string]Holdout{}
	for _, w := range ws {
		out[w] = Holdout{StartedAt: now.AddDate(0, 0, -8), PassedAt: now.AddDate(0, 0, -1)}
	}
	return out
}

func TestHoldoutLifecycle(t *testing.T) {
	g := good("A", 5)
	g[1].ActiveDays = 8 // enough to start, not to promote
	h := rules.Advance(Holdout{}, g[0], g[1], model.Score{}, "", now)
	if !h.Running() {
		t.Fatalf("should start: %+v", h)
	}
	fwd := model.Score{Positions: 6, ClosedCount: 6, DistinctDays: 4, PnlUSD: 20, PnlExBestUSD: 5}
	if x := rules.Advance(h, g[0], g[1], fwd, "", now.AddDate(0, 0, 6)); !x.Running() {
		t.Fatalf("no verdict before 7 days: %+v", x)
	}
	thin := fwd
	thin.ClosedCount = 4
	if x := rules.Advance(h, g[0], g[1], thin, "", now.AddDate(0, 0, 8)); !x.Running() {
		t.Fatalf("too few trades should wait: %+v", x)
	}
	if x := rules.Advance(h, g[0], g[1], thin, "", now.AddDate(0, 0, 30)); x.FailedAt.IsZero() {
		t.Fatalf("should time out: %+v", x)
	}
	p := rules.Advance(h, g[0], g[1], fwd, "", now.AddDate(0, 0, 7))
	if !p.Passed() {
		t.Fatalf("should pass: %+v", p)
	}
	if x := rules.Advance(p, g[0], g[1], fwd, "moved", now.AddDate(0, 0, 9)); x.Passed() {
		t.Fatalf("drift cancels a pass: %+v", x)
	}
	one := fwd
	one.PnlExBestUSD = -1
	at := now.AddDate(0, 0, 7)
	f := rules.Advance(h, g[0], g[1], one, "", at)
	if f.FailedAt.IsZero() {
		t.Fatalf("one-trade profit should fail: %+v", f)
	}
	if x := rules.Advance(f, g[0], g[1], fwd, "", at.AddDate(0, 0, 13)); x != f {
		t.Fatalf("retried too soon: %+v", x)
	}
	if x := rules.Advance(f, g[0], g[1], fwd, "", at.AddDate(0, 0, 14)); !x.Running() {
		t.Fatalf("should retry after 14 days: %+v", x)
	}
}

func TestHoldoutsRoundTripAndSurviveBadJSON(t *testing.T) {
	st, ctx := store.NewMemory(), context.Background()
	want := passed("A")
	if err := SaveHoldouts(ctx, st, want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadHoldouts(ctx, st); err != nil || got["A"] != want["A"] {
		t.Fatalf("got %+v %v", got, err)
	}
	for _, bad := range []string{"{oops", "null"} {
		st.SetSetting(ctx, SettingHoldouts, bad)
		if got, err := LoadHoldouts(ctx, st); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("%s: got %+v %v", bad, got, err)
		}
	}
}

func TestDecideFillsSlotsByScore(t *testing.T) {
	ws := []model.Wallet{wallet("L1", model.StatusLive), wallet("B1", model.StatusBench), wallet("B2", model.StatusBench), wallet("B3", model.StatusBench)}
	var ss []model.Score
	ss = append(ss, good("L1", 3)...)
	ss = append(ss, good("B1", 1)...)
	ss = append(ss, good("B2", 9)...)
	ss = append(ss, good("B3", 4)...)
	ch := rules.Decide(ws, Index(ss), passed("B1", "B2", "B3"), now)
	if len(ch) != 1 || ch[0].Wallet != "B2" || ch[0].To != model.StatusLive {
		t.Fatalf("expected only B2 promoted into the one free slot: %+v", ch)
	}
	// L1 goes negative: demoted, and two slots open
	ss[0].PnlUSD = -5
	ch = rules.Decide(ws, Index(ss), passed("B1", "B2", "B3"), now)
	got := map[string]string{}
	for _, c := range ch {
		got[c.Wallet] = c.To
	}
	if got["L1"] != model.StatusBench || got["B2"] != model.StatusLive || got["B3"] != model.StatusLive || len(got) != 3 {
		t.Fatalf("unexpected changes %v", got)
	}
}

// A wallet set live by hand stays live for a day even if its score dips (but not
// past the drawdown limit), and a demoted wallet isn't promoted again for a day.
func TestManualHoldAndCooldown(t *testing.T) {
	man := wallet("MAN", model.StatusLive)
	man.Reason, man.StatusAt = "manual: set to live from dashboard", now.Add(-3*time.Hour)
	back := wallet("BACK", model.StatusBench)
	back.Reason, back.StatusAt = "demoted: 14d score -0.79 negative at +2s", now.Add(-4*time.Hour)
	ss := append(good("MAN", 2), good("BACK", 5)...)
	ss[0].CopyScore = -0.5
	if ch := rules.Decide([]model.Wallet{man, back}, Index(ss), passed("BACK"), now); len(ch) != 0 {
		t.Fatalf("manual pick held and demoted wallet cooling down, want no changes: %+v", ch)
	}
	ss[0].MaxDrawdown = 0.3
	if ch := rules.Decide([]model.Wallet{man}, Index(ss), nil, now); len(ch) != 1 || ch[0].To != model.StatusBench {
		t.Fatalf("drawdown past the limit still demotes a manual pick: %+v", ch)
	}
	man.StatusAt, back.StatusAt = now.Add(-25*time.Hour), now.Add(-25*time.Hour)
	ss[0].MaxDrawdown = 0
	got := map[string]string{}
	for _, c := range rules.Decide([]model.Wallet{man, back}, Index(ss), passed("BACK"), now) {
		got[c.Wallet] = c.To
	}
	if got["MAN"] != model.StatusBench || got["BACK"] != model.StatusLive {
		t.Fatalf("after a day both rules lapse: %v", got)
	}
}

func TestPrune(t *testing.T) {
	idle := wallet("IDLE", model.StatusBench)
	old := now.AddDate(0, 0, -8)
	idle.LastTradeAt = &old
	never := model.Wallet{Address: "NEW", Status: model.StatusBench, AddedAt: now.AddDate(0, 0, -1)}
	bad := wallet("BAD", model.StatusBench)
	live := wallet("LIVE", model.StatusLive)
	live.LastTradeAt = &old // live wallets are never pruned
	ss := []model.Score{{Wallet: "BAD", DelayS: 2, WindowDays: 30, Positions: 20, PnlUSD: -60}}
	ch := rules.Prune([]model.Wallet{idle, never, bad, live}, Index(ss), now)
	got := map[string]bool{}
	for _, c := range ch {
		got[c.Wallet] = true
	}
	if !got["IDLE"] || !got["BAD"] || got["NEW"] || got["LIVE"] {
		t.Fatalf("prune result %v", got)
	}
}

// A kept wallet stays on the bench however idle or low-scoring it is.
func TestPruneSkipsKept(t *testing.T) {
	r := rules
	r.Keep = map[string]bool{"KEEP": true}
	w := wallet("KEEP", model.StatusBench)
	old := now.AddDate(0, 0, -30)
	w.LastTradeAt = &old
	ss := []model.Score{{Wallet: "KEEP", DelayS: 2, WindowDays: 30, Positions: 20, PnlUSD: -60}}
	if ch := r.Prune([]model.Wallet{w}, Index(ss), now); len(ch) != 0 {
		t.Fatalf("kept wallet pruned: %+v", ch)
	}
}

func TestPruneBenchCap(t *testing.T) {
	var ws []model.Wallet
	var ss []model.Score
	for i, a := range []string{"A", "B", "C", "D", "E"} {
		ws = append(ws, wallet(a, model.StatusBench))
		ss = append(ss, model.Score{Wallet: a, DelayS: 2, WindowDays: 14, ClosedCount: 20, Score: float64(i)})
	}
	ch := rules.Prune(ws, Index(ss), now)
	got := map[string]bool{}
	for _, c := range ch {
		got[c.Wallet] = true
	}
	if len(ch) != 2 || !got["A"] || !got["B"] {
		t.Fatalf("expected the 2 lowest scores (A, B) dropped: %+v", ch)
	}
}

// A lucky three-trade record doesn't outrank a long steady one for a bench place.
func TestPruneCapShrinksThinRecords(t *testing.T) {
	r := rules
	r.BenchMax = 1
	ss := []model.Score{{Wallet: "THIN", DelayS: 2, WindowDays: 14, ClosedCount: 3, Score: 20},
		{Wallet: "STEADY", DelayS: 2, WindowDays: 14, ClosedCount: 60, Score: 10}}
	ch := r.Prune([]model.Wallet{wallet("THIN", model.StatusBench), wallet("STEADY", model.StatusBench)}, Index(ss), now)
	if len(ch) != 1 || ch[0].Wallet != "THIN" {
		t.Fatalf("expected THIN dropped: %+v", ch)
	}
}

func TestApplyLogsRotations(t *testing.T) {
	st := store.NewMemory()
	ctx := context.Background()
	st.AddWallet(ctx, wallet("A", model.StatusBench))
	done, err := Apply(ctx, st, []Change{{Wallet: "A", From: "bench", To: "live", Reason: "r"}, {Wallet: "A", From: "bench", To: "live", Reason: "dup"}}, now)
	if err != nil || len(done) != 1 {
		t.Fatalf("apply %v %v", done, err)
	}
	rs, _ := st.ListRotations(ctx, 10)
	if len(rs) != 1 || rs[0].ToStatus != "live" || rs[0].Reason != "r" {
		t.Fatalf("rotations %+v", rs)
	}
}

// A wallet put back on the bench gets a fresh week before the inactivity drop.
func TestPruneCountsReBenchAsActivity(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -60)
	r := Rules{DropInactiveDays: 7, DropBadPnlUSD: -50, DropBadMinTrades: 15}
	ws := []model.Wallet{{Address: "back", Status: model.StatusBench, AddedAt: old, LastTradeAt: &old, StatusAt: now.AddDate(0, 0, -1)}}
	if cs := r.Prune(ws, Index(nil), now); len(cs) != 0 {
		t.Fatalf("dropped a just re-added wallet: %+v", cs)
	}
}
