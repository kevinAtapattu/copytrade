# Simulation: what a paper copy means

The simulator paper-copies every tracked wallet's trades at +2s, +10s and +60s. This page says how a fill is priced, which executor rules it follows, and where it still differs from real money.

## How a fill gets its price

| | Snapshot mode (default) | Stream mode (`DATA_MODE=stream`, `WALLET_SOURCE=pumpportal`) |
|---|---|---|
| What we see | Tracked wallets' trades, plus reads at +2/+10/+60s and every `MARK_INTERVAL` | Every trade on the token |
| Price used | First price observed at or after the due time | State after the last trade at or before the due time |
| `fill_at` | When that price was observed | The due time |
| No price | See below | Last state is used: no trade means no move. A dropped connection is not detected |

- `delay_s` is the delay we aimed for. `fill_at - target_at` is the delay we got. In snapshot mode it is always a little more than `delay_s` (tick, RPC queue, RPC latency).
- **Buy with no price within 3s of its due time:** skipped, "no price read in time". It used to fill at the wallet's own price, which made failed reads look like perfect entries.
- **Sell with no price yet:** waits for the next one, up to 5 minutes (as long as the executor retries a failed sell). After that it is skipped and the copy stays open. The exit check closes it later if the wallet is out. A missed partial sell is not made up.
- **Coins priced in another token** (NVDAx, USDC...) are copied like the rest. Their amounts and reserves are turned into SOL when a trade or price is read (`internal/quote`): Jupiter quotes 0.4 SOL into the token and back, and the middle is the rate. It is reused for 5 minutes, and for up to 30 while a new one is fetched. If Jupiter fails, the last rate is good for 24 hours. A token that costs over 3% to swap into gets no rate. Rates are kept in `quote_tokens`.
- **No rate:** the trade is stored as pool `nonsol` in the other token's amounts, and its copy is skipped, "priced in a token we can't turn into SOL".
- The exit check's synthetic sell repeats the last stored price, so it never counts as a new one.
- `DATA_MODE=stream` with `WALLET_SOURCE=helius` has neither token trades nor reads, so buys are skipped.

Snapshot rows are stamped when the read came back. Before this change they were stamped with the moment they were due, even when a retry came seconds later. Old `sim_trades` are not rewritten: their `fill_at` is the due time, and some are filled at a stale price.

## Executor rules

| Rule | Paper copies |
|---|---|
| `MIN_TARGET_BUY_SOL` | Same. This replaces the Nov 22 decision to leave paper copies alone. |
| `STOP_LOSS_PCT` | Same formula, per copy, checked on each new price. Fills at the price that tripped it, like the paper executor. Stored as an extra row: `target_sig` starts with `stop:`, note "stop loss". |
| Fees | Same as the paper executor: curve or PumpSwap fee, `PUMPPORTAL_LOCAL_FEE_PCT`, base fee, `EXEC_PRIORITY_FEE_SOL`, `JITO_TIP_SOL`. Coins priced in another token also pay `QUOTE_HOP_PCT` (0.5%) on each buy and sell. `BOT_FEE_ENABLED` still replaces the PumpPortal fee. |
| One copy per wallet and token | Same, per delay. |
| `MAX_OPEN_POSITIONS`, `DAILY_LOSS_LIMIT_USD`, kill switch, low SOL | **Not applied.** They belong to the account. With about 50 wallets tracked, one wallet's score would depend on what the others did that day. |
| `EXEC_MAX_PREMIUM_PCT`, `MAX_MINT_USD` | **Not applied.** |
| `EXEC_BUY_MAX_LAG` | Not applied. +2s fits inside the default 10s; +10s and +60s are what-ifs the executor would cancel. |
| `EXEC_SIZE_USD` | **Not followed.** Paper uses `COPY_SIZE_USD`. Price impact and the fixed network fee weigh differently at another size, so set both the same before comparing. |

So paper results do not say what the account would have made. They say how copyable each wallet is.

## Remaining gaps

- **Landing.** Every paper fill lands, at the observed price. Real ones can fail, land later, be sandwiched or hit the slippage cap.
- **Trade time.** `target_at` is when the wallet's trade reached us, not its block time. Delays start there, so feed lag comes on top.
- **Stop losses** are only as fast as prices arrive: up to `MARK_INTERVAL` apart in snapshot mode, and not at all while marks are paused by `RPC_DAILY_MAX`. Selling at the trigger price is optimistic in a crash.
- **Price impact.** Our buys don't move the simulated curve, so our own sell doesn't see them.
- **Graduated tokens.** With no pool price (replay, or a pool we can't read), a sell uses the last curve price. The copy is marked `migrated`; don't read that PnL as real.
- **PumpSwap buys and coins priced in another token** are charged the PumpPortal fee, though live ones go through Jupiter without it. Slightly pessimistic.
- **Rates** are up to 30 minutes old, or 24 hours while Jupiter fails. Part of a paper result can be the other token moving against SOL.
- **`WALLET_SOURCE=pumpportal`** does not say what a coin is priced in. Ingest checks the curve and marks such trades `nonsol`, so they are not copied.
- **Token account rent** is not counted. **SOL/USD** is fixed at entry.
- **Restarts.** Fills pending at a restart are lost (now up to 5 minutes for a sell waiting on a price). The exit check is the backstop for full exits.

Scores mix rows from before and after this change until the 30-day window passes.

## Same rules as real orders (2027-01-01)
- Paper copies skip a buy priced more than `EXEC_MAX_PREMIUM_PCT` (5%) over the trader's, as real orders do. Before this they bought at any price.
- The paper auto-trader fills at the first price seen `ROTATION_DELAY_S` (2s) after the trade and refuses by the same rule. Before this it filled at once at the trader's own price: in November it made $264 on 103 copies that made $207 at +2s.
- On 14 real trades from November, real money made -$24.77 and the +2s copies -$26.35.
