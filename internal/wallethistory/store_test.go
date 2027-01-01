package wallethistory

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"copytrade/internal/model"
	"copytrade/migrations"
)

func TestPostgres(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	schema := fmt.Sprintf("copytrade_history_test_%d", time.Now().UnixNano())
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	defer exec("DROP SCHEMA " + schema + " CASCADE")
	exec("SET search_path TO " + schema)
	for _, name := range []string{"001_init.sql", "005_history_trades.sql"} {
		b, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(b))
	}
	exec(`INSERT INTO wallets (address, status, reason) VALUES ('A','dropped','Archived watchlist'), ('B','bench',''), ('L','live',''), ('D','dropped','bad pnl'), ('P','paused','');
		INSERT INTO target_trades VALUES ('tracked#0','L','M','buy',1,2,2,0.5,0,0,'pump',now())`)
	exec(CoverageSchema)
	exec(CoverageSchema) // every run creates the table
	st := Store{DB: db}
	if ws, err := st.Wallets(ctx); err != nil || fmt.Sprint(ws) != "[{L live} {B bench} {A archived}]" {
		t.Fatalf("wallets %v, %v", ws, err)
	}
	at := time.Now().UTC()
	tr := model.Trade{Signature: "old#a1", Trader: "L", Mint: "M", Side: model.SideBuy, SolAmount: 1, TokenAmount: 2, Pool: "pump", ReceivedAt: at}
	for range 2 { // repeat is a no-op
		if err := st.SaveTrades(ctx, []model.Trade{tr}); err != nil {
			t.Fatal(err)
		}
	}
	known, err := st.Known(ctx, "L", at.Add(-time.Hour))
	if err != nil || len(known) != 2 || !known["tracked"] || !known["old"] {
		t.Fatalf("known %v, %v", known, err)
	}
	if err := st.SaveCoverage(ctx, Coverage{Wallet: "L", RunAt: at, RequestedFrom: at, StopReason: "call cap"}); err != nil {
		t.Fatal(err)
	}
}
