# copytrade

A research tool for copy trading pump.fun coins on Solana. It watches about 50 traders, copies their trades on paper, and measures **copyability**: what we would really get by copying each one 2, 10 or 60 seconds late, after fees and price impact.

A trader can make money while their copiers lose it. This project tries to find out which ones, if any, are worth following before real money is used.

![Overview page: estimated result of copying each trader, and open paper copies](docs/screenshots/overview.png)

## Status (January 1, 2027)

- **Paper mode. Real trading is off** (`LIVE_TRADING=false`), and no trader is live.
- **No trader has passed the checks for going live.** They need at least 14 days of paper copies and a 7-day test on new ones.
- Of 46 traders watched, an estimate calls 3 "Promising". None of the 3 has a single paper copy yet, so nothing confirms it. 29 lose money, 11 can't be followed, 2 relied on one lucky coin, 1 has too little data.
- Our tests found little sign that past winners keep winning. See [Limits](docs/qualification.md#limits).

Nothing here promises a profit. By our own estimate, copying most of these traders loses money.

## What you see

**Wallets** ranks traders by what copying only them would have made. This is an estimate, not a result.

![Wallets page: traders ranked by the copy estimate, with a verdict for each](docs/screenshots/wallets.png)

**One trader.** This one made 122 SOL in 30 days before fees. Copying them would have lost about $4,600.

![Wallet page: the trader made money, copying them would have lost money](docs/screenshots/wallet.png)

**Trade log.** Every trade we saw, in SOL, also for coins priced in another token.

![Trade log: one trader's trades, some on coins priced in SPCX](docs/screenshots/trades.png)

**On a phone.**

<img src="docs/screenshots/phone.png" alt="Overview page on a phone" width="300">

There are also pages for paper profit by day, past results of any trader, discovery, the auto-trader (safety limits and kill switch) and health.

## How it works

1. **Find traders.** Two sources: wallets that bought early and sold well on 2 or more coins that went 5x, and the Kolscan leaderboard.
2. **Screen them.** Before a new wallet joins, we read its recent trades from the chain and replay them as if we had copied only that wallet. It must make money, also without its best coin, on at least 14 days of trades. `SCREEN_DAILY_CREDITS` caps the cost. Wallets you add by hand skip this.
3. **Copy on paper.** Each trade is copied at +2s, +10s and +60s with $25, after all fees.
4. **Score them.** Every 5 minutes, over 14 and 30 days.
5. **Go live.** Only after the paper record and a 7-day test on new copies both hold up. You can also pick a wallet by hand, which skips the checks. A live wallet that starts losing is demoted.

**If you copied only them.** The estimate behind the Wallets page. It replays a trader's last 30 days at $25 a coin, with a worse price for being late and all fees. Coins they never sold count as $0. It decides the order of the page and who joins, never who goes live.

**Coins priced in another token.** Most pump.fun coins are priced in SOL, some in tokens like NVDAx, TSLAx or USDC. We turn those amounts into SOL when a trade is read, with a rate measured on Jupiter, and then treat the coin like any other. Paper copies pay an extra `QUOTE_HOP_PCT` (0.5%) on each buy and sell for the extra swap. The auto-trader buys and sells these coins through Jupiter. If there is no rate, the trade is kept but not copied.

Rules in full: [qualification](docs/qualification.md), [simulation](docs/simulation.md), [decisions](docs/DECISIONS.md), [plan](docs/PLAN.md).

## Architecture

Go services, Postgres for storage, Redis Streams as the event bus, and a Next.js dashboard.

```
   Helius logsSubscribe: tracked wallets          Solana RPC (Helius free tier)
   PumpPortal websocket (ONE connection):         price reads at +2/+10/+60s
   graduated tokens, free                         and every 30s for held tokens
                              |                         |
                        +-----v------+  <---------------+
                        |   ingest   |----> RECORD_FILE (optional JSONL, replayable)
                        |            |<---- Jupiter: SOL rate of other quote tokens
                        +-----+------+
             persist raw      |      publish
        +---------------------+----------------------+
        |                                            |
        v                                  Redis Stream "trades"
  +-----------+                         /             |            \
  | Postgres  |<---------------- simulator        executor        (more consumers
  |           |   sim_trades     +2/+10/+60s       paper | live     later: shards,
  |  wallets  |   sim_positions  $25 copies        PumpPortal or    strategies)
  |  trades   |                                    Jupiter swaps
  |  scores   |<---- scorer (5 min): 14/30d scores, live/bench rotation
  |  ...      |<---- discovery (10 min): 5x tokens -> early buyers -> screen -> bench
  +-----+-----+
        |                    Redis Stream "events" (fills, rotations, errors)
        |                         |                       |
   +----v----+   SSE + REST  +----v----+            +-----v----+
   |   api   |<--------------| (hub)   |            | alerter  |--> Discord / Telegram
   +----+----+               +---------+            +----------+
        |
   +----v------+
   | dashboard |  http://localhost:3000
   +-----------+
```

Each service is its own process with its own consumer group. `internal/source.Source` is the seam for another data source.

- **Wallet trades** come from Helius `logsSubscribe`, about 1 second after they happen (`WALLET_SOURCE=helius`). It sees trades from every terminal. A wallet over `HELIUS_WALLET_DAILY_MB` a day moves to a low-data feed and stays tracked. Trades sent through the DFlow router name DFlow's account, so we credit them to the wallet that signed.
- **Prices** are read from each coin's bonding curve or PumpSwap pool (`DATA_MODE=snapshot`). `DATA_MODE=stream` needs `WALLET_SOURCE=pumpportal`. It pays for every trade on every coin your wallets hold, which costs 10 to 50 times more.
- **Alerts** go to Discord or Telegram: one message an hour about the auto-trader's copies, plus safety problems at once.

### Commands for research

| Command | What it does |
|---|---|
| `go run ./cmd/screen list.csv` | Ranks a list of candidate wallets by the copy estimate. Drops useless ones early. |
| `go run ./cmd/wallethistory -bulk` | Reads tracked wallets' past trades from the chain. |
| `go run ./cmd/livecheck` | Checks the data formats on mainnet. No key needed. |
| `go run ./cmd/tradecheck` | Builds and simulates real orders. Sends nothing. |

`screen` and `wallethistory -bulk` spend Helius credits. Both take `-max-credits`.

## What it costs to run

With the default settings:

| Item | Cost |
|---|---|
| Helius free tier (1M credits a month) | $0 |
| PumpPortal graduated-token feed | $0 |
| Jupiter quotes | $0 |

Daily caps hold down Helius use: `RPC_DAILY_MAX` (30,000), `DISCOVERY_RPC_DAILY_MAX` (5,000), `SCREEN_DAILY_CREDITS` (3,000) and `HELIUS_WS_DAILY_MB` (300). If all were hit every day, you would go over the free tier.

With `WALLET_SOURCE=pumpportal`, messages cost 0.01 SOL per 10,000. `MSG_DAILY_BUDGET` (1,000 a day) pauses ordinary subscriptions until midnight UTC, and `WALLET_MAX_TRADES_PER_DAY` pauses a busy wallet. Real holdings keep their price checks, so they can go over the budget.

## Try it now, no keys and no Docker

Everything runs in-process on 21 days of scripted fixture data:

```bash
export PATH="$HOME/sdk/go/bin:$PATH"     # Go was installed here (see Prereqs)
go test ./...                             # unit + end-to-end tests
go run ./cmd/replay                       # replay fixtures, print the leaderboard + rotations
go run ./cmd/replay -serve :8080          # ...then keep serving the API on that data
cd dashboard && npm install && API_URL=http://localhost:8080 npm run dev   # http://localhost:3000
```

The fixture has a good wallet (promoted after 14 days), a lucky one-trade wallet (blocked), a fast flipper (loses at +2s), a live wallet that hits -25% drawdown (demoted), an idle wallet (dropped), and two early buyers on 5x tokens (discovered). The executor paper-trades whatever is live.

## Prereqs (macOS)

1. **Accept the Xcode license** (needs your password). Homebrew and `make` are blocked until you do:
   `sudo xcodebuild -license accept`
2. **Go** is installed at `~/sdk/go` (official 1.27.3 tarball, since brew was blocked). The PATH line was added to `~/.zprofile`; open a new terminal or `source ~/.zprofile`.
3. **Docker Desktop** was copied to `/Applications/Docker.app`. Open it once and approve its setup prompts (privileged helper, license). Then `docker compose version` should work.
4. Node 23 is already installed (dashboard).

## Run locally with Docker

```bash
cp .env.example .env              # then fill keys, see KEYS NEEDED below
cp wallets.example.txt wallets.txt  # then put real wallets in it, one per line
make up                           # or: docker compose up -d --build
make logs                         # or: docker compose logs -f --tail=100
open http://localhost:3000
make down
```

Other targets: `make test`, `make migrate` (migrate + seed wallets.txt against `DATABASE_URL`), `make replay`, `make replay-db` (replay into Postgres so the dashboard shows it; **wipes the DB**), `make fixtures`, `make dev-deps` (only Postgres + Redis in Docker, run Go services with `go run ./cmd/<name>`), `make dashboard-dev`.

Services: `migrate` (one-shot), `ingest`, `simulator`, `scorer`, `discovery`, `executor`, `alerter`, `api` (:8080), `dashboard` (:3000), `postgres` (:5432), `redis` (:6379). All ports bind to 127.0.0.1.

To add or remove wallets later, use the dashboard (Wallets page) or edit `wallets.txt` and run `docker compose run --rm migrate`. Seeding only adds wallets; it never changes the status of existing ones.

To record real data for later replays, set `RECORD_FILE=/app/fixtures/recorded.jsonl` for `ingest` and mount `./fixtures`. Then run `go run ./cmd/replay -fixture fixtures/recorded.jsonl -wallets wallets.txt`.

### Paper mode

`make paper` recreates the stack with real orders turned off in the executor, API and alerts, whatever `.env` says. It keeps the database and the wallet list.

Changing `.env` alone does not change a running container, and Docker can restart old containers with their old settings. Check for an old live executor before you reconnect. Paper mode does not manage or sell real holdings.

## Run on a VPS

Any Ubuntu 22.04/24.04 box with 2 vCPU / 4 GB works. For copy speed later, pick a region near Solana validators (Frankfurt, Amsterdam, NY, or Tokyo DCs).

```bash
# on the VPS
curl -fsSL https://get.docker.com | sh
git clone <your repo> copytrade && cd copytrade
cp .env.example .env && nano .env          # keys
nano wallets.txt                           # wallets
docker compose up -d --build
docker compose ps
```

The dashboard and API listen on 127.0.0.1 only. Reach them from your laptop over SSH:

```bash
ssh -N -L 3000:127.0.0.1:3000 user@your-vps   # then open http://localhost:3000
```

If you want it public, put Caddy or nginx in front with HTTPS and basic auth. The dashboard has a kill switch and wallet controls, so never expose it without auth. `restart: unless-stopped` keeps everything up 24/7 across reboots (Docker starts on boot).

Never run two ingest instances against the same API key. PumpPortal bans clients that open parallel or repeated connections.

## Testing

`go test ./...` needs no keys or Docker. It covers curve and fee math, paper fills, scoring, rotation, both data feeds against fake servers, the live trader against fake PumpPortal, Jupiter and RPC servers, the safety limits, and a full replay.

`cmd/livecheck` and `cmd/tradecheck` check the real formats and order building on mainnet without sending anything.

## Going live, step by step

The calendar is a simulation, not your wallet. Paper and sim agree within about $1 for the same wallet and hours (same curve math and fees), but neither models real landing delay (paper fills ~0.1-0.4s after detection; a real tx lands 1s+ later), failed or expired txs, sandwich bots, token account rent (~0.002 SOL per new token, not reclaimed), or SOL/USD moving your balance. The default "Best traders" view also picks wallets with hindsight. A small live pilot is the only way to measure the real gap.

1. Do Prereqs, fill `SOLANA_RPC_URL` (Helius), add wallets, then run `go run ./cmd/livecheck`. Then `make paper`. Check Health: feeds connected, data mode "snapshot", RPC calls counting up.
2. Let it paper-track. The executor paper-trades live wallets (`LIVE_TRADING=false`); the Executor page shows paper P&L and "gap vs sim" (paper fill price vs the +2s sim fill for the same trade).
3. Go/no-go for full size (from PLAN.md): 2-3 wallets positive for 2+ weeks at +2s after costs, the checks in [qualification.md](docs/qualification.md) passed, and gap vs sim small. A pilot can start earlier, sized as money spent to learn the gap.
4. Pilot settings in `.env`: one manually picked wallet, `LIVE_MAX=0` (rotation can't auto-promote anything onto real money; manual picks stay), `EXEC_SIZE_USD=10`, `MAX_OPEN_POSITIONS=2`, `DAILY_LOSS_LIMIT_USD=50`, `JITO_TIP_SOL=0` (our first Jito buys never landed). Restart scorer and executor.
5. Create a fresh hot wallet (Phantom or `solana-keygen new`), never your main one. Fund it with about $80 of SOL (a day's $50 loss limit, 2 positions x $10, and fees/rent headroom). If the balance can't cover one more buy plus every exit, buys pause and you get an alert; sells continue. Paste its secret key into `TRADER_PRIVATE_KEY` in `.env` yourself and use a paid or Helius `SOLANA_RPC_URL`. Run `go run ./cmd/tradecheck` (dry run, sends nothing).
6. Set `LIVE_TRADING=true`, then `docker compose up -d --no-deps executor alerter api` (the alerter reports only the current mode, so the day you switch, earlier paper copies stay out of live P&L). The executor logs `LIVE TRADING ENABLED` with the wallet address, and the dashboard and alerts show LIVE.
7. Watch the first fills on the Executor page and check Solscan: the wallet's SOL change should match the position P&L. The kill switch stops new buys instantly; exits keep working.
8. After ~30 live round trips, compare: live gap vs sim (target within ~2%), failed tx rate (target under 5%), wallet SOL change vs dashboard P&L. If it holds, raise `EXEC_SIZE_USD` to 25 and add a second wallet. If not, set `LIVE_TRADING=false`.

## KEYS NEEDED

Fill these in `.env` (copy from `.env.example`). Everything else has working defaults.

| Variable | Needed for | Where to get it |
|---|---|---|
| `PUMPPORTAL_API_KEY` | Only for `WALLET_SOURCE=pumpportal` or `DATA_MODE=stream` (metered). The free graduated-token feed works without it. | pumpportal.fun, "Create API Key". It makes a key and a linked wallet, which must hold **at least 0.02 SOL**. Messages cost 0.01 SOL per 10k. |
| `SOLANA_RPC_URL` | **Required**: wallet trades, prices, discovery, screening, and live trading | helius.dev: sign up (no card), copy the mainnet RPC URL (`https://mainnet.helius-rpc.com/?api-key=...`). The free tier has 1M credits a month and 10 requests a second. Reading wallet history in bulk needs Helius. |
| `TRADER_PRIVATE_KEY` | Live trading only | Your **new, small** hot wallet's secret key: base58 export from Phantom/Solflare, or the JSON array from `solana-keygen new -o key.json`. Never your main wallet. |
| `LIVE_TRADING` | Live trading only | Set to `true` only when you are ready (step 6 above). |
| `DISCORD_WEBHOOK_URL` | Optional alerts | In Discord: a channel's settings (gear) > Integrations > Webhooks > New Webhook > Copy Webhook URL. Treat the URL like a password. |
| `TELEGRAM_BOT_TOKEN` | Optional alerts | Message @BotFather on Telegram, `/newbot`. |
| `TELEGRAM_CHAT_ID` | Optional alerts | Send your bot any message, then open `https://api.telegram.org/bot<TOKEN>/getUpdates` and copy `chat.id`. |
| `JITO_TIP_SOL` | Optional | No key needed. 0 (the default) sends through your RPC. Above 0 sends through Jito's block engine with that tip. Jupiter orders never use it. |

Also put your wallets in `wallets.txt` (not a key, but nothing gets tracked without it).
