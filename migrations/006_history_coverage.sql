CREATE TABLE IF NOT EXISTS history_coverage (
    wallet         TEXT NOT NULL,
    run_at         TIMESTAMPTZ NOT NULL,
    requested_from TIMESTAMPTZ NOT NULL,
    covered_from   TIMESTAMPTZ,
    complete       BOOLEAN NOT NULL,
    stop_reason    TEXT NOT NULL DEFAULT '',
    signatures     INT NOT NULL,
    trades         INT NOT NULL,
    tx_errors      INT NOT NULL,
    rpc_calls      INT NOT NULL,
    PRIMARY KEY (wallet, run_at)
);
