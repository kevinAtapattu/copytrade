"use client";
import Link from "next/link";
import { useState } from "react";
import { Confirm, Freshness, Notice, useStale } from "@/app/executor/parts";
import { Col, Seg, Table } from "@/components/ui";
import { CompareSummary, Score, Wallet, useApi } from "@/lib/api";
import { ago, dur, num, pct, pnlClass, short, spct, ssol, usd } from "@/lib/format";
import { STATUS_HELP, STATUS_LABEL, help } from "@/lib/glossary";
import { MakeLive } from "./MakeLive";
import { LAST, PROOF_COPIES, VERDICT, copyOnly, copyRank, copyTone, missing, noHistory, scoreParts, verdictCounts, verdictWhy } from "./score";
import { useWalletActions } from "./useWalletActions";
import s from "./wallets.module.css";

type Row = Wallet & { scores: Record<string, Record<string, Score>>; open_positions: number; compare?: CompareSummary; trades_24h: number; quiet?: boolean };

export default function WalletsPage() {
  const [delay, setDelay] = useState(2);
  const [rankBy, setRankBy] = useState<"copy" | "score" | "total" | "best" | "active">("copy");
  const [win, setWin] = useState(30);
  const [showDropped, setShowDropped] = useState(false);
  const [more, setMore] = useState(false);
  const { data, error, updatedAt, reload, loading } = useApi<Row[]>(`wallets${showDropped ? "?dropped=1" : ""}`);
  const [addr, setAddr] = useState("");
  const [label, setLabel] = useState("");
  const stale = useStale(updatedAt, error, 60000);
  const { busy, problems, dismiss, done, clearDone, setStatus, remove, add } = useWalletActions(reload);
  const [ask, setAsk] = useState<{ row: Row; what: "live" | "remove" } | null>(null);
  const nameOf = (r: Row) => r.label || short(r.address);

  const sc = (r: Row) => r.scores?.[String(delay)]?.[String(win)];
  const parts = (r: Row) => scoreParts(sc(r));
  const only = (r: Row) => copyOnly(Object.values(r.scores ?? {}).map((w) => w["30"]));
  // Ranking: "copy" = what copying only them would have made us. "score" = their past trades and our copies combined, "best" = our avg return per copied token at the selected delay (quality),
  // "active" = their trades in the last 24h, "total" = our total paper PnL (quality x activity).
  const rankVal = (r: Row): number => {
    const d = String(delay), c = r.compare;
    if (rankBy === "copy") return copyRank(only(r));
    if (rankBy === "score") return parts(r)?.total ?? LAST;
    if (rankBy === "active") return r.trades_24h ?? 0;
    if (!c?.copied?.[d]) return -1e9; // no copies yet: bottom
    return rankBy === "best" ? c.our_avg_pct[d] : c.our_pnl_usd[d];
  };
  const ranked = (rs: Row[]) => [...rs].sort((a, b) => rankVal(b) - rankVal(a) || (b.trades_24h ?? 0) - (a.trades_24h ?? 0));
  const cols: Col<Row>[] = [
    { key: "rank", label: "#", num: true, render: (r) => <span className="muted">{rankOf.get(r.address) ?? ""}</span> },
    { key: "wallet", label: "Wallet", render: (r) => (<>
      <Link href={`/wallets/${r.address}`} title={r.address}>
        {r.label ? <b>{r.label}</b> : <span className="mono">{short(r.address)}</span>}
      </Link>
      {r.quiet && <span className="hide-sm"> <span className="badge" title={help("lowData")}>low-data</span></span>}
    </>) },
    { key: "only", label: "If you copied only them", help: help("copyOnly"), num: true, sort: (r) => copyRank(only(r)),
      render: (r) => {
        const c = only(r);
        if (!c) return <span className="muted">Not estimated yet</span>;
        return <>
          {c.copies > 0 && <b className={`${s.main} ${copyTone(c)}`}>{usd(c.pnl_usd, true, 0)}</b>}
          <span className={c.verdict === "promising" ? `${s.under} pos` : s.under} title={verdictWhy(c)}>
            {VERDICT[c.verdict]}{c.verdict === "lucky" && <>, <span className={s.nobreak}>{usd(c.pnl_ex_best_usd, true, 0)} without it</span></>}{c.days < 29.5 && <>, <span className={s.nobreak}>{num(c.days, 0)} days only</span></>}
          </span>
        </>;
      } },
    { key: "score", label: "Score", help: `${help("score")} ${help("provisional")}`, num: true, sort: (r) => parts(r)?.total ?? LAST,
      render: (r) => {
        const h = parts(r);
        if (h?.total === undefined) return <span className="muted">Not enough data</span>;
        return <><b className={pnlClass(h.total)}>{num(h.total)}</b>{h.provisional && <span className={s.under} title={`Provisional: ${missing(h).join(", ")}`}>provisional</span>}</>;
      } },
    { key: "hist", label: "They made", help: `Last ${win} days. ${help("history")}`, num: true, sort: (r) => parts(r)?.pnlSol ?? LAST,
      render: (r) => {
        const h = parts(r);
        if (!h?.days) return <span className="muted">{noHistory(h)}</span>;
        return <><span className={pnlClass(h.pnlSol)}>{ssol(h.pnlSol)}</span><span className={s.under}>{h.wins}W {h.losses}L<span className="hide-sm">, {h.days} day{h.days === 1 ? "" : "s"}</span>{h.partial && ", partial"}</span></>;
      } },
    { key: "tot", label: "Our copies made", help: `What all our $25 paper copies of this wallet made in the last 14 days, ${delay}s late, after fees, closed plus open.`, num: true, sort: (r) => r.compare?.our_pnl_usd?.[String(delay)] ?? -1e9,
      render: (r) => { const v = r.compare?.our_pnl_usd?.[String(delay)]; const n = r.compare?.copied?.[String(delay)] ?? 0;
        return v == null || !n ? <span className="muted">No copies</span> : <><span className={pnlClass(v)}>{usd(v, true)}</span><span className={s.under}>{n} {n === 1 ? "copy" : "copies"}{n < PROOF_COPIES && ", too few"}</span></>; } },
    { key: "pnl", label: `Paper PnL ${win}d`, help: help("simPnl"), num: true, sort: (r) => sc(r)?.pnl_usd ?? -1e9, render: (r) => <span className={pnlClass(sc(r)?.pnl_usd)}>{usd(sc(r)?.pnl_usd, true)}</span> },
    { key: "exbest", label: "Without best trade", help: help("exBest"), num: true, sort: (r) => sc(r)?.pnl_ex_best_usd ?? -1e9,
      render: (r) => <span className={pnlClass(sc(r)?.pnl_ex_best_usd)}>{usd(sc(r)?.pnl_ex_best_usd, true)}{sc(r)?.lucky_trade ? " (lucky)" : ""}</span> },
    { key: "vs", label: "Them vs us (14d)", help: help("themVsUs"), num: true, sort: (r) => r.compare?.our_avg_pct?.[String(delay)] ?? -1e9,
      render: (r) => {
        const c = r.compare, d = String(delay), n = c?.copied?.[d] ?? 0;
        if (!c || !n) return <span className="muted">{c?.tokens ? `${c.tokens} tokens, no copies yet` : "-"}</span>;
        return (
          <span title={`Average return per token over the ${n} tokens we copied at +${delay}s. Them = their own trades; us = our $25 paper copy after delay, fees and slippage.`}>
            <span className={pnlClass(c.their_same_pct[d])}>{spct(c.their_same_pct[d])}</span>
            <span className="muted"> vs </span>
            <b className={pnlClass(c.our_avg_pct[d])}>{spct(c.our_avg_pct[d])}</b>
            <span className="muted"> · {n}</span>
          </span>
        );
      } },
    { key: "t24", label: "Trades 24h", help: "How many trades they made in the last 24 hours. Not every trade becomes a copy: we copy only the first buy of each token, and skip tokens priced in another coin.", num: true, sort: (r) => r.trades_24h ?? 0, render: (r) => r.trades_24h ?? 0 },
    { key: "hold", label: "Their typical hold", help: help("hold"), num: true, sort: (r) => r.compare?.hold_median_s ?? -1,
      render: (r) => (r.compare?.hold_median_s ? dur(r.compare.hold_median_s) : <span className="muted">-</span>) },
    { key: "win", label: "Won (closed)", help: `${help("winRate")} Open copies don't count until they're sold.`, num: true, sort: (r) => sc(r)?.win_rate ?? 0,
      render: (r) => sc(r)?.closed ? <span title={`${Math.round((sc(r)!.win_rate) * sc(r)!.closed)} of ${sc(r)!.closed} closed copies made money`}>{pct(sc(r)?.win_rate, 0)} <span className="muted">of {sc(r)!.closed}</span></span> : <span className="muted">-</span> },
    { key: "status", label: "Status", sort: (r) => (r.status === "live" ? 0 : r.status === "dropped" ? 2 : 1),
      render: (r) => <span className="row nowrap">
        <span className={`badge ${r.status === "paused" ? "bench" : r.status}`} title={`${STATUS_HELP[r.status] ?? ""}${r.reason ? `\n\nLast change: ${r.reason}` : ""}`}>{STATUS_LABEL[r.status] ?? r.status}</span>
        {r.quiet && <span className="badge" title={help("lowData")}>low-data feed</span>}
      </span> },
    { key: "dd", label: "Max drawdown", help: help("drawdown"), num: true, sort: (r) => sc(r)?.max_drawdown ?? 0, render: (r) => pct(sc(r)?.max_drawdown) },
    { key: "ahold", label: "Our avg hold", help: help("hold"), num: true, sort: (r) => sc(r)?.avg_hold_s ?? 0, render: (r) => dur(sc(r)?.avg_hold_s) },
    { key: "tpd", label: "Trades/day", num: true, sort: (r) => sc(r)?.trades_per_day ?? 0, render: (r) => num(sc(r)?.trades_per_day, 1) },
    { key: "n", label: "Positions", num: true, sort: (r) => sc(r)?.positions ?? 0, render: (r) => sc(r)?.positions ?? 0 },
    { key: "days", label: "Days watched", num: true, sort: (r) => sc(r)?.active_days ?? 0, render: (r) => `${num(sc(r)?.active_days, 1)}d` },
    { key: "last", label: "Last trade", sort: (r) => r.last_trade_at ?? "", render: (r) => ago(r.last_trade_at) },
    { key: "src", label: "Found by", render: (r) => <span className="muted" title={r.reason}>{r.source}</span> },
    { key: "act", label: "", render: (r) => (
      <div className="row nowrap">
        {(r.status === "bench" || r.status === "paused") && <button className="btn small primary" disabled={busy.includes(r.address)} title="See its record, then let the auto-trader copy it"
          onClick={() => setAsk({ row: r, what: "live" })}>Make live</button>}
        {r.status === "live" && <button className="btn small" disabled={busy.includes(r.address)} title="Stop the auto-trader copying it; keep watching on paper" onClick={() => setStatus(r.address, nameOf(r), "bench")}>Stop live</button>}
        {r.status !== "dropped"
          ? <span className="hide-sm"><button className="btn small danger" disabled={busy.includes(r.address)} title="Stop tracking this wallet" onClick={() => setAsk({ row: r, what: "remove" })}>Remove</button></span>
          : <button className="btn small" disabled={busy.includes(r.address)} onClick={() => add(r.address)}>Re-add</button>}
      </div>
    ) },
  ];
  // Core columns first; the rest behind "More columns" so a new trader isn't buried.
  // Status lives in the section headings (Live / Watching); it's a column only under More columns.
  const core = new Set(["rank", "wallet", "only", "hist", "tot", "t24", "act"]);
  // Phones keep the estimate next to what they made. Live wallets swap the second for Stop live;
  // the wallet's page has the rest.
  const shown = (phone: string[]) => more ? cols : cols.filter((c) => core.has(c.key)).map((c) => ({ ...c, hideSm: !phone.includes(c.key) }));
  const live = ranked((data ?? []).filter((r) => r.status === "live"));
  const rest = ranked((data ?? []).filter((r) => r.status !== "live"));
  const all = (data ?? []).filter((r) => r.status !== "dropped");
  const best = all.filter((r) => only(r)?.verdict === "promising").sort((a, b) => copyRank(only(b)) - copyRank(only(a))).slice(0, 3);
  const size = all.map(only).find(Boolean)?.size_usd;
  const rankOf = new Map<string, number>();
  [live, rest].forEach((list) => list.forEach((r, i) => rankOf.set(r.address, i + 1)));
  return (
    <>
      <div className="page-head">
        <div>
          <h2>Wallets</h2>
          <div className="sub">{rankBy === "copy" ? "Ranked by what you would have made copying only that trader for 30 days, leaving out their best coin. Promising ones come first."
            : rankBy === "score" ? "Ranked by current score: our paper copies plus their own past trades. Wallets without enough data come last."
            : rankBy === "active" ? "Ranked by their trades in the last 24 hours."
            : `Ranked by what copying each one would have made us, ${delay}s late, after fees.`} Hover a column name for what it means.</div>
        </div>
      </div>
      {size !== undefined && <section className={s.best} aria-label="Best to copy">
        {best.length ? <>
          <h3>Best to copy right now</h3>
          <ol>{best.map((r) => { const c = only(r)!; return (
            <li key={r.address}>
              <Link href={`/wallets/${r.address}`}><b>{nameOf(r)}</b></Link>
              <b className="pos">{usd(c.pnl_usd, true, 0)}</b>
              <span className="sub">{usd(c.pnl_ex_best_usd, true, 0)} without the best coin, {c.copies} copies</span>
            </li>); })}</ol>
        </> : <h3>Nobody is worth copying right now</h3>}
        <p>{best.length ? "Everyone else: " : `Of ${all.length} traders, `}{verdictCounts(all.map(only))}.</p>
        <p className="sub">Estimates at {usd(size, false, 0)} a coin, with our delay and all fees. Going live still needs proof from paper copies.</p>
      </section>}
      <div className="toolbar">
        <label className="field"><span>Rank by</span>
          <Seg value={rankBy} onChange={setRankBy} options={[
            { v: "copy", label: "Copying them", title: help("copyOnly") },
            { v: "score", label: "Score", title: help("score") },
            { v: "total", label: "Most profit", title: "Our total paper profit copying them" },
            { v: "best", label: "Best per trade", title: "Our average return per token copied" },
            { v: "active", label: "Most active", title: "Their trades in the last 24 hours" }]} />
        </label>
        <label className="field"><span>Copy delay</span>
          <Seg value={delay} onChange={setDelay} options={[2, 10, 60].map((d) => ({ v: d, label: `+${d}s`, title: help("delay") }))} />
        </label>
        <label className="field"><span>Window</span>
          <Seg value={win} onChange={setWin} options={[{ v: 14, label: "14 days" }, { v: 30, label: "30 days" }]} />
        </label>
        <label className="check"><input type="checkbox" checked={more} onChange={(e) => setMore(e.target.checked)} /> More columns</label>
        <label className="check"><input type="checkbox" checked={showDropped} onChange={(e) => setShowDropped(e.target.checked)} /> Show removed</label>
      </div>
      <Freshness {...{ updatedAt, error, stale, reload }} />
      {Object.entries(problems).map(([k, text]) => <Notice key={k} bad onDismiss={() => dismiss(k)}>{text}</Notice>)}
      {done && <Notice onDismiss={clearDone}>{done}</Notice>}
      <div className="card" style={{ marginBottom: 14 }}>
        <h3><span className="term" title={help("liveWallet")}>Live</span> ({live.length})</h3>
        <Table rows={live} cols={shown(["wallet", "only", "act"])} rowKey={(r) => r.address} loading={loading}
          empty="No live wallets yet. Make a wallet live once it has stayed profitable on paper for 2+ weeks." />
      </div>
      <div className="card" style={{ marginBottom: 14 }}>
        <h3><span className="term" title={help("watching")}>Watching</span> ({rest.length})</h3>
        <div className={more ? "" : s.list}><Table rows={rest} cols={shown(["wallet", "only", "hist"])} rowKey={(r) => r.address} loading={loading} empty="No wallets yet. Add one below, or let Discovery find some." /></div>
      </div>
      <details className="card">
        <summary>Add a wallet to watch</summary>
        <form className="row" style={{ marginTop: 12 }} onSubmit={(e) => {
          e.preventDefault();
          add(addr.trim(), label.trim()).then((ok) => { if (ok) { setAddr(""); setLabel(""); } });
        }}>
          <input placeholder="Solana wallet address" aria-label="Solana wallet address" value={addr} onChange={(e) => setAddr(e.target.value)} className="grow" required minLength={32} />
          <input placeholder="Name (optional)" aria-label="Name (optional)" value={label} onChange={(e) => setLabel(e.target.value)} />
          <button className="btn primary" type="submit" disabled={!addr.trim() || busy.includes(addr.trim())}>Start watching</button>
        </form>
      </details>
      {ask?.what === "live" && (() => {
        const r = data?.find((x) => x.address === ask.row.address) ?? ask.row;
        return <MakeLive name={nameOf(r)} s14={r.scores?.["2"]?.["14"]} s30={r.scores?.["2"]?.["30"]} stale={stale}
          onConfirm={() => setStatus(r.address, nameOf(r), "live")} onClose={() => setAsk(null)} />;
      })()}
      {ask?.what === "remove" && (
        <Confirm title={`Stop tracking ${nameOf(ask.row)}?`} action="Remove" danger onConfirm={() => remove(ask.row.address, nameOf(ask.row))} onClose={() => setAsk(null)}>
          <p>{ask.row.status === "live" ? "The auto-trader stops copying it too. " : ""}Its history is kept, and you can add it again later.</p>
        </Confirm>
      )}
    </>
  );
}
