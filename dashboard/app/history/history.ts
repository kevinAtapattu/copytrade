// GET /api/history: one wallet's own closed trades by day, full size. Not our copies of them.
export type HistoryDay = { date: string; pnl_usd: number | null; pnl_sol: number; wins: number; losses: number; flat: number };
export type History = { month: string; timezone: string; days: HistoryDay[] | null; first_date: string | null; last_date: string | null; unmatched: number; gap_days?: Record<string, number>; truncated?: boolean; coverage?: { transfers_only?: boolean; run_at: string; covered_from: string | null; complete: boolean; tx_errors: number } };
export type Unit = "usd" | "sol";

// A total in dollars that skips the days without a dollar price would be wrong, so one
// unpriced day puts the whole month in SOL.
export function summarize(days: HistoryDay[]) {
  const unpriced = days.filter((d) => d.pnl_usd == null).length;
  const unit: Unit = unpriced ? "sol" : "usd";
  const pnl = (d: HistoryDay) => (unit === "usd" ? d.pnl_usd! : d.pnl_sol);
  const sum = (f: (d: HistoryDay) => number) => days.reduce((s, d) => s + f(d), 0);
  const byPnl = [...days].sort((a, b) => pnl(b) - pnl(a));
  return {
    unit, unpriced, pnl, total: sum(pnl), sol: sum((d) => d.pnl_sol),
    wins: sum((d) => d.wins), losses: sum((d) => d.losses), flat: sum((d) => d.flat),
    green: days.filter((d) => pnl(d) > 0).length,
    best: byPnl.at(0), worst: byPnl.at(-1),
  };
}

// Every month from the first trade on record to the last, newest first.
export function monthsBetween(first: string, last: string) {
  const out: string[] = [];
  for (let m = last.slice(0, 7); m >= first.slice(0, 7); m = shift(m, -1)) out.push(m);
  return out;
}

export function shift(month: string, n: number) {
  const [y, m] = month.split("-").map(Number);
  return new Date(Date.UTC(y, m - 1 + n, 1)).toISOString().slice(0, 7);
}

// The month's dates in weeks that start on Sunday, null where a week spills into another month.
export function monthCells(month: string): (string | null)[] {
  const [y, m] = month.split("-").map(Number);
  const count = new Date(Date.UTC(y, m, 0)).getUTCDate();
  return [...Array(new Date(Date.UTC(y, m - 1, 1)).getUTCDay()).fill(null),
    ...Array.from({ length: count }, (_, i) => `${month}-${String(i + 1).padStart(2, "0")}`)];
}
