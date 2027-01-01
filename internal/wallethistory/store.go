package wallethistory

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"copytrade/internal/model"
)

// ArchivedReason marks dropped wallets that stay on the watchlist for history only.
const ArchivedReason = "Archived watchlist"

// Store reads the wallet list, and writes only history_trades, history_scanned,
// history_coverage and the history_cursor keys in settings.
type Store struct{ DB *pgx.Conn }

// Wallet is a wallet to scan; Group is live, bench or archived.
type Wallet struct{ Address, Group string }

// Wallets lists live wallets first, then bench, then the archived watchlist.
func (s Store) Wallets(ctx context.Context) ([]Wallet, error) {
	rows, err := s.DB.Query(ctx, `SELECT address, CASE status WHEN $3 THEN 'archived' ELSE status END FROM wallets
		WHERE status IN ($1, $2) OR (status = $3 AND reason = $4)
		ORDER BY status = $1 DESC, status = $2 DESC, added_at, address`,
		model.StatusLive, model.StatusBench, model.StatusDropped, ArchivedReason)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Wallet])
}

// Known returns the signatures of wallet's txs a scan has read in full, so they cost
// no RPC calls. Having a tx's trade is no proof: the live stream can miss another one.
func (s Store) Known(ctx context.Context, wallet string) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT signature FROM history_scanned WHERE wallet=$1`, wallet)
	if err != nil {
		return nil, err
	}
	sigs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	known := make(map[string]bool, len(sigs))
	for _, sig := range sigs {
		known[sig] = true
	}
	return known, err
}

// SaveTx stores one tx's trades and marks it read, all or none: a batch runs in one
// transaction.
func (s Store) SaveTx(ctx context.Context, wallet, sig string, ts []model.Trade) error {
	b := &pgx.Batch{}
	for _, t := range ts {
		b.Queue(`INSERT INTO history_trades (signature, wallet, mint, side, sol_amount, token_amount,
			new_token_balance, price, v_sol, v_tokens, pool, received_at, quote_mint)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`,
			t.Signature, t.Trader, t.Mint, t.Side, t.SolAmount, t.TokenAmount, t.NewTokenBalance, t.Price(), t.VSol, t.VTokens,
			t.Pool, t.ReceivedAt, t.QuoteMint)
	}
	b.Queue(`INSERT INTO history_scanned (wallet, signature) VALUES ($1,$2) ON CONFLICT DO NOTHING`, wallet, sig)
	return s.DB.SendBatch(ctx, b).Close()
}

// SaveCoverage adds to the row already there when a bulk run got no further than the
// last one. A transfers-only scan says so in stop_reason, even when it is complete.
func (s Store) SaveCoverage(ctx context.Context, c Coverage) error {
	reason := c.StopReason
	if c.TransfersOnly {
		reason = "transfers only"
		if c.StopReason != "" {
			reason += ": " + c.StopReason
		}
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO history_coverage AS h (wallet, run_at, requested_from, covered_from, complete,
		stop_reason, signatures, trades, tx_errors, rpc_calls) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (wallet, run_at) DO UPDATE SET requested_from=EXCLUDED.requested_from, covered_from=EXCLUDED.covered_from,
		complete=EXCLUDED.complete, stop_reason=EXCLUDED.stop_reason, signatures=h.signatures+EXCLUDED.signatures,
		trades=h.trades+EXCLUDED.trades, tx_errors=EXCLUDED.tx_errors, rpc_calls=h.rpc_calls+EXCLUDED.rpc_calls`,
		c.Wallet, c.RunAt, c.RequestedFrom, c.CoveredFrom, c.Complete, reason, c.Signatures, c.Trades, c.TxErrors, c.RPCCalls)
	return err
}

// cursorKey keeps the two kinds of bulk scan apart: what one covered, the other didn't.
func cursorKey(wallet string, transfersOnly bool) string {
	if transfersOnly {
		return "history_cursor_transfers:" + wallet
	}
	return "history_cursor:" + wallet
}

// Cursor is where wallet's last bulk scan got to, zero if there was none.
func (s Store) Cursor(ctx context.Context, wallet string, transfersOnly bool) (c Cursor, err error) {
	var v string
	err = s.DB.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, cursorKey(wallet, transfersOnly)).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal([]byte(v), &c)
}

func (s Store) SaveCursor(ctx context.Context, wallet string, transfersOnly bool, c Cursor) error {
	v, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ($1,$2,now())
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, cursorKey(wallet, transfersOnly), string(v))
	return err
}
