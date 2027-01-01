package compare

import (
	"math"
	"slices"
	"time"

	"copytrade/internal/curve"
	"copytrade/internal/model"
)

// Thresholds are judgement calls, explained in docs/qualification.md.
const (
	minCopies     = 10
	minCopyDays   = 7
	fastHold      = 60 * time.Second
	launchVSol    = curve.InitialVirtualSol + 0.05 // the curve before anyone else bought
	exitDiscount  = 0.03                           // how much worse we sell than the price left by their sale
	feedLag       = time.Second                    // on top of the copy delay: their trade has to reach us
	wholeSellLeft = 1.0                            // tokens: a sell that leaves less is a full exit
)

// CopyOnlyParams is what a copy costs us. Premium is how far above the price they left we
// buy, as a fraction.
type CopyOnlyParams struct {
	SizeUSD   float64
	DelayS    int
	MinBuySol float64
	Fees      curve.Fees
	Premium   float64
	SolUSD    float64
}

// Copy is one replayed copy of a coin.
type Copy struct {
	Mint      string
	At, Last  time.Time // when they bought, and last sold
	Cost, Got float64   // SOL
	Sold      bool      // whole
	Launch    bool      // they were the coin's first buyer

	held       float64
	unsureExit bool // sold somewhere we can't price
}

// CopyOnly replays one wallet's trades since start as if we copied only that wallet: a
// fixed buy on its first buy of a coin, sells mirrored by percentage, a new copy once it
// is out and buys again. What it never sold is worth nothing.
func CopyOnly(trades []model.Trade, start, now time.Time, p CopyOnlyParams) model.CopyOnly {
	copies, leftOut := Replay(trades, start, now, p)
	return Summarize(copies, leftOut, start, now, p)
}

// Replay returns the copies behind CopyOnly, in no order, and how many coins it left out.
func Replay(trades []model.Trade, start, now time.Time, p CopyOnlyParams) (copies []Copy, leftOut int) {
	by := map[string][]model.Trade{}
	for _, t := range trades {
		// The exit check's rows carry no amounts. Real sells decide what was sold.
		if !t.ReceivedAt.Before(start) && !t.ReceivedAt.After(now) && amountOK(t.TokenAmount) {
			by[t.Mint] = append(by[t.Mint], t)
		}
	}
	for _, ts := range by {
		cs, whole := p.replayMint(ts)
		copies = append(copies, cs...)
		if !whole {
			leftOut++
		}
	}
	return copies, leftOut
}

// Summarize is CopyOnly for copies already replayed, all opened in start..now.
func Summarize(copies []Copy, leftOut int, start, now time.Time, p CopyOnlyParams) model.CopyOnly {
	out := model.CopyOnly{SizeUSD: p.SizeUSD, DelayS: p.DelayS, Premium: p.Premium, Days: now.Sub(start).Hours() / 24, LeftOut: leftOut}
	coins := map[string]float64{}
	var holds []float64
	fast, launch := 0, 0
	half := start.Add(now.Sub(start) / 2)
	for _, c := range copies {
		pnl := (c.Got - c.Cost) * p.SolUSD
		out.PnlUSD += pnl
		coins[c.Mint] += pnl
		if !c.At.Before(half) {
			out.LateUSD += pnl
		}
		if c.Launch {
			launch++
		}
		if c.Sold {
			hold := c.Last.Sub(c.At)
			holds = append(holds, hold.Seconds())
			if hold < fastHold {
				fast++
			}
		}
	}
	out.Copies, out.Coins = len(copies), len(coins)
	best := 0.0
	for _, v := range coins {
		best = max(best, v)
	}
	out.PnlExBestUSD = out.PnlUSD - best
	if n := float64(len(copies)); n > 0 {
		out.ROI = out.PnlUSD / (p.SizeUSD * n)
		out.LaunchShare = float64(launch) / n
	}
	if len(holds) > 0 {
		out.HoldS = Median(holds)
		out.FastShare = float64(fast) / float64(len(holds))
	}
	out.Verdict = verdict(out)
	return out
}

func verdict(c model.CopyOnly) string {
	switch {
	case c.Copies < minCopies || c.Days < minCopyDays:
		return model.VerdictThin
	case c.FastShare > 0.5 || c.LaunchShare > 0.5:
		return model.VerdictCantCopy
	case c.PnlUSD <= 0:
		return model.VerdictLoses
	case c.LeftOut > c.Coins: // a gain on the smaller part of what they trade
		return model.VerdictThin
	case c.PnlExBestUSD <= 0:
		return model.VerdictLucky
	case c.LateUSD <= 0:
		return model.VerdictFading
	}
	return model.VerdictPromising
}

// replayMint copies one coin. whole is false when part of the coin's trades could not be
// replayed: priced in another token, or already held when our record starts.
func (p CopyOnlyParams) replayMint(ts []model.Trade) (out []Copy, whole bool) {
	type step struct {
		model.Trade
		share float64 // of their holding sold
		st    curve.State
		skip  bool // part of a holding we never saw bought
	}
	var steps []step
	txs, hold, seen := walletTxs(ts), 0.0, true
	whole = true
	for i := range txs {
		pullNext(txs[i:], hold)
		x := txs[i]
		if x.known {
			hold = x.before
		}
		if i == 0 && (hold > max(1, x.trades[0].TokenAmount*slack) || !x.known && x.trades[0].Side == model.SideSell) {
			seen, whole = false, false
		}
		for _, t := range x.trades {
			s := step{Trade: t, skip: !seen}
			if t.Side == model.SideBuy {
				hold += t.TokenAmount
			} else {
				s.share = 1
				if left := hold - t.TokenAmount; left > wholeSellLeft {
					s.share = t.TokenAmount / hold
				}
				hold = max(hold-t.TokenAmount, 0)
			}
			s.st = p.stateAfter(t)
			steps = append(steps, s)
		}
		if x.known {
			hold = x.after
		}
		seen = seen || hold <= wholeSellLeft
	}

	delay := time.Duration(p.DelayS)*time.Second + feedLag
	var c *Copy
	for i, s := range steps {
		if s.skip {
			continue
		}
		if s.Side == model.SideBuy {
			if !s.st.Valid() {
				whole = false
				continue
			}
			if c != nil || s.SolAmount < p.MinBuySol {
				continue
			}
			f, err := curve.Buy(shift(s.st, 1+p.Premium), p.SizeUSD/p.SolUSD, p.Fees)
			if err != nil { // the curve would complete before our copy
				whole = false
				continue
			}
			c = &Copy{Mint: s.Mint, At: s.ReceivedAt, Cost: f.SolAmount, held: f.Tokens,
				Launch: !s.st.AMM && s.VSol-s.SolAmount <= launchVSol}
			continue
		}
		if c == nil {
			continue
		}
		// The price they leave by the time we sell, their own further trades included.
		st := s.st
		for _, y := range steps[i+1:] {
			if y.ReceivedAt.Sub(s.ReceivedAt) > delay+clockSlack {
				break
			}
			if y.st.Valid() && y.ReceivedAt.Sub(s.ReceivedAt) <= delay {
				st = y.st
			}
		}
		if f, err := curve.Sell(shift(st, 1-exitDiscount), c.held*s.share, p.Fees); err == nil {
			c.Got += f.SolAmount
		} else {
			c.unsureExit = true
		}
		c.held -= c.held * s.share
		c.Last = s.ReceivedAt
		if c.held <= wholeSellLeft {
			c.Sold = true
			if c.unsureExit {
				whole = false
			} else {
				out = append(out, *c)
			}
			c = nil
		}
	}
	if c != nil {
		if c.unsureExit {
			whole = false
		} else {
			out = append(out, *c)
		}
	}
	return out, whole
}

// stateAfter is the curve or pool right after t, invalid when our SOL math can't price it.
// Backfilled PumpSwap rows were stored with the pool's virtual SOL of today, so their SOL
// reserve is rebuilt from the trade: SOL per token is the reserve before over the tokens
// after. Bought amounts there include the venue fee (docs/qualification.md).
func (p CopyOnlyParams) stateAfter(t model.Trade) curve.State {
	if !model.Priced(t.Pool) || !amountOK(t.SolAmount) || !amountOK(t.TokenAmount) || !amountOK(t.VTokens) {
		return curve.State{}
	}
	if t.Pool != model.PoolPumpSwap {
		return curve.State{VSol: t.VSol, VTokens: t.VTokens}
	}
	sol := t.SolAmount
	if t.Side == model.SideBuy {
		sol /= 1 + p.Fees.AMMPct/100
	}
	before := sol / t.TokenAmount * t.VTokens
	if t.Side != model.SideBuy {
		sol = -sol
	}
	return curve.State{VSol: before + sol, VTokens: t.VTokens, AMM: true}
}

// shift moves a state to by times its price at the same depth.
func shift(s curve.State, by float64) curve.State {
	k := math.Sqrt(by)
	s.VSol *= k
	s.VTokens /= k
	return s
}

// Median of vs, which it sorts. 0 when empty.
func Median(vs []float64) float64 {
	n := len(vs)
	if n == 0 {
		return 0
	}
	slices.Sort(vs)
	return (vs[(n-1)/2] + vs[n/2]) / 2
}
