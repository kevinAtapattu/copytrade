package exec

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"copytrade/internal/model"
	"copytrade/internal/store"
	"github.com/jackc/pgx/v5"
)

// Run the same restart scenario against durable settings, positions and fills.
func TestPostgresUncertainBuy(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("expected a Postgres test URL")
	}
	conn, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	schema := fmt.Sprintf("copytrade_exec_test_%d", time.Now().UnixNano())
	if _, err = conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	st, err := store.OpenPostgres(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = st.AddWallet(ctx, model.Wallet{Address: "LIVE", Status: model.StatusLive}); err != nil {
		t.Fatal(err)
	}
	ex, _ := setup(t, Risk{SizeUSD: 25, MaxOpenPositions: 1})
	checkUncertainBuy(t, restart(t, ex, st, 0), st)
}
