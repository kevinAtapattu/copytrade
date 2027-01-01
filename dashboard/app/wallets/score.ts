import type { Score } from "@/lib/api";

// Rankings put wallets without a number below every real one, losing ones included.
export const LAST = -1e9;

// scoreParts splits the combined score into what backs it: their own past trades and our
// paper copies. Older scores have no history fields, or zeros, and were copies only.
export function scoreParts(s?: Score) {
  if (!s) return undefined;
  const days = s.history_days ?? 0, gaps = s.history_gaps ?? 0;
  const partial = !!s.history_partial;
  // The backend leaves a part at 0 when it has too little to judge (copies: under 3).
  const history = days > 0 && s.history_score ? s.history_score : undefined;
  const copy = s.positions >= 3 ? s.copy_score ?? s.score : undefined;
  return {
    total: history === undefined && copy === undefined ? undefined : s.score,
    history, copy, days, gaps, partial,
    pnlSol: days > 0 ? s.history_pnl_sol ?? 0 : undefined,
    wins: s.history_wins ?? 0, losses: s.history_losses ?? 0,
    provisional: history === undefined || copy === undefined || partial || gaps > 0,
  };
}
export type ScoreParts = NonNullable<ReturnType<typeof scoreParts>>;

export const noHistory = (h?: ScoreParts) => h?.partial || h?.gaps ? "No usable history" : "No history yet";

// Fewer closed copies than the promotion rules ask for (PROMOTE_MIN_TRADES) prove nothing yet.
export const PROOF_COPIES = 10;

// How many wallets make money themselves, and how many our paper copies back up.
export function tally(scores: (Score | undefined)[]) {
  const has = (f: (s: Score) => boolean) => scores.filter((s) => s && f(s)).length;
  return {
    known: has((s) => !!s.history_days), winning: has((s) => !!s.history_days && (s.history_pnl_sol ?? 0) > 0),
    copied: has((s) => s.positions > 0), proven: has((s) => s.closed >= PROOF_COPIES && s.pnl_usd > 0),
  };
}

// Why a score is provisional, in words. Empty when nothing is missing.
export function missing(h: ScoreParts) {
  const out: string[] = [];
  if (!h.days) out.push("no usable past trades");
  else if (h.history === undefined) out.push("too little history to score");
  if (h.partial) out.push("part of their history is missing");
  else if (h.gaps) out.push("some of their sales could not be counted");
  if (h.copy === undefined) out.push("fewer than 3 paper copies");
  return out;
}
