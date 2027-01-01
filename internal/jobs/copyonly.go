package jobs

import (
	"context"
	"time"

	"copytrade/internal/compare"
	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/sim"
	"copytrade/internal/store"
)

const (
	copyOnlyDays = 30
	// premiumDays is how far back our own paper buys say how late copies fill.
	premiumDays = 90
	// premiumPrior is how many copies at the typical premium every wallet starts with.
	premiumPrior = 15
	// premiumMin is how many paper buys a wallet needs to help set the typical premium.
	premiumMin = 5
	// premiumGuess stands in until any wallet has that many: what ours measured on 2027-01-01.
	premiumGuess = 0.12
)

// copyCosts is what a copy costs us, measured once per run for all wallets.
type copyCosts struct {
	compare.CopyOnlyParams
	premium map[string]float64 // by wallet
	typical float64
}

// loadCopyCosts measures, on our own paper buys at the delay the rotation rules use, how
// far the price had moved from the one the wallet left.
func loadCopyCosts(ctx context.Context, st store.Store, c config.Config, now time.Time) (copyCosts, error) {
	out := copyCosts{premium: map[string]float64{}, CopyOnlyParams: compare.CopyOnlyParams{
		SizeUSD: c.CopySizeUSD, DelayS: c.RotationDelayS, MinBuySol: c.MinTargetBuySol, Fees: sim.FeesFrom(c),
		// One SOL price for all 30 days: results are a share of the buy, so it only
		// touches the fixed network fee and our price impact.
		SolUSD: c.SolUSDFallback,
	}}
	sims, err := st.ListSimTrades(ctx, store.SimFilter{DelayS: c.RotationDelayS, Since: now.AddDate(0, 0, -premiumDays)})
	if err != nil {
		return out, err
	}
	ws, err := st.ListWallets(ctx)
	if err != nil {
		return out, err
	}
	watched := map[string]bool{}
	for _, w := range ws {
		watched[w.Address] = w.Status != model.StatusDropped
	}
	var last time.Time
	kept := map[string][]float64{} // share of the tokens we'd get with no premium
	for _, s := range sims {
		if s.Skipped || s.Side != model.SideBuy || s.FillAt.After(now) {
			continue
		}
		if s.SolUSD > 0 && s.FillAt.After(last) {
			out.SolUSD, last = s.SolUSD, s.FillAt
		}
		// Dropped wallets traded differently: theirs moved 8%, against 12% for the watched.
		if watched[s.Wallet] && s.SpotPrice > 0 && s.TargetPrice > 0 {
			moved := min(max(s.SpotPrice/s.TargetPrice-1, -0.5), 2) // one bad read must not decide it
			kept[s.Wallet] = append(kept[s.Wallet], 1/(1+moved))
		}
	}
	var means []float64
	sums := map[string]float64{}
	for w, vs := range kept {
		for _, v := range vs {
			sums[w] += v
		}
		if len(vs) >= premiumMin {
			means = append(means, sums[w]/float64(len(vs)))
		}
	}
	typical := compare.Median(means)
	if len(means) == 0 {
		typical = 1 / (1 + premiumGuess)
	}
	for w, vs := range kept {
		out.premium[w] = max((float64(len(vs))+premiumPrior)/(sums[w]+premiumPrior*typical)-1, 0)
	}
	out.typical = max(1/typical-1, 0)
	return out, nil
}

// params is what copying wallet costs us, at the typical premium if we never copied it.
func (c copyCosts) params(wallet string) compare.CopyOnlyParams {
	p := c.CopyOnlyParams
	p.Premium = c.typical
	if v, ok := c.premium[wallet]; ok {
		p.Premium = v
	}
	return p
}

// CopyParams gives the scorer's copy costs for any wallet. It only reads st.
func CopyParams(ctx context.Context, st store.Store, c config.Config, now time.Time) (func(wallet string) compare.CopyOnlyParams, error) {
	cost, err := loadCopyCosts(ctx, st, c, now)
	return cost.params, err
}

// estimate replays the last 30 days of trades, or as many as the record covers. from is how
// far back a scan read, zero if none did: then it starts at the first trade we have.
func (c copyCosts) estimate(trades []model.Trade, from time.Time, wallet string, now time.Time) *model.CopyOnly {
	if c.SizeUSD <= 0 || c.SolUSD <= 0 {
		return nil
	}
	p := c.params(wallet)
	start := now.AddDate(0, 0, -copyOnlyDays)
	if from.IsZero() {
		from = now
		for _, t := range trades {
			if t.ReceivedAt.Before(from) {
				from = t.ReceivedAt
			}
		}
	}
	if from.After(start) {
		start = from
	}
	out := compare.CopyOnly(trades, start, now, p)
	return &out
}
