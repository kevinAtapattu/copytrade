-- Backfills are for reporting only. Never replay them into the live feed.
CREATE TABLE IF NOT EXISTS history_trades (LIKE target_trades INCLUDING DEFAULTS,
    PRIMARY KEY (signature, wallet));
CREATE INDEX IF NOT EXISTS history_trades_wallet_idx ON history_trades (wallet, received_at);
