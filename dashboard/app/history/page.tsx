"use client";
import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useState } from "react";
import { Chevron, WEEKDAYS, compact, fmtDay, tint } from "@/components/PnlCalendar";
import { Err, Stat } from "@/components/ui";
import { Wallet, useApi, useWalletNames } from "@/lib/api";
import { pnlClass, short, ssol, usd } from "@/lib/format";
import { STATUS_LABEL } from "@/lib/glossary";
import { History, HistoryDay, Unit, gapReasons, monthCells, monthsBetween, openMonth, shift, summarize } from "./history";

const exactSol = (n: number) => `${n > 0 ? "+" : ""}${n.toLocaleString("en-US", { maximumFractionDigits: 3 })} SOL`;
const money = (n: number, unit: Unit) => (unit === "usd" ? usd(n, true) : ssol(n));
const monthName = (m: string) => new Date(`${m}-01T12:00:00Z`).toLocaleDateString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });
const fullDate = (d: string) => new Date(`${d}T12:00:00Z`).toLocaleDateString("en-US", { month: "short", day: "numeric", year: "numeric", timeZone: "UTC" });

export default function HistoryPage() {
  return <Suspense fallback={<div className="empty">Loading...</div>}><HistoryView /></Suspense>;
}

// The wallet lives in the address bar, so other pages can link straight to one. None: your own.
function HistoryView() {
  const wallet = useSearchParams().get("wallet") ?? "";
  const router = useRouter();
  const { names, wallets } = useWalletNames();
  const nameOf = (a: string) => names.get(a) ?? short(a);
  const group = (label: string, match: (w: Wallet) => boolean) => {
    const ws = wallets.filter(match);
    return ws.length > 0 && <optgroup label={label}>{ws.map((w) => <option key={w.address} value={w.address}>{nameOf(w.address)}</option>)}</optgroup>;
  };
  const listed = wallets.some((w) => w.address === wallet);
  return (
    <>
      <div className="page-head">
        <div>
          <h2>P&amp;L history</h2>
          <div className="sub">
            {wallet ? <>What {nameOf(wallet)} made on their own trades, before fees. Not our profit.</> : <>Your closed real-money copies, after recorded fees.</>}
            {" "}Our paper copies are on the <Link href="/calendar" className="link">P&amp;L calendar</Link>.
          </div>
        </div>
      </div>
      <div className="toolbar">
        <select value={wallet} aria-label="Whose trades" onChange={(e) => router.replace(e.target.value ? `/history?wallet=${encodeURIComponent(e.target.value)}` : "/history", { scroll: false })}>
          <option value="">My real trades</option>
          {group(STATUS_LABEL.live, (w) => w.status === "live")}
          {group(STATUS_LABEL.bench, (w) => w.status === "bench" || w.status === "paused")}
          {group("Former wallets", (w) => w.status === "dropped")}
          {wallet && !listed && <option value={wallet}>{nameOf(wallet)}</option>}
        </select>
        {wallet && <Link href={`/wallets/${encodeURIComponent(wallet)}`} className="link">Wallet profile</Link>}
      </div>
      <WalletHistory key={wallet} wallet={wallet} name={wallet ? nameOf(wallet) : ""} />
    </>
  );
}

function WalletHistory({ wallet, name }: { wallet: string; name: string }) {
  const [thisMonth] = useState(() => new Date().toISOString().slice(0, 7));
  const [picked, setPicked] = useState<string | null>(null);
  const [sel, setSel] = useState<string | null>(null);
  const path = (m: string) => `history?month=${m}&wallet=${encodeURIComponent(wallet)}`;
  // Any month's answer says when the trades on record start and end. This one finds the month to open on.
  const range = useApi<History>(path(thisMonth), 60000);
  const first = range.data?.first_date, last = range.data?.last_date;
  const want = picked ?? (first && last ? openMonth(first, last, thisMonth) : null);
  const other = useApi<History>(want && want !== thisMonth ? path(want) : null, 60000);
  // Nothing in the month before after all: open on this one.
  const bare = !picked && other.data && !other.data.days?.length && last?.slice(0, 7) === thisMonth;
  const month = bare ? thisMonth : want;
  const api = month === thisMonth ? range : other;

  if (!range.data) return range.error ? <Err error={range.error} /> : <div className="empty">Loading...</div>;
  const scan = range.data.coverage;
  const scanDate = (at: string) => new Date(at).toLocaleDateString("en-US", { timeZone: range.data!.timezone, month: "short", day: "numeric", year: "numeric" });
  const coverage = wallet && <p className="sub">
    {!scan ? "We have only the trades we saw while watching, so some may be missing."
      : !scan.covered_from ? `We could not check their past trades on ${scanDate(scan.run_at)}, so some may be missing.`
      : scan.complete ? `All trades checked from ${scanDate(scan.covered_from)} to ${scanDate(scan.run_at)}.`
      : `Trades checked from ${scanDate(scan.covered_from)} to ${scanDate(scan.run_at)}. Earlier ones may be missing.`}
    {scan && scan.tx_errors > 0 && ` ${scan.tx_errors} could not be read.`}
  </p>;
  if (!first || !last || !month) {
    return (
      <div className="card"><div className="empty">
        {wallet ? <>No closed trades on record for {name} yet.</> : <>No real trades on record for your wallet yet. Pick a trader above to see theirs.</>}
        {range.data.unmatched > 0 && <> {leftOut(range.data.unmatched, range.data.gaps)}</>}
      </div>{coverage}</div>
    );
  }

  const months = monthsBetween(first, last);
  const go = (m: string) => { setPicked(m); setSel(null); };
  const days = api.data?.days ?? [];
  const s = summarize(days);
  const day = days.find((d) => d.date === sel);
  const count = monthCells(month).filter(Boolean).length;
  const tz = range.data.timezone;
  const eastern = tz === "America/Toronto" || tz === "America/New_York";
  const unmatched = api.data?.unmatched ?? 0;
  const gaps = api.data?.gap_days ?? {};
  return (
    <>
      <Err {...api} />
      {coverage}
      <div className="card cal-hist">
        <div className="cal-head">
          <select value={month} onChange={(e) => go(e.target.value)} aria-label="Month">
            {months.map((m) => <option key={m} value={m}>{monthName(m)}</option>)}
          </select>
          {month !== months[0] && <button type="button" className="btn" onClick={() => go(months[0])}>Latest</button>}
          <button type="button" className="btn icon" onClick={() => go(shift(month, -1))} disabled={month <= months[months.length - 1]} aria-label="Previous month"><Chevron d="M14.5 6 8.5 12l6 6" /></button>
          <button type="button" className="btn icon" onClick={() => go(shift(month, 1))} disabled={month >= months[0]} aria-label="Next month"><Chevron d="m9.5 6 6 6-6 6" /></button>
        </div>
        {!api.data ? <div className="empty" role="status">{api.error ? `${monthName(month)} did not load` : `Loading ${monthName(month)}...`}</div> : <>
          <MonthResult s={s} active={days.length} excluded={unmatched} />
          <Grid month={month} days={days} gaps={gaps} s={s} first={first} last={last} sel={sel} onSelect={setSel} />
          <div className="cal-readout" role="status">
            {day ? <DayResult d={day} excluded={gaps[day.date] ?? 0} /> : days.length > 0 ? <span className="muted">Each day shows profit or loss, then coins won and lost. Pick a day for exact numbers.</span> : null}
          </div>
        </>}
      </div>
      {api.data && days.length > 0 && (
        <div className="grid stats" style={{ marginTop: 24 }}>
          <Stat label="Green days" value={`${s.green} of ${days.length}`} hint="days that ended up" />
          <Stat label="Best day" value={money(s.pnl(s.best!), s.unit)} tone={s.pnl(s.best!)} hint={fmtDay(s.best!.date)} />
          <Stat label="Worst day" value={money(s.pnl(s.worst!), s.unit)} tone={s.pnl(s.worst!)} hint={fmtDay(s.worst!.date)} />
        </div>
      )}
      <section className="cal-caveats" aria-label="About this data">
        <h3>What this covers</h3>
        <ul className="plain">
          <li>We have trades from {fullDate(first)} to {fullDate(last)}{api.data && <>, on {days.length} of {count} days in {monthName(month)}</>}.</li>
          <li>{wallet ? "A blank day has no sale we could count. Only pump.fun and PumpSwap trades are included." : "A blank day has no closed trade."}</li>
          {s.unpriced > 0 && <li>{s.unpriced} {s.unpriced === 1 ? "day has" : "days have"} no dollar price on record, so this month is shown in SOL.</li>}
          {unmatched > 0 && <li>{leftOut(unmatched, api.data?.gaps)}</li>}
          {api.data?.truncated && <li role="alert">History reached the record limit. Earlier activity may be missing.</li>}
          <li>{wallet ? "Sales of the same coin on one day count as one win or loss." : "Each closed position counts once. Open positions are excluded."}</li>
          <li>Days follow {eastern ? "Eastern time" : tz}.</li>
        </ul>
      </section>
    </>
  );
}

const excludedNote = (n: number) => `${n.toLocaleString("en-US")} left out`;
const leftOut = (n: number, gaps?: Record<string, number>) => `${excludedNote(n)} of these totals: ${gapReasons(gaps) || "we could not work out the result"}.`;

// The month's total, with wins and losses on one scale.
function MonthResult({ s, active, excluded }: { s: ReturnType<typeof summarize>; active: number; excluded: number }) {
  if (!active) return <div className="cal-sum"><span className="muted">{excluded > 0 ? `Nothing we could count this month, ${excludedNote(excluded)}` : "No closed trades on record this month"}</span></div>;
  const decided = s.wins + s.losses;
  const bar = (n: number, cls: string) => <i className={cls} style={{ width: `${(n / Math.max(s.wins, s.losses, 1)) * 100}%` }} />;
  return (
    <div className="cal-sum">
      <div>
        <div className={`hero-value ${pnlClass(s.total)}`}>{money(s.total, s.unit)}</div>
        {s.unit === "usd" && <div className="sub">{ssol(s.sol)}</div>}
      </div>
      <div className="versus">
        <span>Won</span>{bar(s.wins, "")}<b>{s.wins.toLocaleString("en-US")}</b>
        <span>Lost</span>{bar(s.losses, "down")}<b>{s.losses.toLocaleString("en-US")}</b>
        <span className="sub">{decided ? `${Math.round((s.wins / decided) * 100)}% won` : "No wins or losses"}{s.flat > 0 && `, ${s.flat} broke even`}{excluded > 0 && `, ${excludedNote(excluded)}`}</span>
      </div>
    </div>
  );
}

function Grid({ month, days, gaps, s, first, last, sel, onSelect }: {
  month: string; days: HistoryDay[]; gaps: Record<string, number>; s: ReturnType<typeof summarize>; first: string; last: string; sel: string | null; onSelect: (d: string | null) => void;
}) {
  const byDate = new Map(days.map((d) => [d.date, d]));
  const maxAbs = Math.max(...days.map((d) => Math.abs(s.pnl(d)))) || 1;
  return (
    <div className="cal" role="group" aria-label={`P&L for ${monthName(month)}`}>
      <div className="cal-row cal-dow" aria-hidden="true">{WEEKDAYS.map((d) => <div key={d}>{d}</div>)}</div>
      <div className="cal-row">
        {monthCells(month).map((date, i) => {
          if (!date) return <div key={i} className="cal-cell" />;
          const d = byDate.get(date), n = Number(date.slice(8)), gap = gaps[date] ?? 0;
          const excluded = gap > 0 && <span className="cal-wl cal-out">{excludedNote(gap)}</span>;
          if (!d) return <div key={date} className={`cal-cell${date >= first && date <= last ? " quiet" : ""}`}><span className="cal-day">{n}</span>{excluded}</div>;
          const pnl = s.pnl(d);
          return (
            <button key={date} type="button" aria-pressed={sel === date} onClick={() => onSelect(sel === date ? null : date)}
              aria-label={`${fmtDay(date)}: ${money(pnl, s.unit)}, ${d.wins} won, ${d.losses} lost${d.flat ? `, ${d.flat} broke even` : ""}${gap ? `, ${excludedNote(gap)}` : ""}`}
              className={`cal-cell${pnl > 0 ? " won" : pnl < 0 ? " lost" : ""}${sel === date ? " sel" : ""}`} style={pnl ? tint(pnl, maxAbs) : undefined}>
              <span className="cal-day">{n}</span>
              <span className="cal-pnl"><span className="full">{money(pnl, s.unit)}</span><span className="compact">{compact(pnl)}</span></span>
              <span className="cal-wl"><span className="full">{d.wins}W {d.losses}L</span><span className="compact">{d.wins}-{d.losses}</span></span>
              {excluded}
            </button>
          );
        })}
      </div>
    </div>
  );
}

function DayResult({ d, excluded }: { d: HistoryDay; excluded: number }) {
  return (
    <>
      <b>{fmtDay(d.date)}</b>
      {d.pnl_usd != null && <span className={pnlClass(d.pnl_usd)}>{usd(d.pnl_usd, true)}</span>}
      <span className={d.pnl_usd == null ? pnlClass(d.pnl_sol) : "muted"}>{exactSol(d.pnl_sol)}</span>
      <span>{d.wins} won, {d.losses} lost{d.flat > 0 && `, ${d.flat} broke even`}{excluded > 0 && `, ${excludedNote(excluded)}`}</span>
    </>
  );
}
