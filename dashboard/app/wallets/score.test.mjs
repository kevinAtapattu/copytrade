// Run: node --test app/wallets/score.test.mjs
import assert from "node:assert/strict";
import { test } from "node:test";
import { missing, noHistory, scoreParts, tally } from "./score.ts";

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
  assert.deepEqual(missing(thin), ["too little history to score", "fewer than 3 paper copies"]);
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

test("their own profit and our paper proof are counted apart", () => {
  const s = { ...full, closed: 12, pnl_usd: 5 };
  assert.deepEqual(tally([s, { ...s, closed: 9 }, { ...s, pnl_usd: -5 }, { ...s, positions: 0, closed: 0, pnl_usd: 0, history_pnl_sol: -2 }, undefined]),
    { known: 4, winning: 3, copied: 3, proven: 1 });
});
