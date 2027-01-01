package compare

import (
	"math"
	"testing"
	"time"

	"copytrade/internal/model"
)

func TestRealized(t *testing.T) {
	t0 := time.Unix(1700000000, 0).UTC()
	type tr struct {
		sig, side     string
		sol, tok, bal float64
	}
	type want struct {
		pnl float64
		gap string
	}
	const b, s = model.SideBuy, model.SideSell
	for name, c := range map[string]struct {
		pool   string
		trades []tr
		want   []want
	}{
		"partial sells at average cost": {"pump", []tr{{"1", b, 1, 100, 100}, {"2", b, 3, 100, 200}, {"3", s, 3, 100, 100}, {"4", s, 1, 100, 0}},
			[]want{{1, ""}, {-1, ""}}},
		"still open": {"pumpswap", []tr{{"1", b, 2, 100, 100}, {"2", s, 2, 50, 50}}, []want{{1, ""}}},
		"sell only":  {"pump", []tr{{"1", s, 5, 100, 0}}, []want{{0, GapMissingBuy}}},
		"held a bag before tracking": {"pump", []tr{{"1", b, 1, 100, 500}, {"2", s, 1, 100, 400}, {"3", s, 9, 400, 0}},
			[]want{{0, GapMissingBuy}, {0, GapMissingBuy}}},
		"bag shows up later, next round counts": {"pump", []tr{{"1", b, 1, 100, 0}, {"2", s, 1, 50, 50}, {"3", s, 9, 500, 0}, {"4", b, 1, 10, 10}, {"5", s, 2, 10, 0}},
			[]want{{0, GapMissingBuy}, {0, GapMissingBuy}, {1, ""}}},
		"sell balance shows a bag":       {"pump", []tr{{"1", b, 1, 100, 0}, {"2", s, 5, 100, 400}}, []want{{0, GapMissingBuy}}},
		"exit check is not a total loss": {"pump", []tr{{"1", b, 2, 100, 100}, {"2", s, 2, 50, 50}, {"3", s, 0, 0, 0}}, []want{{1, ""}, {0, GapUnseenExit}}},
		"moved out, then bought again":   {"pump", []tr{{"1", b, 9, 100, 100}, {"2", b, 1, 100, 100}, {"3", s, 2, 100, 0}}, []want{{0, GapUnseenExit}, {1, ""}}},
		"two buys in one transaction":    {"pump", []tr{{"1#0", b, 1, 100, 200}, {"1#1", b, 1, 100, 200}, {"2", s, 3, 200, 0}}, []want{{1, ""}}},
		"buy without a price":            {"pump", []tr{{"1", b, 0, 100, 100}, {"2", s, 3, 100, 0}}, []want{{0, GapNoPrice}}},
		"other coin is not SOL":          {"nonsol", []tr{{"1", b, 1, 100, 100}, {"2", s, 3, 100, 0}}, []want{{0, GapOtherCoin}}},
		"bag behind split trades": {"pump", []tr{{"1#0", b, 1, 50, 1100}, {"1#1", b, 1, 50, 1100}, {"2#0", s, 2, 50, 1000}, {"2#1", s, 2, 50, 1000}},
			[]want{{0, GapMissingBuy}, {0, GapMissingBuy}}},
		"sell balance shows tokens moved out": {"pump", []tr{{"1", b, 10, 100, 100}, {"2", s, 2, 10, 10}, {"3", s, 2, 10, 0}, {"4#0", b, 1, 50, 100}, {"4#1", b, 1, 50, 100}, {"5", s, 3, 100, 0}},
			[]want{{0, GapUnseenExit}, {1, ""}, {1, ""}, {1, ""}}},
		"moved out and back before the sale": {"pump", []tr{{"1", b, 8, 80, 80}, {"2", b, 1, 10, 30}, {"3", b, 1, 10, 40}, {"4", s, 15, 100, 0}}, []want{{5, ""}}},
		"sold out while the rest was away":   {"pump", []tr{{"1", b, 8, 80, 80}, {"2", b, 2, 20, 40}, {"3", s, 6, 40, 0}, {"4", s, 9, 60, 0}}, []want{{2, ""}, {3, ""}}},
		"more came back than left":           {"pump", []tr{{"1", b, 8, 80, 80}, {"2", b, 2, 20, 40}, {"3", s, 15, 200, 0}}, []want{{0, GapUnseenExit}, {0, GapMissingBuy}}},
	} {
		t.Run(name, func(t *testing.T) {
			var ts []model.Trade
			for i, x := range c.trades {
				ts = append(ts, model.Trade{Signature: x.sig, Mint: "M", Side: x.side, SolAmount: x.sol, TokenAmount: x.tok,
					NewTokenBalance: x.bal, Pool: c.pool, ReceivedAt: t0.Add(time.Duration(i) * time.Minute)})
			}
			got := Realized(ts)
			if len(got) != len(c.want) {
				t.Fatalf("got %+v", got)
			}
			for i, w := range c.want {
				if got[i].Gap != w.gap || math.Abs(got[i].PnlSol-w.pnl) > 1e-9 {
					t.Fatalf("sale %d: got %+v want %+v", i, got[i], w)
				}
			}
		})
	}
}

func TestRealizedSameSecondFlip(t *testing.T) {
	at := time.Unix(1700000000, 0)
	got := Realized([]model.Trade{
		{Signature: "a", Mint: "M", Side: model.SideSell, SolAmount: 3, TokenAmount: 10, ReceivedAt: at},
		{Signature: "b", Mint: "M", Side: model.SideBuy, SolAmount: 1, TokenAmount: 10, ReceivedAt: at},
	})
	if len(got) != 1 || got[0].Gap != "" || got[0].PnlSol != 2 {
		t.Fatalf("%+v", got)
	}
}

// Trades seconds apart can be stored in the wrong order; the balances show the real one.
func TestRealizedOrdersByBalance(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	tr := func(sig, side string, sol, tok, bal, at float64) model.Trade {
		return model.Trade{Signature: sig, Mint: "M", Side: side, SolAmount: sol, TokenAmount: tok, NewTokenBalance: bal,
			ReceivedAt: t0.Add(time.Duration(at * float64(time.Second)))}
	}
	const b, s = model.SideBuy, model.SideSell
	for name, c := range map[string]struct {
		trades []model.Trade
		want   []float64
	}{
		"two buys in a second":          {[]model.Trade{tr("z", b, 1, 100, 100, 0), tr("a", b, 1, 100, 200, 0), tr("c", s, 4, 200, 0, 60)}, []float64{2}},
		"two sells in a second":         {[]model.Trade{tr("k", b, 2, 100, 100, 0), tr("z", s, 2, 50, 50, 60), tr("a", s, 3, 50, 0, 60)}, []float64{1, 2}},
		"sold all and bought back":      {[]model.Trade{tr("k", b, 1, 100, 100, 0), tr("a", s, 2, 100, 0, 60), tr("b", b, 3, 100, 100, 60), tr("d", s, 5, 100, 0, 120)}, []float64{1, 2}},
		"tracked buy received late":     {[]model.Trade{tr("k", b, 1, 100, 100, 2.8), tr("a", s, 2, 100, 0, 2)}, []float64{1}},
		"small buys in a second":        {[]model.Trade{tr("k", b, 10, 1000, 1000, 0), tr("a", b, 1, 5, 1010, 9), tr("z", b, 1, 5, 1005, 9), tr("c", s, 15, 1010, 0, 60)}, []float64{3}},
		"parked, then sold in a second": {[]model.Trade{tr("k", b, 10, 100, 100, 0), tr("l", b, 1, 10, 30, 30), tr("a", s, 20, 50, 0, 60), tr("z", s, 20, 60, 50, 60)}, []float64{14, 15}},
		"split buy before a later sell": {[]model.Trade{tr("z#0", b, 1, 50, 100, 0), tr("z#1", b, 1, 50, 100, 0), tr("a", b, 2, 100, 200, 0), tr("c", s, 6, 200, 0, 9)}, []float64{2}},
	} {
		t.Run(name, func(t *testing.T) {
			got := Realized(c.trades)
			if len(got) != len(c.want) {
				t.Fatalf("got %+v", got)
			}
			for i, w := range c.want {
				if got[i].Gap != "" || math.Abs(got[i].PnlSol-w) > 1e-9 {
					t.Fatalf("sale %d: got %+v want %v", i, got[i], w)
				}
			}
		})
	}
}

func TestRealizedOtherCoinOnlySpoilsItsRound(t *testing.T) {
	t0 := time.Unix(1700000000, 0)
	tr := func(sig, side, pool string, sol, tok, bal float64, h int) model.Trade {
		return model.Trade{Signature: sig, Mint: "M", Side: side, Pool: pool, SolAmount: sol, TokenAmount: tok, NewTokenBalance: bal, ReceivedAt: t0.Add(time.Duration(h) * time.Hour)}
	}
	got := Realized([]model.Trade{
		tr("1", "buy", "pump", 1, 100, 100, 0), tr("2", "sell", "pump", 2, 100, 0, 1),
		tr("exit", "sell", "raydium", 0, 0, 0, 2), // nothing held: not a sale
		tr("3", "buy", "nonsol", 50, 10, 10, 3), tr("4", "sell", "pump", 60, 10, 0, 4),
		tr("5", "buy", "pump", 1, 100, 100, 5), tr("6", "sell", "pump", 4, 100, 0, 6),
	})
	if len(got) != 3 || got[0].PnlSol != 1 || got[0].Gap != "" || got[1].Gap != GapOtherCoin || got[2].PnlSol != 3 || got[2].Gap != "" {
		t.Fatalf("%+v", got)
	}
}

func TestMergeTradesTakesTheWholeTransaction(t *testing.T) {
	tr := func(sig, mint string, tok float64) model.Trade {
		return model.Trade{Signature: sig, Mint: mint, Side: model.SideBuy, TokenAmount: tok}
	}
	// Tracking missed x#1, and y's trade in mint B.
	got := MergeTrades([]model.Trade{tr("x#0", "A", 1), tr("y", "A", 1)},
		[]model.Trade{tr("x#0", "A", 1), tr("x#1", "A", 2), tr("y", "B", 3)})
	var sigs string
	for _, x := range got {
		sigs += x.Signature + x.Mint + " "
	}
	if sigs != "yA x#0A x#1A yB " {
		t.Fatal(sigs)
	}
}

func TestMergeTradesKeepsEachTradeOnce(t *testing.T) {
	tr := func(sig string, tok, bal float64) model.Trade {
		return model.Trade{Signature: sig, Mint: "M", Side: model.SideBuy, TokenAmount: tok, NewTokenBalance: bal}
	}
	got := MergeTrades(
		[]model.Trade{tr("a", 10, 1), tr("b", 5, 1), tr("b#0", 5, 1), tr("b#1", 5, 1)},
		[]model.Trade{tr("a#3", 10, 2), tr("a", 10, 2), tr("c#0", 7, 2), tr("c#0", 7, 2), tr("d", 1, 2)})
	var sigs string
	for _, x := range got {
		sigs += x.Signature + " "
	}
	if sigs != "a b#0 b#1 c#0 d " || got[0].NewTokenBalance != 1 {
		t.Fatalf("%q %+v", sigs, got)
	}
}
