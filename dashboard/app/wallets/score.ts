import type { CopyOnly, Score } from "@/lib/api";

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

// Only the 30-day row at the delay the rules use carries the estimate.
export const copyOnly = (scores: (Score | undefined)[]) => scores.find((s) => s?.copy_only)?.copy_only;

type Verdict = CopyOnly["verdict"];
export const VERDICT: Record<Verdict, string> = {
  promising: "Promising", fading: "Lost lately", lucky: "One lucky coin", loses: "Loses money",
  cant_follow: "Can't follow", thin: "Too little data",
};

// Why it got its verdict, in one sentence.
export function verdictWhy(c: CopyOnly) {
  const share = (n: number) => `${Math.round(n * 100)}%`;
  switch (c.verdict) {
    case "promising": return "You would have made money, also without the best coin and in the second half.";
    case "fading": return "You would have made money early on and lost in the second half.";
    case "lucky": return "Without the best coin you would have lost money.";
    case "loses": return "You would have lost money.";
    case "cant_follow": return c.fast_share > 0.5 ? `They sell ${share(c.fast_share)} of coins within a minute, before a copy can keep up.` : `They are the first buyer ${share(c.launch_share)} of the time, a price a copy never gets.`;
    case "thin": return c.left_out > c.coins ? "Most of their coins could not be replayed." : "Fewer than 10 copies or 7 days to judge from.";
  }
}

// Green is kept for a gain worth trusting, so a lucky or unfollowable one stays plain.
export const copyTone = (c: CopyOnly) => c.verdict === "thin" ? "muted" : c.pnl_usd < 0 ? "neg" : c.verdict === "promising" ? "pos" : "";

// Best candidates first, then by the estimate without the best coin, so one lucky coin
// can't lead. Traders nobody can follow, or judge, come after everyone who can be.
export function copyRank(c?: CopyOnly) {
  if (!c) return LAST;
  const shelf = { promising: 1e8, cant_follow: -1e8, thin: -2e8 } as Partial<Record<Verdict, number>>;
  return (shelf[c.verdict] ?? 0) + c.pnl_ex_best_usd;
}

// "26 lose money, 17 can't be followed": why nobody, or hardly anybody, is worth copying.
export function verdictCounts(cs: (CopyOnly | undefined)[]) {
  const words: [Verdict, string, string][] = [["fading", "lost lately", "lost lately"], ["lucky", "relied on one lucky coin", "relied on one lucky coin"],
    ["loses", "loses money", "lose money"], ["cant_follow", "can't be followed", "can't be followed"], ["thin", "has too little data", "have too little data"]];
  return words.map(([v, one, many]) => ({ n: cs.filter((c) => c?.verdict === v).length, one, many }))
    .filter((w) => w.n).map((w) => `${w.n} ${w.n === 1 ? w.one : w.many}`).join(", ");
}

// Why a score is provisional, in words. Empty when nothing is missing.
export function missing(h: ScoreParts) {
  const out: string[] = [];
  if (!h.days) out.push("no usable past trades");
  else if (h.history === undefined) out.push("their past trades did not count toward it");
  if (h.partial) out.push("part of their history is missing");
  else if (h.gaps) out.push("some of their sales could not be counted");
  if (h.copy === undefined) out.push("fewer than 3 paper copies");
  return out;
}
