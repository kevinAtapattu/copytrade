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
	for _, name := range []string{"001_init.sql", "005_history_trades.sql", "006_history_coverage.sql", "007_history_scanned.sql"} {
		b, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(b))
	}
	exec(`INSERT INTO wallets (address, status, reason) VALUES ('A','dropped','Archived watchlist'), ('B','bench',''), ('L','live',''), ('D','dropped','bad pnl'), ('P','paused','');
		INSERT INTO target_trades VALUES ('tracked#0','L','M','buy',1,2,2,0.5,0,0,'pump',now())`)
	st := Store{DB: db}
	if ws, err := st.Wallets(ctx); err != nil || fmt.Sprint(ws) != "[{L live} {B bench} {A archived}]" {
		t.Fatalf("wallets %v, %v", ws, err)
	}
	at := time.Now().UTC()
	tr := model.Trade{Signature: "old#a1", Trader: "L", Mint: "M", Side: model.SideBuy, SolAmount: 1, TokenAmount: 2, Pool: "pump", ReceivedAt: at}
	for range 2 { // repeat is a no-op
		if err := st.SaveTx(ctx, "L", "old", []model.Trade{tr}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveTx(ctx, "L", "transfer", nil); err != nil {
		t.Fatal(err)
	}
	// A tracked trade does not mean its whole tx was read.
	known, err := st.Known(ctx, "L")
	if err != nil || len(known) != 2 || !known["transfer"] || !known["old"] {
		t.Fatalf("known %v, %v", known, err)
	}
	for range 2 { // a bulk run that got no further adds to the same row
		if err := st.SaveCoverage(ctx, Coverage{Wallet: "L", RunAt: at, RequestedFrom: at, StopReason: "call cap", TransfersOnly: true, Signatures: 2}); err != nil {
			t.Fatal(err)
		}
	}
	var reason string
	var sigs int
	if err := db.QueryRow(ctx, `SELECT stop_reason, signatures FROM history_coverage`).Scan(&reason, &sigs); err != nil || reason != "transfers only: call cap" || sigs != 4 {
		t.Fatalf("coverage %q %d, %v", reason, sigs, err)
	}
	cur := Cursor{From: now.Add(-time.Hour), To: now, Failed: map[string]int64{"x": 1}}
	for range 2 {
		if err := st.SaveCursor(ctx, "L", true, cur); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.Cursor(ctx, "L", true); err != nil || fmt.Sprint(got) != fmt.Sprint(cur) {
		t.Fatalf("cursor %v, %v", got, err)
	}
	if got, err := st.Cursor(ctx, "L", false); err != nil || !got.To.IsZero() {
		t.Fatalf("raw cursor must be separate: %v, %v", got, err)
	}
}
