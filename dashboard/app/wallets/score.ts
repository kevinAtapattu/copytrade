import type { Score } from "@/lib/api";

// Rankings put wallets without a number below every real one, losing ones included.
export const LAST = -1e9;

// scoreParts splits the combined score into what backs it: their own past trades and our
// paper copies. Older scores have no history fields, or zeros, and were copies only.
export function scoreParts(s?: Score) {
  if (!s) return undefined;
  const days = s.history_days ?? 0, gaps = s.history_gaps ?? 0;
  const partial = !!s.history_partial || gaps > 0;
  // The backend leaves a part at 0 when it has too little to judge (copies: under 3).
  const history = days > 0 && s.history_score ? s.history_score : undefined;
  const copy = s.positions >= 3 ? s.copy_score ?? s.score : undefined;
  return {
    total: history === undefined && copy === undefined ? undefined : s.score,
    history, copy, days, gaps, partial,
    pnlSol: days > 0 ? s.history_pnl_sol ?? 0 : undefined,
    wins: s.history_wins ?? 0, losses: s.history_losses ?? 0,
    provisional: history === undefined || copy === undefined || partial,
  };
}
export type ScoreParts = NonNullable<ReturnType<typeof scoreParts>>;

export const noHistory = (h?: ScoreParts) => h?.partial ? "No usable history, partial data" : "No history yet";
export const record = (h: ScoreParts) =>
  `${h.wins}W ${h.losses}L, ${h.days} day${h.days === 1 ? "" : "s"}${h.partial ? ", partial" : ""}`;

// Why a score is provisional, in words. Empty when nothing is missing.
export function missing(h: ScoreParts) {
  const out: string[] = [];
  if (!h.days) out.push("no usable past trades");
  else if (h.history === undefined) out.push("too little history to score");
  if (h.partial) out.push("their history has missing data");
  if (h.copy === undefined) out.push("fewer than 3 paper copies");
  return out;
}
