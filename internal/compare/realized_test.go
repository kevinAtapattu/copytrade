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
