// Package sim simulates a fixed-size copy of every target trade at several
// delays, using the token's own trade stream as the price source.
//
// Time is event time: each trade carries received_at. A fill due at T+d uses the
// curve state after the last trade at or before T+d. It is finalized when a
// later trade on that mint arrives, or when Tick(now) passes T+d+Grace.
//
// That needs every trade on the mint. With Params.Sampled (snapshot mode) we only
// see reads and tracked trades, so the last state before T+d may be stale: a fill
// takes the first price observed at or after T+d, and FillAt is when it was observed.
// See docs/simulation.md.
package sim

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"copytrade/internal/config"
	"copytrade/internal/curve"
	"copytrade/internal/model"
	"copytrade/internal/price"
	"copytrade/internal/store"
)

// Dust: below this our simulated token balance counts as fully sold.
const Dust = 1e-6

// sellWait is how long a sampled sell waits for a price (the executor retries a
// failed sell for as long). After that the exit check has to close the copy.
const sellWait = 5 * time.Minute

type Params struct {
	SizeUSD float64
	Delays  []int
	Fees    curve.Fees
	Grace   time.Duration // wait this long past due for late trades before finalizing on Tick
	// Sampled: prices are periodic reads, not the full trade stream. A buy with no
	// price within Grace of its due time is skipped, never filled at an older one.
	Sampled bool
	// The executor's per-copy rules (exec.Risk). 0 = off.
	MinTargetSol float64
	StopLossPct  float64
	// MaxPremiumPct skips a buy that would pay this much more than they did, before fees.
	MaxPremiumPct float64
}

// Sink is notified of every simulated fill (used to publish events).
type Sink func(s model.SimTrade, p model.SimPosition)

type Engine struct {
	P     Params
	Store store.Store
	Price price.Source
	Sink  Sink
	// Wall is the wall clock used by TickWall (overridable in tests).
	Wall func() time.Time

	mu        sync.Mutex
	mints     map[string]*mintState
	positions map[posKey]*model.SimPosition
	pending   map[string][]pending // by mint, sorted by due
	lastEvent time.Time            // received_at of the newest processed trade
	lastWall  time.Time            // wall time when it was processed
}

type mintState struct {
	st       curve.State
	at       time.Time // last observation, priced or not
	migrated bool      // graduated and we have no PumpSwap price: frozen at the last curve state
	amm      bool      // priced from its PumpSwap pool
}

type posKey struct {
	wallet, mint string
	delay        int
}

type pending struct {
	due    time.Time
	delay  int
	target model.Trade
}

func New(p Params, st store.Store, ps price.Source) *Engine {
	if len(p.Delays) == 0 {
		p.Delays = model.Delays
	}
	return &Engine{
		P: p, Store: st, Price: ps, Wall: time.Now,
		mints: map[string]*mintState{}, positions: map[posKey]*model.SimPosition{}, pending: map[string][]pending{},
	}
}

// LoadOpen restores open positions after a restart.
func (e *Engine) LoadOpen(ctx context.Context) error {
	ps, err := e.Store.ListSimPositions(ctx, store.SimFilter{OpenOnly: true})
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range ps {
		p := ps[i]
		e.positions[posKey{p.Wallet, p.Mint, p.DelayS}] = &p
	}
	return nil
}

// HandleTrade processes one trade from the stream, in event-time order.
func (e *Engine) HandleTrade(ctx context.Context, t model.Trade) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t.ReceivedAt.After(e.lastEvent) {
		e.lastEvent = t.ReceivedAt
	}
	e.lastWall = e.Wall()

	// 1. Fills due strictly before this trade see the state before it.
	if !e.P.Sampled {
		e.finalizeMint(ctx, t.Mint, func(p pending) bool { return p.due.Before(t.ReceivedAt) })
	}

	// 2. Advance curve state.
	ms := e.mints[t.Mint]
	if ms == nil {
		ms = &mintState{}
		e.mints[t.Mint] = ms
	}
	priced := false
	switch {
	case t.ReceivedAt.Before(ms.at): // delivered late: never replace a newer price
	case e.P.Sampled && t.IsTarget && t.Side == model.SideSell && t.TokenAmount == 0 && model.Priced(t.Pool):
		// Exit check's synthetic sell: it carries the last stored price, not a new one.
	case t.Pool == model.PoolPumpSwap && t.VSol > 0 && t.VTokens > 0:
		ms.st = t.State()
		ms.at = t.ReceivedAt
		ms.amm, ms.migrated = true, false
		priced = true
	case !model.Priced(t.Pool):
		if !ms.amm { // a late "curve complete" read must not undo a pool price
			ms.migrated = true
			ms.at = t.ReceivedAt
		}
	case t.VSol > 0 && t.VTokens > 0 && !ms.amm:
		ms.st = t.State()
		ms.at = t.ReceivedAt
		priced = true
	}

	// 3. Schedule copies of target trades.
	if t.IsTarget {
		q := e.pending[t.Mint]
		for _, d := range e.P.Delays {
			q = append(q, pending{due: t.ReceivedAt.Add(time.Duration(d) * time.Second), delay: d, target: t})
		}
		sort.SliceStable(q, func(i, j int) bool { return q[i].due.Before(q[j].due) })
		e.pending[t.Mint] = q
	}

	// 4. Sampled fills take the first price at or after their due time. It may have
	// been read before this trade was decoded, so this runs after scheduling.
	if e.P.Sampled {
		e.finalizeMint(ctx, t.Mint, func(p pending) bool { return !p.due.After(ms.at) })
	}
	if priced {
		e.stopLoss(ctx, t, ms)
	}
}

// Tick finalizes fills whose due time + grace has passed with no newer trade.
func (e *Engine) Tick(ctx context.Context, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cut := now.Add(-e.P.Grace)
	for mint := range e.pending {
		e.finalizeMint(ctx, mint, func(p pending) bool {
			if e.P.Sampled && p.target.Side == model.SideSell && model.Priced(p.target.Pool) {
				return !p.due.After(now.Add(-sellWait))
			}
			return !p.due.After(cut)
		})
	}
}

// EventNow is the stream's notion of now: the newest processed received_at plus
// wall time elapsed since it was processed. While working through a backlog this
// stays at stream time (so fills are never finalized before the trades that
// should price them are read); when the stream is idle it advances with the clock.
func (e *Engine) EventNow() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastEvent.IsZero() {
		return time.Time{}
	}
	return e.lastEvent.Add(e.Wall().Sub(e.lastWall))
}

// TickWall runs Tick at EventNow. Use this in production instead of Tick(time.Now()).
func (e *Engine) TickWall(ctx context.Context) {
	if now := e.EventNow(); !now.IsZero() {
		e.Tick(ctx, now)
	}
}

// Flush finalizes everything pending (end of replay).
func (e *Engine) Flush(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for mint := range e.pending {
		e.finalizeMint(ctx, mint, func(pending) bool { return true })
	}
}

// PendingCount is the number of scheduled, unfinalized fills.
func (e *Engine) PendingCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, q := range e.pending {
		n += len(q)
	}
	return n
}

// OpenCount is the number of open simulated positions.
func (e *Engine) OpenCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.positions)
}

func (e *Engine) finalizeMint(ctx context.Context, mint string, ready func(pending) bool) {
	q := e.pending[mint]
	i := 0
	for i < len(q) && ready(q[i]) {
		e.fill(ctx, q[i])
		i++
	}
	if i == len(q) {
		delete(e.pending, mint)
	} else if i > 0 {
		e.pending[mint] = q[i:]
	}
}

func (e *Engine) fill(ctx context.Context, p pending) {
	t := p.target
	s := model.SimTrade{
		ID: ID(t.Signature, t.Trader, fmt.Sprint(p.delay)), TargetSig: t.Signature, Wallet: t.Trader, Mint: t.Mint,
		DelayS: p.delay, Side: t.Side, TargetAt: t.ReceivedAt, FillAt: p.due, TargetPrice: t.Price(),
	}
	ms := e.mints[t.Mint]
	key := posKey{t.Trader, t.Mint, p.delay}
	pos := e.positions[key]
	noPrice := false
	if e.P.Sampled && model.Priced(t.Pool) { // no reads are scheduled for other pools
		wait := e.P.Grace
		if t.Side == model.SideSell {
			wait = sellWait
		}
		noPrice = ms == nil || ms.at.Before(p.due) || ms.at.Sub(p.due) > wait
		if !noPrice {
			s.FillAt = ms.at
		}
	}

	switch {
	case t.Pool == model.PoolUnpriced:
		s.Skipped, s.SkipReason = true, "priced in a token we can't turn into SOL"
	case ms == nil || !ms.st.Valid():
		s.Skipped, s.SkipReason = true, "no curve state"
	case noPrice && (pos != nil) == (t.Side == model.SideSell): // otherwise skipped below for a better reason
		s.Skipped, s.SkipReason = true, "no price read in time"
	case t.Side == model.SideBuy:
		e.fillBuy(&s, ms, pos, key, t)
	default:
		e.fillSell(&s, ms, pos, SellFraction(t))
	}
	e.commit(ctx, s, key)
}

// stopLoss sells copies whose value fell StopLossPct below what is still invested,
// with the executor's formula. Like its paper fills, it fills at the price that
// tripped it.
func (e *Engine) stopLoss(ctx context.Context, t model.Trade, ms *mintState) {
	if e.P.StopLossPct <= 0 {
		return
	}
	for key, pos := range e.positions {
		basis := pos.CostSol - pos.ProceedsSol
		if key.mint != t.Mint || basis <= 0 || ms.st.Price()*pos.TokensHeld > basis*(1-e.P.StopLossPct/100) {
			continue
		}
		// "stop:" keeps this row apart from the copy of the same target trade.
		s := model.SimTrade{
			ID: ID("stop", t.Signature, pos.ID), TargetSig: "stop:" + t.Signature, Wallet: key.wallet, Mint: key.mint,
			DelayS: key.delay, Side: model.SideSell, TargetAt: t.ReceivedAt, FillAt: t.ReceivedAt, TargetPrice: t.Price(),
		}
		e.fillSell(&s, ms, pos, 1)
		if !s.Skipped {
			s.SkipReason = "stop loss"
		}
		e.commit(ctx, s, key)
	}
}

// commit stores a fill and the position it touched, and announces it.
func (e *Engine) commit(ctx context.Context, s model.SimTrade, key posKey) {
	if err := e.Store.InsertSimTrade(ctx, s); err != nil {
		slog.Warn("insert sim trade", "err", err)
	}
	var snap model.SimPosition
	if pp := e.positionFor(s, key); pp != nil {
		snap = *pp
		if err := e.Store.UpsertSimPosition(ctx, snap); err != nil {
			slog.Warn("upsert sim position", "err", err)
		}
		if snap.Status != model.PosOpen {
			delete(e.positions, key)
		}
	}
	if e.Sink != nil {
		e.Sink(s, snap)
	}
}

// positionFor returns the position a non-skipped fill touched.
func (e *Engine) positionFor(s model.SimTrade, key posKey) *model.SimPosition {
	if s.Skipped || s.PositionID == "" {
		return nil
	}
	return e.positions[key]
}

func (e *Engine) fillBuy(s *model.SimTrade, ms *mintState, pos *model.SimPosition, key posKey, target model.Trade) {
	if ms.migrated {
		s.Skipped, s.SkipReason = true, "graduated, and no pool price"
		return
	}
	if pos != nil {
		// Fixed size per position: extra target buys while we hold are not copied.
		s.Skipped, s.SkipReason, s.PositionID = true, "already in position", pos.ID
		return
	}
	if e.P.MinTargetSol > 0 && target.SolAmount < e.P.MinTargetSol {
		s.Skipped = true
		s.SkipReason = fmt.Sprintf("their buy was only %.3f SOL (we copy %.2f SOL+)", target.SolAmount, e.P.MinTargetSol)
		return
	}
	solUSD := e.Price.SOLUSD()
	s.SolUSD = solUSD
	size := e.P.SizeUSD / solUSD
	if e.P.MaxPremiumPct > 0 && target.SolAmount > 0 && target.TokenAmount > 0 {
		if tokens, _, err := ms.st.BuyOut(size); err == nil {
			if p := curve.PremiumPct(size, tokens, target.SolAmount/target.TokenAmount); p > e.P.MaxPremiumPct {
				s.Skipped = true
				s.SkipReason = fmt.Sprintf("price was %.1f%% over theirs (limit %.0f%%)", p, e.P.MaxPremiumPct)
				return
			}
		}
	}
	f, err := curve.Buy(ms.st, size, e.P.Fees)
	if err != nil {
		s.Skipped, s.SkipReason = true, err.Error()
		return
	}
	applyFill(s, f)
	np := &model.SimPosition{
		ID:     ID("pos", key.wallet, key.mint, fmt.Sprint(key.delay), s.FillAt.Format(time.RFC3339Nano)),
		Wallet: key.wallet, Mint: key.mint, DelayS: key.delay, OpenedAt: s.FillAt, Status: model.PosOpen,
		CostSol: f.SolAmount, TokensHeld: f.Tokens, TokensBought: f.Tokens, SolUSD: solUSD,
	}
	s.PositionID = np.ID
	e.positions[key] = np
}

func (e *Engine) fillSell(s *model.SimTrade, ms *mintState, pos *model.SimPosition, frac float64) {
	if pos == nil {
		s.Skipped, s.SkipReason = true, "no open position"
		return
	}
	s.SolUSD = pos.SolUSD
	s.SellFraction = frac
	tokens := pos.TokensHeld * frac
	if frac >= 0.999 || pos.TokensHeld-tokens < Dust {
		tokens = pos.TokensHeld
	}
	f, err := curve.Sell(ms.st, tokens, e.P.Fees)
	if err != nil {
		s.Skipped, s.SkipReason, s.PositionID = true, err.Error(), pos.ID
		return
	}
	applyFill(s, f)
	if ms.migrated {
		s.SkipReason = "migrated: priced at last curve state"
	}
	s.PositionID = pos.ID
	pos.ProceedsSol += f.SolAmount
	pos.TokensHeld -= tokens
	if pos.TokensHeld < Dust {
		pos.TokensHeld = 0
		at := s.FillAt
		pos.ClosedAt = &at
		pos.Status = model.PosClosed
		if ms.migrated {
			pos.Status = model.PosMigrated
		}
	}
}

// SellFraction is the share of their position the target sold in this trade.
func SellFraction(t model.Trade) float64 {
	if t.NewTokenBalance <= 1 { // ingest.Dust: treat as full exit
		return 1
	}
	before := t.NewTokenBalance + t.TokenAmount
	if before <= 0 {
		return 1
	}
	return t.TokenAmount / before
}

func applyFill(s *model.SimTrade, f curve.Fill) {
	s.SolAmount, s.TokenAmount = f.SolAmount, f.Tokens
	s.SpotPrice, s.FillPrice, s.SlippagePct = f.SpotPrice, f.FillPrice, f.SlippagePct
	s.PumpFeeSol, s.BotFeeSol, s.NetworkFeeSol = f.PumpFeeSol, f.BotFeeSol, f.NetworkSol
}

// ID makes a stable short id from parts, so re-processing is idempotent.
func ID(parts ...string) string {
	h := sha1.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// FeesFrom builds the fee model from config. Paper copies pay what the live
// trader would (same as exec.Paper): PumpPortal's trade fee on every buy and sell,
// unless a different bot fee is configured (BOT_FEE_ENABLED), plus the executor's
// priority fee and Jito tip.
func FeesFrom(c config.Config) curve.Fees {
	f := curve.Fees{PumpPct: c.PumpFeePct, AMMPct: c.PumpSwapFeePct, HopPct: c.QuoteHopPct, BotPct: c.PumpPortalLocalFeePct,
		NetworkSol: c.BaseFeeSol + c.ExecPriorityFee + c.JitoTipSol}
	if c.BotFeeEnabled {
		f.BotPct = c.BotFeePct
	}
	return f
}
