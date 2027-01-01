package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

// A token with no price is not a total loss, an old price is flagged, and the daily
// result is the one the executor's limit uses (realized plus open copies).
func TestMarksAndDailyResult(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	now := time.Date(2026, 11, 18, 17, 0, 0, 0, time.UTC)
	for mint, at := range map[string]time.Time{"FRESH": now.Add(-time.Minute), "OLD": now.Add(-time.Hour)} {
		if err := st.UpsertTokenFromTrade(ctx, model.Trade{Mint: mint, Pool: "pump", SolAmount: 1, TokenAmount: 1e7, VSol: 50, VTokens: 5e8, ReceivedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	closed := now.Add(-time.Hour)
	st.UpsertLivePosition(ctx, model.LivePosition{ID: "closed", Mode: "live", Mint: "X", OpenedAt: now.Add(-2 * time.Hour),
		ClosedAt: &closed, Status: model.PosClosed, CostSol: 0.3, ProceedsSol: 0.1, SolUSD: 100})
	for _, mint := range []string{"FRESH", "OLD", "NONE"} {
		// 1e6 tokens at 1e-7 SOL = 0.1 SOL: $10 down on a 0.2 SOL buy.
		st.UpsertLivePosition(ctx, model.LivePosition{ID: mint, Mode: "live", Mint: mint, OpenedAt: now.Add(-2 * time.Hour),
			Status: model.PosOpen, CostSol: 0.2, TokensHeld: 1e6, SolUSD: 100})
	}
	st.SetSetting(ctx, store.SettingDayStop, "live:2026-11-18")
	s := New(st, nil, nil, config.Config{LiveTrading: true, AlertTZ: "UTC", DailyLossLimitUSD: 30})
	s.Now = func() time.Time { return now }

	w := httptest.NewRecorder()
	s.executor(w, httptest.NewRequest("GET", "/api/executor", nil))
	var ex struct {
		Positions []struct {
			ID    string     `json:"id"`
			Pnl   *float64   `json:"mark_pnl_usd"`
			At    *time.Time `json:"mark_at"`
			Stale bool       `json:"mark_stale"`
		} `json:"positions"`
		Realized float64 `json:"day_realized_usd"`
		Result   float64 `json:"day_result_usd"`
		Stopped  bool    `json:"day_stopped"`
		Unpriced int     `json:"open_unpriced"`
		Stale    int     `json:"open_stale"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ex); err != nil {
		t.Fatal(err, w.Body.String())
	}
	if math.Abs(ex.Realized+20) > 0.01 || math.Abs(ex.Result+40) > 0.01 || !ex.Stopped || ex.Unpriced != 1 || ex.Stale != 1 {
		t.Fatalf("want -20 realized, -40 result, stopped, 1 unpriced, 1 stale: %+v", ex)
	}
	for _, p := range ex.Positions {
		priced := p.ID == "FRESH" || p.ID == "OLD"
		if (p.Pnl != nil) != priced || (p.At != nil) != priced || p.Stale != (p.ID == "OLD") {
			t.Errorf("mark of %s: %+v", p.ID, p)
		}
	}

	w = httptest.NewRecorder()
	s.overview(w, httptest.NewRequest("GET", "/api/overview", nil))
	var ov struct {
		Today struct {
			OpenUSD  float64 `json:"open_usd"`
			Unpriced int     `json:"open_unpriced"`
			Stale    int     `json:"open_stale"`
		} `json:"exec_today"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil {
		t.Fatal(err, w.Body.String())
	}
	// Two copies $10 down each plus exit costs; the unpriced $20 one adds nothing.
	if ov.Today.OpenUSD > -20 || ov.Today.OpenUSD < -22 || ov.Today.Unpriced != 1 || ov.Today.Stale != 1 {
		t.Fatalf("overview open: %+v", ov.Today)
	}
}

type noTokens struct{ *store.Memory }

func (noTokens) GetTokens(context.Context, []string) (map[string]model.Token, error) {
	return nil, errors.New("db down")
}

// A failed price lookup is an error, not a page of unpriced positions.
func TestTokenErrors(t *testing.T) {
	st := noTokens{store.NewMemory()}
	st.AddWallet(context.Background(), model.Wallet{Address: "W", Status: model.StatusLive})
	h := New(st, nil, nil, config.Config{AlertTZ: "UTC"}).Handler()
	for _, path := range []string{"overview", "calendar", "wallets", "wallets/W", "executor"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/"+path, nil))
		if w.Code != 500 {
			t.Errorf("%s: got %d, want 500", path, w.Code)
		}
	}
}
