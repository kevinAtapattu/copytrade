// Package api serves REST + SSE for the dashboard.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"copytrade/internal/bus"
	"copytrade/internal/compare"
	"copytrade/internal/config"
	"copytrade/internal/curve"
	"copytrade/internal/ingest"
	"copytrade/internal/model"
	"copytrade/internal/score"
	"copytrade/internal/seed"
	"copytrade/internal/sim"
	"copytrade/internal/source"
	"copytrade/internal/store"
)

// Lagger reports consumer group lag (Redis); optional.
type Lagger interface {
	Lag(ctx context.Context, stream, group string) (int64, error)
}

type Server struct {
	Store store.Store
	Bus   bus.Bus
	Lag   Lagger
	Cfg   config.Config
	Now   func() time.Time
	// Wallet, if set, reads the trading wallet's address and SOL balance (live mode).
	Wallet func(ctx context.Context) (addr string, sol float64, err error)
	// SolUSD, if set, is the current SOL price.
	SolUSD func() float64
	hub    *hub

	walletMu  sync.Mutex
	walletAt  time.Time
	walletVal map[string]any
}

func New(st store.Store, b bus.Bus, lag Lagger, c config.Config) *Server {
	return &Server{Store: st, Bus: b, Lag: lag, Cfg: c, Now: time.Now, hub: newHub()}
}

// RunHub tails the events stream and fans out to SSE clients. Blocks.
func (s *Server) RunHub(ctx context.Context) error {
	return s.Bus.Subscribe(ctx, bus.StreamEvents, "", "api", func(_ context.Context, b []byte) error {
		s.hub.broadcast(b)
		return nil
	})
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/overview", s.overview)
	m.HandleFunc("GET /api/calendar", s.calendar)
	m.HandleFunc("GET /api/history", s.history)
	m.HandleFunc("GET /api/wallets", s.wallets)
	m.HandleFunc("POST /api/wallets", s.addWallet)
	m.HandleFunc("GET /api/wallets/{addr}", s.walletDetail)
	m.HandleFunc("DELETE /api/wallets/{addr}", s.removeWallet)
	m.HandleFunc("POST /api/wallets/{addr}/status", s.setStatus)
	m.HandleFunc("GET /api/trades", s.trades)
	m.HandleFunc("GET /api/discovery", s.discovery)
	m.HandleFunc("GET /api/rotations", s.rotations)
	m.HandleFunc("GET /api/health", s.health)
	m.HandleFunc("GET /api/executor", s.executor)
	m.HandleFunc("POST /api/executor/kill", s.kill)
	m.HandleFunc("POST /api/executor/positions/{id}/sell", s.sellPosition)
	m.HandleFunc("GET /api/stream", s.stream)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	// Other websites must not be able to trigger writes from Kevin's browser. Requests
	// without browser headers (the dashboard proxy, curl) pass.
	return http.NewCrossOriginProtection().Handler(m)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func qInt(r *http.Request, k string, def int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get(k)); err == nil {
		return n
	}
	return def
}

// ---- overview

type point struct {
	Date string  `json:"date"`
	Pnl  float64 `json:"pnl"`
	Cum  float64 `json:"cum"`
}

type openPos struct {
	model.SimPosition
	mark
	LastPrice float64 `json:"last_price"`
}

// staleMark is how old a token's last trade can be before its price is flagged.
const staleMark = 15 * time.Minute

// mark is what an open position would make if sold now, after fees, and how far
// to trust it. PnlUSD is nil when we have no price for the token.
type mark struct {
	PnlUSD *float64   `json:"mark_pnl_usd,omitempty"`
	At     *time.Time `json:"mark_at,omitempty"` // the token's last trade
	Stale  bool       `json:"mark_stale,omitempty"`
}

// value is score.Value, except an open position whose token has no price counts as
// even (like the executor's daily limit) instead of a total loss.
func value(p model.SimPosition, tok *model.Token, fees curve.Fees, now time.Time) (score.Outcome, mark) {
	o := score.Value(p, tok, fees, now)
	if o.Closed {
		return o, mark{}
	}
	if p.TokensHeld <= 0 { // nothing left to price
		return o, mark{PnlUSD: &o.PnlUSD}
	}
	if tok == nil || !tok.State().Valid() {
		o.PnlUSD = 0
		return o, mark{}
	}
	// On a pool we can't price, trades keep coming but the reserves are frozen.
	stale := !model.Priced(tok.Pool) || now.Sub(tok.LastTradeAt) > staleMark
	return o, mark{PnlUSD: &o.PnlUSD, At: &tok.LastTradeAt, Stale: stale}
}

// markCounts says how many open positions have no price, or an old one.
type markCounts struct{ unpriced, stale int }

func (c *markCounts) add(m mark) {
	if m.PnlUSD == nil {
		c.unpriced++
	} else if m.Stale {
		c.stale++
	}
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.Now()
	delay := qInt(r, "delay", s.Cfg.RotationDelayS)
	scope := r.URL.Query().Get("scope")
	wallets, err := s.Store.ListWallets(ctx)
	if err != nil {
		fail(w, 500, err)
		return
	}
	inScope := map[string]bool{}
	counts := map[string]int{}
	for _, wl := range wallets {
		counts[wl.Status]++
		if wl.Status == model.StatusLive || (scope == "all" && wl.Status != model.StatusDropped) {
			inScope[wl.Address] = true
		}
	}
	if scope == "" && counts[model.StatusLive] == 0 {
		scope = "all" // nothing live yet: show the whole bench so the page is useful
		for _, wl := range wallets {
			if wl.Status != model.StatusDropped {
				inScope[wl.Address] = true
			}
		}
	}
	ps, err := s.Store.ListSimPositions(ctx, store.SimFilter{DelayS: delay, Since: now.AddDate(0, 0, -90)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	fees := sim.FeesFrom(s.Cfg)
	execMode := s.viewMode(r)
	live, err := s.Store.ListLivePositions(ctx, store.LiveFilter{Mode: execMode, Since: now.AddDate(0, 0, -90)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	var mints []string
	for _, p := range ps {
		if inScope[p.Wallet] {
			mints = append(mints, p.Mint)
		}
	}
	for _, p := range live {
		mints = append(mints, p.Mint)
	}
	toks, err := s.tokens(ctx, mints)
	if err != nil {
		fail(w, 500, err)
		return
	}
	var outs []score.Outcome
	var open []openPos
	openPnl, openCost := 0.0, 0.0
	var marks, execMarks markCounts
	for _, p := range ps {
		if !inScope[p.Wallet] {
			continue
		}
		tok := toks(p.Mint)
		o, m := value(p, tok, fees, now)
		outs = append(outs, o)
		if p.Status == model.PosOpen {
			openPnl += o.PnlUSD
			openCost += p.CostSol * p.SolUSD
			marks.add(m)
			op := openPos{SimPosition: p, mark: m}
			if tok != nil {
				op.LastPrice = tok.LastPrice
			}
			open = append(open, op)
		}
	}
	// "Today" is the local day (ALERT_TZ), matching the Discord summaries.
	loc := s.loc()
	day := midnight(dayOf(now, loc), loc)
	sum := func(since time.Time) float64 {
		t := 0.0
		for _, o := range outs {
			if !o.At.Before(since) {
				t += o.PnlUSD
			}
		}
		return t
	}
	// Closed today only (open positions are reported separately as open_pnl).
	dayClosed, dayN, dayWon := 0.0, 0, 0
	for _, o := range outs {
		if o.Closed && !o.At.Before(day) {
			dayClosed += o.PnlUSD
			dayN++
			if o.PnlUSD > 0 {
				dayWon++
			}
		}
	}
	var execOuts []score.Outcome
	// The auto-trader's own numbers, same day boundary as above: the overview's
	// "real money" view.
	et := map[string]any{"closed_usd": 0.0, "closed": 0, "won": 0, "open_usd": 0.0, "open_cost_usd": 0.0, "open": 0}
	var execOpen []execPos
	var execAll, execWeek float64
	var execSince *time.Time
	for _, p := range live {
		o, m := value(liveAsSim(p), toks(p.Mint), fees, now)
		execOuts = append(execOuts, o)
		execAll += o.PnlUSD
		if !o.At.Before(now.AddDate(0, 0, -7)) {
			execWeek += o.PnlUSD
		}
		if execSince == nil || p.OpenedAt.Before(*execSince) {
			t := p.OpenedAt
			execSince = &t
		}
		switch {
		case p.Status == model.PosOpen:
			execMarks.add(m)
			execOpen = append(execOpen, execPos{LivePosition: p, mark: m})
			et["open_usd"] = et["open_usd"].(float64) + o.PnlUSD
			et["open_cost_usd"] = et["open_cost_usd"].(float64) + p.CostSol*p.SolUSD
			et["open"] = et["open"].(int) + 1
		case o.Closed && !o.At.Before(day):
			et["closed_usd"] = et["closed_usd"].(float64) + o.PnlUSD
			et["closed"] = et["closed"].(int) + 1
			if o.PnlUSD > 0 {
				et["won"] = et["won"].(int) + 1
			}
		}
	}
	var shown []string
	for _, p := range open {
		shown = append(shown, p.Mint)
	}
	for _, p := range execOpen {
		shown = append(shown, p.Mint)
	}
	et["open_unpriced"], et["open_stale"] = execMarks.unpriced, execMarks.stale
	var liveWallets []string
	for _, wl := range wallets {
		if wl.Status == model.StatusLive {
			liveWallets = append(liveWallets, wl.Address)
		}
	}
	writeJSON(w, 200, map[string]any{
		"delay": delay, "scope": scope, "wallet_counts": counts, "bankroll_usd": s.Cfg.BankrollUSD,
		"pnl":            map[string]float64{"day": sum(day), "week": sum(now.AddDate(0, 0, -7)), "month": sum(now.AddDate(0, -1, 0)), "all": sum(time.Time{})},
		"today":          map[string]any{"closed_usd": dayClosed, "closed": dayN, "won": dayWon, "open_usd": openPnl, "open_cost_usd": openCost, "open": len(open), "open_unpriced": marks.unpriced, "open_stale": marks.stale, "tz": loc.String()},
		"equity":         dailySeries(outs),
		"exec_equity":    dailySeries(execOuts),
		"open_positions": open,
		"exec_open":      execOpen,
		"exec_mode":      execMode,
		"run_mode":       s.runMode(),
		"exec_today":     et,
		"exec_pnl":       map[string]any{"week": execWeek, "all": execAll, "since": execSince},
		"live_wallets":   liveWallets,
		"wallet":         s.walletInfo(ctx, execMode),
		"positions":      len(outs),
		"priced_in":      s.pricedIn(ctx, nil, shown),
	})
}

// walletInfo is the trading wallet's address and balance, read at most every 15s
// (nil in paper view or when no wallet is configured).
func (s *Server) walletInfo(ctx context.Context, mode string) map[string]any {
	if mode != "live" || s.Wallet == nil {
		return nil
	}
	s.walletMu.Lock()
	defer s.walletMu.Unlock()
	if s.walletVal != nil && s.Now().Sub(s.walletAt) < 15*time.Second {
		return s.walletVal
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addr, bal, err := s.Wallet(cctx)
	if err != nil {
		slog.Warn("wallet balance", "err", err)
		return s.walletVal // last known, or nil
	}
	v := map[string]any{"address": addr, "balance_sol": bal}
	if s.SolUSD != nil {
		v["sol_usd"] = s.SolUSD()
	}
	s.walletVal, s.walletAt = v, s.Now()
	return v
}

// liveAsSim views an auto-trader position as a paper one, so the same valuing,
// calendar and their-result code applies to real money.
func liveAsSim(p model.LivePosition) model.SimPosition {
	return model.SimPosition{ID: p.ID, Wallet: p.Wallet, Mint: p.Mint, Status: p.Status, ClosedAt: p.ClosedAt, OpenedAt: p.OpenedAt,
		CostSol: p.CostSol, ProceedsSol: p.ProceedsSol, TokensHeld: p.TokensHeld, SolUSD: p.SolUSD}
}

func dailySeries(outs []score.Outcome) []point {
	by := map[string]float64{}
	for _, o := range outs {
		by[o.At.UTC().Format("2006-01-02")] += o.PnlUSD
	}
	days := make([]string, 0, len(by))
	for d := range by {
		days = append(days, d)
	}
	sort.Strings(days)
	pts := make([]point, 0, len(days))
	cum := 0.0
	for _, d := range days {
		cum += by[d]
		pts = append(pts, point{Date: d, Pnl: round2(by[d]), Cum: round2(cum)})
	}
	return pts
}

func round2(f float64) float64 { return float64(int64(f*100+math.Copysign(0.5, f))) / 100 }

// loc is the time zone days are counted in (ALERT_TZ).
func (s *Server) loc() *time.Location {
	loc, err := time.LoadLocation(s.Cfg.AlertTZ)
	if err != nil {
		return time.UTC
	}
	return loc
}

// tokens loads mints in one query and returns a lookup (nil for a token we don't have).
func (s *Server) tokens(ctx context.Context, mints []string) (func(string) *model.Token, error) {
	m, err := s.Store.GetTokens(ctx, slices.Compact(slices.Sorted(slices.Values(mints))))
	if err != nil {
		return nil, err
	}
	return func(mint string) *model.Token {
		if t, ok := m[mint]; ok {
			return &t
		}
		return nil
	}, nil
}

// pricedIn names the token each coin is priced in, by the coin's mint. Coins priced in
// SOL are left out. It covers the coins in trades and in mints. Only a label, so a failed
// lookup costs the label and not the page.
func (s *Server) pricedIn(ctx context.Context, trades []model.Trade, mints []string) map[string]string {
	out := map[string]string{} // coin -> quote mint, then its symbol
	toks, err := s.tokens(ctx, mints)
	if err != nil {
		slog.Warn("priced in", "err", err)
		toks = func(string) *model.Token { return nil }
	}
	for _, m := range mints {
		if t := toks(m); t != nil && t.QuoteMint != "" {
			out[m] = t.QuoteMint
		}
	}
	for _, t := range trades {
		if t.QuoteMint != "" {
			out[t.Mint] = t.QuoteMint
		}
	}
	if len(out) == 0 {
		return out
	}
	qs, err := s.Store.ListQuoteTokens(ctx)
	if err != nil {
		slog.Warn("priced in", "err", err)
	}
	symbols := map[string]string{}
	for _, q := range qs {
		symbols[q.Mint] = q.Symbol
	}
	for m, q := range out {
		if sym := symbols[q]; sym != "" {
			out[m] = sym
		} else if len(q) > 10 {
			out[m] = q[:4] + ".." + q[len(q)-4:]
		}
	}
	return out
}

// ---- wallets

type walletRow struct {
	model.Wallet
	// scores[delay][window]
	Scores map[string]map[string]model.Score `json:"scores"`
	Open   int                               `json:"open_positions"`
	// Them vs us over the last 14 days (see compare.Build).
	Compare compare.Summary `json:"compare"`
	// Their trades seen in the last 24h (activity).
	Trades24h int `json:"trades_24h"`
	// Quiet: tracked on the low-data feed because other bots spam this address.
	Quiet bool `json:"quiet,omitempty"`
}

func (s *Server) wallets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ws, err := s.Store.ListWallets(ctx)
	if err != nil {
		fail(w, 500, err)
		return
	}
	scores, err := s.Store.LatestScores(ctx)
	if err != nil {
		fail(w, 500, err)
		return
	}
	open, _ := s.Store.ListSimPositions(ctx, store.SimFilter{OpenOnly: true, DelayS: s.Cfg.RotationDelayS})
	openBy := map[string]int{}
	for _, p := range open {
		openBy[p.Wallet]++
	}
	quiet := map[string]bool{}
	if v, ok, _ := s.Store.GetSetting(ctx, source.KeyQuietWallets); ok {
		var qs []string
		_ = json.Unmarshal([]byte(v), &qs)
		for _, q := range qs {
			quiet[q] = true
		}
	}
	rows := map[string]*walletRow{}
	var out []*walletRow
	for _, wl := range ws {
		if wl.Status == model.StatusDropped && r.URL.Query().Get("dropped") != "1" {
			continue
		}
		row := &walletRow{Wallet: wl, Scores: map[string]map[string]model.Score{}, Open: openBy[wl.Address], Quiet: quiet[wl.Address]}
		rows[wl.Address] = row
		out = append(out, row)
	}
	now := s.Now()
	since := now.AddDate(0, 0, -14)
	tts, _ := s.Store.ListTargetTrades(ctx, store.TradeFilter{Since: since})
	sps, _ := s.Store.ListSimPositions(ctx, store.SimFilter{Since: since})
	ttBy, psBy := map[string][]model.Trade{}, map[string][]model.SimPosition{}
	dayAgo := now.Add(-24 * time.Hour)
	var mints []string
	for _, t := range tts {
		mints = append(mints, t.Mint)
		ttBy[t.Trader] = append(ttBy[t.Trader], t)
		if row := rows[t.Trader]; row != nil && !t.ReceivedAt.Before(dayAgo) && !strings.HasPrefix(t.Signature, ingest.SignaturePrefix) {
			row.Trades24h++
		}
	}
	for _, p := range sps {
		mints = append(mints, p.Mint)
		psBy[p.Wallet] = append(psBy[p.Wallet], p)
	}
	fees := sim.FeesFrom(s.Cfg)
	toks, err := s.tokens(ctx, mints)
	if err != nil {
		fail(w, 500, err)
		return
	}
	for addr, row := range rows {
		_, row.Compare = compare.Build(ttBy[addr], psBy[addr], toks, fees, now)
	}
	for _, sc := range scores {
		row := rows[sc.Wallet]
		if row == nil {
			continue
		}
		d := strconv.Itoa(sc.DelayS)
		if row.Scores[d] == nil {
			row.Scores[d] = map[string]model.Score{}
		}
		row.Scores[d][strconv.Itoa(sc.WindowDays)] = sc
	}
	writeJSON(w, 200, out)
}

func (s *Server) addWallet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Address string `json:"address"`
		Label   string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	body.Address = strings.TrimSpace(body.Address)
	if !seed.ValidAddress(body.Address) {
		fail(w, 400, errors.New("not a valid Solana address"))
		return
	}
	now := s.Now()
	added, err := s.Store.AddWallet(r.Context(), model.Wallet{Address: body.Address, Label: body.Label,
		Status: model.StatusBench, Source: model.SourceManual, Reason: "added from dashboard", AddedAt: now, StatusAt: now})
	if err != nil {
		fail(w, 500, err)
		return
	}
	if !added { // re-adding a dropped wallet puts it back on the bench
		if _, err := s.Store.SetWalletStatus(r.Context(), body.Address, model.StatusBench, "re-added from dashboard", now); err != nil {
			fail(w, 500, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "new": added})
}

func (s *Server) removeWallet(w http.ResponseWriter, r *http.Request) {
	addr := r.PathValue("addr")
	ok, err := s.Store.SetWalletStatus(r.Context(), addr, model.StatusDropped, "removed from dashboard", s.Now())
	if err != nil {
		fail(w, 500, err)
		return
	}
	s.emitRotation(r.Context(), addr, model.StatusDropped, "removed from dashboard", ok)
	writeJSON(w, 200, map[string]any{"ok": true, "changed": ok})
}

func (s *Server) setStatus(w http.ResponseWriter, r *http.Request) {
	addr := r.PathValue("addr")
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	switch body.Status {
	case model.StatusLive, model.StatusBench, model.StatusDropped, model.StatusPaused:
	default:
		fail(w, 400, fmt.Errorf("bad status %q", body.Status))
		return
	}
	reason := "manual: set to " + body.Status + " from dashboard"
	ok, err := s.Store.SetWalletStatus(r.Context(), addr, body.Status, reason, s.Now())
	if err != nil {
		fail(w, 500, err)
		return
	}
	s.emitRotation(r.Context(), addr, body.Status, reason, ok)
	writeJSON(w, 200, map[string]any{"ok": true, "changed": ok})
}

func (s *Server) emitRotation(ctx context.Context, addr, to, reason string, changed bool) {
	if !changed {
		return
	}
	_ = bus.PublishJSON(ctx, s.Bus, bus.StreamEvents, model.Event{Kind: "rotation", At: s.Now(), Service: "api",
		Message: addr + " -> " + to + ": " + reason, Data: map[string]string{"wallet": addr, "to": to, "reason": reason}})
}

type targetRow struct {
	model.Trade
	Price float64                    `json:"price"`
	Sims  map[string]*model.SimTrade `json:"sims"` // by delay
}

func (s *Server) walletDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	addr := r.PathValue("addr")
	wl, ok, err := s.Store.GetWallet(ctx, addr)
	if err != nil {
		fail(w, 500, err)
		return
	}
	if !ok {
		fail(w, 404, errors.New("wallet not found"))
		return
	}
	now := s.Now()
	trades, err := s.Store.ListTargetTrades(ctx, store.TradeFilter{Wallet: addr, Limit: qInt(r, "limit", 200)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	sims, err := s.Store.ListSimTrades(ctx, store.SimFilter{Wallet: addr, Since: now.AddDate(0, 0, -45)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	simBy := map[string]map[string]*model.SimTrade{}
	for i := range sims {
		x := &sims[i]
		if simBy[x.TargetSig] == nil {
			simBy[x.TargetSig] = map[string]*model.SimTrade{}
		}
		simBy[x.TargetSig][strconv.Itoa(x.DelayS)] = x
	}
	rows := make([]targetRow, 0, len(trades))
	for _, t := range trades {
		sm := simBy[t.Signature]
		if sm == nil {
			sm = map[string]*model.SimTrade{}
		}
		rows = append(rows, targetRow{Trade: t, Price: t.Price(), Sims: sm})
	}
	scores, _ := s.Store.LatestScores(ctx)
	var mine []model.Score
	for _, sc := range scores {
		if sc.Wallet == addr {
			mine = append(mine, sc)
		}
	}
	history := map[string][]model.Score{}
	for _, d := range model.Delays {
		h, _ := s.Store.ScoreHistory(ctx, addr, d, 14, now.AddDate(0, 0, -30))
		history[strconv.Itoa(d)] = thin(h, 200)
	}
	ps, _ := s.Store.ListSimPositions(ctx, store.SimFilter{Wallet: addr, Since: now.AddDate(0, 0, -30)})
	fees := sim.FeesFrom(s.Cfg)
	// Them vs us needs every trade on each token, not just the latest page: with only
	// the last 200 a token's early buys drop out and its sells look like a huge return.
	cmpTrades, _ := s.Store.ListTargetTrades(ctx, store.TradeFilter{Wallet: addr, Since: now.AddDate(0, 0, -30)})
	var mints []string
	for _, p := range ps {
		mints = append(mints, p.Mint)
	}
	for _, t := range cmpTrades {
		mints = append(mints, t.Mint)
	}
	toks, err := s.tokens(ctx, mints)
	if err != nil {
		fail(w, 500, err)
		return
	}
	curves := map[string][]point{}
	for _, d := range model.Delays {
		var outs []score.Outcome
		for _, p := range ps {
			if p.DelayS == d {
				o, _ := value(p, toks(p.Mint), fees, now)
				outs = append(outs, o)
			}
		}
		curves[strconv.Itoa(d)] = dailySeries(outs)
	}
	rots, _ := s.Store.ListRotations(ctx, 500)
	var myRots []model.Rotation
	for _, x := range rots {
		if x.Wallet == addr {
			myRots = append(myRots, x)
		}
	}
	cmpRows, cmpSum := compare.Build(cmpTrades, ps, toks, fees, now)
	writeJSON(w, 200, map[string]any{"wallet": wl, "scores": mine, "score_history": history, "equity": curves,
		"trades": rows, "positions": ps, "rotations": myRots, "compare": cmpRows, "compare_summary": cmpSum,
		"priced_in": s.pricedIn(ctx, append(trades, cmpTrades...), mints)})
}

func thin(s []model.Score, n int) []model.Score {
	if len(s) <= n {
		return s
	}
	step := float64(len(s)) / float64(n)
	out := make([]model.Score, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, s[int(float64(i)*step)])
	}
	return append(out, s[len(s)-1])
}

// ---- trade log, discovery, rotations

func (s *Server) trades(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	lim := qInt(r, "limit", 200)
	wallet := r.URL.Query().Get("wallet")
	tt, err := s.Store.ListTargetTrades(ctx, store.TradeFilter{Wallet: wallet, Limit: lim})
	if err != nil {
		fail(w, 500, err)
		return
	}
	st, err := s.Store.ListSimTrades(ctx, store.SimFilter{Wallet: wallet, DelayS: qInt(r, "delay", 0), Limit: lim})
	if err != nil {
		fail(w, 500, err)
		return
	}
	lf, err := s.Store.ListLiveFills(ctx, store.LiveFilter{Wallet: wallet, Limit: lim})
	if err != nil {
		fail(w, 500, err)
		return
	}
	s.attachSim(ctx, lf)
	var mints []string
	for _, t := range tt {
		mints = append(mints, t.Mint)
	}
	for _, t := range st {
		mints = append(mints, t.Mint)
	}
	writeJSON(w, 200, map[string]any{"target_trades": tt, "sim_trades": st, "live_fills": lf, "priced_in": s.pricedIn(ctx, tt, mints)})
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hits, err := s.Store.ListDiscoveryHits(ctx, 500)
	if err != nil {
		fail(w, 500, err)
		return
	}
	ws, _ := s.Store.ListWallets(ctx)
	var cands []model.Wallet
	status := map[string]string{}
	for _, wl := range ws {
		status[wl.Address] = wl.Status
		if wl.Source == model.SourceDiscovery {
			cands = append(cands, wl)
		}
	}
	type hitRow struct {
		model.DiscoveryHit
		WalletStatus string `json:"wallet_status"`
	}
	var mints []string
	rows := make([]hitRow, 0, len(hits))
	for _, h := range hits {
		mints = append(mints, h.Mint)
		rows = append(rows, hitRow{h, status[h.Wallet]})
	}
	toks, _ := s.Store.ListTokens(ctx, s.Cfg.DiscoveryMult, false)
	for _, t := range toks {
		mints = append(mints, t.Mint)
	}
	writeJSON(w, 200, map[string]any{"hits": rows, "candidates": cands, "tokens_5x": toks, "priced_in": s.pricedIn(ctx, nil, mints)})
}

func (s *Server) rotations(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Store.ListRotations(r.Context(), qInt(r, "limit", 200))
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, rs)
}

// ---- health

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.Now()
	hs, err := s.Store.ListHealth(ctx)
	if err != nil {
		fail(w, 500, err)
		return
	}
	type svc struct {
		Data      json.RawMessage `json:"data"`
		UpdatedAt time.Time       `json:"updated_at"`
		Stale     bool            `json:"stale"`
	}
	services := map[string]svc{}
	for k, v := range hs {
		services[k] = svc{v.Data, v.UpdatedAt, now.Sub(v.UpdatedAt) > 90*time.Second}
	}
	lag := map[string]int64{}
	if s.Lag != nil {
		for _, g := range []string{"simulator", "executor"} {
			if n, err := s.Lag.Lag(ctx, bus.StreamTrades, g); err == nil {
				lag[g] = n
			}
		}
	}
	day := now.UTC().Truncate(24 * time.Hour)
	today, _ := s.Store.CountTokenTradesSince(ctx, day)
	last24, _ := s.Store.CountTokenTradesSince(ctx, now.Add(-24*time.Hour))
	lastMin, _ := s.Store.CountTokenTradesSince(ctx, now.Add(-time.Minute))
	fills, _ := s.Store.ListLiveFills(ctx, store.LiveFilter{Since: now.Add(-24 * time.Hour)})
	failed := 0
	for _, f := range fills {
		if f.Status == "failed" {
			failed++
		}
	}
	// Stream lag in seconds: how far behind the simulator's last processed trade is.
	var lastTrade time.Time
	if t, err := s.Store.ListTokenTrades(ctx, store.TradeFilter{Limit: 1}); err == nil && len(t) > 0 {
		lastTrade = t[0].ReceivedAt
	}
	// PumpPortal bills per wallet-trade message only when it is the wallet source;
	// the Helius stream is free on its plan (data-capped instead).
	paid := 0.01 / 10000
	if s.Cfg.WalletSource == "helius" {
		paid = 0
	}
	writeJSON(w, 200, map[string]any{
		"now": now, "services": services, "stream_lag": lag,
		"wallet_source":   s.Cfg.WalletSource,
		"msgs_per_sec_1m": float64(lastMin) / 60,
		"messages_today":  today,
		"messages_24h":    last24,
		"est_sol_today":   float64(today) * paid,
		"est_sol_24h":     float64(last24) * paid,
		"est_sol_month":   float64(last24) * paid * 30,
		"failed_tx_24h":   failed,
		"live_fills_24h":  len(fills),
		"last_trade_at":   lastTrade,
	})
}

// ---- executor

func (s *Server) executor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.Now()
	kill, _, err := s.Store.GetSetting(ctx, store.SettingKillSwitch)
	if err != nil {
		fail(w, 500, err)
		return
	}
	dayStop, _, err := s.Store.GetSetting(ctx, store.SettingDayStop)
	if err != nil {
		fail(w, 500, err)
		return
	}
	view := s.viewMode(r)
	fills, err := s.Store.ListLiveFills(ctx, store.LiveFilter{Mode: view, Limit: qInt(r, "limit", 200)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	s.attachSim(ctx, fills)
	pos, err := s.Store.ListLivePositions(ctx, store.LiveFilter{Mode: view, Since: now.AddDate(0, 0, -30)})
	if err != nil {
		fail(w, 500, err)
		return
	}
	// What each open position would sell for now, after fees: the number to judge
	// a "Sell now" by.
	fees := sim.FeesFrom(s.Cfg)
	var mints []string
	for _, p := range pos {
		mints = append(mints, p.Mint)
	}
	for _, f := range fills {
		mints = append(mints, f.Mint)
	}
	toks, err := s.tokens(ctx, mints)
	if err != nil {
		fail(w, 500, err)
		return
	}
	rows := make([]execPos, len(pos))
	var marks markCounts
	openSpot := 0.0 // open copies as the daily limit sees them: latest price, no exit fees
	for i, p := range pos {
		rows[i].LivePosition = p
		if p.Status != model.PosOpen {
			continue
		}
		tok := toks(p.Mint)
		_, rows[i].mark = value(liveAsSim(p), tok, fees, now)
		marks.add(rows[i].mark)
		if tok != nil && tok.VTokens > 0 {
			openSpot += (p.ProceedsSol + tok.State().Price()*p.TokensHeld - p.CostSol) * p.SolUSD
		}
	}
	// Same day as the executor's daily loss limit and the alerts (ALERT_TZ midnight).
	loc := s.loc()
	day := midnight(dayOf(now, loc), loc)
	var dayPnl, gapSum float64
	gapN := 0
	for _, p := range pos {
		if p.ClosedAt != nil && !p.ClosedAt.Before(day) {
			dayPnl += (p.ProceedsSol - p.CostSol) * p.SolUSD
		}
	}
	for _, f := range fills {
		if f.Status == "filled" && f.SimFillPrice > 0 && f.FillPrice > 0 {
			g := (f.FillPrice/f.SimFillPrice - 1) * 100
			if f.Side == model.SideSell {
				g = -g
			}
			gapSum += g
			gapN++
		}
	}
	avgGap := 0.0
	if gapN > 0 {
		avgGap = gapSum / float64(gapN)
	}
	writeJSON(w, 200, map[string]any{
		// mode: what the executor is running now; view: which results this response shows
		"mode": s.runMode(), "view": view, "kill_switch": kill == "on", "fills": fills, "positions": rows,
		"day_realized_usd": dayPnl, "daily_loss_limit_usd": s.Cfg.DailyLossLimitUSD,
		// day_result_usd is what the limit is checked against: realized today plus open copies
		"day_result_usd": dayPnl + openSpot, "day_stopped": dayStop == view+":"+day.Format("2006-01-02"),
		"open_unpriced": marks.unpriced, "open_stale": marks.stale,
		"max_open_positions": s.Cfg.MaxOpenPositions, "stop_loss_pct": s.Cfg.StopLossPct, "size_usd": s.Cfg.ExecSizeUSD,
		// positive = worse than simulated
		"avg_gap_vs_sim_pct": avgGap, "gap_samples": gapN,
		"priced_in": s.pricedIn(ctx, nil, mints),
	})
}

// attachSim fills in what the simulator got for the same target trade at the
// rotation delay, so the dashboard can show the live-vs-sim gap.
func (s *Server) attachSim(ctx context.Context, fills []model.LiveFill) {
	for i := range fills {
		f := &fills[i]
		if f.SimFillPrice > 0 || f.TargetSig == "" || f.Reason != "copy" {
			continue
		}
		sims, err := s.Store.SimTradesForTarget(ctx, f.TargetSig)
		if err != nil {
			continue
		}
		for _, x := range sims {
			if x.DelayS == s.Cfg.RotationDelayS && x.Wallet == f.Wallet && !x.Skipped {
				f.SimFillPrice = x.FillPrice
			}
		}
	}
}

// runMode is the executor's configured mode.
func (s *Server) runMode() string {
	if s.Cfg.LiveTrading {
		return "live"
	}
	return "paper"
}

// viewMode picks which executor results to show: ?mode=paper|live, defaulting to
// the mode the executor is running in, so paper and real money never mix in totals.
func (s *Server) viewMode(r *http.Request) string {
	switch m := r.URL.Query().Get("mode"); m {
	case "paper", "live":
		return m
	}
	return s.runMode()
}

func (s *Server) kill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	v := "off"
	if body.On {
		v = "on"
	}
	if err := s.Store.SetSetting(r.Context(), store.SettingKillSwitch, v); err != nil {
		fail(w, 500, err)
		return
	}
	_ = bus.PublishJSON(r.Context(), s.Bus, bus.StreamEvents, model.Event{Kind: "info", At: s.Now(), Service: "api",
		Message: "kill switch " + v})
	writeJSON(w, 200, map[string]any{"ok": true, "kill_switch": body.On})
}

type execPos struct {
	model.LivePosition
	mark // open only
}

// sellPosition asks the executor to sell part or all of an open position now.
// The API never trades; the executor does the sell through its normal path
// (paper or live, whichever it runs in).
func (s *Server) sellPosition(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		Pct float64 `json:"pct"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if body.Pct <= 0 || body.Pct > 100 {
		fail(w, 400, fmt.Errorf("pct must be between 0 and 100"))
		return
	}
	id := r.PathValue("id")
	open, err := s.Store.ListLivePositions(ctx, store.LiveFilter{OpenOnly: true})
	if err != nil {
		fail(w, 500, err)
		return
	}
	var pos *model.LivePosition
	for i := range open {
		if open[i].ID == id {
			pos = &open[i]
		}
	}
	if pos == nil {
		fail(w, 404, fmt.Errorf("no open position %s", id))
		return
	}
	c := model.Command{Kind: model.CmdSellPosition, PositionID: id, Pct: body.Pct, At: s.Now()}
	if err := bus.PublishJSON(ctx, s.Bus, bus.StreamCommands, c); err != nil {
		fail(w, 500, err)
		return
	}
	_ = bus.PublishJSON(ctx, s.Bus, bus.StreamEvents, model.Event{Kind: "info", At: s.Now(), Service: "api",
		Message: fmt.Sprintf("sell now requested: %.0f%% of %s (%s)", body.Pct, pos.Mint, pos.Mode)})
	writeJSON(w, 202, map[string]any{"ok": true})
}

// ---- SSE

type hub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func newHub() *hub { return &hub{clients: map[chan []byte]struct{}{}} }

func (h *hub) add() chan []byte {
	c := make(chan []byte, 64)
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *hub) remove(c chan []byte) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *hub) broadcast(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c <- b:
		default: // slow client: drop
		}
	}
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	c := s.hub.add()
	defer s.hub.remove(c)
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case b := <-c:
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
	}
}

// Serve runs the HTTP server until ctx ends.
func (s *Server) Serve(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	slog.Info("api listening", "addr", addr)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
