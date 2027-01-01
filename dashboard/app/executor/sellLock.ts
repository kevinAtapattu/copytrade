import type { LiveFill } from "@/lib/api";

// A sell is only a request: the executor sells later and keeps retrying a failed
// sell. Until its result shows up the position stays locked, so a second tap can't
// sell twice. Kept in localStorage to survive leaving the page or reloading.
// shortcut: locks are per browser, move them to the API if two devices sell at once.
export type Lock = { pct: number; at: number; seen: string[] };
export type Locks = Record<string, Lock>;

const KEY = "sell-locks";
let locks: Locks = {};

export function readLocks(): Locks {
  try { locks = JSON.parse(localStorage.getItem(KEY) ?? "{}"); } catch { /* storage blocked: this tab only */ }
  return locks;
}

export function setLock(id: string, lock: Lock | null): Locks {
  const next = { ...readLocks() };
  if (lock) next[id] = lock;
  else delete next[id];
  locks = next;
  try { localStorage.setItem(KEY, JSON.stringify(next)); } catch { /* storage blocked */ }
  return next;
}

export const manualSells = (id: string, fills: LiveFill[]) => fills.filter((f) => f.position_id === id && f.reason === "manual");

export type SellState = "filled" | "waiting" | "retrying";

export function sellState(lock: Lock, id: string, fills: LiveFill[]): SellState {
  const ours = manualSells(id, fills).filter((f) => !lock.seen.includes(f.id));
  if (ours.some((f) => f.status === "filled")) return "filled";
  return ours.length ? "retrying" : "waiting";
}

// With no order at all after 2 minutes the request was probably dropped (the executor
// ignores ones older than a minute), or the sale is still being confirmed.
export const overdue = (state: SellState, lock: Lock, now: number) => state === "waiting" && now - lock.at > 2 * 60_000;

// May this sell be sent? A full sell may follow a failing one: the executor folds
// it into the sell it already owes instead of selling twice.
export const maySell = (lock: Lock | undefined, pct: number, state?: SellState) => !lock || (pct >= 100 && state === "retrying");
