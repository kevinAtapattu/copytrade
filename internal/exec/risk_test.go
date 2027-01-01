package exec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/price"
	"copytrade/internal/store"
)

// shaky is a store that fails while down is set.
type shaky struct {
	*store.Memory
	down atomic.Bool
}

var errDown = errors.New("db down")

func (s *shaky) GetSetting(ctx context.Context, k string) (string, bool, error) {
	if s.down.Load() {
		return "", false, errDown
	}
	return s.Memory.GetSetting(ctx, k)
}

func (s *shaky) SetSetting(ctx context.Context, k, v string) error {
	if s.down.Load() {
		return errDown
	}
	return s.Memory.SetSetting(ctx, k, v)
}

func (s *shaky) UpsertLivePosition(ctx context.Context, p model.LivePosition) error {
	if s.down.Load() {
		return errDown
	}
	return s.Memory.UpsertLivePosition(ctx, p)
}

// resolves answers Resolve with a fixed outcome.
type resolves struct {
	mu  sync.Mutex
	res Result
	err error
	ids []string
}

func (r *resolves) Resolve(_ context.Context, id string) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, id)
	return r.res, r.err
}

func (r *resolves) set(res Result, err error) {
	r.mu.Lock()
	r.res, r.err = res, err
	r.mu.Unlock()
}

// journal is a fake OrderJournal.
type journal struct {
	left []Entry
	done []string
}

func (j *journal) Unfinished() []Entry { return j.left }
func (j *journal) Done(_ context.Context, id string) error {
	j.done = append(j.done, id)
	return nil
}

func restart(t *testing.T, old *Executor, st store.Store, at time.Duration) *Executor {
	t.Helper()
	ex := New(old.Trader, st, bus.NewMemory(), price.Fixed(150), old.Risk)
	ex.Sync, ex.SellRetryEvery = true, 20*time.Millisecond
	if err := ex.Load(context.Background(), t0.Add(at)); err != nil {
		t.Fatal(err)
	}
	return ex
}

func lastFill(t *testing.T, st store.Store) model.LiveFill {
	t.Helper()
	fs, _ := st.ListLiveFills(context.Background(), store.LiveFilter{})
	if len(fs) == 0 {
		t.Fatal("no fills")
	}
	return fs[0]
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

// A failed read of the kill switch keeps it on and stops buys; startup refuses to run
// without knowing the day's stop.
func TestUnreadableStateBlocksBuys(t *testing.T) {
	ex, mem := setup(t, Risk{SizeUSD: 25})
	st := &shaky{Memory: mem}
	ex.Store = st
	ctx := context.Background()
	mem.SetSetting(ctx, store.SettingKillSwitch, "on")
	if err := ex.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	st.down.Store(true)
	if ex.Refresh(ctx) == nil || !ex.killed {
		t.Fatal("a failed read turned the kill switch off")
	}
	ex.killed = false // even if it was off when last read
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 31, 0, true, 1e6, 1e6))
	if f := fills(mem); f["buy:filled"] != 0 || f["buy:rejected"] != 1 {
		t.Fatalf("bought without readable settings: %v", f)
	}
	if New(ex.Trader, st, ex.Bus, price.Fixed(150), ex.Risk).Load(ctx, t0) == nil {
		t.Fatal("Load must fail when settings can't be read")
	}
	st.down.Store(false)
	mem.SetSetting(ctx, store.SettingKillSwitch, "off")
	if err := ex.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "buy", 31, time.Second, true, 1e6, 1e6))
	if f := fills(mem); f["buy:filled"] != 1 {
		t.Fatalf("buys should resume: %v", f)
	}
}

// A buy waiting in the queue is dropped if the kill switch went on, or the wallet was
// benched, in the meantime. The trader gets the same check for its resends.
func TestQueuedBuyChecksAgain(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25})
	rec := &recorder{Paper: ex.Trader.(Paper)}
	ex.Trader = rec
	ctx := context.Background()
	ex.curves["M1"] = curve.State{VSol: 31, VTokens: 1e9}
	tr := trd("a", "LIVE", "M1", "buy", 31, 0, true, 1e6, 1e6)

	send := queued(t, ex, tr)
	st.SetSetting(ctx, store.SettingKillSwitch, "on")
	send()
	if f := lastFill(t, st); len(rec.orders) != 0 || f.Error != "kill switch on" {
		t.Fatalf("orders %d, fill %+v", len(rec.orders), f)
	}
	st.SetSetting(ctx, store.SettingKillSwitch, "off")
	tr.Signature = "b"
	send = queued(t, ex, tr)
	st.SetWalletStatus(ctx, "LIVE", model.StatusBench, "x", t0)
	ex.Refresh(ctx)
	send()
	if f := lastFill(t, st); len(rec.orders) != 0 || !strings.Contains(f.Error, "no longer live") {
		t.Fatalf("orders %d, fill %+v", len(rec.orders), f)
	}
	st.SetWalletStatus(ctx, "LIVE", model.StatusLive, "x", t0)
	ex.Refresh(ctx)
	tr.Signature = "c"
	queued(t, ex, tr)()
	o := rec.orders[0]
	if o.ID == "" || o.Key != "LIVE|M1" || o.Abort == nil || o.Meta == nil {
		t.Fatalf("order %+v", o)
	}
	st.SetSetting(ctx, store.SettingKillSwitch, "on")
	if o.Abort() == nil {
		t.Fatal("a resend would ignore the kill switch")
	}
}

// An event from yesterday must not bring yesterday back and clear today's stop.
func TestLateEventKeepsDailyStop(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, DailyLossUSD: 10})
	ctx := context.Background()
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 50, 0, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "sell", 31, time.Minute, true, 1e6, 0))
	ex.HandleTrade(ctx, trd("late", "OTHER", "M1", "buy", 31, -24*time.Hour, false, 1, 1))
	ex.HandleTrade(ctx, trd("c", "LIVE", "M2", "buy", 31, 2*time.Minute, true, 1e6, 1e6))
	if f := lastFill(t, st); !strings.Contains(f.Error, "daily limit") {
		t.Fatalf("daily stop was cleared: %+v", f)
	}
}

// slow counts sells running at once.
type slow struct {
	Paper
	mu              sync.Mutex
	now, most, sold int
}

func (s *slow) Execute(ctx context.Context, o Order) (Result, error) {
	if o.Side == model.SideSell {
		s.mu.Lock()
		s.now++
		s.most = max(s.most, s.now)
		s.mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		defer func() { s.mu.Lock(); s.now--; s.sold++; s.mu.Unlock() }()
	}
	return s.Paper.Execute(ctx, o)
}

// Copy sell, stop loss and manual sell of one copy never overlap or sell more than it
// holds, whoever's trade triggered them.
func TestSellsOfOneCopyNeverOverlap(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, StopLossPct: 40})
	ctx := context.Background()
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ps, _ := st.ListLivePositions(ctx, store.LiveFilter{})
	sl := &slow{Paper: ex.Trader.(Paper)}
	ex.Trader, ex.Sync = sl, false
	ex.HandleTrade(ctx, trd("s1", "LIVE", "M1", "sell", 39, time.Second, true, 5e5, 5e5)) // half
	if ex.ManualSell(ctx, ps[0].ID, 50, t0) == nil {
		t.Fatal("second partial sell accepted while one is running")
	}
	ex.HandleTrade(ctx, trd("x", "OTHER", "M1", "sell", 25, 2*time.Second, false, 1e6, 0)) // stop loss
	ex.HandleTrade(ctx, trd("s2", "LIVE", "M1", "sell", 25, 3*time.Second, true, 5e5, 0))  // full copy sell
	eventually(t, "closed", func() bool { return ex.OpenCount() == 0 })
	time.Sleep(50 * time.Millisecond)
	var sold float64
	fs, _ := st.ListLiveFills(ctx, store.LiveFilter{})
	for _, f := range fs {
		if f.Side == model.SideSell {
			sold += f.TokenAmount
		}
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.most != 1 || sl.sold != 2 || sold > ps[0].TokensHeld*1.0001 {
		t.Fatalf("%d at once, %d sells, sold %.0f of %.0f", sl.most, sl.sold, sold, ps[0].TokensHeld)
	}
}

// A sell still owed when the process dies is sold after the restart.
func TestOwedSellSurvivesRestart(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25})
	ctx, die := context.WithCancel(context.Background())
	paper := ex.Trader
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	st.UpsertTokenFromTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ex.Trader = &flaky{Paper: paper.(Paper), fails: 1 << 30}
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "sell", 40, time.Second, true, 1e6, 0))
	die()
	ex.Trader = paper
	ex2 := restart(t, ex, st, time.Minute)
	if ex2.OpenCount() != 1 {
		t.Fatal("copy should still be open")
	}
	ex2.ResumeOrders(context.Background())
	if f := lastFill(t, st); ex2.OpenCount() != 0 || f.Status != "filled" || f.Reason != "copy" {
		t.Fatalf("owed sell not done after the restart: %+v", f)
	}
	if v, _, _ := st.GetSetting(ctx, ex2.ordersKey()); v != "[]" {
		t.Fatalf("still owed: %s", v)
	}
}

// A buy that may have landed keeps its slot, blocks a second buy, and becomes a copy
// once the trader knows, also across a restart. It is applied once.
func TestUncertainBuyIsAdoptedOnce(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, MaxOpenPositions: 1})
	checkUncertainBuy(t, ex, st)
}

func checkUncertainBuy(t *testing.T, ex *Executor, st store.Store) {
	ctx, die := context.WithCancel(context.Background())
	paper, n := ex.Trader, 0
	ex.Trader = errTrader{&n, fmt.Errorf("%w: rpc down", ErrUncertain)}
	ex.Resolver = &resolves{err: ErrUncertain}
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("a2", "LIVE", "M1", "buy", 40, time.Second, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("b", "LIVE", "M2", "buy", 40, time.Second, true, 1e6, 1e6))
	if f := fills(st); n != 1 || f["buy:failed"] != 0 || f["buy:rejected"] != 1 {
		t.Fatalf("sent %d, fills %v", n, f)
	}
	die()
	saved, _, _ := st.GetSetting(context.Background(), ex.ordersKey())

	ex.Trader = paper
	ex2 := restart(t, ex, st, time.Minute)
	res, j := &resolves{err: ErrUnresolved}, &journal{}
	ex2.Resolver, ex2.Journal = res, j
	ex2.ResumeOrders(context.Background())
	res.set(Result{Signature: "TX", SolAmount: 0.17, Tokens: 5e6, FilledAt: t0}, nil)
	eventually(t, "adopted", func() bool { return ex2.OpenCount() == 1 })
	ps, _ := st.ListLivePositions(context.Background(), store.LiveFilter{OpenOnly: true})
	if len(ps) != 1 || ps[0].TokensHeld != 5e6 || ps[0].SolUSD != 150 || len(j.done) != 1 || lastFill(t, st).Signature != "TX" {
		t.Fatalf("positions %+v done %v", ps, j.done)
	}

	// Crash after storing but before forgetting the order: nothing is applied twice.
	st.SetSetting(context.Background(), ex.ordersKey(), saved)
	ex3 := restart(t, ex, st, 2*time.Minute)
	ex3.Resolver = res
	ex3.ResumeOrders(context.Background())
	if f := fills(st); f["buy:filled"] != 1 || ex3.OpenCount() != 1 || len(ex3.orders) != 0 {
		t.Fatalf("applied twice: %v", f)
	}
}

// Sent sells are looked up after a restart: landed ones are applied, not sold again.
func TestUncertainSellIsNotSoldAgain(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25})
	ctx, die := context.WithCancel(context.Background())
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ps, _ := st.ListLivePositions(ctx, store.LiveFilter{})
	n := 0
	ex.Trader = errTrader{&n, ErrUncertain}
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "sell", 40, time.Second, true, 1e6, 0))
	die()
	ex2 := restart(t, ex, st, time.Minute)
	res := &resolves{res: Result{SolAmount: 0.16, Tokens: ps[0].TokensHeld, FilledAt: t0}}
	ex2.Resolver = res
	ex2.ResumeOrders(context.Background())
	if f := fills(st); n != 1 || f["sell:filled"] != 1 || ex2.OpenCount() != 0 {
		t.Fatalf("sent %d times, fills %v, open %d", n, f, ex2.OpenCount())
	}
}

// Orders only the journal knows are restored from it; one it can't explain pauses buys.
func TestOrphanJournalOrders(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25})
	ctx := context.Background()
	o := &pending{ID: "X", PositionID: "P", Reason: "copy", SolUSD: 150, First: t0, Trade: trd("a", "LIVE", "M1", "buy", 40, 0, true, 1, 1)}
	ex2 := New(ex.Trader, st, bus.NewMemory(), price.Fixed(150), ex.Risk)
	ex2.Sync, ex2.Journal = true, &journal{left: []Entry{{ID: "X", Key: "LIVE|M1", Meta: o.meta()}}}
	ex2.Resolver = &resolves{res: Result{SolAmount: 0.1, Tokens: 1e6, FilledAt: t0}}
	if err := ex2.Load(ctx, t0); err != nil {
		t.Fatal(err)
	}
	ex2.ResumeOrders(ctx)
	if ex2.OpenCount() != 1 || len(ex2.paused) != 0 {
		t.Fatalf("not restored: open %d, paused %v", ex2.OpenCount(), ex2.paused)
	}
	ex3 := New(ex.Trader, st, bus.NewMemory(), price.Fixed(150), ex.Risk)
	ex3.Sync, ex3.Journal = true, &journal{left: []Entry{{ID: "Y", Key: "LIVE|M2", Side: "buy"}}}
	if err := ex3.Load(ctx, t0); err != nil {
		t.Fatal(err)
	}
	ex3.HandleTrade(ctx, trd("c", "LIVE", "M3", "buy", 31, time.Second, true, 1e6, 1e6))
	if f := lastFill(t, st); !strings.Contains(f.Error, "not explained") {
		t.Fatalf("bought with an unexplained order: %+v", f)
	}
}

// A fill the store refused is kept, blocks buys, and is stored when it recovers.
func TestFillStoredWhenStoreRecovers(t *testing.T) {
	ex, mem := setup(t, Risk{SizeUSD: 25})
	st := &shaky{Memory: mem}
	ex.Store = st
	ctx := context.Background()
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	st.down.Store(true)
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "sell", 45, time.Second, true, 1e6, 0)) // still sold
	ps, _ := mem.ListLivePositions(ctx, store.LiveFilter{OpenOnly: true})
	if ex.OpenCount() != 0 || len(ps) != 1 {
		t.Fatalf("open %d, stored open %d", ex.OpenCount(), len(ps))
	}
	ex.HandleTrade(ctx, trd("c", "LIVE", "M2", "buy", 40, 2*time.Second, true, 1e6, 1e6))
	st.down.Store(false)
	if err := ex.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ps, _ = mem.ListLivePositions(ctx, store.LiveFilter{OpenOnly: true})
	if f := fills(mem); len(ps) != 0 || f["sell:filled"] != 1 || f["buy:rejected"] != 1 {
		t.Fatalf("open %d, fills %v", len(ps), f)
	}
}

// Copies of any age are loaded, and count at their last known price.
func TestLoadOldPositions(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, DailyLossUSD: 10})
	ctx := context.Background()
	st.UpsertLivePosition(ctx, model.LivePosition{ID: "old", Mode: "paper", Wallet: "LIVE", Mint: "M1", Status: model.PosOpen,
		OpenedAt: t0.AddDate(0, 0, -90), CostSol: 0.17, TokensHeld: 1e6, SolUSD: 150})
	st.UpsertTokenFromTrade(ctx, trd("z", "OTHER", "M1", "sell", 30, 0, false, 1, 1))
	ex2 := restart(t, ex, st, 0)
	if ex2.OpenCount() != 1 || !ex2.dayStopped {
		t.Fatalf("open %d, stopped %v (down about $21 at the last price)", ex2.OpenCount(), ex2.dayStopped)
	}
}

func TestMaxPerToken(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, MaxMintUSD: 40})
	ctx := context.Background()
	st.AddWallet(ctx, model.Wallet{Address: "LIVE2", Status: model.StatusLive})
	ex.Refresh(ctx)
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("b", "LIVE2", "M1", "buy", 40, time.Second, true, 1e6, 1e6))
	if f := lastFill(t, st); !strings.Contains(f.Error, "in this token") {
		t.Fatalf("second copy of one token: %+v", f)
	}
	ex.HandleTrade(ctx, trd("c", "LIVE2", "M2", "buy", 40, 2*time.Second, true, 1e6, 1e6))
	if f := lastFill(t, st); f.Status != "filled" {
		t.Fatalf("another token is fine: %+v", f)
	}
}

// Falling MaxDrawdown of the account below the peak turns the kill switch on, for good
// until someone turns it off, and then it measures from there.
func TestDrawdownTurnsKillSwitchOn(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, BankrollUSD: 40, MaxDrawdown: 0.25})
	ctx := context.Background()
	ex.HandleTrade(ctx, trd("a", "LIVE", "M1", "buy", 40, 0, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("b", "LIVE", "M1", "sell", 50, time.Second, true, 1e6, 0)) // a win sets the peak
	peak := ex.peak
	if peak <= 0 {
		t.Fatalf("peak %v", peak)
	}
	ex = restart(t, ex, st, time.Minute) // the peak is kept
	if ex.peak != peak {
		t.Fatalf("peak %v, want %v", ex.peak, peak)
	}
	ex.HandleTrade(ctx, trd("c", "LIVE", "M2", "buy", 50, 2*time.Minute, true, 1e6, 1e6))
	ex.HandleTrade(ctx, trd("x", "OTHER", "M2", "sell", 30, 3*time.Minute, false, 1, 0)) // open copy down ~$16
	if v, _, _ := st.GetSetting(ctx, store.SettingKillSwitch); v != "on" {
		t.Fatal("kill switch not on")
	}
	ex = restart(t, ex, st, time.Hour)
	ex.HandleTrade(ctx, trd("d", "LIVE", "M3", "buy", 30, time.Hour, true, 1e6, 1e6))
	if f := lastFill(t, st); f.Error != "kill switch on" {
		t.Fatalf("restart lifted it: %+v", f)
	}
	st.SetSetting(ctx, store.SettingKillSwitch, "off")
	ex.Refresh(ctx)
	ex.HandleTrade(ctx, trd("e", "LIVE", "M4", "buy", 30, time.Hour, true, 1e6, 1e6))
	if f := lastFill(t, st); f.Status != "filled" {
		t.Fatalf("turning it off should allow buys: %+v", f)
	}
}

// A wallet whose actual copies lose money is benched; its open copies still exit, and
// making it live again starts the count over.
func TestLosingWalletIsBenched(t *testing.T) {
	ex, st := setup(t, Risk{SizeUSD: 25, LiveMinCopies: 2})
	ctx := context.Background()
	st.AddWallet(ctx, model.Wallet{Address: "W", Status: model.StatusLive, StatusAt: t0.Add(-time.Hour)})
	ex.Refresh(ctx)
	lose := func(m string, at time.Duration) {
		ex.HandleTrade(ctx, trd("b"+m, "W", m, "buy", 40, at, true, 1e6, 1e6))
		ex.HandleTrade(ctx, trd("s"+m, "W", m, "sell", 35, at+time.Second, true, 1e6, 0))
	}
	status := func() model.Wallet { w, _, _ := st.GetWallet(ctx, "W"); return w }
	lose("M1", 0)
	if status().Status != model.StatusLive {
		t.Fatal("benched after one copy")
	}
	lose("M2", time.Minute)
	if w := status(); w.Status != model.StatusBench || !strings.HasPrefix(w.Reason, "demoted:") {
		t.Fatalf("still live: %+v", w)
	}
	lose("M3", 2*time.Minute)
	if f := fills(st); f["buy:filled"] != 2 {
		t.Fatalf("copied a benched wallet: %v", f)
	}
	st.SetWalletStatus(ctx, "W", model.StatusLive, "manual", t0.Add(time.Hour))
	ex.Refresh(ctx)
	lose("M4", 2*time.Hour)
	if status().Status != model.StatusLive {
		t.Fatal("old losses counted after it was made live again")
	}
}
