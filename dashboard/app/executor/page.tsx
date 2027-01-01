"use client";
import { useEffect, useRef, useState } from "react";
import { Hero, Mark, Seg, Table, WalletName } from "@/components/ui";
import { ApiError, LiveFill, LivePosition, apiSend, useApi, useWalletNames } from "@/lib/api";
import { help } from "@/lib/glossary";
import { ago, num, pnlClass, price, short, sol, time, usd } from "@/lib/format";
import { Confirm, Facts, Freshness, Notice, useStale } from "./parts";
import { Locks, manualSells, maySell, overdue, readLocks, sellState, setLock } from "./sellLock";
import p from "./parts.module.css";
import s from "./executor.module.css";

type Exec = {
  mode: string; view: string; kill_switch: boolean; fills: LiveFill[] | null; positions: LivePosition[] | null;
  day_realized_usd: number; daily_loss_limit_usd: number; max_open_positions: number; stop_loss_pct: number;
  size_usd: number; avg_gap_vs_sim_pct: number; gap_samples: number;
  day_result_usd?: number; day_stopped?: boolean; // what the daily limit checks: closed today plus open copies
};

const msg = (e: unknown) => String((e as Error).message || e);
const amount = (pct: number) => (pct >= 100 ? "all" : "half");

export default function ExecutorPage() {
  // "" = let the server pick (the mode the executor runs in); then the toggle overrides.
  const [view, setView] = useState<"" | "paper" | "live">("");
  const { data, error, updatedAt, reload } = useApi<Exec>(`executor${view ? `?mode=${view}` : ""}`, 5000);
  // What the executor is doing now, whichever results are on screen: the switch and its evidence use this.
  const now = useApi<Exec>("executor", 5000);
  const ctl = now.data;
  const stale = useStale(updatedAt, error, 20000);
  const ctlStale = useStale(now.updatedAt, now.error, 20000);
  const { names, wallets, loaded } = useWalletNames();
  const shown = (view || data?.view || "paper") as "paper" | "live";
  const fills = data?.fills ?? [];
  const open = (data?.positions ?? []).filter((x) => x.status === "open");
  const closed = (data?.positions ?? []).filter((x) => x.status !== "open");

  // Errors stay until dismissed or until the same action works.
  const [problems, setProblems] = useState<Record<string, string>>({});
  const problem = (key: string, text: string | null) => setProblems(({ [key]: _, ...rest }) => (text ? { ...rest, [key]: text } : rest));
  const [done, setDone] = useState<string | null>(null);

  // Our own switch change counts until the server data is newer than it.
  const [set, setSet] = useState<{ on: boolean; at: number } | null>(null);
  const stopped = set && set.at > (now.updatedAt ?? 0) ? set.on : ctl?.kill_switch;
  const [sending, setSending] = useState<"stop" | "resume" | null>(null);
  const [askResume, setAskResume] = useState(false);
  const resuming = useRef<Promise<unknown> | null>(null);

  const stop = async () => {
    setSending("stop");
    try {
      await apiSend("executor/kill", "POST", { on: true });
      // A resume still on its way could land after the stop and undo it: stop again once it has.
      if (resuming.current) {
        await resuming.current.catch(() => {});
        await apiSend("executor/kill", "POST", { on: true });
      }
      setSet({ on: true, at: Date.now() });
      problem("switch", null);
    } catch (e) {
      problem("switch", `Buying may still be on. The stop did not go through: ${msg(e)}. Press Stop again.`);
    } finally { setSending(null); now.reload(); }
  };
  const resume = async () => {
    if (resuming.current) return;
    setSending("resume");
    const req = apiSend("executor/kill", "POST", { on: false });
    resuming.current = req;
    try {
      await req;
      setSet({ on: false, at: Date.now() });
      problem("switch", null);
    } catch (e) {
      problem("switch", `Could not confirm that buying resumed: ${msg(e)}.`);
    } finally {
      resuming.current = null;
      setSending((x) => (x === "resume" ? null : x));
      now.reload();
    }
  };

  const [locks, setLocks] = useState<Locks>({});
  const [ask, setAsk] = useState<{ pos: LivePosition; pct: number } | null>(null);
  useEffect(() => {
    const sync = () => setLocks(readLocks());
    sync();
    window.addEventListener("storage", sync);
    return () => window.removeEventListener("storage", sync);
  }, []);
  // Unlock positions whose sale has finished.
  useEffect(() => {
    for (const x of data?.positions ?? []) {
      const lock = locks[x.id];
      if (!lock) continue;
      const filled = sellState(lock, x.id, data?.fills ?? []) === "filled";
      if (!filled && x.status === "open") continue;
      setLocks(setLock(x.id, null));
      problem(x.id, null);
      setDone(filled ? `Sold ${amount(lock.pct)} of ${short(x.mint)}.` : `${short(x.mint)} is closed.`);
    }
  }, [data, locks]);
  const sell = async (x: LivePosition, pct: number) => {
    const held = readLocks()[x.id];
    if (!maySell(held, pct, held && sellState(held, x.id, fills))) { setLocks(readLocks()); return; }
    setLocks(setLock(x.id, { pct, at: Date.now(), seen: manualSells(x.id, fills).map((f) => f.id) }));
    problem(x.id, null);
    setDone(null);
    try {
      await apiSend(`executor/positions/${x.id}/sell`, "POST", { pct });
    } catch (e) {
      // Only a clear refusal unlocks. After a timeout the sale may still happen.
      if (e instanceof ApiError && e.status < 500) {
        setLocks(setLock(x.id, held ?? null));
        problem(x.id, `${short(x.mint)} was not sold: ${msg(e)}.`);
      } else problem(x.id, `No clear answer about selling ${short(x.mint)}: ${msg(e)}. It may still sell, so it stays locked while we check.`);
    }
    reload();
  };

  const real = ctl?.mode === "live";
  const limit = ctl?.daily_loss_limit_usd ?? 0;
  const copying = wallets.filter((w) => w.status === "live").map((w) => w.label || short(w.address));
  const askPos = ask && (open.find((x) => x.id === ask.pos.id) ?? null);
  return (
    <>
      <div className="page-head">
        <h2>Auto-trader</h2>
      </div>
      {Object.entries(problems).map(([k, text]) => <Notice key={k} bad onDismiss={() => problem(k, null)}>{text}</Notice>)}
      {done && <Notice onDismiss={() => setDone(null)}>{done}</Notice>}

      <section className={`${p.section} ${s.control}`} aria-label="Buying switch">
        <div>
          <p className={s.state} role="status">
            {stopped === undefined ? "Checking if buying is on" : ctlStale ? `Buying was ${stopped ? "stopped" : "on"} when last checked` : stopped ? "Buying is stopped" : ctl?.day_stopped ? "Buying is paused until tomorrow" : "Buying is on"}
          </p>
          <p className={s.about}>
            {ctl && <><b className={real ? "neg" : undefined}>{real ? "Real money" : "Paper, no real money"}</b>, {usd(ctl.size_usd)} per trade. </>}
            {!stopped && ctl?.day_stopped && "Today's loss limit was reached. "}
            {stopped ? "Open positions can still sell." : "Stopping takes about 5 seconds to apply. Open positions can still sell."}
          </p>
        </div>
        <div className={s.switch}>
          {/* Stop is offered whenever we aren't sure buying is off. It never asks first. */}
          {(!stopped || ctlStale || sending === "resume") && (
            <button type="button" className={`${p.action} ${p.danger}`} disabled={sending === "stop"} onClick={stop} title={help("killSwitch")}>
              {sending === "stop" ? "Stopping..." : "Stop all buying"}
            </button>
          )}
          {stopped && !ctlStale && sending !== "stop" && (
            <button type="button" className={`${p.action} ${p.primary}`} disabled={sending !== null} onClick={() => setAskResume(true)}>
              {sending === "resume" ? "Resuming..." : "Resume buying"}
            </button>
          )}
        </div>
      </section>

      <div className={s.bar}>
        <Seg value={shown} onChange={setView} options={[{ v: "paper", label: "Paper results", title: help("paper") }, { v: "live", label: "Real results", title: help("live") }]} />
        {!stale && !error && <Freshness {...{ updatedAt, error, stale, reload }} />}
      </div>
      {(stale || error) && <Freshness {...{ updatedAt, error, stale, reload }} />}

      <Hero label={`Closed today, ${shown === "live" ? "real money" : "paper"}`} value={<span className={pnlClass(data?.day_realized_usd)}>{usd(data?.day_realized_usd, true)}</span>} />
      <section className={p.section} aria-label="Limits">
        <Facts rows={[
          ["Today with open positions", usd(data?.day_result_usd, true)],
          ["Stops buying for the day at", data ? (data.daily_loss_limit_usd ? usd(-data.daily_loss_limit_usd) : "No limit") : "-"],
          ["Open positions", data ? `${open.length}${data.max_open_positions ? ` of ${data.max_open_positions}` : ""}` : "-"],
          ["Sells on its own if down", data ? (data.stop_loss_pct ? `${data.stop_loss_pct}%` : "Never") : "-"],
          ["Price vs paper copies", data?.gap_samples ? `${num(Math.abs(data.avg_gap_vs_sim_pct), 2)}% ${data.avg_gap_vs_sim_pct > 0 ? "worse" : "better"}, ${data.gap_samples} orders` : "No orders yet"],
        ]} />
      </section>

      <section className={p.section} aria-label="Open positions">
        <h3>Open positions</h3>
        {open.length === 0 && <div className="empty">{data ? `No open ${shown} positions. The auto-trader buys when a live wallet does.` : error ? "Not loaded" : "Loading..."}</div>}
        <ul className={s.positions}>
          {open.map((x) => {
            const lock = locks[x.id], state = lock && sellState(lock, x.id, fills);
            return (
              <li key={x.id}>
                <div className={s.who}>
                  <WalletName addr={x.wallet} names={names} />
                  <span className={s.meta}>
                    <a className="mono" href={`https://pump.fun/coin/${x.mint}`} target="_blank" rel="noreferrer">{short(x.mint)}</a>, bought {ago(x.opened_at)}
                  </span>
                </div>
                <div className={s.worth}>
                  <b><Mark p={x} /></b>
                  <span className={s.meta}>if sold now, paid {usd(x.cost_sol * x.sol_usd)}</span>
                </div>
                {lock ? (
                  <div className={s.selling} role="status">
                    <span>
                      {state === "retrying" ? `Selling ${amount(lock.pct)} failed. The auto-trader keeps trying.`
                        : overdue(state, lock, Date.now()) ? "No result yet. The sale may still go through, so check your trading wallet before selling again."
                          : `Selling ${amount(lock.pct)}, waiting for the result.`}
                    </span>
                    {state === "retrying" && <button type="button" className={p.quiet} onClick={() => setAsk({ pos: x, pct: 100 })}>Sell all now</button>}
                    {overdue(state, lock, Date.now()) && (
                      <button type="button" className={p.quiet} onClick={() => setLocks(setLock(x.id, null))}>Allow another sale</button>
                    )}
                  </div>
                ) : (
                  <div className={s.sell}>
                    <button type="button" className={p.action} onClick={() => setAsk({ pos: x, pct: 50 })}>Sell half</button>
                    <button type="button" className={p.action} onClick={() => setAsk({ pos: x, pct: 100 })}>Sell all</button>
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      </section>

      <details className={`${p.section} ${p.more}`}>
        <summary>Closed positions, last 30 days ({closed.length})</summary>
        <Table rows={closed} rowKey={(x) => x.id} initialSort={{ key: "r", desc: true }} empty={`No closed ${shown} positions`} cols={[
          { key: "w", label: "Copying", render: (x) => <WalletName addr={x.wallet} names={names} /> },
          { key: "p", label: "Result", num: true, sort: (x) => (x.proceeds_sol - x.cost_sol) * x.sol_usd,
            render: (x) => <span className={pnlClass(x.proceeds_sol - x.cost_sol)}>{usd((x.proceeds_sol - x.cost_sol) * x.sol_usd, true)}</span> },
          { key: "r", label: "Closed", sort: (x) => x.closed_at ?? "", render: (x) => time(x.closed_at) },
          { key: "o", label: "Opened", sort: (x) => x.opened_at, render: (x) => time(x.opened_at) },
          { key: "t", label: "Token", render: (x) => <span className="mono">{short(x.mint)}</span> },
          { key: "c", label: "Cost", num: true, render: (x) => sol(x.cost_sol) },
        ]} />
      </details>
      <details className={`${p.section} ${p.more}`}>
        <summary>Orders vs paper copies ({fills.length})</summary>
        <Table rows={fills} rowKey={(f) => f.id} empty={`No ${shown} orders yet`} cols={[
          { key: "t", label: "Sent", render: (f) => time(f.sent_at) },
          { key: "st", label: "Status", render: (f) => <span className={`badge ${f.status === "failed" ? "failed" : ""}`} title={f.error}>{f.status}</span> },
          { key: "side", label: "Side", render: (f) => `${f.side}${f.reason !== "copy" ? ` (${f.reason})` : ""}` },
          { key: "w", label: "Copying", render: (f) => <WalletName addr={f.wallet} names={names} /> },
          { key: "px", label: "Our price", num: true, render: (f) => <span className="mono">{price(f.fill_price)}</span> },
          { key: "sim", label: "Paper +2s", num: true, render: (f) => <span className="mono">{price(f.sim_fill_price)}</span> },
          { key: "lat", label: "Delay", help: "Time from their trade to our order landing.", num: true, render: (f) => f.filled_at ? `${((new Date(f.filled_at).getTime() - new Date(f.target_at).getTime()) / 1000).toFixed(1)}s` : "-" },
          { key: "fee", label: "Fees", num: true, render: (f) => sol(f.fees_sol) },
          { key: "err", label: "Error", render: (f) => <span className="muted">{f.error}</span> },
        ]} />
      </details>

      {askResume && ctl && (
        <Confirm title={real ? "Resume buying with real money?" : "Resume paper buying?"} action="Resume buying" danger={real}
          disabled={ctlStale || !loaded} onConfirm={resume} onClose={() => setAskResume(false)}>
          <p>The auto-trader will copy the next buy from any live wallet.</p>
          <Facts rows={[
            ["Will copy", loaded ? copying.join(", ") || "No live wallets" : "Checking..."],
            ["Per trade", usd(ctl.size_usd)],
            ["Closed today", <span key="d" className={pnlClass(ctl.day_realized_usd)}>{usd(ctl.day_realized_usd, true)}</span>],
            ["Daily loss limit", !limit ? "No limit" : ctl.day_stopped ? `${usd(limit)}, reached, so nothing is bought until tomorrow` : usd(limit)],
            ["Open positions", `${(ctl.positions ?? []).filter((x) => x.status === "open").length}${ctl.max_open_positions ? ` of ${ctl.max_open_positions}` : ""}`],
          ]} />
          {ctlStale && <p role="alert">These numbers are old. Wait for a fresh update before resuming.</p>}
        </Confirm>
      )}
      {ask && (
        <Confirm title={`Sell ${amount(ask.pct)} of this position?`} action={`Sell ${amount(ask.pct)}`} danger={ask.pos.mode === "live"}
          disabled={!askPos || !maySell(locks[ask.pos.id], ask.pct, locks[ask.pos.id] && sellState(locks[ask.pos.id], ask.pos.id, fills))} onConfirm={() => sell(ask.pos, ask.pct)} onClose={() => setAsk(null)}>
          <p>{ask.pos.mode === "live" ? "This sells real tokens at the market price." : "This is a paper position. No real money moves."}</p>
          {askPos ? (
            <Facts rows={[
              ["Copying", names.get(askPos.wallet) ?? short(askPos.wallet)],
              ["Token", short(askPos.mint)],
              ["Paid", usd(askPos.cost_sol * askPos.sol_usd)],
              ["Whole position if sold now", askPos.mark_pnl_usd == null ? "No price" : <Mark key="n" p={askPos} />],
            ]} />
          ) : <p role="alert">This position is no longer open here.</p>}
          {stale && <p role="alert">This estimate is old. The real price may be different.</p>}
        </Confirm>
      )}
    </>
  );
}
