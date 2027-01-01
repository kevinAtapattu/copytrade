# Decisions

Current [qualification rules](qualification.md) and [simulation behavior](simulation.md) supersede older entries below.

Choices made while building, so they can be revisited. Newest at the bottom of each section.

## Infra
- One Go module, one binary per service under `cmd/`, shared code in `internal/`. One Docker image holds every binary; compose picks the command. Faster builds, same code everywhere.
- Every service runs migrations on start (idempotent, tracked in `schema_migrations`), plus a one-shot `migrate` container that also seeds `wallets.txt`. Any service can come up first.
- `Store`, `Bus` and `Source` are interfaces with in-memory implementations, so tests and replay run the full pipeline without Docker or keys.
- Money and token amounts are stored as float64 (`DOUBLE PRECISION`). Fine for analytics at $25 sizes. The executor works in lamports and raw token units when it talks to the chain.
- `wallets.txt` is gitignored (your alpha list). `wallets.example.txt` documents the format. A missing file just skips seeding.
- Postgres and Redis ports bind to 127.0.0.1 only, so a VPS does not expose them.

## Ingest
- PumpPortal trade messages have no timestamp, so ingest stamps `received_at` when the frame arrives. Everything downstream uses that as event time. If PumpPortal ever adds a `timestamp`, the parser already reads it.
- Numbers are parsed leniently (number or numeric string) and non-trade frames (acks, errors) are logged and skipped.
- One goroutine owns the websocket and does every write. Subscribe/unsubscribe calls only update the desired sets and queue a command, so callers never block and never touch the socket.
- After any reconnect, all account and token subscriptions are re-sent in batches of 100.
- Backoff starts at 5s, doubles to 10 min, with jitter. A session that lasted 2+ min resets it. An error mentioning "ban" waits 1 hour, since bans expire hourly. Compose pins `replicas: 1`.
- On startup, ingest re-subscribes tokens that tracked wallets still held at their last seen trade (within `TOKEN_MAX_WATCH`), so a restart does not orphan open positions.
- Without `PUMPPORTAL_API_KEY`, ingest stays idle instead of connecting (the metered streams need a key) and health shows why.
- Tracked wallets = every wallet that is not `dropped` (live + bench).
- A token is subscribed when a tracked wallet buys it (or partially sells one we were not watching). It is unsubscribed once every tracked holder's `newTokenBalance` drops under 1 token, plus a cooldown (default 5 min, never below 90s so the +60s sim can fill), or after `TOKEN_MAX_WATCH` (24h) to cap metered usage.
- Trades are deduped by `signature|trader`, since a tracked wallet's trade arrives on both its account and its token subscription.
- The PumpPortal SOL usage estimate is metered messages / 10,000 * 0.01 SOL.

## Simulator
- Event time, not sleeps. A fill due at T+d uses the curve state after the last trade at or before T+d. It is finalized when a later trade on that mint arrives, or by a 1s ticker once T+d+3s has passed (3s of grace for late frames). The ticker's clock is stream time: the newest processed `received_at` plus wall time since it was processed. During a backlog (restart, Redis lag) it stays at stream time, so fills are never finalized before the trades that should price them have been read. When idle, it advances with the wall clock. Replay finalizes from event time, then flushes at the end.
- The target's own trade carries post-trade reserves, so it seeds the curve state. That covers the gap before our token subscription is live: if nobody trades before T+d, we fill at the target's post-trade price.
- Curve math is constant product on PumpPortal's virtual reserves. Buys that would push virtual tokens below 279.9M (curve complete) are skipped.
- Fees, all configurable:
  - pump.fun curve fee: 1.25% by default (0.95% protocol + 0.30% creator, per 2026 sources). Charged on top of the SOL that enters the curve on buys, and taken from the SOL that leaves it on sells.
  - Bot fee: 1% when `BOT_FEE_ENABLED=true`, on the same SOL side.
  - Network: base fee 0.000005 plus `PRIORITY_FEE_SOL` (0.0005) per tx.
- $25 converts to SOL at the live CoinGecko SOL/USD (refreshed every minute, `SOL_USD_FALLBACK` if it fails). Replay and tests use a fixed price.
- Slippage is reported as pure curve price impact vs spot. Fees are reported separately. The all-in `fill_price` includes everything.
- There is one position per (wallet, mint, delay). Extra target buys while we hold are recorded as skipped ("already in position"), so size stays fixed at $25. This keeps one sim_trades row per target trade per delay.
- Sells mirror the percentage: `tokenAmount / (newTokenBalance + tokenAmount)` of our remaining tokens. A balance under 1 token counts as a full exit.
- Our simulated buys are not applied to the curve state. Each delay is an independent what-if, so the three delays do not distort each other.
- Tokens that leave the bonding curve (`pool` other than `pump`) are not simulated for new buys. An open position on a migrated token is sold at the last known curve state and marked `migrated`.
- Open positions are restored from the DB on restart. Fills pending at the moment of a restart (60s max) are lost. That is acceptable for research data.

## Scorer + rotation
- Scores are computed per wallet, per delay (2/10/60s), per window (14/30 days, by position open time), every `SCORE_INTERVAL` (5 min). Each run is stored as a snapshot, so history is kept.
- Closed positions count realized PnL. Open positions are marked by selling the remaining tokens into the token's last known curve state, fees included. A wallet that never sells its losers therefore still shows the loss.
- PnL is in USD at the SOL/USD rate when the position opened, so SOL price moves do not leak into wallet skill.
- Max drawdown is the peak-to-trough drop of `BANKROLL_USD` ($500) + cumulative PnL, ordered by close time (open positions at now).
- One lucky trade: `pnl_ex_best = pnl - best trade`. `lucky_trade` is true when the total is positive only because of the best trade.
- `score` = ROI% on deployed capital with the best trade removed, scaled down by `(1 - drawdown)` when positive. Fewer than 3 positions scores 0.
- Rules judge the +2s delay (`ROTATION_DELAY_S`):
  - Demote live to bench when the 14d PnL is < 0, the 14d score is < 0, or drawdown >= 25%.
  - Promote bench to live only if all of these hold:
    - 14+ days of sim history
    - >= `PROMOTE_MIN_TRADES` (10) positions in 14d
    - 14d and 30d PnL > 0
    - PnL still positive ex-best-trade
    - score > 0
    - drawdown < 25%
  - The best scores fill free slots, up to `LIVE_MAX` (3).
- "Positive for 2+ weeks" is read as positive over both the rolling 14d and 30d windows, with at least 14 days of history. That is less brittle than requiring every daily snapshot to be positive.
- Every status change goes to the `rotations` table and the events stream, which feeds the dashboard and Telegram.

## Discovery
- A token qualifies when `max_price / first_price >= 5` (`DISCOVERY_MULT`), measured from the first trade we observed. It is scanned once, then marked `discovered`.
- We only see trades after a tracked wallet entered, since that is when we subscribe. "Early" therefore means relative to our first observation: the wallet's first buy was at or below 1.5x our first seen price (`DISCOVERY_EARLY_MULT`). Helius history could widen this later.
- "Exited well" means an average exit of at least 2x the average entry (`DISCOVERY_EXIT_MULT`), with at least 50% of the bought tokens sold.
- Wallets with hits on 2+ distinct 5x tokens (`DISCOVERY_MIN_HITS`) join the bench with `source=discovery` and a reason listing the tokens and the average exit multiple.
- Wallets already known, including dropped ones, are not re-added automatically. You can re-add them from the dashboard.
- Auto-drop runs after each discovery pass and applies to bench wallets only:
  - No trade for `DROP_INACTIVE_DAYS` (7).
  - 30d sim PnL <= `DROP_BAD_PNL_USD` (-$50) over >= 15 trades.
  - When the bench exceeds `BENCH_MAX` (50), the lowest 14d scores are dropped.

## API
- Plain `net/http` with Go 1.22+ route patterns, no framework. CORS is open (`*`) because it binds to 127.0.0.1 and the dashboard proxies to it anyway.
- Live updates use SSE (`/api/stream`), not websockets: one-way, works through the Next.js proxy, auto-reconnects in the browser. One hub goroutine tails the Redis `events` stream and fans out to clients. Slow clients drop messages instead of blocking.
- The overview defaults to live wallets at +2s. While no wallet is live yet, it shows all bench wallets so the page is not empty.
- PumpPortal SOL usage = token trades stored / 10,000 * 0.01 SOL. Every metered message we keep is one stored trade (a tracked wallet's trade can arrive twice, on its account and token subs, so this slightly undercounts). The monthly figure extrapolates the last 24h.

## Dashboard
- Next.js 16 app router, every page a client component. A catch-all route handler (`app/api/[...path]`) proxies to the Go API at runtime (`API_URL`), so the browser talks to a single origin. One build works on localhost and on a VPS, and SSE streams through.
- Package versions are pinned exactly to releases at least two weeks old (next 16.3.8, react 19.3.0, recharts 3.10.1, TypeScript 5.9.3).
- There are no data-fetching libraries. A small `useApi` hook refetches every 15s, and on live SSE events (throttled to once per 2s).
- Dark only. Chart series use the first three slots of the validated reference palette, dark steps (blue/orange/aqua, all checks pass on `#1a1a19`). PnL numbers carry a +/- sign as well as color.
- The add/remove/promote/bench buttons call the API directly. Removing a wallet sets it to `dropped` (history is kept, and you can re-add it).

## Executor
- PAPER is the default. Only `LIVE_TRADING=true` plus a valid `TRADER_PRIVATE_KEY` builds the live trader. With LIVE_TRADING=true and no key, the executor refuses to start.
- Paper fills hit the curve state at the moment the target trade arrives. They pay the same fees a live trade would: pump.fun 1.25% + PumpPortal local API 0.5% + base fee + priority fee (+ Jito tip if set).
- Live trades go through PumpPortal `trade-local`. The tx is signed locally with stdlib ed25519 (a small hand-rolled wire-format parser for legacy and v0 messages, no big Solana SDK) and sent through `SOLANA_RPC_URL` with `skipPreflight` and `maxRetries: 0`.
- With `JITO_TIP_SOL > 0`, the request uses the bundle form (an array body, where the first tx's priorityFee is the tip) and goes to the Jito block engine via `sendBundle`.
- Retries rebuild the tx from PumpPortal, which brings a fresh blockhash. A retry is sent only when one of these holds:
  - the node returned a definite JSON-RPC rejection,
  - the previous tx failed on-chain,
  - or its blockhash stopped being valid without the tx landing.
  On a transport error (timeout, dropped connection), the tx may have been forwarded anyway, so we wait for it to land or expire before rebuilding. A tx that landed but can't be read is not retried.
- Real fills are read from `getTransaction` balance deltas: SOL change (including the network fee) and the token balance change for our wallet.
- Sells use PumpPortal's percentage form (`"37.50%"`), so we mirror the target's percentage of our actual on-chain balance.
- Risk controls:
  - Fixed `EXEC_SIZE_USD`, one position per (wallet, token).
  - `MAX_OPEN_POSITIONS` counts in-flight buys too.
  - Stop-loss: when the curve value of the remaining tokens drops below cost basis by `STOP_LOSS_PCT`, sell 100%.
  - Daily loss limit: UTC-day realized PnL at or below `-DAILY_LOSS_LIMIT_USD` blocks new buys.
  - Kill switch (dashboard, stored in `settings`, polled every 5s) blocks new buys. Exits and stop-losses still run, so you are never stuck in a position.
- Blocked buys are recorded as `rejected` fills with the reason, so the dashboard shows what was skipped and why.
- Target BUYS older than 30s when consumed (backlog after a restart) are not copied. Stale SELLS still go through, so we exit positions the target exited while we were down.
- Live requests use `pool: "auto"`, so sells still work after a token migrates off the bonding curve. These are exactly the winners. Stop-loss can't price a migrated token (no curve reserves in the stream), but copy sells still exit it.
- Each (wallet, token) gets its own ordered worker goroutine. A slow live tx never blocks the stream, and a sell can't overtake its buy.
- The live-vs-sim gap: the API joins each executor fill to the simulator's fill for the same target trade at +2s. The dashboard shows the price gap per fill and on average.

## Alerts
- A separate `alerter` process consumes the `events` stream (its own consumer group), so alerting can never slow down trading.
- It alerts on executor fills, failures, rejections and kill-switch changes, plus rotations, discovery adds and service errors. Simulated fills and raw target trades are excluded because they would flood the chat.
- Messages are paced at 1/sec with a 100-message queue. Overflow is dropped and counted in health.
- Without `TELEGRAM_BOT_TOKEN`/`TELEGRAM_CHAT_ID`, alerts only go to the log.

## Testing + replay
- `internal/pipeline` wires ingest, simulator, executor (paper, synchronous), scorer and discovery on an in-memory bus and store, driven by a replay source in event time. `cmd/replay` and the end-to-end test share it, so what is tested is what runs.
- The replay source honors subscriptions exactly like PumpPortal. It only delivers trades by subscribed wallets or on subscribed tokens, so auto-subscribe and the entry race are exercised (about 1/3 of fixture messages are filtered out).
- `fixtures/replay.jsonl` comes from `internal/fixture` (seed 42, 21 days, about 6k trades) with scripted wallets. The e2e test regenerates the same data in memory and asserts:
  - Good is promoted only after 14 days.
  - Lucky is blocked by the one-trade rule.
  - Fast (flips within 3s) loses at +2s.
  - Draw (starts live) gets demoted on drawdown.
  - Idle is auto-dropped.
  - Two early buyers on 5x tokens are discovered.
  - The executor copies only while a wallet is live.
  - sim fills = 3 x target trades.
- `RECORD_FILE=path` on ingest appends every live trade in the same JSONL format, so real sessions can be replayed later with `go run ./cmd/replay -fixture path -wallets wallets.txt`.
- The live trader is tested against fake PumpPortal and RPC HTTP servers: request shape, local signature verifies, confirm, balance-delta parsing, and 3 fresh rebuilds on on-chain failure. The PumpPortal websocket client is tested against a fake websocket server: one connection at a time, resubscribe after reconnect, handler can subscribe without deadlock.
- Discord was added (`DISCORD_WEBHOOK_URL`, a plain channel webhook, no bot). Every configured destination gets each alert. @mentions are disabled in messages.

## Spending guard
- PumpPortal bills per message received, duplicates included, so ingest meters every message before dedupe.
- `MSG_DAILY_BUDGET` (default 1000/day, about 0.001 SOL/day or roughly $4 CAD/month at most): when hit, ingest **closes the PumpPortal websocket** and keeps it closed until midnight UTC, then opens one fresh connection and re-sends every subscription. Closing the connection, rather than relying on unsubscribe messages, means the cap holds even if PumpPortal ignores or mishandles keyed `unsubscribeAccountTrade` (its docs don't show that form). A restart that finds today's budget already spent starts disconnected. 80% usage sends a warning alert. After a restart, today's count is restored from the DB, so restarting can't reset the budget.
- `WALLET_MAX_TRADES_PER_HOUR` (default 30): a tracked wallet over this in a rolling hour is set to `dropped` with reason "spam guard", unsubscribed, and alerted. It stays dropped until you re-add it from the dashboard.
- PumpPortal may deliver a few messages after an unsubscribe; those are still counted. The spam guard uses keyed unsubscribe for the one wallet. If that is ignored, the daily cap is still the backstop.
- The non-SOL check (`Classify`) runs on the stream's reader goroutine, after the price reads are scheduled, with a 1.5s timeout. It fails open, so a slow RPC can't stall ingest or delay the +2s read.

## Snapshot mode (default, `DATA_MODE=snapshot`)
- The stream design paid for every trade on every token a wallet touched, roughly $85+ CAD/month. Snapshot mode subscribes only to tracked wallets (`subscribeAccountTrade`) and reads prices from the chain for free.
- For each tracked trade on the bonding curve, the snapshotter reads the token's bonding curve account (`getMultipleAccounts`, `processed` commitment) at +2s, +10s and +60s. Each read is published on the trades stream as a `snapshot` trade carrying the reserves, stamped with the intended moment. The simulator and executor needed no changes.
- Tokens tracked wallets hold are re-read every `MARK_INTERVAL` (30s) in one batched call (up to 100 accounts each), for open-position marks and the executor's stop-loss. Ingest's existing watch/unwatch logic drives this through a `TokenWatcher` interface, so stream and snapshot share it.
- The curve address comes from PumpPortal's `bondingCurveKey`. If missing, it is derived as the PDA `["bonding-curve", mint]` of the pump program.
- A completed (migrated) curve is published with `pool=migrated`, so the simulator stops new buys and prices exits at the last curve state, as before.
- RPC is rate-limited (`RPC_RPS`, 8/s) and counted per UTC day. Over `RPC_DAILY_MAX` (30k), periodic marks pause; fill reads never do. Expected use is a few thousand calls a day, well within Helius free (1M/month).
- Accuracy: a read reflects the chain about 0.25s plus RPC latency after the intended moment. Stream mode instead used the last trade before the moment. Both are within the simulator's 3s grace window.
- Replay supports both modes. `-mode snapshot` delivers only tracked wallets' trades and answers curve reads from the recorded history. On the fixture it reaches the same promotions and demotions with 329 metered messages instead of 4,255.
- Discovery in snapshot mode: when a watched token reaches 5x (from our curve reads), the discovery job fetches the token's earliest trades from its bonding curve address. It walks back with `getSignaturesForAddress` (up to `DISCOVERY_MAX_PAGES` x 1000), decodes the oldest `DISCOVERY_MAX_TX` (400) transactions, and reads pump.fun's own `TradeEvent` from them. Events come from both "Program data:" logs and Anchor `emit_cpi` inner instructions, deduped. This is better than stream mode's view: "early" is now measured from launch, not from when we started watching.
- Discovery uses its own RPC client at a quarter of `RPC_RPS` and a separate daily cap (`DISCOVERY_RPC_DAILY_MAX`, 15000 calls; raised from 5000 when the cap was being hit by midday. Standard Helius calls cost 1 credit, so about 450k of the free 1M credits a month), so it can never starve ingest's price reads. A token whose fetch fails is retried on the next run.
- Tokens remember their bonding curve address (migration `002`).
- Unverified until it runs against mainnet: the `TradeEvent` byte layout (taken from pump.fun's IDL: mint, sol_amount, token_amount, is_buy, user, timestamp, virtual reserves) and the PDA derivation fallback. Both are only fallbacks or best-effort; a decode mismatch means discovery finds nothing, not wrong trades.

## Verified on mainnet (`go run ./cmd/livecheck`, October 2026)
- PumpPortal messages have the fields we parse (`signature, mint, traderPublicKey, txType, bondingCurveKey, vSolInBondingCurve, vTokensInBondingCurve, marketCapSol, pool`). Reserves are in SOL and UI tokens, and sit on the constant-product curve k = 30 x 1.073e9.
- Bonding curve PDA derivation matched PumpPortal's `bondingCurveKey` on 6/6 tokens.
- Curve account parsing matches the stream on SOL curves.
- `TradeEvent` decoding works. The event appears both as "Program data:" in the logs and as an emit_cpi inner instruction (tag e445a52e51cb9a1d); the two are deduped.
- **Non-SOL curves exist.** (Skipping them: superseded 2027-01-01.) pump.fun now launches tokens priced in another token. Their curve account has a non-zero quote mint at bytes [83:115], and "vSol" is not SOL. On the first tracked buy of a mint, ingest does one curve read (`Classify`, cached per mint) and tags these trades `pool=nonsol`. The simulator and executor skip them like migrated tokens. PumpPortal still reported vSol=30 for such a token, so the message alone cannot tell.
- **Transaction v1 exists.** RPC calls now request `maxSupportedTransactionVersion: 1`; with 0, those transactions error out. v1 has a different wire layout (version byte first), and our signer only handles legacy/v0. It refuses v1 with an error rather than mis-signing. If PumpPortal ever returns v1 transactions for trading, live sends fail safely and the signer needs v1 support.
- The public RPC rate-limits `getTransaction` (429s). Discovery needs a real RPC key such as Helius free.

## Paper / Live view
- Executor results are always tagged `paper` or `live`. The Executor page and the Overview's executor line show one mode at a time, through a toggle (`?mode=paper|live` on `/api/executor` and `/api/overview`). The default is the mode the executor is running in, so real-money totals (today's PnL, gap vs sim, equity) never include paper history. The trade log still lists every fill with its mode badge.

## Self-discovery from graduated tokens
- Discovery used to scan only tokens our tracked wallets touched, so with no wallets it found nothing. Ingest now also subscribes to PumpPortal's **free** `subscribeMigration` stream on its one existing connection (no second socket). It is free per the PumpPortal docs, and the spending guard does not count it.
- Every token that completes its bonding curve has run about 14.7x from launch (vSol 30 to ~115). Each migration is stored as a token with `first_price` = launch price and `max_price` = completion price, so "early" is judged against the real launch, not our first sighting.
- Discovery fetches the token's earliest curve transactions from Helius and runs the existing early-buyer / exited-well logic. A wallet that does this on `DISCOVERY_MIN_HITS` (2) tokens joins the bench.
- **Cost control.** Migrations arrive every minute or so, far more than the RPC budget can scan. Discovery scans newest first and stops at `DISCOVERY_RPC_DAILY_MAX`; the backlog is just skipped. A graduated token whose history is longer than `DISCOVERY_MAX_PAGES` (raised to 15 x 1000 signatures) is skipped without decoding, because its "earliest" trades would really be mid-life ones.
- **This can start PumpPortal charges on its own.** Discovered wallets go to the bench, and bench wallets are paper-tracked through metered `subscribeAccountTrade`. The daily message budget and per-wallet spam limit still cap it. Set `DISCOVERY_SEED_MIGRATIONS=false` to stop it.
- Unrecognized PumpPortal messages that carry a mint are logged once, so a changed migration format is visible.

## Alerts: three tiers instead of a ping per trade
- With 20+ wallets, per-trade alerts would be hundreds a day. Alerts are now tiered (`internal/alert/policy.go`):
  - **Instant:** executor position closed (paper or live, with our result, their result on the token and the wallet's 14d record), real-money fills, promotions to / demotions from live, budget hit, kill switch / daily loss limit (once a day), errors (same error at most every 3h, digits ignored). Capped at `ALERT_MAX_PER_HOUR`; anything held back is counted in the next roll-up.
  - **Roll-up:** every closed paper copy at `ALERT_SIM_DELAY` in one message per `ALERT_ROLLUP_EVERY` (default 1h), biggest result first, each line with wallet, token, our $ and %, their % and hold time. Nothing closed means no message. Built to fit Discord's 2000-character limit.
  - **Daily digest** at `ALERT_DIGEST_HOUR` in `ALERT_TZ`: 24h net, best/worst wallets, executor results, discoveries, drops, PumpPortal spend.
- No longer instant: paper executor buys, executor rejections, bench drops (spam guard, inactivity), discovery adds, the new-day notice.
- Roll-ups and the digest are built from the database for a time window, with the last window stored in `settings`, so container restarts neither lose nor repeat them. The first run starts at "now", so turning alerts on never dumps history. Stream events older than 1h (backlog after downtime) are not sent instantly.
- "Their return" comes from one shared function (`internal/compare`) used by both the dashboard and alerts.

## Spam guard pauses instead of dropping
- A wallet over `WALLET_MAX_TRADES_PER_HOUR` used to be dropped, which hid it from the Wallets page and lost track of it for good. It is now **paused**: status `paused` with the reason and resume time, still listed (orange "paused (spam)" badge), not subscribed so it costs nothing, and back on the bench after `WALLET_SPAM_PAUSE` (default 6h). The Resume button brings it back sooner. A live wallet that spams resumes to the bench, not live.
- Ingest only tracks `live` and `bench`; the pause expiry is checked on each wallet reload (every 30s).

## Wallet trades come from Helius, not PumpPortal (verified October 24 2026)
- **Problem found on mainnet:** PumpPortal's `subscribeAccountTrade` delivered trades placed through GMGN (program `GMgnVF…`), but **nothing** from trades placed through the `term9Y…` trading terminal, which most tracked wallets use. Over ~2 hours only one wallet (theo, GMGN) produced any data while the chain showed others trading.
- **Side-by-side probe (12 min, same wallets):** Helius `logsSubscribe` (`mentions: [wallet]`, commitment confirmed) delivered 14 trades for Johnson and dash with ~1s lag; PumpPortal delivered 0. Data volume was 0.34 MB (~7 credits), so a day is ~1k of the free plan's 1M credits/month. A spam-flooded wallet produced 42 notifications and no trades.
- **Now:** `WALLET_SOURCE=helius` (default) subscribes each tracked wallet over one Helius websocket. Trades are decoded from the pump program's own log events (failed txs and non-pump txs skipped; truncated logs fall back to `getTransaction`). Each trade's post-trade token balance is read with one `getTransaction` so partial sells copy correctly (logs don't carry it; without it every sell would look like a full exit). `HELIUS_WS_DAILY_MB` caps data per UTC day.
- **Per-wallet data cap (`HELIUS_WALLET_DAILY_MB`, default 10).** On day one the 150 MB cap was used up in about 85 minutes, and tracking stopped for every wallet. A 2-minute probe showed why: other copy-trading bots put a few wallets' addresses (theo, Jijo, Nyhrox, Kadenox) in thousands of mostly failed txs a minute (program BevFQ2..., error 0x3), and `logsSubscribe` bills each notification even though we drop it. `mentions` takes only one address and no program filter, so the noise can't be filtered server side. Instead each wallet's bytes are metered: a wallet over its cap is unsubscribed and set to `paused` with the reason shown, and it resumes at the next UTC midnight like the daily trade limit. Worst case the noisy wallets cost about 10 MB each per day, and the rest keep streaming.
- **Paused never means untracked (Helius).** The first version of the noise guard paused noisy wallets, and a paused wallet's sells were missed, leaving copies stuck open. Now a wallet over `HELIUS_WALLET_DAILY_MB` moves to a quiet feed: `accountSubscribe` on the wallet itself, which fires only when its SOL balance changes. The bot spam is other people's txs and never changes it (a 2-minute probe on the 4 noisy wallets: 0 notifications). Each notification is resolved with `getSignaturesForAddress` (filtered to successful txs in that slot) and `getTransaction`, so these trades arrive about 1s later and cost a few credits each. Quiet wallets are remembered in the `helius_quiet_wallets` setting and stay on the bench. With Helius the per-wallet trade limit and the message budget are off (they guarded a per-message bill), and any wallet still marked `paused` stays tracked and copied; the pause is only a label.
- PumpPortal keeps its single connection for the free migration (graduation) stream only, so it bills nothing; the message budget is disabled in this mode and the Health page shows Helius usage instead. `WALLET_SOURCE=pumpportal` restores the old behavior.
- **Decoder bug fixed alongside:** trading terminals emit their own Anchor `TradeEvent` with the same discriminator as pump's. Events are now accepted only from the pump program's log frame or its own emit_cpi inner instructions; before, the terminal's event decoded as a zero-SOL trade.
- Data before this change only contains GMGN-routed trades, so early scores and rankings were biased toward those wallets.

## Per-wallet limit is daily, not hourly
- The hourly limit (30 trades/hour) paused active traders during normal bursts (theo did 30 in his first hour). With wallet trades now free via Helius, the only cost per trade is one balance lookup, so the guard is a daily safety net instead: `WALLET_MAX_TRADES_PER_DAY` (default 1000). Over it, the wallet is paused until the next UTC midnight (8pm Eastern), stays visible, and resumes on its own.

## Hourly alert is a net summary, not a trade list
- The roll-up listed every closed copy. Kevin wants the high-level picture instead, so it is now a few lines: the period's net, closed count and win rate, the best and worst copy (wallet, $ and %), today's running total since local midnight (`ALERT_TZ`), and the top and bottom wallet today. It stays short no matter how many copies closed. Per-trade detail lives on the dashboard.

## PumpSwap (graduated tokens)

- **Problem.** When a pump.fun token graduates it moves to PumpSwap (program `pAMMBay6...`). The trade reader only decoded the bonding curve, so wallets' PumpSwap buys and sells were dropped as "not a pump.fun trade", and the price reader kept reading the frozen curve. Copies of graduated tokens never closed and were marked at the graduation price (7 of 12 open copies on 2026-10-25, showing +$237 that wasn't real).
- **Decoding.** `internal/pumpswap` decodes SellEvent/BuyEvent from "Program data:" logs (scoped to PumpSwap frames) or, when logs are truncated, from the emit_cpi inner instruction. The mint comes from the pool account (cached 10 min). Layouts were checked against real mainnet txs, saved as golden fixtures in `internal/pumpswap/testdata`.
- **Virtual SOL reserve.** Plain constant product on the vault balances did not fit real trades (a sell got 22% more SOL than x*y=k allowed). The pool account carries a virtual SOL reserve (u64 at offset 245, about 17.58 SOL); adding it to the SOL vault fits a real buy to 0.1%. It drifts slowly, so the price reader re-reads it on every read.
- **Pricing.** Graduated tokens are priced as `curve.State{AMM: true}`: same constant-product math, no completion limit, and `PUMPSWAP_FEE_PCT` (default 1.25%, the all-in fee observed on real trades: LP 0.02% + protocol 0.93% + creator) instead of the curve fee. The snapshot reader switches a token to its pool as soon as a curve read says complete, deriving the canonical pool address (`["pool", 0, pool-authority(mint), mint, WSOL]`), so it also works after a restart. Wallets' PumpSwap buys are now copied too.
- **Backfill.** The 19 copies stuck before this fix were closed at the state after each wallet's real sells (partial sells by fraction), using today's virtual reserve. Approximate, like earlier manual closes.
- **Exit check (`EXIT_CHECK_EVERY`, default 2m).** Some exits never show up as a trade by the wallet: Mel moved tokens to a terminal's account that sold them through Jupiter, and sells on exchanges we don't decode (Raydium, Meteora) look the same. Every 2 minutes ingest reads the wallet's token accounts (both token programs, one batched `getMultipleAccounts` per 50 open copies) for every open paper or live copy older than 2 minutes. If both are empty or closed, `getTokenAccountsByOwner` confirms across all its accounts, then a full-exit sell (`exit-check:` signature, shown as "exit found by balance check" in the trade log) goes through the normal trade path: paper copies close at the price 2/10/60s later, and a live copy sells. Each wallet+token is reported once per 30 minutes. The close is later than the real exit by up to 2 minutes.
- **Them vs us counts PumpSwap trades.** Their return used to skip anything off the bonding curve, so a wallet that sold after graduation looked like it still held (bust showed -77% on a token it sold for 4x). Missed trades from before the decoder (46 rows) were recovered from the chain into `target_trades`.

## Tracking audit (2026-10-25)

An on-chain scan of every tracked wallet's last 26 hours: every tx that changed its balance of a token it traded, classified, and checked against `target_trades`.

- **Bonding-curve trades: 279 of 279 recorded** since tracking recovered from the Helius cap (18:30 UTC). The ~550 misses earlier in the day were before the switch to Helius and during the cap outage.
- **PumpSwap trades: none missed since the decoder shipped.** About 1,250 curve and PumpSwap trades missed before it (outage + pre-decoder) were decoded from the chain with the same decoder and added to `target_trades`, so "Them" is complete. They were never copied, so they don't change our paper PnL; "Them vs us" compares only tokens both sides traded.
- **What wallets do that we don't copy, and how each is handled:**
  - *Tokens quoted in something other than SOL* (superseded 2027-01-01: now copied) (curves and pools priced in USD1 etc., often bought through Jupiter from SOL). Skipped as `nonsol`: our SOL math can't price them and PumpPortal's support is unverified. This is the largest skip reason at +2s (115 of ~280 buys). A missed opportunity, not a hidden loss, since we never hold them.
  - *Moving tokens between their own accounts* (theo, dash, Qtdegen hold one token in 2 accounts). Handled: a sell's remaining balance is read across all their accounts, so a partial sell isn't copied as a full exit.
  - *Selling through a terminal's account or an exchange we don't decode* (Mel via Jupiter, FLASHX/Raydium/Meteora routes). Handled for full exits by the 2-minute exit check. Partial sells this way are not copied (rare: none seen on a token we held).
  - *Tokens sent to them by others* (pump buys signed by someone else with the wallet as recipient, ~200 for slingoor, and 5-token spam transfers to bust). Not their trades; correctly ignored.
- **Bug found by the backfill: routing hops recorded as trades.** A swap routed token -> USDC -> SOL emits a PumpSwap event on the USDC/SOL pool too, which decoded as a "USDC trade" (73 in the backfill; none had reached live data yet, but the next one would have been copied). SOL-quoted PumpSwap events now count only on the token's canonical graduation pool.
- **Routing hops through pump tokens (supersedes the rule above as the main guard).** King-Solomon bought token B through a pool quoted in token A (SOL -> A -> B). A's own pool is canonical, so the A legs passed the check above and we copied an "A buy". Now a decoded trade only counts if the wallet's balance of that token moved by at least 1% of the trade size in that tx (`TokenDelta` from the balance lookup every trade already makes); otherwise it is logged as a routing hop and dropped. A sweep found 16 such rows (5 wallets); they and the 12 copies they opened or mis-sized were removed. slingoor's H74CYm and Ce2gx9 copies were real buys but mispriced (next item), so they were deleted rather than repriced.
- **Pools with an all-ones virtual reserve.** Some PumpSwap pools hold 0xFF..FF in the virtual reserve field (-1 as a signed number) and read 0 later; read as unsigned it added 18 billion SOL to the price, and copies "bought" a fraction of one token for $25. The field is now read as signed and anything negative counts as 0. 26 trade rows and 7 price rows were corrected; the 7 copies bought at that price were removed.
- **Stale balance reads on sells.** The multi-account sell fix read the wallet's total a second after the trade, and the RPC sometimes still showed the sold account's pre-sell balance (two CXVJew sells were copied as 25% instead of 33%). Now the tx itself is the truth for the accounts it touched, and only accounts it did not touch are added from the live read. Checked on the real CXVJew sell: 23.17M left, matching the tx.
- **Costs.** A real curve buy cost 2.75% beyond the curve's SOL. Paper copies now pay the curve fee plus PumpPortal's 0.5% local-trade fee (`PUMPPORTAL_LOCAL_FEE_PCT`) on every buy and sell, like live. The one-time token account rent (~0.002 SOL, refunded when the account is closed) is not modelled.
- **Columns.** Wallet totals, wins and closed counts were recomputed from raw `sim_positions` and matched the API for every wallet; the overview's open total equals the sum of open marks. "Trades 24h" excludes the exit check's synthetic sells.

## Sell now (take profit) is on the auto-trader, not on paper copies

- Kevin asked to be able to close a profitable open copy early. Paper copies are the ruler for scores, ranks and Them vs us: they must follow the wallet exactly, or the ranking would measure our timing instead of the wallet's. So manual sells exist only for the auto-trader's positions (paper or live), the ones that would hold real money.
- The Auto-trader page shows each open position's value if sold now (after fees and price impact) and has **Sell half** and **Sell all**, each with a confirm. The API never trades: it checks the position is open and puts a `sell_position` command on the `commands` Redis stream; the executor sells through its normal sell path (`reason: manual`), so live stays gated by `LIVE_TRADING` and the fill shows in Orders. Requests older than a minute are ignored, so a restart can't replay one at a stale price.
- After a half sell the rest keeps following the wallet: its next sell is sized off what is left. A full manual sell blocks copy sells while it runs, like a stop-loss. Selling a closed position is refused.
- Not built yet: an automatic take-profit rule (say, sell half at 3x) simulated next to the exact copies, to see whether it beats following the wallet.

## Live trading dry run (2026-10-29)

- **`go run ./cmd/tradecheck` checks the live path without spending.** It asks for the exact buy and sell transactions the executor would send, signs them with our key like the executor does, and has the RPC node simulate them (`simulateTransaction`); nothing is sent. With no `TRADER_PRIVATE_KEY` it uses a throwaway key that is never saved or funded, so our own buy stops at "no SOL" after the signature check. To check the trade itself, the same buy and a 100% sell are built for a tracked wallet that has SOL and holds the token, and must simulate cleanly. It also reads one of that wallet's real buys the way the executor reads its own fills. It runs on one bonding-curve token and one graduated token. Rerun it after funding the key: then our own buy must succeed too.
- **Bug it found: PumpPortal can't buy freshly graduated tokens.** Its PumpSwap buy ignores the pool's virtual SOL reserve (about 17.6 SOL, the same field our pricing needed), so it asks for 2-10x more tokens than the SOL buys, and the 15% slippage cap makes the buy fail on-chain (`ExceededSlippage`). 6 of 8 graduated tokens we held failed; only pools with 100+ real SOL passed. Paper copies assumed these fills worked. Buys and sells on the bonding curve, and sells on PumpSwap, are fine.
- **Fix: buys on graduated tokens are built with Jupiter** (`JUPITER_URL`, default the free `lite-api.jup.ag/swap/v1`, no key), which routes through the same PumpSwap pool and prices it correctly; every one of those buys then simulates cleanly. Same slippage cap, priority fee capped at `EXEC_PRIORITY_FEE_SOL`. Everything else stays on PumpPortal. Jupiter transactions go through our RPC even when Jito is on, because they carry no tip. Set `JUPITER_URL=` to go back to PumpPortal for everything.
- **Wallet page "Them vs us" used only the last 200 trades (fixed 2026-10-29).** For a busy wallet a token's early buys fell off that page while its later sells stayed, so the wallet's own return looked huge (Swan's k1WWS9 showed +697% on 0.24 SOL instead of +60% on 5.38 SOL; his average showed +40% instead of +9%). It now reads every trade in the last 30 days, like the positions it is compared with. The Wallets table was not affected (it already read the whole window).

## Wallets come from the leaderboard, constantly (2026-11-03)

- **Why:** the drop rule (-$50 over 15+ copies) had removed 32 of 34 wallets, and discovery added 11 in 10 days (10 later dropped), so only 2 were left. Nothing refilled the pool.
- **Source:** Kolscan's leaderboard page (free, no key). It embeds ~540 traders, ~85 with 1/7/30-day profit and win/loss counts. GMGN and pump.fun block scripts; Birdeye and Dune need keys. Nobody publishes a free top-1000; a paid source can plug in later through the same `Leader` list.
- **Refill:** every `LEADERBOARD_EVERY` (3h) the discovery service fetches the page and, if fewer than `WATCH_TARGET` (50) wallets are watched, adds untried traders to the bench: profitable on the board first, by win rate (smoothed toward 50% so 16-0 doesn't beat 555-76), then profit, then traders listed without stats. As the drop rule removes losers, the next run replaces them, so the pool keeps turning over. First run added 48. Since 2027-01-01 they must pass a screen first (docs/qualification.md, "Joining the bench"), so the bench can stay below target.
- **Retries:** a dropped wallet comes back once it was dropped 30+ days ago and is profitable on the board again. 30 days, not 14, because the drop rule reads the 30-day score and would drop it again on the old losses. A re-added wallet also gets a fresh 7 days before the inactivity drop (it counts from when it re-joined the bench).
- **Budget:** discovery's own lookups cut from 15k to 5k a day (`DISCOVERY_RPC_DAILY_MAX`) to leave room for 50 tracked wallets on the free Helius plan. `RPC_DAILY_MAX` still pauses price marks (never fills) if tracking runs over.
- **Caveat:** Kolscan lists well-known traders, who are copied by many bots that act faster than our 2 seconds. Their copyability may be worse than their leaderboard numbers; the paper copies measure exactly that.

## P&L calendar: copying only the best, us vs them

- **What a day shows:** what copying only our best wallets would have made, not everyone (every wallet together is red almost every day). Each day has **us** (our $25 copies at the chosen delay, after fees) and **them** (the same trades for the wallet itself, scaled to our size: their return on the token times our cost). Counted on the day each copy closed, Eastern time. Clicking a day lists the wallets copied, their result vs ours, and each token.
- **Picks, no hindsight:** each morning the top N (3 or 5) wallets are picked from copies that had closed in the previous 14 days: at least 5 closed copies, median hold of a minute or more, ranked by copy profit without the wallet's single best trade. Only copies opened that day by a picked wallet count. Picking from today's ranking and replaying the past would look great and mean nothing.
- **Only wallets making us money (default on):** a wallet is picked only if that ranking number is above 0. On days nobody qualifies we copy nobody, so the day is $0. With this on, no wallet has qualified yet (Nov 3), so the strategy sat out every day; copying the top 3 anyway (switch off) would have made -$547 over the same days. "Everyone" and one-wallet views are still there.
- **Snipers are never picked:** 5KhMUK held a median 6 seconds; 2 seconds late our buys averaged 41% above his, so his "them" was +$146 on a token where we made +$31. Not copyable at our speed.
- API: `GET /api/calendar?delay=&n=3|5&strict=0|1&pick=all&wallet=&date=`.

## P&L calendar: "Best traders" is the default view (2026-11-05)

Kevin wanted the calendar to show closed profit from our best traders each day, with a tab per trader when clicking a day.
- "Best traders" = every wallet whose copies that closed in the last 14 days made us money (closed only, no minimum count). The same set applies to every day, so older days use today's knowledge. The page says so. The no-hindsight Top 3 / Top 5 morning picks stay as other options.
- A day shows only copies that closed that day. Open copies count on the day they close.
- Clicking a day shows one tab per trader with closes that day, ranked by our result, #1 open first.

## Two live wallets buying the same token (2026-11-09)

Copies are kept per wallet and token, so two live wallets buying the same token gives us two copies in one token balance. Sells used to send "X% of our balance", which would also sell the other wallet's copy. Now, when another copy holds the same token, a sell sends that copy's exact token count (rounded down to 6 decimals). The last copy left still sells 100%, so no dust is left. tradecheck dry-runs an exact-count sell on both pools; it passes.

## "Them" skips tokens they held before we tracked them (2026-11-11)

A wallet that already held a bag, made a dust buy, then sold the bag read as +10,000,000% (3BLj on 4yxnt3: 238 tokens bought, 29M sold), which put the Everyone calendar's "them" at $2.6M. compare.Build now skips a token when they sold more than 5% beyond what we saw them buy, the same as tokens bought before tracking.

## Alerts: one hourly message (2026-11-12)

Kevin asked for alerts that only say P&L this hour, P&L today, then trade notes.
- The message is built from the executor's copies of live wallets (paper now, real money later), not from paper copies of all ~50 tracked wallets. That is what we'd actually trade.
- Header shows [PAPER] or [LIVE]. Each trade note: wallet, token, our result, their result on the token, hold time. Quiet hours send nothing. Long hours are cut at Discord's limit with "...and N more".
- Removed: per-close pings, the daily digest, the startup message, error alerts, promotion/demotion alerts, budget alerts. Kept: kill switch and daily loss limit, since they mean trading stopped.

## Rotation: manual live picks hold a day, demoted wallets cool down a day (2026-11-12)

Dior was demoted 3.5h after "Make live" (score dipped to -0.50), and Swan flipped live/bench 9 times in one day with its score hovering at 0.
- A wallet set live by hand is not demoted for 24h, unless its drawdown reaches MAX_DRAWDOWN.
- A demoted wallet is not auto-promoted again for 24h.
- A manual pick can go over LIVE_MAX; rotation only fills free slots.

## Going live: pilot first
Paper and the +2s sim agree within about $1 on the same trades (nad +$29.78 paper vs +$30.69 sim over 19 trades), but that is one model agreeing with another. Real landing delay, failed txs, sandwiching, token account rent and SOL/USD are unmodeled, and the go/no-go bar (2-3 wallets positive 2+ weeks) isn't met yet. So the plan is a small pilot: one manual wallet, LIVE_MAX=0 so rotation can't put an auto-picked wallet on real money, $10 size, 2 open max, $50 daily loss limit (raised from $20 on Nov 18), ~$80 in the wallet, judged on gap vs sim and failed tx rate after ~30 round trips.

## Late buys cancel themselves (EXEC_BUY_MAX_LAG, default 10s)
A Solana tx can't be recalled once sent; it can land any time until its blockhash is 150 blocks old (60-90s). A copy buy landing that late buys at a price unrelated to theirs. So a buy gets a deadline (their trade + EXEC_BUY_MAX_LAG): it isn't sent or retried past it, and it is signed with an older blockhash (getSlot + getBlock, fetched while PumpPortal builds the tx) chosen so the tx expires at the deadline. It lands in time or never. Measured on mainnet: asked for 3.2s of life, the blockhash stopped working after 2.1-3.2s, never later. Sells have no deadline: we always want out.

## Jito bundle falls back to a normal tx
With JITO_TIP_SOL set, PumpPortal's bundle endpoint returns 400 ("isCashbackCoin") for sells of bonding-curve tokens (Nov 2026); buys and PumpSwap sells work. A bundle it won't build is rebuilt as a normal tx and sent through our RPC, so exits never depend on Jito.

## Daily loss limit: counts open copies, holds for the day, survives restarts
Today's result is realized P&L plus open copies marked at the latest price (proceeds so far + tokens x price - cost), so a copy that is down a lot counts before it closes. The day is ALERT_TZ midnight (Eastern), the same "today" as the alerts and the Executor page; it was UTC midnight. Once the limit is hit, new buys stop until midnight even if prices recover, the stop is saved in settings so a restart keeps it, and one alert goes out per day. Open copies keep following the wallet's sells and the stop loss; we don't dump them. At $10 a trade, nad's worst intraday low in November was about -$38, so $50 is a disaster stop, not a daily-noise stop. At $25 a trade it should be about $100-120: nad went -$71 on Nov 13 before ending +$30.

## Other go-live fixes (Nov 18)
- Sells are copied whatever the wallet's status, and ingest keeps watching a wallet while we hold a copy of it. Before, a demotion mid-position stopped us copying the exit.
- A sell that arrives while our buy is still landing waits for the buy on the same worker, then sells what it got (nad sold within 10s of buying 17 times).
- Live mode checks the wallet's SOL every minute. Below one buy plus the fees to exit everything open, buys pause and an alert goes out; sells continue.
- A buy with a deadline is not sent at all if the short-lived blockhash can't be fetched.
- Don't restart the executor while a live buy is in flight: a buy that lands after the restart isn't recorded, and the tokens would sit in the wallet untracked.

## First live buys didn't land (Nov 18)
- The first three live buys (nad, same token, 13:25 to 13:32) were sent 0.35s after nad's trade as Jito bundles (0.0001 SOL tip, above the 75th percentile of landed tips) and never landed. Nothing was spent. A dropped bundle gives no error, and we hadn't kept the bundle id, so Jito's reason is unknown.
- Buys now go as normal transactions through our RPC with the 0.0005 SOL priority fee (`JITO_TIP_SOL=0`), the same path sells already use.
- Our RPC send uses `maxRetries: 0`, so a tx was passed on once and never again. The trader now re-sends the same signed tx every second until it lands or its blockhash expires. It is the same signature, so it can't fill twice.
- If Jito is turned back on, a bundle's tx is also sent through our RPC, and an unlanded bundle's Jito status ("Failed", "Invalid"...) goes into the order's error. Failed orders now keep their signature so they can be looked up on-chain.

## Sells right after a token migrates (Nov 18)
- A copy bought on the bonding curve (7qgvmE) migrated to PumpSwap seconds before nad sold. PumpPortal's `pool: "auto"` kept building a bonding-curve sell, which failed on-chain with 6005 (curve complete) on all 3 tries, twice. We held the token until a manual sell.
- Sells of a token whose last known trade was on PumpSwap now ask PumpPortal for `pool: "pump-amm"`. When the executor has no PumpSwap state for the token (e.g. right after a restart), it checks the stored token pool before selling.
- A sell that fails (all its tries) is now tried again every 10s, as a fresh order on the copy's worker, until the copy closes or 5 minutes pass (`Executor.SellRetryEvery` / `SellRetryFor`). Each retry starts only after the previous order failed on-chain or its blockhash expired, so it can't sell twice. No retry when the tx may have landed ("confirmed but could not read fill", "confirmation timed out"). The failed-sell alert still fires (deduped per token for 15 minutes); after 5 minutes the 30-minute exit check and the stop loss remain.

## Other coins page: nad on coins we skip (Nov 19)
Superseded 2027-01-01: page removed, see the end.

- New page `/other-coins` (API `GET /api/other-coins`, default the live wallets) shows how nad does on pump.fun coins priced in a token other than SOL (pool `nonsol`). It reads target_trades only and feeds nothing else: not the overview, calendar, exec totals, sims or alerts.
- It is nad's own fill-to-fill result, not a copy. We have almost no other trades on these coins (14 of 68 have any, about one row each), so there's no price after their buy to simulate a delayed copy. The page says so, and that SOL copies usually do a bit worse than nad.
- `sol_amount` on these trades is an amount of the quote token, with unknown scale. So the math is per coin: a round runs from the first buy until holdings (by token amount) are about zero (under 1% of the peak), its return is sells got / buys paid - 1, and money is shown as "$ per $10 copy" (percent x 10). Raw amounts are never added across coins.
- Bonding-curve trades on these coins store a quote amount of 0 (the curve event has no SOL amount). Coins with only those are left out as "no price recorded" (30 coins); coins mixing them with PumpSwap trades are flagged "mixed units" (7) and left out. We checked that curve reserves alone could estimate a percent (it works exactly on SOL curves), but about 4% of recent SOL curve trades show k changing, and we can't check it on non-SOL curves, so we don't guess.
- A round that starts with tokens bought before we tracked nad (balance above the buy) or sells more than we saw bought is left out, as are sells with no recorded buy.
- First numbers (Nov 19): 35 rounds on 30 coins, 34% won, -$20.50 per $10 total, -$34.99 without the best round (+$14.49). So far nad does not make money on these coins.

## Quote amounts on non-SOL curve trades (Nov 19)
Partly superseded 2027-01-01: the event layout still holds, amounts are now stored in SOL, `cmd/backfillquote` is gone.

- pump.fun's TradeEvent grew a tail (2026). After `ix_name` (u32 length + bytes at offset 250) come 37 bytes we skip, then the quote mint, quote_amount, virtual_quote_reserves and real_quote_reserves. On non-SOL curves `sol_amount` and SOL reserves are 0 and the size is in quote_amount; on SOL curves quote_amount equals sol_amount and the quote mint is zero. Checked on 12 real txs (sell, buy_exact_quote_in, multi_hop_swap) against vault balance changes and fees.
- Stream trades on pool `nonsol` now store quote_amount in `sol_amount`, as raw units / 1e9 whatever the token's decimals. That is the scale PumpSwap trades already used (`pumpswap.Event.Quote`), so a coin's curve and AMM trades compare. Pool, VSol and MarketCapSol stay as before, so sim, executor and snapshot still skip these coins.
- Consumers of `sol_amount`: compare, sim and exec already skip unpriced pools. Discovery did not, and 457 nonsol tokens have a first price, so it now drops non-priced trades before looking for hits. The dashboard's trade tables show "-" instead of a SOL amount on nonsol rows.
- `cmd/backfillquote` re-reads nad's stored nonsol curve trades still at 0 and fills them in (88 target_trades rows, 88 token_trades rows). It only touches rows at 0, so it can be run again after ingest restarts to catch trades recorded in between.
- Other coins: the "mixed units" bar between curve and AMM median prices went from 3x to 10x. Units now agree by construction, and D4dpAs moved 4.3x across graduation in 4 minutes. A real unit mismatch would be ~1000x.
- New numbers (Nov 19): 75 rounds on 67 coins, 39% won, +$64.69 per $10 total, +$19.19 without the best round (+$45.50). 6 coins not counted, all sells with no recorded buy. Earlier -$20.50 was only the 35 rounds that had AMM prices.

## Watching a wallet without copying it (Nov 20)
Kevin wanted to watch Zyaf's volume without copying it live. Bench wallets are paper-tracked already, but rotation drops them after 7 idle days, on a bad 30-day result, or when the bench is over its cap, and Zyaf had a 7-day gap (Nov 11 to 18). KEEP_WALLETS lists bench wallets that Prune skips. It never makes a wallet live: that stays manual (LIVE_MAX=0 turns off auto-promotion).

## Skip nad's tiny buys (Nov 22)
nad sometimes buys 0.01 SOL (pings or tests) and we copied each at the full $10: GXnTGD lost $0.75 that way. On paper, nad's buys under 0.05 SOL lost 3 of 3; the profit is in the 0.5 SOL+ buys. MIN_TARGET_BUY_SOL (default 0.05) makes the live trader skip smaller buys. Kevin asked for 0.1, but nad's 0.098 SOL re-buy on A3skRG made +$2.72, so 0.05 keeps those and still skips the 0.01 pings. Paper copies are unchanged so the comparison stays like for like.

## SOL price at startup (Nov 22)
nad bought 0.5s after an executor restart, before the first CoinGecko fetch, so the buy was sized at the $150 fallback: 0.0667 SOL (about $4.70) instead of $10. price.New now fetches once (3 tries) before returning, and the .env fallback is set near the real price (70). The open position's sol_usd was corrected to 69.95 by hand.

## Paper copies on other coins with Jupiter quotes (Nov 22)
Superseded 2027-01-01: `nonsolsim` removed, see the end.

- The Other coins page only showed nad's own fill-to-fill result. We have almost no other trades on these coins, so the SOL sim's curve replay can't price a delayed copy. Jupiter's free quote API can: it routes SOL into these coins (e.g. "Meteora DLMM > Pump.fun", "Raydium CLMM > Pump.fun Amm"), and its quote already includes pool fees and price impact.
- New service `nonsolsim` (cmd/nonsolsim, internal/nonsolsim) with its own consumer group on the trades stream. On a buy by a live wallet, a KEEP_WALLETS wallet or a NONSOL_WALLETS wallet (default nad, copied whatever its status: rotation moved nad to bench on Nov 23 and nobody was live) on a pool `nonsol` coin, it waits until 3s after their trade (when our live buys land, ~2.5-3s) and quotes $10 of SOL into the coin (slippage 10%). On each of their sells it waits 1.5s (our live sell delay) and quotes the same share of our tokens (sim.SellFraction) back to SOL. 0.0005 SOL priority + base fee is taken off per swap. Live buys on graduated coins already go through Jupiter, so no PumpPortal fee.
- One open copy per wallet+coin, fixed size, like the SOL sim. Their later buys are ignored while it is open. A buy Jupiter can't route (TOKEN_NOT_TRADABLE, NO_ROUTES_FOUND) is saved as skipped with the reason, and more buys of that coin are ignored until they sell out. Buys seen more than 20s late are not copied.
- MIN_TARGET_BUY_SOL doesn't apply: `sol_amount` on these trades is in the quote token, not SOL.
- A sell quote that fails keeps the tokens and is retried on their next sell or on the 5-minute mark. Every 5 minutes open copies get a sell quote for what they hold (shown as "open now").
- No stop loss in v1. Token account rent is not counted (it comes back when the account closes). Quotes are not fills: no failed txs, no sandwiching, and Jupiter's price can be a bit better than what lands.
- Own table `nonsol_copies` (migration 003), not sim_positions, and no events emitted, so SOL stats, scores, rotation, calendar, overview and alerts can't see these copies. Shown only on Other coins (`GET /api/other-coins/copies`).
- Quotes are rate limited to about 2.5 per second across the service, with one retry on 429. Quotes run on a worker per wallet+coin, so a sell waits for a buy still waiting on its 3s.

## Executor recovery and pauses (supersedes the five-minute retry policy)

The executor saves orders before sending. On restart it checks unresolved transactions
before applying fills. Failed sells remain queued with backoff up to one hour between
attempts. An unexplained order or a wallet mismatch blocks new buys. Use one executor
per database. Paper and live share the kill switch, so a paper drawdown can leave it on.
The peak starts from current results and advances on closed copies. A manual promotion
can override qualification. Review outstanding orders and actual holdings before
enabling live execution. Paper mode cannot manage live holdings.

## Every coin in one system (2027-01-01)
- **Coins priced in another token are ordinary coins.** Amounts and reserves become SOL when a trade is read (`internal/quote`, rates from Jupiter, table `quote_tokens`, migration 010). They are paper-copied, scored and ranked with the rest. `QUOTE_HOP_PCT` (0.5) is the extra swap cost on each buy and sell. Pool `nonsol` now only means there was no rate.
- The auto-trader buys and sells them through Jupiter, because PumpPortal can't be trusted to trade SOL for them.
- Removed: `cmd/nonsolsim`, `cmd/backfillquote`, `NONSOL_WALLETS`, the Other coins page (`/other-coins` goes to the trade log) and the "moved to non-SOL coins" drift rule. Table `nonsol_copies` stays but nothing uses it.
- **Placeholder amounts.** pump.fun writes the largest uint64 as `quote_amount` on some sells. The amount is then worked out from the reserves after the trade (constant product).
- **DFlow.** Trades through the DFlow router name DFlow's own account as the user. They are credited to the transaction's signer. The logs don't show the signer, so these trades need a transaction lookup.
- **New wallets are screened** before they join the bench (`internal/screen`, `internal/jobs/gate.go`, `SCREEN_DAILY_CREDITS`). `cmd/screen` ranks a list of candidates the same way.
- **"If you copied only them"** orders the Wallets page and decides who joins. It never makes a wallet live. Rules and limits are in [qualification.md](qualification.md).
- **Rates:** refreshed after 2 minutes and never used after 30. A token that loses its last Jupiter route has no rate at once, so a copy can't sell it at its old price. Tokens that cost over 1.5% to swap into are not priced. Checked on 2027-01-01 against Jupiter on 49 coins in 22 tokens: round trips came out a median 1% worse than real quotes.
