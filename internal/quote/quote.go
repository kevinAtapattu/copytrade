// Package quote turns the tokens pump.fun coins are priced in into SOL, so a coin priced
// in NVDAx or USDC is traded, tested and scored by the same code as one priced in SOL.
package quote

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"copytrade/internal/jupiter"
	"copytrade/internal/model"
	"copytrade/internal/solana"
)

const (
	probe = 400_000_000 // lamports a rate is measured with, about what we trade
	// maxHop is the most one swap between SOL and the token may cost, as a fraction.
	// Most cost under 0.005, which is what copies are charged (QUOTE_HOP_PCT). Dearer ones
	// are mostly small pump coins, whose price also moves too fast for a cached rate.
	maxHop   = 0.015
	fresh    = 2 * time.Minute  // used as is
	usable   = 15 * time.Minute // used while a newer one is fetched
	retry    = 2 * time.Minute  // after a failed fetch
	keepLast = 30 * time.Minute // when Jupiter can't be reached, an older rate still beats none
)

// Source gives the SOL worth of 1e9 raw units of a token. false: we can't price it.
type Source interface {
	Rate(ctx context.Context, mint string) (float64, bool)
}

// Store keeps rates, so services share them and restarts don't ask again.
type Store interface {
	SaveQuoteToken(ctx context.Context, q model.QuoteToken) error
	ListQuoteTokens(ctx context.Context) ([]model.QuoteToken, error)
}

// Market is what Rates needs of jupiter.Jupiter.
type Market interface {
	Quote(ctx context.Context, inMint, outMint string, amount uint64) (jupiter.Quote, error)
	Symbol(ctx context.Context, mint string) (string, error)
}

// Rates measures and caches rates.
type Rates struct {
	Market Market
	Store  Store
	Now    func() time.Time

	mu     sync.Mutex
	tokens map[string]*entry
}

type entry struct {
	sync.Mutex // held while fetching, so a token is measured once at a time
	q          model.QuoteToken
	failed     time.Time
}

// New loads the rates already stored. Without them each is fetched when first needed.
func New(ctx context.Context, m Market, st Store) *Rates {
	r := &Rates{Market: m, Store: st, Now: time.Now, tokens: map[string]*entry{}}
	qs, err := st.ListQuoteTokens(ctx)
	if err != nil {
		slog.Warn("load quote tokens", "err", err)
	}
	for _, q := range qs {
		r.tokens[q.Mint] = &entry{q: q}
	}
	return r
}

func (r *Rates) Rate(ctx context.Context, mint string) (float64, bool) {
	if mint == "" || mint == solana.WSOL {
		return 1, true
	}
	r.mu.Lock()
	e := r.tokens[mint]
	if e == nil {
		e = &entry{q: model.QuoteToken{Mint: mint}}
		r.tokens[mint] = e
	}
	r.mu.Unlock()
	if e.TryLock() {
		age := r.Now().Sub(e.q.At)
		if e.q.Rate > 0 && age < usable {
			rate := e.q.Rate
			if age < fresh || r.Now().Sub(e.failed) < retry {
				e.Unlock()
				return rate, true
			}
			go func() {
				defer e.Unlock()
				r.fetch(context.WithoutCancel(ctx), e)
			}()
			return rate, true
		}
	} else {
		e.Lock() // another caller is measuring it
	}
	defer e.Unlock()
	if r.Now().Sub(e.q.At) >= usable && r.Now().Sub(e.failed) >= retry {
		r.fetch(ctx, e)
	}
	return e.q.Rate, e.q.Rate > 0 && r.Now().Sub(e.q.At) < keepLast
}

// fetch measures e's token by swapping SOL into it and back: the middle is the rate.
func (r *Rates) fetch(ctx context.Context, e *entry) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	mint := e.q.Mint
	in, err := r.Market.Quote(ctx, solana.WSOL, mint, probe)
	var back jupiter.Quote
	if err == nil {
		back, err = r.Market.Quote(ctx, mint, solana.WSOL, in.OutAmount)
	}
	if err != nil {
		e.failed = r.Now()
		slog.Warn("no SOL rate for quote token", "mint", mint, "err", err)
		if errors.Is(err, jupiter.ErrNoRoute) { // it can't be sold: its last price means nothing
			r.drop(ctx, e)
		}
		return
	}
	hop := 1 - math.Sqrt(float64(back.OutAmount)/probe)
	if hop > maxHop {
		e.failed = r.Now()
		r.drop(ctx, e)
		slog.Info("quote token costs too much to swap into", "mint", mint, "hop_pct", hop*100)
		return
	}
	e.q.Rate, e.q.At = math.Sqrt(probe*float64(back.OutAmount))/float64(in.OutAmount), r.Now().UTC()
	if e.q.Symbol == "" {
		if e.q.Symbol, err = r.Market.Symbol(ctx, mint); err != nil {
			slog.Warn("quote token name", "mint", mint, "err", err)
		}
	}
	r.save(ctx, e)
}

// drop forgets e's rate, also for other services and after a restart.
func (r *Rates) drop(ctx context.Context, e *entry) {
	if e.q.Rate > 0 {
		e.q.Rate = 0
		r.save(ctx, e)
	}
}

func (r *Rates) save(ctx context.Context, e *entry) {
	if err := r.Store.SaveQuoteToken(ctx, e.q); err != nil {
		slog.Warn("save quote token", "mint", e.q.Mint, "err", err)
	}
}

// InSOL turns t, recorded in raw units of its QuoteMint / 1e9, into SOL. Without a rate t
// is marked model.PoolUnpriced and keeps its amounts.
func InSOL(ctx context.Context, src Source, t *model.Trade) {
	if t.QuoteMint == "" || t.QuoteMint == solana.WSOL {
		t.QuoteMint = ""
		return
	}
	rate, ok := 0.0, false
	if src != nil {
		rate, ok = src.Rate(ctx, t.QuoteMint)
	}
	if !ok {
		t.Pool = model.PoolUnpriced
		return
	}
	t.SolAmount *= rate
	t.VSol *= rate
	t.MarketCapSol *= rate
}
