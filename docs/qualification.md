# How a wallet qualifies

What a wallet must show before we copy it with real money, and what sends it back. Replaces the promotion rules under "Scorer + rotation" in DECISIONS.md. Code: `internal/score`, `internal/rotation`, `internal/jobs/drift.go`, `internal/jobs/history.go`, `internal/compare/copyonly.go`. All rules judge paper copies at `ROTATION_DELAY_S` (+2s), except the one on the trader's own losses.

The path is: bench -> record looks good -> 7-day holdout on new copies -> live.

## Joining the bench
- **Discovery:** early-buyer hits on `DISCOVERY_MIN_HITS` (2) different 5x tokens. Only hits found in the last 30 days count.
- **Leaderboard:** ranked by the low end of the 95% range for the true win rate (Wilson), then profit. 16-0 ranks below 555-76.
- **Screened first:** both kinds must pass the estimate below ("If you copied only them") before they join: Promising, on at least 14 days read from the chain. Costs up to 400 Helius credits a wallet and `SCREEN_DAILY_CREDITS` (3000) a day. A wallet turned away is remembered in the `screened_wallets` setting and asked again after `RETRY_DROPPED_AFTER`. Wallets added by hand skip it. Code: `internal/jobs/gate.go`, `internal/screen`.
- **Full bench:** the lowest 14d scores go first. A score is multiplied by `n / (n + 20)`, where n is closed trades, so a thin record sits near 0, like an untested wallet. That applies to the paper part. The trader's own part (below) is added as is.

## What the numbers mean
- **Fresh marks:** an open copy's price is stale when the token's last price is over 15 minutes old, missing, or on a pool we can't price. A stale copy keeps its loss, but only gains already sold for count.
- **Closed trades:** open copies count in PnL, not as evidence.
- **Days:** copies are grouped by the UTC day they opened.
- **Best day out:** PnL without the best day, next to the existing PnL without the best trade.
- **Low estimate (`lower_roi`):** average return per copy minus 1.53 standard errors, about the bottom of a one-sided 90% range. Each day is one sample, because copies from the same day move together. 1.53 is the t value for 5 days, slightly strict with more.

## If you copied only them
What we would have made copying one wallet and nobody else over the last 30 days. It sets the order of the Wallets page. **It is an estimate, and it never makes a wallet live:** only joining the bench depends on it. Code: `internal/compare/copyonly.go`, costs in `internal/jobs/copyonly.go`, stored as `scores.copy_only` on the 30d row at `ROTATION_DELAY_S`.

It replays the wallet's own trades, tracked plus backfilled:
- **Size:** `COPY_SIZE_USD` ($25) on their first buy of a coin, if it is at least `MIN_TARGET_BUY_SOL`. Sells mirror by percentage. A new copy starts when they are out and buy again. Real orders use `EXEC_SIZE_USD`, which may differ.
- **Entry:** the price they left, plus what our paper buys of that wallet really paid `ROTATION_DELAY_S` later. Paper buys from the last 90 days, averaged as tokens received, each capped at -50% and +200%. Every wallet starts with 15 imaginary copies at the median of the watched wallets (12%), so a few samples can't decide it. It is never below 0.
- **Exit:** the last price they left within the delay plus 1 second, and 3% worse. Our paper sells averaged about 0% worse, so 3% is on the careful side.
- **Fees:** the same as paper copies: venue, PumpPortal, network, and `QUOTE_HOP_PCT` on coins priced in another token. Our own price impact is included.
- **Never sold:** worth $0, even if bought an hour ago.
- **Left out and counted (`left_out`):** coins with trades we can't turn into SOL (no rate for the token they are priced in), already held when the record starts, or whose curve was about to complete.
- **Days:** 30, or back to where the latest scan stopped. `partial` means no scan vouches for them.

**PumpSwap prices** come from `sol_amount / token_amount`, not the stored reserves: backfilled rows hold the pool's virtual SOL of the day of the scan, and 26% were over 5% off. Stored PumpSwap buy amounts mostly include the 1.25% fee, so it is taken off before pricing and charged once. Checked on 4,026 tracked buys: they sit a median 1.05% above the pool's own price with a peak at 1.25%, and sells at 0%. The one buy in the decoder's test data is without the fee, so some entries are up to 1.25% too cheap.

| Verdict | When, first match wins |
|---|---|
| Too little data | under 10 copies or 7 days |
| Can't follow | over half of sold copies out within 60s, or over half of copies bought as the coin's first buyer |
| Loses money | total at or below 0 |
| Too little data | more coins left out than copied |
| One lucky coin | at or below 0 without the best coin |
| Lost lately | at or below 0 in the second half of the days |
| Promising | everything else |

**Order:** Promising first, then the total without the best coin. Can't follow comes after those, Too little data last.

Checked on 2027-01-01 against a separate Python replay of the same 50 wallets: same signs for all, 39 of 50 within 10%. The rest is the median instead of the mean for the typical premium, the PumpSwap fee, and using only the wallet's own trades for exit prices.

## The trader's own record
What the wallet made at its own size, from tracked trades plus the ones `wallethistory` backfilled, 14 and 30 days. It ranks wallets and can rule one out. It never helps one go live.

- `copy_score` is the paper score alone. Every paper gate uses it.
- `history_score` is the trader's own record, from -5 to +3.
- `score = copy_score + history_score * 20 / (20 + closed copies)`. With no copies, `score` is the history alone and is provisional. With no history, `score` equals `copy_score`.

`history_score = limit * steadiness * trust`, rounded to 2 decimals:
- **Limit:** 3 for a gain, 5 for a loss. A trader's profit may not survive our delay, so it earns less than a loss costs.
- **Steadiness (0 to 1):** the total divided by 1.53 standard errors, days as samples, at most 1. The best coin is left out (the worst, for a loss), and the total must hold without the biggest day too, or it is 0.
- **Gains pay first** for venue fees on every trade and for coins bought in the window and not sold, counted as worthless. Losses use sales alone.
- **Trust:** `days / (days + 7)`, times the share of sales with a known result, halved when the record is partial.
- **A gain counts only if we could have shared it:** it is 0 when "If you copied only them" is at or below 0 without the best coin, or the wallet can't be followed. A loss always counts.
- **It is 0** with under 5 days of matched sales, under 10 wins plus losses, more unknown sales than known, or no matched sale in the last 7 days.

Stored next to it: `history_pnl_sol` (before fees), `history_days`, `history_wins` and `history_losses` (per coin per UTC day), `history_gaps` (sales with no known result), `history_partial`.

**Partial** means no scan proves the whole window: none ran, the latest one had errors, stopped early, started after the window did, or is over 7 days old. A scan of token transfers only counts as whole: on 2027-01-01, raw scans of six wallets (about 15,000 more transactions) found no trade it had missed.

## Gates
Checked at every scorer run. "Start" begins the holdout, "live" is needed at promotion.

| Check | Start | Live |
|---|---|---|
| History (30d window) | 7 days (half of `PROMOTE_MIN_DAYS`) | 14 days (`PROMOTE_MIN_DAYS`) |
| Closed trades in 14d | 10 (`PROMOTE_MIN_TRADES`) | same |
| Days with a closed trade in 14d | 5 | 7 |
| 14d and 30d PnL | above 0 | same |
| 14d PnL without best trade, and without best day | above 0 | same |
| 30d low estimate | above 0 | same |
| 14d `copy_score` | above 0 | same |
| 14d drawdown | under 25% (`MAX_DRAWDOWN`) | same |
| Stale open copies in 14d | at most 10% of copies | same |
| Trader's own 30d `history_score` | above -2, ignored if partial | same |
| No drift (below) | yes | yes |
| On the full live feed: the quiet feed misses trades of wallets bots flood | | yes |
| Holdout passed | | yes |

Free live slots go to the highest 30d low estimate, not the highest score.

## Holdout
- Only copies opened after the start count, so the trades that got a wallet picked can't also confirm it.
- It gets one verdict, at the first run with 7+ days, 5+ closed trades on 3+ days, and at most 10% stale copies.
- Pass: PnL above 0, with and without the best trade. Otherwise it fails.
- No verdict after 30 days is a fail.
- After a fail, drift or a demotion, a new holdout can start 14 days later. The soonest way back to live is 21 days.
- State is one JSON object in `settings`, key `wallet_holdouts`. If it can't be read, holdouts start over and demotions keep working.

## Drift
Each check compares the last 7 days with the 23 before. Drift demotes a live wallet and cancels a bench wallet's holdout or pass.
- **Paper results:** the last 7 days lose money and are worse than before by more than 1.53 combined standard errors. Needs 10 closed copies on 5 days on each side.
- **Real results:** `LIVE_MIN_COPIES` (10) or more closed real copies that lost money in total.
  - Live wallets: the last 14 days, only since going live.
  - Bench wallets: the last 90 days. Paper profit alone can't bring back a wallet that lost real money until those losses age out. "Make live" on the dashboard still can.

The older demotion rules stay: negative 14d PnL or `copy_score`, or drawdown at the limit. A wallet made live by hand is still held for 24 hours unless it hits the drawdown limit.

## Limits
- On 2027-01-01 `cmd/screen` read 261 new wallets. Of 192 judged on their first 20 days, 11 made money without their best coin and 1 still did over the last 10 (by $0.04). Early winners did no better later than early losers, so passing the screen is a reason to paper trade, not evidence of skill. A second round looked for wallets that buy on most days: of 325 judged, 2 were positive in both parts without their best coin, and 1 still was at real prices 2 to 3s later.
- The thresholds are judgement calls, not fitted to our data. Review them once 20+ wallets have finished a holdout.
- "If you copied only them" assumes every order lands and ignores our stop loss, `EXEC_MAX_PREMIUM_PCT`, `MAX_MINT_USD` and position limits. It uses one SOL price for all 30 days. With 50 wallets, one can look Promising by luck.
- The trader's own record: fees are estimated from our own fee settings, without network or bot fees. Coins priced in another token count, except trades with no SOL rate. The calendar counts days in Toronto time, this in UTC.
- A complete scan vouches for 7 days after it, though a paused wallet or a stream outage can lose trades in that time.
- With 50 wallets screened at about 90%, a few will look good by luck. The holdout is there to catch them, and it is short enough to let some through.
- Coins priced in another token are scored like the rest, in SOL. Backfilled and screened trades use the rate at the time of the scan, not of the trade, so a token that moved against SOL since then shifts their amounts. Profit in percent is not affected when a coin's trades all got the same rate.
- If price marks pause (`RPC_DAILY_MAX`), open gains stop counting after 15 minutes. That can hold back a promotion, or demote a live wallet whose profit is mostly unsold.
