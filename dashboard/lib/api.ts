"use client";
import { createContext, useCallback, useContext, useEffect, useRef, useState } from "react";

export type Score = {
  wallet: string; delay_s: number; window_days: number; computed_at: string; positions: number; closed: number;
  pnl_usd: number; pnl_ex_best_usd: number; best_trade_usd: number; win_rate: number; max_drawdown: number;
  avg_hold_s: number; trades_per_day: number; active_days: number; lucky_trade: boolean; score: number;
  // Promotion evidence, read it through evidence(): zeros are left out, and so is everything on older scores.
  distinct_days?: number; pnl_ex_best_day_usd?: number; lower_roi?: number; stale_marks?: number;
  // score combines the next two. History is the wallet's own trades in SOL before fees, missing or 0
  // on older scores. Read both through scoreParts().
  copy_score?: number; history_score?: number;
  history_pnl_sol?: number; history_days?: number; history_wins?: number; history_losses?: number;
  history_gaps?: number; history_partial?: boolean;
  copy_only?: CopyOnly; // on one row per wallet, find it with copyOnly()
};
// What copying this wallet and nobody else would have made us: an estimate from replaying their trades.
export type CopyOnly = {
  verdict: "promising" | "fading" | "lucky" | "loses" | "cant_follow" | "thin";
  size_usd: number; delay_s: number; days: number; partial: boolean;
  pnl_usd: number; pnl_ex_best_usd: number; late_usd: number; roi: number; copies: number; coins: number; left_out: number;
  hold_s: number; fast_share: number; launch_share: number; premium: number;
};
export type Wallet = {
  address: string; label: string; status: "live" | "bench" | "paused" | "dropped"; source: string; reason: string;
  added_at: string; status_at: string; last_trade_at?: string;
};
// evidence is undefined when a score has none recorded. Any score with a closed copy
// has at least one distinct day, so once that is there a missing field means 0.
export const evidence = (s?: Score) => s?.distinct_days
  ? { days: s.distinct_days, exBestDay: s.pnl_ex_best_day_usd ?? 0, lowerRoi: s.lower_roi ?? 0, stale: s.stale_marks ?? 0 }
  : undefined;
// Them vs us: a wallet's own return on each token next to our paper copy's (by delay).
export type CopyResult = { cost_sol: number; pnl_usd: number; pnl_pct: number; open: boolean };
export type CompareRow = {
  mint: string; first_buy_at: string; last_at: string; their_sol_in: number; their_pct: number; their_open: boolean;
  ours: Record<string, CopyResult>;
};
export type CompareSummary = {
  tokens: number; their_avg_pct: number; our_avg_pct: Record<string, number>; copied: Record<string, number>;
  their_same_pct: Record<string, number>; our_pnl_usd: Record<string, number>; hold_median_s: number;
};
export type Trade = {
  signature: string; mint: string; trader: string; side: "buy" | "sell"; sol_amount: number; token_amount: number;
  new_token_balance: number; v_sol: number; v_tokens: number; pool: string; received_at: string; is_target: boolean;
};
// A trade whose price we couldn't turn into SOL: its amounts aren't SOL.
export const unpriced = (t: Trade) => t.pool === "nonsol";
// What each coin that isn't priced in SOL is priced in, by the coin's mint. Show it with <Coin>.
export type PricedIn = Record<string, string>;
export type SimTrade = {
  id: string; position_id: string; target_sig: string; wallet: string; mint: string; delay_s: number; side: string;
  target_at: string; fill_at: string; sol_amount: number; token_amount: number; spot_price: number; fill_price: number;
  target_price: number; slippage_pct: number; pump_fee_sol: number; bot_fee_sol: number; network_fee_sol: number;
  sol_usd: number; sell_fraction?: number; skipped: boolean; skip_reason?: string;
};
export type SimPosition = {
  id: string; wallet: string; mint: string; delay_s: number; opened_at: string; closed_at?: string; status: string;
  cost_sol: number; proceeds_sol: number; tokens_held: number; tokens_bought: number; sol_usd: number;
  mark_pnl_usd?: number; last_price?: number; // no mark: we have no price for the token
  mark_at?: string; mark_stale?: boolean;
};
export type LiveFill = {
  id: string; position_id: string; mode: string; target_sig: string; wallet: string; mint: string; side: string; reason: string;
  target_at: string; sent_at: string; filled_at?: string; signature?: string; status: string; error?: string;
  attempts: number; sol_amount: number; token_amount: number; fill_price: number; fees_sol: number; sol_usd: number;
  sim_fill_price?: number;
};
export type LivePosition = {
  id: string; mode: string; wallet: string; mint: string; opened_at: string; closed_at?: string; status: string;
  cost_sol: number; proceeds_sol: number; tokens_held: number; entry_price: number; sol_usd: number;
  mark_pnl_usd?: number; // open only: result if sold now, after fees; missing without a price
  mark_at?: string; mark_stale?: boolean;
};
export type Point = { date: string; pnl: number; cum: number };
export type Rotation = { id: number; wallet: string; from_status: string; to_status: string; reason: string; at: string };
export type AppEvent = { kind: string; at: string; service: string; message: string; data?: unknown };

// ApiError is an answer from the server. Any other failure (timeout, dropped
// connection) means we don't know whether the request got through.
export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) { super(message); this.status = status; }
}

// request gives up after ms, so a dead connection can't hold a button or a refresh forever.
async function request(path: string, init: RequestInit, ms: number, ctrl = new AbortController()) {
  const timer = setTimeout(() => ctrl.abort(new Error(`no answer after ${ms / 1000}s`)), ms);
  try {
    const res = await fetch(`/api/${path}`, { ...init, signal: ctrl.signal });
    if (!res.ok) {
      const json = await res.json().catch(() => null);
      throw new ApiError(res.status, json?.error || res.statusText || `HTTP ${res.status}`);
    }
    return await res.json();
  } finally { clearTimeout(timer); }
}

export function apiSend(path: string, method: string, body?: unknown) {
  return request(path, {
    method, headers: { "content-type": "application/json" }, body: body ? JSON.stringify(body) : undefined,
  }, 15000);
}

// ---- live events (SSE) shared by all pages

type EventsCtx = { tick: number; events: AppEvent[]; connected: boolean };
const Ctx = createContext<EventsCtx>({ tick: 0, events: [], connected: false });
export const EventsContext = Ctx;

export function useEventsState(): EventsCtx {
  const [state, setState] = useState<EventsCtx>({ tick: 0, events: [], connected: false });
  useEffect(() => {
    const es = new EventSource("/api/stream");
    let pending = false;
    es.onopen = () => setState((s) => ({ ...s, connected: true }));
    es.onerror = () => setState((s) => ({ ...s, connected: false }));
    es.onmessage = (m) => {
      let ev: AppEvent;
      try { ev = JSON.parse(m.data); } catch { return; }
      setState((s) => ({ ...s, events: [ev, ...s.events].slice(0, 100) }));
      // Throttle refetches to one every 2s no matter how busy the stream is.
      if (!pending) {
        pending = true;
        setTimeout(() => { pending = false; setState((s) => ({ ...s, tick: s.tick + 1 })); }, 2000);
      }
    };
    return () => es.close();
  }, []);
  return state;
}

export function useEvents() { return useContext(Ctx); }

type Loaded<T> = { path: string | null; data: T | null; error: string | null; updatedAt: number | null };
const NOTHING = { path: null, data: null, error: null, updatedAt: null };
// Requests made for the current path. seq numbers them; settled is the newest one applied.
type Feed = { path: string; seq: number; settled: number; inFlight: Set<AbortController>; again: boolean };

// useApi fetches path, refetching on live events and every refreshMs. Data always
// belongs to the current path, and an older response never replaces a newer one.
// updatedAt is when the shown data was asked for (ms); a failed refresh keeps both.
export function useApi<T>(path: string | null, refreshMs = 15000) {
  const { tick } = useEvents();
  const [state, setState] = useState<Loaded<T>>(NOTHING);
  const feed = useRef<Feed | null>(null);
  const load = useCallback(async () => {
    const f = feed.current;
    if (!f) return;
    const seq = ++f.seq, at = Date.now(), ctrl = new AbortController();
    f.inFlight.add(ctrl);
    let data: T | null = null, error: string | null = null;
    try {
      data = await request(f.path, { cache: "no-store" }, 30000, ctrl);
    } catch (e) {
      error = String((e as Error).message || e);
    }
    f.inFlight.delete(ctrl);
    if (feed.current !== f) return;
    if (seq > f.settled) {
      f.settled = seq;
      setState((s) => error === null ? { path: f.path, data, error, updatedAt: at }
        : { ...(s.path === f.path ? s : NOTHING), path: f.path, error });
    }
    if (f.again && !f.inFlight.size) { f.again = false; load(); }
  }, []);
  // Background refreshes wait for the running one, so a slow API doesn't pile up requests.
  const poll = useCallback(() => {
    if (feed.current?.inFlight.size) feed.current.again = true;
    else load();
  }, [load]);
  useEffect(() => {
    if (!path) return;
    const f: Feed = { path, seq: 0, settled: 0, inFlight: new Set(), again: false };
    feed.current = f;
    load();
    return () => { feed.current = null; f.inFlight.forEach((c) => c.abort()); };
  }, [path, load]);
  useEffect(() => { if (tick) poll(); }, [tick, poll]);
  useEffect(() => {
    const t = setInterval(poll, refreshMs);
    return () => clearInterval(t);
  }, [poll, refreshMs]);
  const { data, error, updatedAt } = state.path === path ? state : NOTHING;
  return { data: data as T | null, error, updatedAt, loading: path !== null && state.path !== path, reload: load };
}

// useWalletNames: address -> label for every wallet (refreshed each minute).
export function useWalletNames() {
  const { data } = useApi<Wallet[]>("wallets?dropped=1", 60000);
  return { names: new Map((data ?? []).filter((w) => w.label).map((w) => [w.address, w.label])), wallets: data ?? [], loaded: data != null };
}
