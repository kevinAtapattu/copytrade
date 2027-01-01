package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/model"
	"copytrade/internal/sim"
	"copytrade/internal/store"
)

// pending is an order we owe: queued, being sent, waiting for a retry, or filled but
// not stored yet. The list is saved before anything is sent, so a restart neither
// forgets a sell nor loses track of a buy.
type pending struct {
	ID         string      `json:"id"` // LiveFill ID of the current try
	PositionID string      `json:"position_id"`
	Pct        float64     `json:"pct,omitempty"` // sells
	Reason     string      `json:"reason"`
	SolUSD     float64     `json:"sol_usd"`
	First      time.Time   `json:"first"` // first try, wall clock
	Trade      model.Trade `json:"trade"` // what triggered it; Side is ours
	// Set once filled, until both are stored.
	Fill     *model.LiveFill     `json:"fill,omitempty"`
	Position *model.LivePosition `json:"position,omitempty"`

	waiting   bool // a timer will run it
	uncertain bool // sent, outcome unknown: ask the trader before doing anything else
}

func (o *pending) key() string { return pkey(o.Trade.Trader, o.Trade.Mint) }
func (o *pending) buy() bool   { return o.Trade.Side == model.SideBuy }
func (o *pending) full() bool  { return !o.buy() && o.Pct >= 99.9 }

// meta is the order as the journal keeps it.
func (o *pending) meta() json.RawMessage {
	b, _ := json.Marshal(o)
	return b
}

// Resolver looks up an order that may have been sent (*Live).
type Resolver interface {
	Resolve(ctx context.Context, id string) (Result, error)
}

// OrderJournal is the live trader's record of sent orders (*Journal).
type OrderJournal interface {
	Unfinished() []Entry
	Done(ctx context.Context, id string) error
}

func (e *Executor) ordersKey() string { return "exec_orders:" + e.Trader.Mode() }

// saveLocked writes a setting. If that fails it is kept for Refresh to write, and
// buys stay paused until then.
func (e *Executor) saveLocked(ctx context.Context, key, value string) error {
	err := e.Store.SetSetting(ctx, key, value)
	if err != nil {
		e.unsaved[key] = value
		e.stateErr = err
		slog.Warn("save executor state", "key", key, "err", err)
		return err
	}
	delete(e.unsaved, key)
	return nil
}

func (e *Executor) saveOrdersLocked(ctx context.Context) error {
	b, err := json.Marshal(e.orders)
	if err != nil {
		e.stateErr = err
		return err
	}
	return e.saveLocked(ctx, e.ordersKey(), string(b))
}

// storeFillsLocked stores filled orders in the order they filled, then forgets them.
// Stored twice is harmless: the position is a snapshot and fills are unique by ID.
func (e *Executor) storeFillsLocked(ctx context.Context) error {
	for i := 0; i < len(e.orders); {
		o := e.orders[i]
		if o.Fill == nil {
			i++
			continue
		}
		err := e.Store.UpsertLivePosition(ctx, *o.Position)
		if err == nil {
			err = e.Store.InsertLiveFill(ctx, *o.Fill)
		}
		if err == nil && e.Journal != nil {
			err = e.Journal.Done(ctx, o.ID)
		}
		if err != nil {
			e.stateErr = err
			slog.Warn("store fill, will try again", "fill", o.ID, "err", err)
			return err
		}
		if err := e.dropLocked(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) dropLocked(ctx context.Context, o *pending) error {
	for i, x := range e.orders {
		if x == o {
			e.orders = append(e.orders[:i], e.orders[i+1:]...)
			return e.saveOrdersLocked(ctx)
		}
	}
	return nil
}

// buyingLocked returns the reserved buy for wallet|mint k that has no position yet.
func (e *Executor) buyingLocked(k string) *pending {
	for _, o := range e.orders {
		if o.buy() && o.Fill == nil && o.key() == k {
			return o
		}
	}
	return nil
}

// sellingLocked returns the owed full sell of a position, and whether any sell is owed.
func (e *Executor) sellingLocked(posID string) (full *pending, any bool) {
	for _, o := range e.orders {
		if !o.buy() && o.Fill == nil && o.PositionID == posID {
			any = true
			if o.full() {
				full = o
			}
		}
	}
	return full, any
}

// storedLocked: the fill with this ID is already in the store.
func (e *Executor) storedLocked(ctx context.Context, wallet, id string) (bool, error) {
	fs, err := e.Store.ListLiveFills(ctx, store.LiveFilter{Mode: e.Trader.Mode(), Wallet: wallet})
	for _, f := range fs {
		if f.ID == id && f.Status == "filled" {
			return true, nil
		}
	}
	return false, err
}

// addBuyLocked reserves a buy. It fails if the reservation can't be saved.
func (e *Executor) addBuyLocked(ctx context.Context, t model.Trade) (func(), error) {
	solUSD := e.Price.SOLUSD()
	if !(solUSD > 0) {
		return nil, errors.New("no SOL price")
	}
	mode := e.Trader.Mode()
	o := &pending{ID: sim.ID(mode, t.Signature, "buy"), PositionID: sim.ID("lpos", mode, t.Signature), Reason: "copy",
		SolUSD: solUSD, First: time.Now(), Trade: t}
	e.orders = append(e.orders, o)
	if err := e.saveOrdersLocked(ctx); err != nil {
		_ = e.dropLocked(ctx, o)
		return nil, err
	}
	return func() { e.work(ctx, o) }, nil
}

// addSellLocked reserves a sell and returns the job that runs it. A full sell already
// owed covers every later one; urgent runs it now instead of at its next retry.
func (e *Executor) addSellLocked(ctx context.Context, posID, k string, pct float64, reason string, solUSD float64, t model.Trade, urgent bool) func() {
	id := sim.ID(e.Trader.Mode(), t.Signature, posID, reason)
	if full, _ := e.sellingLocked(posID); full != nil {
		if !urgent || !full.waiting {
			return nil
		}
		full.waiting = false
		return func() { e.work(ctx, full) }
	}
	for _, o := range e.orders {
		if o.ID == id {
			return nil // the same trade delivered twice
		}
	}
	wallet, mint := splitKey(k)
	t.Trader, t.Mint, t.Side = wallet, mint, model.SideSell // a stop loss is triggered by someone else's trade
	o := &pending{ID: id, PositionID: posID, Pct: pct, Reason: reason, SolUSD: solUSD, First: time.Now(), Trade: t}
	e.orders = append(e.orders, o)
	_ = e.saveOrdersLocked(ctx) // on failure still sell: getting out matters more
	return func() { e.work(ctx, o) }
}

// work runs one order on its wallet+token worker.
func (e *Executor) work(ctx context.Context, o *pending) {
	e.mu.Lock()
	uncertain := o.uncertain
	stored, err := false, error(nil)
	if uncertain {
		stored, err = e.storedLocked(ctx, o.Trade.Trader, o.ID)
	}
	if err != nil {
		e.retryLaterLocked(ctx, o)
		e.mu.Unlock()
		return
	}
	if stored { // applied before a restart or by an earlier delivery of the same trade
		_ = e.dropLocked(ctx, o)
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	if uncertain {
		res, err := Result{}, errors.New("never sent")
		if e.Resolver != nil {
			res, err = e.Resolver.Resolve(ctx, o.ID)
		}
		if errors.Is(err, ErrUnresolved) || errors.Is(err, ErrUncertain) {
			e.mu.Lock()
			e.retryLaterLocked(ctx, o)
			e.mu.Unlock()
			return
		}
		if err == nil || o.buy() {
			e.finish(ctx, o, time.Now(), res, err)
			return
		}
		// Proven not to have sold: sell again now.
		slog.Info("earlier sell did not trade, selling again", "mint", o.Trade.Mint, "why", err)
		e.mu.Lock()
		e.nextTryLocked(ctx, o)
		e.mu.Unlock()
	}
	if o.buy() {
		e.buy(ctx, o)
	} else {
		e.sell(ctx, o)
	}
}

// nextTryLocked gives a sell a new fill ID: the trader refuses to send one twice.
func (e *Executor) nextTryLocked(ctx context.Context, o *pending) {
	now := time.Now()
	o.uncertain = false
	o.Trade.Signature = fmt.Sprintf("retry:%d:%d:%s", o.First.UnixNano(), now.UnixNano(), o.PositionID)
	o.Trade.ReceivedAt = now
	o.ID = sim.ID(e.Trader.Mode(), o.Trade.Signature, o.PositionID, o.Reason)
	_ = e.saveOrdersLocked(ctx)
}

// retryLaterLocked runs o again in SellRetryEvery. Once an order is older than
// SellRetryFor it backs off (each try can cost fees) but never stops.
func (e *Executor) retryLaterLocked(ctx context.Context, o *pending) {
	wait, fast := e.SellRetryEvery, e.SellRetryFor
	if wait <= 0 {
		wait = 10 * time.Second
	}
	if fast <= 0 {
		fast = 5 * time.Minute
	}
	if age := time.Since(o.First); age > fast {
		most := time.Hour
		if o.uncertain {
			most = fast // only a lookup, and it holds up everything else on this copy
		}
		wait = max(wait, min(age, most))
	}
	o.waiting = true
	time.AfterFunc(wait, func() {
		e.mu.Lock()
		due := o.waiting && ctx.Err() == nil
		if due {
			o.waiting = false
		}
		e.mu.Unlock()
		if due {
			e.run(o.key(), func() { e.work(ctx, o) })
		}
	})
}

// finish applies what the trader reported for an order.
func (e *Executor) finish(ctx context.Context, o *pending, sent time.Time, res Result, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := o.Trade
	switch {
	case errors.Is(err, ErrUncertain), errors.Is(err, ErrDuplicate): // duplicate: look up what it did
		if !o.uncertain {
			slog.Warn("order outcome unknown", "side", t.Side, "mint", t.Mint, "sig", res.Signature, "err", err)
			_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "error", At: sent, Service: "executor",
				Message: fmt.Sprintf("[%s] %s %s may have landed, checking before doing anything else: %v", e.Trader.Mode(), t.Side, short(t.Mint), err)})
		}
		o.uncertain = true
		e.retryLaterLocked(ctx, o)
		return
	case errors.Is(err, ErrUnresolved) && !o.buy(): // another order for this copy first
		e.retryLaterLocked(ctx, o)
		return
	}
	if err == nil && !(res.Tokens > 0) {
		err = errors.New("no tokens moved")
	}
	f := model.LiveFill{ID: o.ID, PositionID: o.PositionID, Mode: e.Trader.Mode(), TargetSig: t.Signature, Wallet: t.Trader,
		Mint: t.Mint, Side: t.Side, Reason: o.Reason, TargetAt: t.ReceivedAt, SentAt: sent, Signature: res.Signature,
		Attempts: res.Attempts, SolUSD: o.SolUSD}
	if err != nil {
		f.Status, f.Error = "failed", err.Error()
		if e.Journal != nil {
			_ = e.Journal.Done(ctx, o.ID) // landed without moving tokens: nothing to apply
		}
		if o.buy() {
			f.PositionID = ""
			_ = e.dropLocked(ctx, o)
			e.recordLocked(ctx, f)
			return
		}
		e.recordLocked(ctx, f)
		e.nextTryLocked(ctx, o)
		e.retryLaterLocked(ctx, o)
		return
	}
	at := res.FilledAt
	f.Status, f.FilledAt, f.SolAmount, f.TokenAmount, f.FeesSol = "filled", &at, res.SolAmount, res.Tokens, res.FeesSol
	f.FillPrice = res.SolAmount / res.Tokens
	k := o.key()
	p := e.positions[k]
	if o.buy() {
		p = &model.LivePosition{ID: o.PositionID, Mode: e.Trader.Mode(), Wallet: t.Trader, Mint: t.Mint, OpenedAt: at,
			Status: model.PosOpen, CostSol: res.SolAmount, TokensHeld: res.Tokens, EntryPrice: f.FillPrice, SolUSD: o.SolUSD}
		e.positions[k] = p
	} else if p == nil || p.ID != o.PositionID {
		slog.Error("a sell filled for a copy that isn't open", "position", o.PositionID, "sig", res.Signature)
		e.recordLocked(ctx, f)
		if e.Journal != nil {
			_ = e.Journal.Done(ctx, o.ID)
		}
		_ = e.dropLocked(ctx, o)
		return
	} else {
		p.ProceedsSol += res.SolAmount
		p.TokensHeld = math.Max(p.TokensHeld-res.Tokens, 0)
		if p.TokensHeld < 1e-6 || o.full() {
			p.TokensHeld = 0
			p.Status = model.PosClosed
			p.ClosedAt = &at
			delete(e.positions, k)
			e.rollDay(at)
			pnl := (p.ProceedsSol - p.CostSol) * p.SolUSD
			e.dayPnl += pnl
			e.realized += pnl
			e.recheck[p.Wallet] = true
			e.raisePeakLocked(ctx)
		}
	}
	snap := *p
	o.Fill, o.Position, o.uncertain = &f, &snap, false
	_ = e.saveOrdersLocked(ctx)
	_ = e.storeFillsLocked(ctx) // kept and stored by Refresh if this fails
	e.announceLocked(ctx, f, &snap)
	e.checkLimitsLocked(ctx, at)
	_ = e.checkWalletsLocked(ctx, at)
}

// loadOrdersLocked restores owed orders saved by the last run and stores any fills it
// didn't get to. Everything else counts as maybe sent until the trader says otherwise.
func (e *Executor) loadOrdersLocked(ctx context.Context) error {
	v, _, err := e.Store.GetSetting(ctx, e.ordersKey())
	if err != nil {
		return err
	}
	if v == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(v), &e.orders); err != nil {
		return fmt.Errorf("saved orders: %w", err)
	}
	for _, o := range e.orders {
		o.uncertain = o.Fill == nil
	}
	return e.storeFillsLocked(ctx)
}

// checkJournalLocked picks up sent orders missing from our own list, from the copy the
// journal keeps. One it can't explain pauses buys until someone looks.
func (e *Executor) checkJournalLocked(ctx context.Context) error {
	if e.Journal == nil {
		return nil
	}
	known := map[string]bool{}
	for _, o := range e.orders {
		known[o.ID] = true
	}
	for _, x := range e.Journal.Unfinished() {
		if known[x.ID] {
			continue
		}
		wallet, _ := splitKey(x.Key)
		stored, err := e.storedLocked(ctx, wallet, x.ID)
		if err != nil {
			return err
		}
		if stored {
			if err := e.Journal.Done(ctx, x.ID); err != nil {
				return err
			}
			continue
		}
		var o pending
		if json.Unmarshal(x.Meta, &o) == nil && o.ID == x.ID {
			o.uncertain = true
			e.orders = append(e.orders, &o)
			if err := e.saveOrdersLocked(ctx); err != nil {
				return err
			}
			continue
		}
		why := fmt.Sprintf("an order we sent is not explained: %s %s, tx %s", x.Side, x.Mint, x.Signature)
		slog.Error("buys paused", "why", why)
		e.paused["journal"] = why
		_ = bus.PublishJSON(ctx, e.Bus, bus.StreamEvents, model.Event{Kind: "error", At: time.Now(), Service: "executor", Message: "buys paused: " + why})
	}
	return nil
}
