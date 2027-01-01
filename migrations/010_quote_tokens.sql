-- Tokens pump.fun coins are priced in besides SOL. Trade amounts are stored in SOL.
CREATE TABLE IF NOT EXISTS quote_tokens (
    mint   TEXT PRIMARY KEY,
    symbol TEXT NOT NULL DEFAULT '',
    rate   DOUBLE PRECISION NOT NULL, -- SOL for 1e9 raw units
    at     TIMESTAMPTZ NOT NULL
);

-- '' is SOL.
ALTER TABLE target_trades  ADD COLUMN IF NOT EXISTS quote_mint TEXT NOT NULL DEFAULT '';
ALTER TABLE history_trades ADD COLUMN IF NOT EXISTS quote_mint TEXT NOT NULL DEFAULT '';
ALTER TABLE token_trades   ADD COLUMN IF NOT EXISTS quote_mint TEXT NOT NULL DEFAULT '';
ALTER TABLE tokens         ADD COLUMN IF NOT EXISTS quote_mint TEXT NOT NULL DEFAULT '';
