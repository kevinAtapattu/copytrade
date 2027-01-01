package exec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/price"
	"copytrade/internal/sim"
	"copytrade/internal/store"
)

type Risk struct {
	SizeUSD          float64
	MaxOpenPositions int
	StopLossPct      float64
	DailyLossUSD     float64
	// MinTargetSol skips buys where they spent less than this (0.01 SOL pings
	// lost on paper; their profit is in the 0.5 SOL+ buys). 0 = copy all.
	MinTargetSol float64
	// BuyMaxLag: a buy that can't land within this long after their trade is
	// cancelled, since we'd be buying at a price that no longer matches theirs. 0 = no limit.
	BuyMaxLag time.Duration
	// DayLoc sets when the trading day (and the daily loss limit) resets. nil = UTC.
	DayLoc *time.Location
	// MaxMintUSD caps the money in one token across all wallets. 0 = no limit.
	MaxMintUSD float64
	// MaxDrawdown (fraction of the account: BankrollUSD plus peak P&L) turns the kill
	// switch on when P&L falls that far below its peak. 0 = off.
	BankrollUSD, MaxDrawdown float64
	// LiveMinCopies: after this many closed copies in 14 days a wallet that lost us
	// money overall goes back to the bench. 0 = off.
	LiveMinCopies int
}

// paperPriceWait is how long a paper order waits for a price, as the simulator does.
const paperPriceWait = 3 * time.Second

type Executor struct {
	Trader Trader
	Store  store.Store
	Bus    bus.Bus
	Price  price.Source
	Risk   Risk
	// Sync runs orders inline (replay/tests). Otherwise each (wallet, mint) gets its
	// own ordered worker so a slow live tx never blocks the stream.
	Sync bool
	// PaperDelay makes paper orders fill at the first price seen this long after their
	// trade, as a real one would, and PaperMaxPremiumPct refuses buys as Live does. 0 = off.
	PaperDelay         time.Duration
	PaperMaxPremiumPct float64
	// A sell that fails is tried again every SellRetryEvery (default 10s), and less and
	// less often once SellRetryFor (default 5m) has passed, until the copy is closed.
	SellRetryEvery, SellRetryFor time.Duration
	// Set by New for a journaled live trader: what became of orders it may have sent.
	Journal  OrderJournal
	Resolver Resolver

	mu        sync.Mutex
	curves    map[string]curve.State
	curvesAt  map[string]time.Time // when that was the price
	migrated  map[string]bool
	live      map[string]model.Wallet
	positions map[string]*model.LivePosition // by wallet|mint
	orders    []*pending                     // owed or not stored yet, oldest first
	workers   map[string]chan func()
	killed    bool
	dayStart  time.Time
	dayPnl    float64 // realized today
	// dayStopped: the daily loss limit was hit today; no new buys until the day rolls.
	dayStopped bool
	paused     map[string]string // why buys are paused, by who paused them
	// stateErr: the last read or write of our own state failed, so the kill switch or
	// limits may be out of date. No buys until Refresh succeeds.
	stateErr error
	unsaved  map[string]string // settings that failed to save
	realized float64           // all-time realized USD
	peak     float64           // highest total P&L, see checkDrawdownLocked
	recheck  map[string]bool   // wallets with a newly closed copy to judge
}

func New(t Trader, st store.Store, b bus.Bus, p price.Source, r Risk) *Executor {
	e := &Executor{Trader: t, Store: st, Bus: b, Price: p, Risk: r,
		curves: map[string]curve.State{}, curvesAt: map[string]time.Time{}, migrated: map[string]bool{}, live: map[string]model.Wallet{},
		positions: map[string]*model.LivePosition{}, workers: map[string]chan func(){},
		paused: map[string]string{}, unsaved: map[string]string{}, recheck: map[string]bool{}}
	if l, ok := t.(*Live); ok && l.Journal != nil {
		e.Journal, e.Resolver = l.Journal, l
	}
	return e
}

func pkey(wallet, mint string) string { return wallet + "|" + mint }

func splitKey(k string) (wallet, mint string) {
	wallet, mint, _ = strings.Cut(k, "|")
	return wallet, mint
}

// sharedLocked: another copy (open or being bought) holds mint besides key k.
func (e *Executor) sharedLocked(k, mint string) bool {
	for o, p := range e.positions {
		if o != k && p.Mint == mint && p.TokensHeld > 0 {
			return true
		}
	}
	for _, o := range e.orders {
		if o.buy() && o.Fill == nil && o.Trade.Mint == mint && o.key() != k {
			return true
		}
	}
	return false
}

// Load restores open positions, owed orders, today's realized PnL and the limits for
// this mode. On error don't trade. Call ResumeOrders once the trader is set up.
func (e *Executor) Load(ctx context.Context, now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.loadOrdersLocked(ctx); err != nil { // first: may store positions
		return err
	}
	ps, err := e.Store.ListLivePositions(ctx, store.LiveFilter{Mode: e.Trader.Mode()})
	if err != nil {
		return err
	}
	open, err := e.Store.ListLivePositions(ctx, store.LiveFilter{Mode: e.Trader.Mode(), OpenOnly: true})
	if err != nil {
		return err
	}
	e.rollDay(now)
	v, _, err := e.Store.GetSetting(ctx, store.SettingDayStop)
	if err != nil {
		return err
	}
	e.dayStopped = v == e.dayKey()
	for _, p := range ps {
		if p.Status != model.PosOpen {
			pnl := (p.ProceedsSol - p.CostSol) * p.SolUSD
			e.realized += pnl
			if p.ClosedAt != nil && !p.ClosedAt.Before(e.dayStart) {
				e.dayPnl += pnl
			}
		}
	}
	for i := range open {
		p := &open[i]
		k := pkey(p.Wallet, p.Mint)
		if old := e.positions[k]; old != nil {
			return fmt.Errorf("two open copies of %s for %s (%s, %s): close one by hand", p.Mint, p.Wallet, old.ID, p.ID)
		}
		e.positions[k] = p
		// Last known price, so losses on open copies count before their next trade.
		tok, ok, err := e.Store.GetToken(ctx, p.Mint)
		if err != nil {
			return err
		}
		if ok && model.Priced(tok.Pool) && tok.VSol > 0 && tok.VTokens > 0 {
			e.curves[p.Mint] = tok.State()
		}
	}
	if err := e.checkJournalLocked(ctx); err != nil {
		return err
	}
	if err := e.loadPeakLocked(ctx); err != nil {
		return err
	}
	if err := e.refreshLocked(ctx); err != nil {
		return err
	}
	e.checkLimitsLocked(ctx, now)
	return nil
}

// ResumeOrders picks up orders the last run left: finds out what the sent ones did and
// sells what is still owed.
func (e *Executor) ResumeOrders(ctx context.Context) {
	e.mu.Lock()
	left := append([]*pending(nil), e.orders...)
	e.mu.Unlock()
	for _, o := range left {
		e.run(o.key(), func() { e.work(ctx, o) })
	}
}

// Refresh reloads live wallets and the kill switch, and saves anything that failed to.
func (e *Executor) Refresh(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refreshLocked(ctx)
}

func (e *Executor) refreshLocked(ctx context.Context) error {
	err := e.syncLocked(ctx)
	e.stateErr = err
	return err
}

func (e *Executor) syncLocked(ctx context.Context) error {
	for k, v := range e.unsaved {
		if err := e.saveLocked(ctx, k, v); err != nil {
			return err
		}
	}
	if err := e.storeFillsLocked(ctx); err != nil {
		return err
	}
	if err := e.checkWalletsLocked(ctx, time.Now()); err != nil {
		return err
	}
	ws, err := e.Store.ListWallets(ctx)
	if err != nil {
		return err
	}
	live := map[string]model.Wallet{}
	for _, w := range ws {
		if w.Status == model.StatusLive {
			live[w.Address] = w
		}
	}
	e.live = live
	return e.readKillLocked(ctx)
}

// readKillLocked keeps the last known state when the switch can't be read.
func (e *Executor) readKillLocked(ctx context.Context) error {
	if _, ok := e.unsaved[store.SettingKillSwitch]; ok {
		return e.stateErr // we turned it on and couldn't save that yet
	}
	v, ok, err := e.Store.GetSetting(ctx, store.SettingKillSwitch)
	if err != nil {
		e.stateErr = err
		return err
	}
	e.killed = ok && v != "off"
	return nil
}

func (e *Executor) rollDay(now time.Time) {
	loc := e.Risk.DayLoc
	if loc == nil {
		loc = time.UTC
	}
	l := now.In(loc)
	d := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	if d.After(e.dayStart) { // a late event must not bring yesterday back and clear the stop
		e.dayStart, e.dayPnl, e.dayStopped = d, 0, false
	}
}

// dayKey names today for the daily stop setting: "<mode>:<date>".
func (e *Executor) dayKey() string {
	return e.Trader.Mode() + ":" + e.dayStart.Format("2006-01-02")
}

// dayResultLocked is today's realized P&L plus open copies at the latest price.
func (e *Executor) dayResultLocked() float64 { return e.dayPnl + e.openPnlLocked() }

// checkDayLocked trips the daily stop the moment today's result reaches the
// limit, saves it so a restart keeps it, and announces it once.
func (e *Executor) checkDayLocked(ctx context.Context, now time.Time) {
	if e.dayStopped || e.Risk.DailyLossUSD <= 0 {
		return
	}
	r := e.dayResultLocked()
	if r > -e.Risk.DailyLossUSD {
		return
	}
	e.dayStopped = true
	_ = e.saveLocked(ctx, store.SettingDayStop, e.dayKey())
	day := e.dayStart.Format("2006-01-02")
	msg := fmt.Sprintf("[%s] daily loss limit hit: %s today (limit -$%.0f). No new buys until midnight; open copies still follow their sells and the stop loss.",
		strings.ToUpper(e.Trader.Mode()), usdStr(r), e.Risk.DailyLossUSD)
	slog.Warn("daily loss limit hit", "result_usd", r, "day", day)
	_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "info", At: now, Service: "executor", Message: msg,
		Data: map[string]any{"day": day, "result_usd": r}})
}

// PauseBuys refuses new buys for a reason, per source; "" resumes that source.
// Sells always go on.
func (e *Executor) PauseBuys(source, why string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if why == "" {
		delete(e.paused, source)
		return
	}
	e.paused[source] = why
}

// SetLowBalance pauses buys while the wallet can't pay for one more buy and the
// exits of everything open; "" resumes.
func (e *Executor) SetLowBalance(why string) { e.PauseBuys("balance", why) }

func usdStr(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}

// OpenCount returns open positions.
func (e *Executor) OpenCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.positions)
}

// HandleTrade processes one trade from the stream.
func (e *Executor) HandleTrade(ctx context.Context, t model.Trade) {
	e.mu.Lock()
	e.rollDay(t.ReceivedAt)
	switch {
	case t.Pool == model.PoolPumpSwap && t.VSol > 0 && t.VTokens > 0:
		e.curves[t.Mint], e.curvesAt[t.Mint] = t.State(), t.ReceivedAt
		delete(e.migrated, t.Mint)
	case !model.Priced(t.Pool):
		// Unpriced is about this trade only: the next one may have a rate again.
		if t.Pool != model.PoolUnpriced && !e.curves[t.Mint].AMM {
			e.migrated[t.Mint] = true
		}
	case t.VSol > 0 && t.VTokens > 0 && !e.curves[t.Mint].AMM:
		e.curves[t.Mint], e.curvesAt[t.Mint] = t.State(), t.ReceivedAt
	}
	type job struct {
		key string // the position's worker, so orders for one copy never overlap
		fn  func()
	}
	var jobs []job

	// Stop-loss on every price update for mints we hold.
	if st, ok := e.curves[t.Mint]; ok && e.Risk.StopLossPct > 0 {
		for k, p := range e.positions {
			if p.Mint != t.Mint || p.TokensHeld <= 0 {
				continue
			}
			value := st.Price() * p.TokensHeld
			basis := p.CostSol - p.ProceedsSol
			if basis > 0 && value <= basis*(1-e.Risk.StopLossPct/100) {
				if fn := e.addSellLocked(ctx, p.ID, k, 100, "stop_loss", p.SolUSD, t, false); fn != nil {
					jobs = append(jobs, job{k, fn})
				}
			}
		}
	}

	if t.IsTarget {
		k := pkey(t.Trader, t.Mint)
		pos, buying := e.positions[k], e.buyingLocked(k)
		switch {
		case t.Side == model.SideBuy:
			if _, live := e.live[t.Trader]; !live || pos != nil || buying != nil {
				break // fixed size: one position per wallet+token
			}
			reason := e.buyStopLocked(k, t)
			if reason == "" {
				fn, err := e.addBuyLocked(ctx, t)
				if err == nil {
					jobs = append(jobs, job{k, fn})
					break
				}
				reason = "order not saved: " + err.Error()
			}
			jobs = append(jobs, job{k, func() { e.reject(ctx, t, reason) }})
		// Sells are copied whatever the wallet's status now: a copy we hold must
		// still exit with them after a demotion.
		case pos != nil:
			if fn := e.addSellLocked(ctx, pos.ID, k, sim.SellFraction(t)*100, "copy", pos.SolUSD, t, true); fn != nil {
				jobs = append(jobs, job{k, fn})
			}
		case buying != nil:
			// They sold while our buy was still landing. The job runs on the same
			// worker after the buy, so it sells whatever the buy got.
			if fn := e.addSellLocked(ctx, buying.PositionID, k, sim.SellFraction(t)*100, "copy", buying.SolUSD, t, true); fn != nil {
				jobs = append(jobs, job{k, fn})
			}
		}
	}
	e.checkLimitsLocked(ctx, t.ReceivedAt)
	e.mu.Unlock()

	for _, j := range jobs {
		e.run(j.key, j.fn)
	}
}

// buyStopLocked returns why a buy for k may not go out now, "" if it may. Checked when
// the trade arrives and again right before sending.
func (e *Executor) buyStopLocked(k string, t model.Trade) string {
	open := 0
	for o := range e.positions {
		if o != k {
			open++
		}
	}
	for _, o := range e.orders {
		if o.buy() && o.Fill == nil && o.key() != k {
			open++
		}
	}
	switch {
	case e.stateErr != nil:
		return "can't read or save the safety settings: " + e.stateErr.Error()
	case e.killed:
		return "kill switch on"
	case t.Pool == model.PoolUnpriced:
		return "no SOL price for the token this coin is priced in"
	case e.migrated[t.Mint]:
		return "graduated, and its PumpSwap price is not known yet"
	case e.Risk.MinTargetSol > 0 && t.SolAmount < e.Risk.MinTargetSol:
		return fmt.Sprintf("their buy was only %.3f SOL (we copy %.2f SOL+)", t.SolAmount, e.Risk.MinTargetSol)
	case e.Risk.MaxOpenPositions > 0 && open >= e.Risk.MaxOpenPositions:
		return fmt.Sprintf("max open positions (%d)", e.Risk.MaxOpenPositions)
	case e.dayStopped:
		return fmt.Sprintf("stopped for today: lost more than the $%.0f daily limit", e.Risk.DailyLossUSD)
	}
	for _, why := range e.paused {
		return why
	}
	if in := e.mintUSDLocked(k, t.Mint); e.Risk.MaxMintUSD > 0 && in+e.Risk.SizeUSD > e.Risk.MaxMintUSD {
		return fmt.Sprintf("already $%.2f in this token (max $%.0f per token)", in, e.Risk.MaxMintUSD)
	}
	if _, ok := e.curves[t.Mint]; !ok {
		return "no curve state"
	}
	return ""
}

func (e *Executor) run(key string, job func()) {
	if e.Sync {
		job()
		return
	}
	e.mu.Lock()
	ch, ok := e.workers[key]
	if !ok {
		ch = make(chan func(), 16)
		e.workers[key] = ch
		// Lives for the process; there is one per traded wallet+token, which stays small.
		go func() {
			for j := range ch {
				j()
			}
		}()
	}
	e.mu.Unlock()
	ch <- job
}

// buy sends one reserved buy.
func (e *Executor) buy(ctx context.Context, o *pending) {
	t, k := o.Trade, o.key()
	// It may have waited in the queue, so ask again, and before every resend.
	stop := func() error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if err := e.readKillLocked(ctx); err != nil {
			return fmt.Errorf("can't read the kill switch: %w", err)
		}
		if _, live := e.live[t.Trader]; !live {
			return errors.New("wallet is no longer live")
		}
		if why := e.buyStopLocked(k, t); why != "" {
			return errors.New(why)
		}
		return nil
	}
	e.mu.Lock()
	st := e.curves[t.Mint]
	e.mu.Unlock()
	sent := time.Now()
	if e.Sync {
		sent = t.ReceivedAt
	}
	ord := Order{ID: o.ID, Key: k, Meta: o.meta(), Mint: t.Mint, Side: model.SideBuy, SolIn: e.Risk.SizeUSD / o.SolUSD, State: st, At: t.ReceivedAt, Abort: stop}
	if t.SolAmount > 0 && t.TokenAmount > 0 {
		ord.RefPrice = t.SolAmount / t.TokenAmount
	}
	err := stop()
	if e.Risk.BuyMaxLag > 0 && !e.Sync {
		ord.Deadline = t.ReceivedAt.Add(e.Risk.BuyMaxLag)
		if late := tooLate(ord, sent); late != nil {
			err = late // queued behind other work for too long: nothing sent
		}
	}
	if err != nil {
		e.mu.Lock()
		_ = e.dropLocked(ctx, o)
		e.mu.Unlock()
		e.reject(ctx, t, err.Error())
		return
	}
	if e.PaperDelay > 0 {
		late, at, ok := e.priceAfter(ctx, t.Mint, t.ReceivedAt.Add(e.PaperDelay))
		err := stop()
		if err == nil && !ok {
			err = errors.New("no price read in time")
		}
		if tokens, _, berr := late.BuyOut(ord.SolIn); err == nil && berr == nil && e.PaperMaxPremiumPct > 0 && ord.RefPrice > 0 {
			if p := curve.PremiumPct(ord.SolIn, tokens, ord.RefPrice); p > e.PaperMaxPremiumPct {
				err = fmt.Errorf("buy not sent: price is %.1f%% over theirs (limit %.0f%%)", p, e.PaperMaxPremiumPct)
			}
		}
		if err != nil {
			e.finish(ctx, o, sent, Result{}, err)
			return
		}
		ord.State, ord.At = late, at
	}
	res, err := e.Trader.Execute(ctx, ord)
	e.finish(ctx, o, sent, res, err)
}

// priceAfter waits for a price of mint from due or later. false: none came within
// paperPriceWait, and the price is the last one known.
func (e *Executor) priceAfter(ctx context.Context, mint string, due time.Time) (st curve.State, at time.Time, ok bool) {
	for {
		e.mu.Lock()
		st, at = e.curves[mint], e.curvesAt[mint]
		e.mu.Unlock()
		if ok = !at.Before(due); ok || time.Since(due) > paperPriceWait || ctx.Err() != nil {
			return st, at, ok
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sell sends one owed sell, sized off what the copy holds now.
func (e *Executor) sell(ctx context.Context, o *pending) {
	k := o.key()
	e.mu.Lock()
	p := e.positions[k]
	if p == nil || p.ID != o.PositionID || p.TokensHeld <= 0 {
		if b := e.buyingLocked(k); b != nil && b.PositionID == o.PositionID {
			e.retryLaterLocked(ctx, o) // our buy may still turn out to have landed
		} else {
			_ = e.dropLocked(ctx, o) // nothing left to sell
		}
		e.mu.Unlock()
		return
	}
	mint := p.Mint
	st := e.curves[mint]
	tokens, sellPct := p.TokensHeld*o.Pct/100, o.Pct
	if o.full() {
		tokens = p.TokensHeld
	}
	// Two wallets we copy can buy the same token; our balance then holds both
	// copies. A percent of the balance would sell the other copy too, so sell
	// this copy's exact token count instead.
	if e.sharedLocked(k, mint) {
		sellPct = 0
	}
	meta := o.meta()
	e.mu.Unlock()
	if !st.AMM {
		// No PumpSwap trade seen since start (or the token migrated meanwhile): the
		// stored token says where it trades now and in what, so the sell isn't built for
		// a completed bonding curve or for SOL on a coin priced in another token.
		tok, ok, err := e.Store.GetToken(ctx, mint)
		if err != nil && !st.Valid() {
			slog.Warn("sell waits, can't tell where the coin trades", "mint", mint, "err", err)
			e.mu.Lock()
			e.retryLaterLocked(ctx, o)
			e.mu.Unlock()
			return
		}
		if err == nil && ok {
			st.AMM, st.Routed = tok.Pool == model.PoolPumpSwap, st.Routed || tok.QuoteMint != ""
		}
	}
	sent := time.Now()
	if e.Sync {
		sent = o.Trade.ReceivedAt
	}
	at := o.Trade.ReceivedAt
	if e.PaperDelay > 0 {
		due := at.Add(e.PaperDelay)
		late, seen, ok := e.priceAfter(ctx, mint, due)
		st.VSol, st.VTokens, at = late.VSol, late.VTokens, due
		if ok {
			at = seen
		}
	}
	res, err := e.Trader.Execute(ctx, Order{ID: o.ID, Key: k, Meta: meta, Mint: mint, Side: model.SideSell, Tokens: tokens, SellPct: sellPct,
		State: st, At: at})
	e.finish(ctx, o, sent, res, err)
}

// ManualSell sells pct of an open position now, at the market, when you ask from
// the dashboard (taking profit before the wallet sells). Later copy sells size
// off what is left, so after a half sell the wallet's next 50% sell sells half
// of the remaining half. A full manual sell blocks copy sells while it runs,
// like a stop-loss. A partial one is refused while another sell is running, so a
// double click can't sell twice.
func (e *Executor) ManualSell(ctx context.Context, id string, pct float64, now time.Time) error {
	if pct <= 0 || pct > 100 {
		return fmt.Errorf("sell percent %v is out of range", pct)
	}
	e.mu.Lock()
	var pos *model.LivePosition
	var k string
	for key, p := range e.positions {
		if p.ID == id {
			pos, k = p, key
			break
		}
	}
	if pos == nil {
		e.mu.Unlock()
		return errors.New("position is not open")
	}
	full, selling := e.sellingLocked(id)
	if pct < 99.9 && selling {
		e.mu.Unlock()
		return errors.New("a sell of this position is already running")
	}
	if full != nil && !full.waiting {
		e.mu.Unlock()
		return errors.New("a full sell of this position is already running")
	}
	t := model.Trade{Signature: fmt.Sprintf("manual:%s:%d", id, now.UnixNano()), ReceivedAt: now}
	fn := e.addSellLocked(ctx, id, k, pct, "manual", pos.SolUSD, t, true)
	e.mu.Unlock()
	e.run(k, fn)
	return nil
}

func (e *Executor) reject(ctx context.Context, t model.Trade, reason string) {
	f := model.LiveFill{ID: sim.ID(e.Trader.Mode(), t.Signature, "buy"), Mode: e.Trader.Mode(), TargetSig: t.Signature,
		Wallet: t.Trader, Mint: t.Mint, Side: model.SideBuy, Reason: "copy", TargetAt: t.ReceivedAt, SentAt: t.ReceivedAt,
		Status: "rejected", Error: reason}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recordLocked(ctx, f)
}

// recordLocked stores and announces a try that didn't fill. Caller holds e.mu (store
// calls are quick).
func (e *Executor) recordLocked(ctx context.Context, f model.LiveFill) {
	if err := e.Store.InsertLiveFill(ctx, f); err != nil {
		slog.Warn("insert live fill", "err", err)
	}
	e.announceLocked(ctx, f, nil)
}

func (e *Executor) announceLocked(ctx context.Context, f model.LiveFill, p *model.LivePosition) {
	kind := "live_fill"
	msg := fmt.Sprintf("[%s] %s %s %s: %s", f.Mode, f.Side, short(f.Mint), f.Status, fmtFill(f))
	if f.Status == "failed" {
		kind = "error"
	}
	if f.Status == "rejected" {
		kind = "info"
	}
	_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: kind, At: f.SentAt, Service: "executor", Message: msg, Data: f})
	if p != nil && p.Status != model.PosOpen {
		_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "exec_closed", At: f.SentAt, Service: "executor",
			Message: "[" + f.Mode + "] position closed", Data: p})
	}
}

func fmtFill(f model.LiveFill) string {
	if f.Status != "filled" {
		return f.Error
	}
	return fmt.Sprintf("%.4f SOL for %.0f tokens (%s, copying %s)", f.SolAmount, f.TokenAmount, f.Reason, short(f.Wallet))
}

func short(a string) string {
	if len(a) <= 10 {
		return a
	}
	return a[:4] + ".." + a[len(a)-4:]
}
