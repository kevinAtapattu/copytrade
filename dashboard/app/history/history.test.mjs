// Run: node --test app/history/history.test.mjs
import assert from "node:assert/strict";
import { test } from "node:test";
import { monthCells, monthsBetween, summarize } from "./history.ts";

const day = (date, pnl_usd, pnl_sol, wins = 0, losses = 0, flat = 0) => ({ date, pnl_usd, pnl_sol, wins, losses, flat });

test("a priced month totals in dollars", () => {
  const s = summarize([day("2026-11-03", 30, 0.2, 3, 1), day("2026-11-04", -10, -0.1, 0, 2, 1)]);
  assert.deepEqual([s.unit, s.total, s.wins, s.losses, s.flat, s.green], ["usd", 20, 3, 3, 1, 1]);
  assert.deepEqual([s.best.date, s.worst.date], ["2026-11-03", "2026-11-04"]);
});

test("one day without a dollar price puts the month in SOL", () => {
  const s = summarize([day("2026-11-03", 30, 0.5), day("2026-11-04", null, -2)]);
  assert.deepEqual([s.unit, s.unpriced, s.total, s.worst.date], ["sol", 1, -1.5, "2026-11-04"]);
});

test("an empty month has no best or worst day", () => {
  const s = summarize([]);
  assert.deepEqual([s.total, s.best, s.worst], [0, undefined, undefined]);
});

test("months run from the last trade back to the first, across a year", () => {
  assert.deepEqual(monthsBetween("2025-11-30", "2026-02-01"), ["2026-02", "2026-01", "2025-12", "2025-11"]);
});

test("weeks start on Sunday and leap days count", () => {
  const feb = monthCells("2028-02"); // starts on a Tuesday
  assert.deepEqual(feb.slice(0, 3), [null, null, "2028-02-01"]);
  assert.equal(feb.at(-1), "2028-02-29");
});
