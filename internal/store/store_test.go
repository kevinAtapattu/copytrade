package store

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"copytrade/internal/model"
	"copytrade/migrations"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// testPostgres opens TEST_DATABASE_URL in a new schema that is dropped afterwards.
// search_path is only that schema, so existing tables are never touched.
func testPostgres(t *testing.T) *Postgres {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL is not a valid Postgres URL")
	}
	schema := fmt.Sprintf("copytrade_test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	return &Postgres{pool: pool}
}

func trade(sig, mint string, sol float64, at time.Time) model.Trade {
	return model.Trade{Signature: sig, Trader: "w1", Mint: mint, Side: model.SideBuy, SolAmount: sol, TokenAmount: 1000,
		VSol: 30 * sol, VTokens: 1e9, Pool: "pump", BondingCurveKey: "curve-" + mint, ReceivedAt: at}
}

func TestMemory(t *testing.T) { testStore(t, NewMemory()) }

func TestPostgres(t *testing.T) {
	pg := testPostgres(t)
	if _, err := pg.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testStore(t, pg)
}

// testStore holds the rules both stores must agree on.
func testStore(t *testing.T, st Store) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Batch token reads match single reads.
	check(st.UpsertTokenFromTrade(ctx, trade("s1", "m1", 1, t0)))
	check(st.UpsertTokenFromTrade(ctx, trade("s2", "m1", 3, t0.Add(time.Second))))
	check(st.UpsertTokenFromTrade(ctx, trade("s3", "m2", 1, t0)))
	check(st.UpsertTokenFromTrade(ctx, trade("s4", "m3", 1, t0)))
	got, err := st.GetTokens(ctx, []string{"m1", "m2", "m1", "missing"})
	check(err)
	if len(got) != 2 {
		t.Fatalf("GetTokens returned %d tokens, want m1 and m2: %+v", len(got), got)
	}
	for _, mint := range []string{"m1", "m2"} {
		one, ok, err := st.GetToken(ctx, mint)
		check(err)
		if !ok || !reflect.DeepEqual(got[mint], one) {
			t.Errorf("%s: GetTokens %+v, GetToken %+v (found %v)", mint, got[mint], one, ok)
		}
	}
	if m1 := got["m1"]; m1.MaxPrice != trade("", "", 3, t0).Price() || m1.LastPrice != m1.MaxPrice || !m1.LastTradeAt.Equal(t0.Add(time.Second)) {
		t.Errorf("m1 did not fold both trades: %+v", m1)
	}
	for _, mints := range [][]string{nil, {}, {"missing"}} {
		if got, err := st.GetTokens(ctx, mints); err != nil || got == nil || len(got) != 0 {
			t.Errorf("GetTokens(%v) = %v, %v; want an empty map", mints, got, err)
		}
	}

	// Seeding a known token keeps its history.
	added, err := st.SeedMigratedToken(ctx, model.Token{Mint: "m2", FirstSeen: t0, LastTradeAt: t0, MaxPrice: 9, CurveKey: "other"})
	check(err)
	tok, _, err := st.GetToken(ctx, "m2")
	check(err)
	if added || !tok.Migrated || tok.MaxPrice != 9 || tok.FirstPrice != got["m2"].FirstPrice || tok.CurveKey != "curve-m2" {
		t.Errorf("seed over known token: added %v, %+v", added, tok)
	}

	// Duplicate trades are ignored, and an older one can't move last_trade_at back.
	_, err = st.AddWallet(ctx, model.Wallet{Address: "w1", Label: "first", Status: model.StatusBench, AddedAt: t0})
	check(err)
	for i, tr := range []model.Trade{trade("s1", "m1", 1, t0), trade("s1", "m1", 1, t0), trade("s0", "m1", 1, t0.Add(-time.Hour))} {
		added, err := st.InsertTargetTrade(ctx, tr)
		check(err)
		if added != (i != 1) {
			t.Errorf("trade %d: added = %v", i, added)
		}
	}
	again, err := st.AddWallet(ctx, model.Wallet{Address: "w1", Label: "second", Status: model.StatusLive})
	check(err)
	w, _, err := st.GetWallet(ctx, "w1")
	check(err)
	if again || w.Label != "first" || w.Status != model.StatusBench || w.LastTradeAt == nil || !w.LastTradeAt.Equal(t0) {
		t.Errorf("wallet changed: re-added %v, %+v", again, w)
	}

	// Updating a position replaces it and takes it off the open list.
	pos := model.SimPosition{ID: "p1", Wallet: "w1", Mint: "m1", DelayS: 2, OpenedAt: t0, Status: model.PosOpen, TokensHeld: 5}
	check(st.UpsertSimPosition(ctx, pos))
	closed := t0.Add(time.Minute)
	pos.Status, pos.ClosedAt, pos.TokensHeld, pos.ProceedsSol = model.PosClosed, &closed, 0, 2
	check(st.UpsertSimPosition(ctx, pos))
	all, err := st.ListSimPositions(ctx, SimFilter{})
	check(err)
	open, err := st.ListSimPositions(ctx, SimFilter{OpenOnly: true})
	check(err)
	if len(all) != 1 || all[0].ProceedsSol != 2 || all[0].ClosedAt == nil || len(open) != 0 {
		t.Errorf("positions: all %+v, open %+v", all, open)
	}
}

func TestPostgresMigrateConcurrent(t *testing.T) {
	pg := testPostgres(t)
	files, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 8 {
		wg.Go(func() {
			applied, err := pg.Migrate(context.Background())
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			total += len(applied)
		})
	}
	wg.Wait()
	if total != len(files) {
		t.Errorf("applied %d migrations across all callers, want each of %d once", total, len(files))
	}
}

// A database that stopped at 001 gets the rest without losing rows.
func TestPostgresMigrateUpgrade(t *testing.T) {
	pg := testPostgres(t)
	ctx := context.Background()
	first, err := migrations.FS.ReadFile("001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.pool.Exec(ctx, string(first)+`
		CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now());
		INSERT INTO schema_migrations (name) VALUES ('001_init.sql');
		INSERT INTO tokens (mint, first_seen, first_price, max_price, last_price, v_sol, v_tokens, last_trade_at)
			VALUES ('old', now(), 1, 7, 2, 30, 1e9, now())`); err != nil {
		t.Fatal(err)
	}
	applied, err := pg.Migrate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) == 0 || applied[0] != "002_token_curve_key.sql" {
		t.Errorf("applied %v, want everything after 001", applied)
	}
	if tok, ok, err := pg.GetToken(ctx, "old"); err != nil || !ok || tok.MaxPrice != 7 || tok.CurveKey != "" {
		t.Errorf("old token after upgrade: %+v, found %v, err %v", tok, ok, err)
	}
}

func TestPostgresQuoteTokens(t *testing.T) {
	pg := testPostgres(t)
	ctx := context.Background()
	if _, err := pg.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, rate := range []float64{1, 22.4} {
		if err := pg.SaveQuoteToken(ctx, model.QuoteToken{Mint: "Q", Symbol: "NVDAx", Rate: rate, At: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if qs, err := pg.ListQuoteTokens(ctx); err != nil || len(qs) != 1 || qs[0].Rate != 22.4 || qs[0].Symbol != "NVDAx" {
		t.Fatalf("%+v %v", qs, err)
	}
	tr := model.Trade{Signature: "s", Trader: "w", Mint: "M", Side: model.SideBuy, SolAmount: 1, TokenAmount: 2, VSol: 3, VTokens: 4, Pool: "pump", QuoteMint: "Q", ReceivedAt: t0}
	if _, err := pg.InsertTargetTrade(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.InsertTokenTrade(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertTokenFromTrade(ctx, tr); err != nil {
		t.Fatal(err)
	}
	a, err1 := pg.ListTargetTrades(ctx, TradeFilter{Mint: "M"})
	b, err2 := pg.ListTokenTrades(ctx, TradeFilter{Mint: "M"})
	tok, _, err3 := pg.GetToken(ctx, "M")
	if err1 != nil || err2 != nil || err3 != nil || a[0].QuoteMint != "Q" || b[0].QuoteMint != "Q" || tok.QuoteMint != "Q" {
		t.Fatalf("quote mint lost: %+v %+v %+v %v %v %v", a, b, tok, err1, err2, err3)
	}
}

func TestPostgresScoreEvidence(t *testing.T) {
	pg := testPostgres(t)
	ctx := context.Background()
	if _, err := pg.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s := model.Score{Wallet: "w", DelayS: 2, WindowDays: 14, ComputedAt: t0, DistinctDays: 7, PnlExBestDayUSD: 4.5, LowerROI: -1.25, StaleMarks: 2, HistoryPnLSol: -0.5, HistoryDays: 3, HistoryWins: 4, HistoryLosses: 5, HistoryGaps: 6, HistoryPartial: true, HistoryScore: -2, CopyScore: 1,
		CopyOnly: &model.CopyOnly{Verdict: "loses", SizeUSD: 25, Days: 29.5, PnlUSD: -3, Copies: 12, LeftOut: 2}}
	if err := pg.InsertScores(ctx, []model.Score{s}); err != nil {
		t.Fatal(err)
	}
	got, err := pg.LatestScores(ctx)
	if err != nil || len(got) != 1 {
		t.Fatalf("scores %v, error %v", got, err)
	}
	got[0].ComputedAt = got[0].ComputedAt.UTC()
	if !reflect.DeepEqual(got[0], s) {
		t.Fatalf("got %+v, want %+v", got[0], s)
	}
}

func TestPostgresHistoryIsSeparate(t *testing.T) {
	ctx := context.Background()
	pg := testPostgres(t)
	if _, err := pg.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.pool.Exec(ctx, `INSERT INTO history_trades VALUES ('s','w','m','buy',1,2,2,0.5,0,0,'pump',now())`); err != nil {
		t.Fatal(err)
	}
	got, err := pg.ListHistoryTrades(ctx, "w")
	if err != nil || len(got) != 1 || got[0].Signature != "s" {
		t.Fatalf("history %v %v", got, err)
	}
	if tracked, err := pg.ListTargetTrades(ctx, TradeFilter{}); err != nil || len(tracked) != 0 {
		t.Fatalf("backfill leaked into tracked trades %v %v", tracked, err)
	}
}

func TestLatestCoverage(t *testing.T) {
	ctx := context.Background()
	p := testPostgres(t)
	if _, err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if c, err := p.LatestCoverage(ctx, "w"); c != nil || err != nil {
		t.Fatal(c, err)
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO history_coverage(wallet,run_at,requested_from,covered_from,complete,tx_errors,signatures,trades,rpc_calls) VALUES
		('w',now()-interval '2 days',now(),now(),true,0,1,1,1),('w',now()-interval '1 day',now(),now(),false,3,4,1,8),('w',now(),now(),NULL,false,0,0,0,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE history_coverage SET stop_reason='transfers only: capped' WHERE tx_errors=3`); err != nil {
		t.Fatal(err)
	}
	if c, err := p.LatestCoverage(ctx, "w"); err != nil || c == nil || !c.TransfersOnly || c.Complete || c.Errors != 3 || c.CoveredFrom == nil {
		t.Fatal(c, err)
	}
}
