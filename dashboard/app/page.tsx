"use client";
import Link from "next/link";
import { useState } from "react";
import LineChart, { mergeSeries } from "@/components/LineChart";
import { Err, Hero, Mark, Seg, Stat, Table, Term, WalletName } from "@/components/ui";
import { LiveFill, LivePosition, Point, Score, SimPosition, Wallet, useApi, useEvents, useWalletNames } from "@/lib/api";
import { ago, num, pnlClass, short, sol, usd } from "@/lib/format";
import { help } from "@/lib/glossary";
import { useView } from "@/lib/view";
import { VERDICT, copyOnly, copyTone, verdictCounts, verdictWhy } from "./wallets/score";
import w from "./wallets/wallets.module.css";

// Open trades come with how far to trust their price.
type Marked = { mark_stale?: boolean };
type Open = { closed_usd: number; closed: number; won: number; open_usd: number; open_cost_usd: number; open: number; open_unpriced?: number; open_stale?: number };
type Overview = {
  delay: number; scope: string; wallet_counts: Record<string, number>; bankroll_usd: number;
  pnl: { day: number; week: number; month: number; all: number };
  today: Open & { tz: string };
  equity: Point[]; exec_equity: Point[]; open_positions: (SimPosition & Marked)[]; exec_open: (LivePosition & Marked)[] | null; exec_mode: string; positions: number;
  run_mode: string; live_wallets: string[] | null;
  exec_today: Open;
  exec_pnl: { week: number; all: number; since: string | null };
  wallet: { address: string; balance_sol: number; sol_usd?: number } | null;
};

export default function OverviewPage() {
  const { view, ready, error } = useView();
  if (!ready) return error ? <Err error={error} /> : <div className="empty">Loading...</div>;
  return view === "real" ? <RealOverview /> : <PaperOverview />;
}

// What today's finished trades made, under the balance.
function Today({ t, what, tz }: { t: Open; what: string; tz: string }) {
  return (
    <div className="hero-change">
      <b className={pnlClass(t.closed_usd)}>{usd(t.closed_usd, true)}</b> today, {t.won} of {t.closed} <Term help={help("closed")}>closed {what}</Term> won
      <div className="sub">Since midnight {tz}, after fees</div>
    </div>
  );
}

// Says when the open total leans on missing or old prices.
function openHint(t: Open, what: string) {
  if (!t.open) return "nothing open";
  const doubts = [t.open_unpriced && `${t.open_unpriced} without a price, counted as break-even`, t.open_stale && `${t.open_stale} on an old price`].filter(Boolean);
  return `${t.open} ${what}, ${usd(t.open_cost_usd)} in, not final${doubts.length ? `. ${doubts.join(", ")}` : ""}`;
}

// RealOverview is the live wallet: its balance, what the auto-trader made, and
// its open trades and orders. Only the wallets being copied appear.
function RealOverview() {
  const api = useApi<Overview>("overview?mode=live");
  const { data, error } = api;
  const { names } = useWalletNames();
  const orders = useApi<{ fills: LiveFill[] | null }>("executor?mode=live&limit=15", 10000);
  const ex = orders.data;
  if (!data) return <><div className="page-head"><h2>Overview</h2></div>{error ? <Err error={error} /> : <div className="empty">Loading...</div>}</>;
  const t = data.exec_today;
  const w = data.wallet;
  const rows = mergeSeries({ exec: data.exec_equity });
  const who = (data.live_wallets ?? []).map((a) => names.get(a) ?? short(a));
  return (
    <>
      <div className="page-head">
        <div>
          <h2>Overview</h2>
          <div className="sub">
            Real money: your wallet{w ? <> <a className="mono link" href={`https://solscan.io/account/${w.address}`} target="_blank" rel="noreferrer">{short(w.address)}</a></> : ""}{" "}
            copying {who.length ? who.join(", ") : "no one yet"}. Results are after all fees.
          </div>
        </div>
      </div>
      <Err {...api} />
      <Hero label="Wallet balance" value={w ? (w.sol_usd ? usd(w.balance_sol * w.sol_usd) : sol(w.balance_sol)) : "-"}>
        <Today t={t} what="trades" tz="Eastern" />
        <div className="sub">{w ? `${sol(w.balance_sol)} free to trade. Open trades are on top of this.` : "No trading wallet set"}</div>
        <Link href="/history" className="btn hero-link">P&amp;L history by day</Link>
      </Hero>
      <div className="card" style={{ marginBottom: 24 }}>
        <h3>Real P&amp;L by day</h3>
        {rows.length < 2 ? <div className="empty">This fills in after the first days of live trading.</div>
          : <LineChart rows={rows} series={[{ key: "exec", label: "Real money", color: "var(--series-2)" }]} />}
      </div>
      <div className="grid stats">
        <Stat label="Open right now" help={help("open")} value={usd(t.open_usd, true)} tone={t.open ? t.open_usd : undefined} hint={openHint(t, t.open > 1 ? "trades" : "trade")} />
        <Stat label="Since going live" value={usd(data.exec_pnl.all, true)} tone={data.exec_pnl.all}
          hint={data.exec_pnl.since ? `closed + open, since ${new Date(data.exec_pnl.since).toLocaleDateString([], { month: "short", day: "numeric" })}` : "no trades yet"} />
        <Stat label="Copying" value={who.length ? who.join(", ") : "-"} hint={<Link href="/executor" className="link">limits and controls</Link>} />
      </div>
      <div className="grid two" style={{ marginTop: 24 }}>
        <div className="card">
          <h3>Open trades ({data.exec_open?.length ?? 0})</h3>
          <Table rows={data.exec_open ?? []} rowKey={(p) => p.id} initialSort={{ key: "opened", desc: true }}
            empty="Nothing open. A trade opens here when a wallet you copy buys."
            cols={[
              { key: "wallet", label: "Copying", render: (p) => <WalletName addr={p.wallet} names={names} /> },
              { key: "mint", label: "Token", render: (p) => <a className="mono" href={`https://pump.fun/coin/${p.mint}`} target="_blank" rel="noreferrer">{short(p.mint)}</a> },
              { key: "opened", label: "Opened", sort: (p) => p.opened_at, render: (p) => ago(p.opened_at) },
              { key: "cost", label: "In", num: true, hideSm: true, render: (p) => usd(p.cost_sol * p.sol_usd) },
              { key: "mark", label: "Now", help: help("open"), num: true, sort: (p) => p.mark_pnl_usd ?? 0, render: (p) => <Mark p={p} /> },
            ]} />
        </div>
        <div className="card">
          <h3>Recent orders</h3>
          <Err {...orders} />
          <div className="sub" style={{ marginBottom: 8 }}>Skipped buys of coins priced in something other than SOL are left out; the Auto-trader page lists them.</div>
          <Table rows={(ex?.fills ?? []).filter((f) => !f.error?.startsWith("not on a SOL bonding curve"))} rowKey={(f) => f.id} loading={orders.loading} empty={orders.error ? "Orders didn't load." : "No real orders yet. The first one goes out on the next buy by a wallet you copy."}
            cols={[
              { key: "t", label: "Sent", render: (f) => new Date(f.sent_at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) },
              { key: "st", label: "Status", render: (f) => f.signature ? <a href={`https://solscan.io/tx/${f.signature}`} target="_blank" rel="noreferrer"
                className={`badge ${f.status === "failed" ? "failed" : ""}`} title={f.error}>{f.status}</a>
                : <span className={`badge ${f.status === "failed" ? "failed" : ""}`} title={f.error}>{f.status}</span> },
              { key: "side", label: "Order", render: (f) => `${f.side}${f.reason !== "copy" ? ` (${f.reason.replace(/_/g, " ")})` : ""}` },
              { key: "mint", label: "Token", render: (f) => <span className="mono">{short(f.mint)}</span> },
              { key: "amt", label: "SOL", num: true, render: (f) => f.status === "filled" ? num(f.sol_amount, 4) : "-" },
              { key: "lat", label: "Delay", help: "Time from their trade to our order landing.", num: true,
                render: (f) => f.filled_at ? `${((new Date(f.filled_at).getTime() - new Date(f.target_at).getTime()) / 1000).toFixed(1)}s` : "-" },
            ]} />
        </div>
      </div>
    </>
  );
}

// OnePerson lists what copying one trader, and nobody else, would have made. Most profit
// first, with the verdict beside it: the top one may have had a single lucky coin.
function OnePerson() {
  const api = useApi<(Wallet & { scores?: Record<string, Record<string, Score>> })[]>("wallets", 60000);
  const all = (api.data ?? []).flatMap((r) => {
    const c = copyOnly(Object.values(r.scores ?? {}).map((x) => x["30"]));
    return c ? [{ r, c }] : [];
  });
  const top = all.filter((x) => x.c.verdict !== "thin").sort((a, b) => b.c.pnl_usd - a.c.pnl_usd).slice(0, 5);
  const good = all.filter((x) => x.c.verdict === "promising").length;
  return (
    <section className={w.best} aria-label="Profit per trader">
      <Err {...api} />
      {!api.data ? !api.error && <div className="empty">Loading...</div> : !all.length ? <p>No estimates yet. They appear after the next scoring run.</p> : <>
        <h3>{good ? `${good} ${good === 1 ? "trader looks" : "traders look"} worth copying` : "Nobody is worth copying right now"}</h3>
        <p className="sub">Most profit from copying one trader for 30 days, {usd(all[0].c.size_usd, false, 0)} a coin</p>
        <ol>{top.map(({ r, c }) => (
          <li key={r.address}>
            <Link href={`/wallets/${r.address}`}><b>{r.label || short(r.address)}</b></Link>
            <b className={copyTone(c)}>{usd(c.pnl_usd, true, 0)}</b>
            <span className="sub" title={verdictWhy(c)}>
              {VERDICT[c.verdict]}{c.verdict === "lucky" && `, ${usd(c.pnl_ex_best_usd, true, 0)} without it`}{c.days < 29.5 && `, ${num(c.days, 0)} days only`}
            </span>
          </li>))}</ol>
        <p className="sub">Of {all.length} traders, {verdictCounts(all.map((x) => x.c))}. Estimates, after our delay and all fees.</p>
        <Link href="/wallets" className="btn hero-link">See every trader</Link>
      </>}
    </section>
  );
}

function PaperOverview() {
  const [delay, setDelay] = useState(2);
  const [execView, setExecView] = useState<"" | "paper" | "live">("");
  const api = useApi<Overview>(`overview?delay=${delay}${execView ? `&mode=${execView}` : ""}`);
  const { data, error, loading } = api;
  const { names } = useWalletNames();
  const shownExec = (execView || data?.exec_mode || "paper") as "paper" | "live";
  const { events } = useEvents();
  const rows = mergeSeries({ sim: data?.equity, exec: data?.exec_equity });
  const hasExec = (data?.exec_equity?.length ?? 0) > 0;
  const counts = data?.wallet_counts ?? {};
  const live = counts.live ?? 0;
  const watching = (counts.bench ?? 0) + (counts.paused ?? 0);
  // With no live wallets the API adds up everyone we watch, a total nobody could earn.
  const nobody = !!data && live === 0;
  const t = data?.today;
  return (
    <>
      <div className="page-head">
        <div>
          <h2>Overview</h2>
          <div className="sub">
            {nobody ? "Paper mode. No trader is being copied with real money."
              : `Paper results: a $25 copy of every trade by live wallets, copied ${delay}s late, after fees and slippage.`}
          </div>
        </div>
        {!nobody && <div className="row">
          <Seg value={delay} onChange={setDelay} options={[2, 10, 60].map((d) => ({ v: d, label: `+${d}s`, title: help("delay") }))} />
        </div>}
      </div>
      <Err {...api} />
      {!data || !t ? !error && <div className="empty">Loading...</div> : <>
      {nobody ? <OnePerson /> : <>
      <Hero label="Paper balance" value={usd(data.bankroll_usd + data.pnl.all)}>
        <Today t={t} what="copies" tz={tzName(t.tz) ?? t.tz} />
        <div className="sub">Started at {usd(data.bankroll_usd)}. Pretend money.</div>
        <Link href="/history" className="btn hero-link">P&amp;L history by day</Link>
      </Hero>
      <div className="card" style={{ marginBottom: 24 }}>
        <h3>Paper balance change, by day{hasExec ? `, simulated vs auto-trader (${shownExec})` : ""}</h3>
        {rows.length < 3 && !loading ? (
          <div className="empty">
            {rows.length === 0 ? "No results yet. This fills in once copies start closing." :
              <>Only {rows.length} day{rows.length > 1 ? "s" : ""} of results so far ({rows.map((r) => `${new Date(`${r.x}T12:00:00Z`).toLocaleDateString([], { month: "short", day: "numeric" })}: ${usd(Number(r.sim), true)}`).join(", ")}). The chart appears after 3 days, when a trend starts to mean something.</>}
          </div>
        ) : (
          <LineChart rows={rows} series={[
            { key: "sim", label: `Paper copies +${delay}s`, color: "var(--series-1)" },
            ...(hasExec ? [{ key: "exec", label: `Auto-trader ${shownExec}`, color: "var(--series-2)" }] : []),
          ]} />
        )}
        {hasExec && (
          <div className="row" style={{ marginTop: 8 }}>
            <span className="sub">Auto-trader line:</span>
            <Seg value={shownExec} onChange={setExecView} options={[{ v: "paper", label: "Paper" }, { v: "live", label: "Live" }]} />
          </div>
        )}
      </div>
      <div className="grid stats">
        <Stat label="Open right now" help={help("open")} value={usd(t.open_usd, true)} tone={t.open_usd} hint={openHint(t, t.open > 1 ? "copies" : "copy")} />
        <Stat label="Last 7 days" value={usd(data.pnl.week, true)} tone={data.pnl.week} hint="closed + open" />
        <Stat label="Wallets" value={<>{watching} <span className="unit">watching</span></>} hint={`${live} live`} />
      </div>
      </>}
      <div className="grid two" style={{ marginTop: 24 }}>
        <div className="card">
          <h3>Open paper copies ({data?.open_positions?.length ?? 0})</h3>
          <Table rows={data?.open_positions ?? []} rowKey={(p) => p.id} loading={loading}
            empty="Nothing open. A copy opens here when a watched wallet buys."
            initialSort={{ key: "opened", desc: true }}
            cols={[
              { key: "wallet", label: "Copying", render: (p) => <WalletName addr={p.wallet} names={names} /> },
              { key: "mint", label: "Token", hideSm: true, render: (p) => <a className="mono" href={`https://pump.fun/coin/${p.mint}`} target="_blank" rel="noreferrer">{short(p.mint)}</a> },
              { key: "opened", label: "Opened", sort: (p) => p.opened_at, render: (p) => ago(p.opened_at) },
              { key: "mark", label: "Now", help: help("open"), num: true, sort: (p) => p.mark_pnl_usd ?? 0, render: (p) => <Mark p={p} /> },
            ]} />
          {(data?.exec_open?.length ?? 0) > 0 && (
            <>
              <h3 style={{ marginTop: 16 }}>Auto-trader open positions, {shownExec} ({data!.exec_open!.length})</h3>
              <Table rows={data!.exec_open ?? []} rowKey={(p) => p.id} cols={[
                { key: "mode", label: "Mode", render: (p) => <span className="badge">{p.mode}</span> },
                { key: "wallet", label: "Copying", render: (p) => <WalletName addr={p.wallet} names={names} /> },
                { key: "mint", label: "Token", render: (p) => <span className="mono">{short(p.mint)}</span> },
                { key: "cost", label: "Cost", num: true, render: (p) => usd(p.cost_sol * p.sol_usd) },
                { key: "held", label: "Tokens", num: true, render: (p) => num(p.tokens_held, 0) },
              ]} />
            </>
          )}
        </div>
        <div className="card">
          <h3>Activity</h3>
          <div className="events" aria-live="polite">
            {events.length === 0 && <div className="muted">Quiet so far. Copies, closes and alerts show up here as they happen.</div>}
            {events.map((e, i) => (
              <div key={i}>
                <span className="muted">{new Date(e.at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}</span>{" "}
                <span className={`badge ${e.kind === "error" ? "critical" : ""}`}>{KIND[e.kind] ?? e.kind.replace(/_/g, " ")}</span>{" "}
                {describe(e, names) || e.message}
              </div>
            ))}
          </div>
        </div>
      </div>
      </>}
    </>
  );
}

const KIND: Record<string, string> = {
  sim_fill: "paper copy", copy_closed: "copy closed", exec_closed: "auto-trader closed", live_fill: "auto-trader",
  rotation: "wallet", info: "note", error: "problem", discovery: "discovery",
};

function tzName(tz: string) {
  return tz === "America/Toronto" || tz === "America/New_York" ? "Eastern" : tz === "UTC" ? "UTC" : tz.split("/").pop()?.replace(/_/g, " ");
}

function describe(e: { kind: string; data?: unknown }, names: Map<string, string>) {
  const d = e.data as Record<string, unknown> | undefined;
  if (!d) return "";
  const who = (a: unknown) => names.get(String(a)) ?? short(String(a));
  if (e.kind === "sim_fill") return `${d.side === "buy" ? "Bought" : "Sold"} ${short(String(d.mint))} copying ${who(d.wallet)} (+${d.delay_s}s)`;
  return "";
}
