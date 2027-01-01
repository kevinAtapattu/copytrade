package wallethistory

import (
	"context"

	"github.com/jackc/pgx/v5"

	"copytrade/internal/model"
)

// ArchivedReason marks dropped wallets that stay on the watchlist for history only.
const ArchivedReason = "Archived watchlist"

// Store reads the wallet list, and writes only history_trades, history_scanned and
// history_coverage.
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
			new_token_balance, price, v_sol, v_tokens, pool, received_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT DO NOTHING`,
			t.Signature, t.Trader, t.Mint, t.Side, t.SolAmount, t.TokenAmount, t.NewTokenBalance, t.Price(), t.VSol, t.VTokens,
			t.Pool, t.ReceivedAt)
	}
	b.Queue(`INSERT INTO history_scanned (wallet, signature) VALUES ($1,$2) ON CONFLICT DO NOTHING`, wallet, sig)
	return s.DB.SendBatch(ctx, b).Close()
}

func (s Store) SaveCoverage(ctx context.Context, c Coverage) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO history_coverage (wallet, run_at, requested_from, covered_from, complete,
		stop_reason, signatures, trades, tx_errors, rpc_calls) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		c.Wallet, c.RunAt, c.RequestedFrom, c.CoveredFrom, c.Complete, c.StopReason, c.Signatures, c.Trades, c.TxErrors, c.RPCCalls)
	return err
}
