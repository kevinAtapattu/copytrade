package score

import (
	"context"
	"math"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
)

// StaleAfter is how old a token's last price can be before an open copy's gain is
// not trusted. Same as the dashboard's stale flag (internal/api).
const StaleAfter = 15 * time.Minute

// Z is the one-sided 90% t value for 5 trading days (4 degrees of freedom), the
// fewest any rule accepts. Slightly strict when there are more days.
const Z = 1.53

// Book is a wallet's copies with their values, index for index.
type Book struct {
	Positions []model.SimPosition
	Outcomes  []Outcome
}

// Load values every copy of a wallet opened in the longest window, all delays.
func (sc *Scorer) Load(ctx context.Context, wallet string, now time.Time) (Book, error) {
	b := Book{}
	var err error
	b.Positions, err = sc.Store.ListSimPositions(ctx, store.SimFilter{Wallet: wallet, Since: now.AddDate(0, 0, -Windows[len(Windows)-1])})
	if err != nil {
		return b, err
	}
	var mints []string
	seen := map[string]bool{}
	for _, p := range b.Positions {
		if p.Status == model.PosOpen && !seen[p.Mint] {
			seen[p.Mint] = true
			mints = append(mints, p.Mint)
		}
	}
	toks, err := sc.Store.GetTokens(ctx, mints)
	if err != nil {
		return b, err
	}
	for _, p := range b.Positions {
		var tok *model.Token
		if t, ok := toks[p.Mint]; ok {
			tok = &t
		}
		o := Value(p, tok, sc.P.Fees, now)
		if !o.Closed && p.TokensHeld > 0 && !fresh(tok, now) {
			o.Stale = true
			// Keep the loss, but count only gains already sold for.
			o.PnlUSD = min(o.PnlUSD, max(p.RealizedSol()*p.SolUSD, 0))
		}
		b.Outcomes = append(b.Outcomes, o)
	}
	return b, nil
}

// fresh is false on pools we can't price: trades keep coming but the reserves are frozen.
func fresh(tok *model.Token, now time.Time) bool {
	return tok != nil && tok.VSol > 0 && tok.VTokens > 0 && model.Priced(tok.Pool) && now.Sub(tok.LastTradeAt) <= StaleAfter
}

// Between keeps copies at one delay opened in [from, to].
func (b Book) Between(delay int, from, to time.Time) Book {
	var out Book
	for i, p := range b.Positions {
		if p.DelayS == delay && !p.OpenedAt.Before(from) && !p.OpenedAt.After(to) {
			out.Positions = append(out.Positions, p)
			out.Outcomes = append(out.Outcomes, b.Outcomes[i])
		}
	}
	return out
}

func openDay(p model.SimPosition) string { return p.OpenedAt.UTC().Format(time.DateOnly) }

// dayStats groups copies by the UTC day they opened: days with a closed copy, and
// the total PnL without the best day.
func dayStats(ps []model.SimPosition, outs []Outcome) (distinct int, exBest float64) {
	pnl, closed := map[string]float64{}, map[string]bool{}
	for i, p := range ps {
		d := openDay(p)
		pnl[d] += outs[i].PnlUSD
		exBest += outs[i].PnlUSD
		if outs[i].Closed {
			closed[d] = true
		}
	}
	best := 0.0
	for _, v := range pnl {
		best = max(best, v)
	}
	return len(closed), exBest - best
}

// ROI is the average return per copy in %, with its standard error. Copies opened the
// same day rise and fall together, so days count as the samples, not single copies.
// The error needs 2+ days.
func ROI(ps []model.SimPosition, outs []Outcome, sizeUSD float64) (roi, se float64, days int) {
	if len(ps) == 0 || sizeUSD <= 0 {
		return 0, 0, 0
	}
	type day struct{ pnl, n float64 }
	by := map[string]day{}
	total := 0.0
	for i, p := range ps {
		d := by[openDay(p)]
		d.pnl += outs[i].PnlUSD
		d.n++
		by[openDay(p)] = d
		total += outs[i].PnlUSD
	}
	days = len(by)
	n := float64(len(ps))
	avg := total / n
	if days > 1 {
		ss := 0.0
		for _, d := range by {
			ss += (d.pnl - avg*d.n) * (d.pnl - avg*d.n)
		}
		g := float64(days)
		se = 100 * math.Sqrt(ss*g/(g-1)) / (n * sizeUSD)
	}
	return 100 * avg / sizeUSD, se, days
}
