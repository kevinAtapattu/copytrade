-- Transactions wallethistory has read in full, with or without trades. Rows in
-- history_trades from before this table are read once more to fill what was missed.
CREATE TABLE IF NOT EXISTS history_scanned (
    wallet    TEXT NOT NULL,
    signature TEXT NOT NULL,
    PRIMARY KEY (wallet, signature)
);
