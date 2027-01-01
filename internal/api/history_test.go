package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

type backfilledStore struct {
	*store.Memory
	old []model.Trade
}

func (b backfilledStore) ListHistoryTrades(context.Context, string) ([]model.Trade, error) {
	return b.old, nil
}

func getHistory(t *testing.T, st store.Store, query string) (int, historyResult) {
	t.Helper()
	w := httptest.NewRecorder()
	// LiveTrading is off: real results must show while the executor runs on paper.
	New(st, nil, nil, config.Config{}).Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/history?"+query, nil))
	var res historyResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err, w.Body.String())
	}
	return w.Code, res
}

func TestHistoryMineIsClosedLivePositionsOnly(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	add := func(id, mode, status string, closed time.Time, cost, got float64) {
		p := model.LivePosition{ID: id, Mode: mode, Status: status, CostSol: cost, ProceedsSol: got, SolUSD: 100, OpenedAt: closed.Add(-time.Hour)}
		if status == model.PosClosed {
			p.ClosedAt = &closed
		}
		if err := st.UpsertLivePosition(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// 03:30 UTC on Dec 1 is still Nov 30 in Toronto.
	night := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	add("win", "live", model.PosClosed, night, 1, 1.5)
	add("loss", "live", model.PosClosed, night, 1, 0.80001) // sub-cent USD must survive
	add("flat", "live", model.PosClosed, night, 1, 1)
	add("dec", "live", model.PosClosed, night.Add(24*time.Hour), 1, 9)
	add("paper", "paper", model.PosClosed, night, 1, 9)
	add("open", "live", model.PosOpen, night, 1, 0)

	code, res := getHistory(t, st, "month=2026-11")
	if code != 200 || res.Timezone != "America/Toronto" || len(res.Days) != 1 || !res.FeesIn || res.Unmatched != 0 {
		t.Fatalf("%d %+v", code, res)
	}
	d := res.Days[0]
	if d.Date != "2026-11-30" || *d.PnlUSD != 30.001 || d.PnlSol != 0.30001 || d.Wins != 1 || d.Losses != 1 || d.Flat != 1 {
		t.Fatalf("day %+v", d)
	}
	if *res.FirstDate != "2026-11-30" || *res.LastDate != "2026-12-01" {
		t.Fatalf("range %s %s", *res.FirstDate, *res.LastDate)
	}
}

func TestHistoryTrader(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	t0 := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	st.AddWallet(ctx, model.Wallet{Address: "W", Status: model.StatusDropped})
	tr := func(sig, mint, side string, sol, tok, bal float64, at time.Time) model.Trade {
		return model.Trade{Signature: sig, Trader: "W", Mint: mint, Side: side, SolAmount: sol, TokenAmount: tok, NewTokenBalance: bal, Pool: "pump", ReceivedAt: at}
	}
	day := 24 * time.Hour
	for _, x := range []model.Trade{
		tr("a2", "A", "sell", 15, 50, 50, t0),          // bought in the backfill for 20
		tr("a3", "A", "sell", 8, 50, 0, t0.Add(5*day)), // no SOL price near this day
		tr("b1", "B", "sell", 50, 100, 0, t0),          // never saw the buy
	} {
		st.InsertTargetTrade(ctx, x)
	}
	st.UpsertSimPosition(ctx, model.SimPosition{ID: "p", Wallet: "X", DelayS: 2, Status: model.PosOpen, OpenedAt: t0.Add(-time.Hour), SolUSD: 200})
	bf := backfilledStore{st, []model.Trade{
		tr("a1#0", "A", "buy", 20, 100, 0, t0.AddDate(0, -1, 0)),
		tr("a2#0", "A", "sell", 15, 50, 0, t0), // the same sell again
	}}

	code, res := getHistory(t, bf, "month=2026-11&wallet=W")
	if code != 200 || len(res.Days) != 2 || res.Unmatched != 1 || res.Gaps["missing_buy"] != 1 || res.GapDays["2026-11-10"] != 1 || res.USDMissing != 1 || res.FeesIn {
		t.Fatalf("%d %+v", code, res)
	}
	if d := res.Days[0]; d.Date != "2026-11-10" || d.PnlSol != 5 || d.PnlUSD == nil || *d.PnlUSD != 1000 || d.Wins != 1 {
		t.Fatalf("day %+v", d)
	}
	if d := res.Days[1]; d.PnlSol != -2 || d.PnlUSD != nil || d.Losses != 1 {
		t.Fatalf("day without a price %+v", d)
	}
	// Without the backfill the same sells have no known cost.
	if _, res = getHistory(t, st, "month=2026-11&wallet=W"); len(res.Days) != 0 || res.Unmatched != 3 || res.GapDays["2026-11-10"] != 2 || res.GapDays["2026-11-15"] != 1 {
		t.Fatalf("no backfill %+v", res)
	}
	if code, _ = getHistory(t, st, "month=2026-13&wallet=W"); code != 400 {
		t.Fatalf("bad month %d", code)
	}
	if code, _ = getHistory(t, st, "month=2026-11&wallet=nobody"); code != 404 {
		t.Fatalf("unknown wallet %d", code)
	}
}
