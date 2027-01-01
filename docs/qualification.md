# How a wallet qualifies

What a wallet must show before we copy it with real money, and what sends it back. Replaces the promotion rules under "Scorer + rotation" in DECISIONS.md. Code: `internal/score`, `internal/rotation`, `internal/jobs/drift.go`. All rules judge paper copies at `ROTATION_DELAY_S` (+2s).

The path is: bench -> record looks good -> 7-day holdout on new copies -> live.

## Joining the bench
- **Discovery:** early-buyer hits on `DISCOVERY_MIN_HITS` (2) different 5x tokens. Only hits found in the last 30 days count.
- **Leaderboard:** ranked by the low end of the 95% range for the true win rate (Wilson), then profit. 16-0 ranks below 555-76.
- **Full bench:** the lowest 14d scores go first. A score is multiplied by `n / (n + 20)`, where n is closed trades, so a thin record sits near 0, like an untested wallet.

## What the numbers mean
- **Fresh marks:** an open copy's price is stale when the token's last price is over 15 minutes old, missing, or on a pool we can't price. A stale copy keeps its loss, but only gains already sold for count.
- **Closed trades:** open copies count in PnL, not as evidence.
- **Days:** copies are grouped by the UTC day they opened.
- **Best day out:** PnL without the best day, next to the existing PnL without the best trade.
- **Low estimate (`lower_roi`):** average return per copy minus 1.53 standard errors, about the bottom of a one-sided 90% range. Each day is one sample, because copies from the same day move together. 1.53 is the t value for 5 days, slightly strict with more.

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
| 14d score | above 0 | same |
| 14d drawdown | under 25% (`MAX_DRAWDOWN`) | same |
| Stale open copies in 14d | at most 10% of copies | same |
| No drift (below) | yes | yes |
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
- **Non-SOL coins:** at least 50% of coins bought lately are not priced in SOL, up at least 25 points. Needs 5 coins on each side. We can't copy those, so the SOL score no longer describes the wallet.
- **Real results:** `LIVE_MIN_COPIES` (10) or more closed real copies that lost money in total.
  - Live wallets: the last 14 days, only since going live.
  - Bench wallets: the last 90 days. Paper profit alone can't bring back a wallet that lost real money until those losses age out. "Make live" on the dashboard still can.

The older demotion rules stay: negative 14d PnL or score, or drawdown at the limit. A wallet made live by hand is still held for 24 hours unless it hits the drawdown limit.

## Limits
- The thresholds are judgement calls, not fitted to our data. Review them once 20+ wallets have finished a holdout.
- With 50 wallets screened at about 90%, a few will look good by luck. The holdout is there to catch them, and it is short enough to let some through.
- Paper copies on non-SOL coins (`nonsol_copies`) are not scored. Only the share of such coins is used.
- If price marks pause (`RPC_DAILY_MAX`), open gains stop counting after 15 minutes. That can hold back a promotion, or demote a live wallet whose profit is mostly unsold.
- `distinct_days`, `pnl_ex_best_day_usd`, `lower_roi` and `stale_marks` are recomputed each run and not stored, so the API does not show them with Postgres.
