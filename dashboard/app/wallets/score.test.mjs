// Run: node --test app/wallets/score.test.mjs
import assert from "node:assert/strict";
import { test } from "node:test";
import { copyOnly, copyRank, missing, noHistory, scoreParts, verdictCounts, verdictWhy } from "./score.ts";

const full = { positions: 12, score: 4, copy_score: 2, history_score: 6, history_pnl_sol: 1.5, history_days: 9, history_wins: 14, history_losses: 6, history_gaps: 0, history_partial: false };

test("history and copies together make a settled score", () => {
  const h = scoreParts(full);
  assert.deepEqual([h.total, h.history, h.copy, h.provisional], [4, 6, 2, false]);
  assert.deepEqual(missing(h), []);
});

test("old scores are copies only, with history fields left out or zero", () => {
  const zeros = { history_score: 0, history_pnl_sol: 0, history_days: 0, history_wins: 0, history_losses: 0, history_gaps: 0, history_partial: false };
  for (const s of [{ positions: 5, score: -3 }, { positions: 5, score: -3, copy_score: -3, ...zeros }]) {
    const h = scoreParts(s);
    assert.deepEqual([h.total, h.copy, h.history, h.pnlSol, h.provisional], [-3, -3, undefined, undefined, true]);
    assert.equal(noHistory(h), "No history yet");
  }
});

test("too little data is no score, not zero", () => {
  assert.equal(scoreParts(undefined), undefined);
  assert.equal(scoreParts({ positions: 2, score: 0 }).total, undefined);
  const thin = scoreParts({ ...full, positions: 0, score: 0, copy_score: 0, history_score: 0, history_days: 1 });
  assert.deepEqual([thin.total, thin.history, thin.pnlSol], [undefined, undefined, 1.5]);
  assert.deepEqual(missing(thin), ["their past trades did not count toward it", "fewer than 3 paper copies"]);
});

test("a break-even record with real copies still scores zero", () => {
  assert.equal(scoreParts({ positions: 4, score: 0, copy_score: 0 }).total, 0);
});

test("a partial scan or a gap keeps the score provisional, only the scan is called partial", () => {
  const scan = scoreParts({ ...full, history_partial: true }), gap = scoreParts({ ...full, history_gaps: 2 });
  assert.ok(scan.provisional && gap.provisional);
  assert.deepEqual([scan.partial, gap.partial], [true, false]);
  assert.deepEqual(missing(gap), ["some of their sales could not be counted"]);
});

const est = { verdict: "loses", pnl_usd: -50, pnl_ex_best_usd: -60, copies: 20, coins: 20, left_out: 0, fast_share: 0.1, launch_share: 0 };

test("promising first, then without the best coin, then those we can't follow or judge", () => {
  const order = [
    { ...est, verdict: "promising", pnl_ex_best_usd: 5 }, { ...est, verdict: "fading", pnl_ex_best_usd: 40 },
    { ...est, verdict: "lucky", pnl_usd: 900, pnl_ex_best_usd: -20 }, est, { ...est, pnl_ex_best_usd: -9000 },
    { ...est, verdict: "cant_follow", pnl_ex_best_usd: 300 }, { ...est, verdict: "thin", pnl_ex_best_usd: 800 }, undefined,
  ];
  assert.deepEqual([...order].reverse().sort((a, b) => copyRank(b) - copyRank(a)), order);
});

test("verdicts are counted and explained in words", () => {
  assert.equal(verdictCounts([est, est, { ...est, verdict: "thin" }, undefined]), "2 lose money, 1 has too little data");
  assert.match(verdictWhy({ ...est, verdict: "cant_follow", fast_share: 0.9 }), /90% of coins within a minute/);
  assert.match(verdictWhy({ ...est, verdict: "cant_follow", launch_share: 0.8 }), /first buyer 80%/);
  assert.match(verdictWhy({ ...est, verdict: "thin", left_out: 21 }), /could not be replayed/);
});

test("the estimate is found on whichever score row has it", () => {
  assert.equal(copyOnly([undefined, full, { ...full, copy_only: est }]), est);
  assert.equal(copyOnly([full]), undefined);
});
