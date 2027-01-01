// Run: node --test app/executor/sellLock.test.mjs
import assert from "node:assert/strict";
import { test } from "node:test";
import { maySell, overdue, readLocks, sellState, setLock } from "./sellLock.ts";

const lock = { pct: 50, at: 0, seen: ["old"] };
const fill = (id, status, error) => ({ id, position_id: "p", reason: "manual", status, error });

test("only a new manual fill of this position ends a sell", () => {
  assert.equal(sellState(lock, "p", []), "waiting");
  assert.equal(sellState(lock, "p", [fill("old", "filled")]), "waiting");
  assert.equal(sellState(lock, "p", [{ ...fill("a", "filled"), position_id: "q" }]), "waiting");
  assert.equal(sellState(lock, "p", [{ ...fill("a", "filled"), reason: "copy" }]), "waiting");
  assert.equal(sellState(lock, "p", [fill("a", "failed", "slippage")]), "retrying");
  assert.equal(sellState(lock, "p", [fill("b", "filled"), fill("a", "failed", "slippage")]), "filled");
});

test("a locked position only takes a full sell over a failing one", () => {
  assert.equal(overdue("waiting", lock, 60_000), false);
  assert.equal(overdue("waiting", lock, 121_000), true);
  assert.equal(overdue("retrying", lock, 1e9), false);
  assert.equal(maySell(undefined, 50), true);
  assert.equal(maySell(lock, 100, "waiting"), false);
  assert.equal(maySell(lock, 50, "retrying"), false);
  assert.equal(maySell(lock, 100, "retrying"), true);
});

test("locks hold without storage", () => {
  setLock("p", lock);
  assert.deepEqual(readLocks(), { p: lock });
  assert.deepEqual(setLock("p", null), {});
});
