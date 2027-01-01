package compare

import (
	"fmt"
	"math"
	"testing"
	"time"

	"copytrade/internal/curve"
	"copytrade/internal/model"
)

var (
	copyEnd    = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	copyStart  = copyEnd.AddDate(0, 0, -30)
	copyParams = CopyOnlyParams{SizeUSD: 25, DelayS: 2, MinBuySol: 0.05, SolUSD: 100,
		Fees: curve.Fees{PumpPct: 1.25, AMMPct: 1.25, BotPct: 0.5, NetworkSol: 0.0005}}
)

// flip is one coin bought for 1 SOL on day d and sold whole hold later, at mult times the price.
func flip(coin string, d int, hold time.Duration, mult float64) []model.Trade {
	at, st := copyStart.AddDate(0, 0, d).Add(time.Hour), curve.State{VSol: 40, VTokens: 8e8}
	tok, st, _ := st.BuyOut(1)
	up := shift(st, mult)
	out, after, _ := up.SellOut(tok)
	return []model.Trade{
		{Signature: "b" + coin, Mint: coin, Side: model.SideBuy, SolAmount: 1, TokenAmount: tok, NewTokenBalance: tok, VSol: st.VSol, VTokens: st.VTokens, Pool: "pump", ReceivedAt: at},
		{Signature: "s" + coin, Mint: coin, Side: model.SideSell, SolAmount: out, TokenAmount: tok, VSol: after.VSol, VTokens: after.VTokens, Pool: "pump", ReceivedAt: at.Add(hold)},
	}
}

// flips is n coins spread over the 30 days, mult(i) deciding each result.
func flips(n int, hold time.Duration, mult func(i int) float64) (ts []model.Trade) {
	for i := range n {
		ts = append(ts, flip(fmt.Sprint("c", i), i*30/n, hold, mult(i))...)
	}
	return ts
}

func TestCopyOnlyVerdicts(t *testing.T) {
	flat := func(m float64) func(int) float64 { return func(int) float64 { return m } }
	launched := flips(20, time.Hour, flat(2))
	for i := 0; i < len(launched); i += 2 {
		launched[i].VSol, launched[i].VTokens = 31, curve.InitialVirtualSol*curve.InitialVirtualTokens/31
		got := curve.InitialVirtualTokens - launched[i].VTokens
		launched[i].TokenAmount, launched[i].NewTokenBalance, launched[i+1].TokenAmount = got, got, got
	}
	for name, c := range map[string]struct {
		ts   []model.Trade
		want string
	}{
		"steady winner": {flips(20, time.Hour, flat(1.5)), model.VerdictPromising},
		"fast winner":   {flips(20, 30*time.Second, flat(1.5)), model.VerdictCantCopy},
		"launch buyer":  {launched, model.VerdictCantCopy},
		"flat, so fees": {flips(20, time.Hour, flat(1)), model.VerdictLoses},
		"one coin": {flips(20, time.Hour, func(i int) float64 {
			if i == 15 {
				return 30
			}
			return 0.9
		}), model.VerdictLucky},
		"only early": {flips(20, time.Hour, func(i int) float64 {
			if i < 10 {
				return 2
			}
			return 0.7
		}), model.VerdictFading},
		"few copies": {flips(9, time.Hour, flat(1.5)), model.VerdictThin},
		"none":       {nil, model.VerdictThin},
	} {
		if got := CopyOnly(c.ts, copyStart, copyEnd, copyParams); got.Verdict != c.want {
			t.Errorf("%s: want %s, got %+v", name, c.want, got)
		}
	}
	if got := CopyOnly(flips(20, time.Hour, flat(1.5)), copyEnd.AddDate(0, 0, -6), copyEnd, copyParams); got.Verdict != model.VerdictThin || got.Days != 6 {
		t.Errorf("6 days can't judge anyone: %+v", got)
	}
}

func TestCopyOnlyMath(t *testing.T) {
	// Same price in and out: 3.5% fees, 3% worse on the way out, and the 5% their own sale moves it.
	flat := CopyOnly(flip("A", 1, time.Hour, 1), copyStart, copyEnd, copyParams)
	if flat.Copies != 1 || flat.ROI < -0.13 || flat.ROI > -0.11 || flat.HoldS != 3600 {
		t.Fatalf("flat round trip: %+v", flat)
	}
	p := copyParams
	p.Premium = 0.25
	if got := CopyOnly(flip("A", 1, time.Hour, 1), copyStart, copyEnd, p); math.Abs((1+got.ROI)*1.25-(1+flat.ROI)) > 0.005 {
		t.Fatalf("a 25%% worse entry should get 1/1.25 as much back: %v then %v", flat.ROI, got.ROI)
	}

	held := flip("A", 1, time.Hour, 1)[:1]
	if got := CopyOnly(held, copyStart, copyEnd, copyParams); got.PnlUSD != -25 || got.Copies != 1 || got.HoldS != 0 {
		t.Fatalf("never sold is worth nothing: %+v", got)
	}

	// Half sold at the same price, the rest kept: about half comes back.
	half := flip("A", 1, time.Hour, 1)
	half[1].TokenAmount /= 2
	half[1].NewTokenBalance = half[1].TokenAmount
	if got := CopyOnly(half, copyStart, copyEnd, copyParams); got.ROI > -0.5 || got.ROI < -0.58 {
		t.Fatalf("sells mirror by percentage: %+v", got)
	}

	// They keep selling within our delay, so we get the price after all of it.
	dump := flip("A", 1, time.Hour, 1)
	late := dump[1]
	late.Signature, late.ReceivedAt, late.VSol, late.VTokens = "z", late.ReceivedAt.Add(2*time.Second), late.VSol/2, late.VTokens*2
	late.NewTokenBalance, dump[1].TokenAmount, late.TokenAmount = 0, dump[1].TokenAmount*0.9, dump[1].TokenAmount*0.1
	dump[1].NewTokenBalance = late.TokenAmount
	if got := CopyOnly(append(dump, late), copyStart, copyEnd, copyParams); got.ROI > -0.7 {
		t.Fatalf("sold at a price that was gone: %+v", got)
	}
}

func TestCopyOnlyLeavesOut(t *testing.T) {
	good := flip("A", 1, time.Hour, 2)
	sellOnly := flip("B", 2, time.Hour, 2)[1:]
	other := flip("C", 3, time.Hour, 2)
	for i := range other {
		other[i].Pool = "nonsol"
	}
	small := flip("D", 4, time.Hour, 2)
	small[0].SolAmount = 0.01
	got := CopyOnly(append(append(append(good, sellOnly...), other...), small...), copyStart, copyEnd, copyParams)
	if got.Copies != 1 || got.LeftOut != 2 {
		t.Fatalf("want A copied, B and C left out, D under our smallest buy: %+v", got)
	}
}

// Backfilled PumpSwap rows carry a SOL reserve that was never true. The trade's own price counts.
func TestCopyOnlyPumpSwapPrice(t *testing.T) {
	st := curve.State{VSol: 200, VTokens: 4e8, AMM: true}
	tok, st, _ := st.BuyOut(1)
	buy := model.Trade{Signature: "b", Mint: "A", Side: model.SideBuy, SolAmount: 1.0125, TokenAmount: tok, NewTokenBalance: tok,
		VSol: 90, VTokens: st.VTokens, Pool: model.PoolPumpSwap, ReceivedAt: copyStart.Add(time.Hour)}
	if got := copyParams.stateAfter(buy); math.Abs(got.VSol-st.VSol) > 1e-6 || !got.AMM {
		t.Fatalf("buy: got %+v want %+v", got, st)
	}
	out, after, _ := st.SellOut(tok)
	sell := buy
	sell.Side, sell.SolAmount, sell.VTokens = model.SideSell, out, after.VTokens
	if got := copyParams.stateAfter(sell); math.Abs(got.VSol-after.VSol) > 1e-6 {
		t.Fatalf("sell: got %+v want %+v", got, after)
	}
}
