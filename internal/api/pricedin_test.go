package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"testing"
	"time"

	"copytrade/internal/config"
	"copytrade/internal/model"
	"copytrade/internal/store"
)

// A coin not priced in SOL comes with its token's symbol, or a short address while we
// don't know the symbol. SOL coins are left out.
func TestPricedIn(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const nvda, unknown = "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh", "ANTBTZQ1EUuTxUs3tfeampxdqTWPHmwyJmcWj4xoAyNe"
	st.SaveQuoteToken(ctx, model.QuoteToken{Mint: nvda, Symbol: "NVDAx", Rate: 1, At: now})
	st.AddWallet(ctx, model.Wallet{Address: "W", Status: model.StatusBench})
	for i, q := range []string{"", nvda, unknown} {
		mint := []string{"SOLCOIN", "STOCK", "ODD"}[i]
		tr := model.Trade{Signature: mint, Mint: mint, Trader: "W", Side: model.SideBuy, SolAmount: 1, TokenAmount: 10,
			VSol: 30, VTokens: 1e9, Pool: "pump", ReceivedAt: now, IsTarget: true, QuoteMint: q}
		st.InsertTargetTrade(ctx, tr)
		if mint == "STOCK" { // a paper copy knows only its mint, so the token has to say
			tr.Mint = "HELD"
			st.UpsertTokenFromTrade(ctx, tr)
			st.UpsertSimPosition(ctx, model.SimPosition{ID: "p", Wallet: "W", Mint: "HELD", DelayS: 2, OpenedAt: now, Status: model.PosOpen, CostSol: 0.1, TokensHeld: 1, SolUSD: 100})
		}
	}
	s := New(st, nil, nil, config.Config{AlertTZ: "UTC", RotationDelayS: 2})
	s.Now = func() time.Time { return now }
	for path, want := range map[string]map[string]string{
		"/api/trades":    {"STOCK": "NVDAx", "ODD": "ANTB..AyNe"},
		"/api/wallets/W": {"STOCK": "NVDAx", "ODD": "ANTB..AyNe", "HELD": "NVDAx"},
		"/api/overview":  {"HELD": "NVDAx"},
		"/api/executor":  {},
	} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var got struct {
			PricedIn map[string]string `json:"priced_in"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.PricedIn == nil || !maps.Equal(got.PricedIn, want) {
			t.Errorf("%s: %v %v, want %v", path, err, got.PricedIn, want)
		}
	}
}
