"use client";
import { useEffect, useMemo, useRef, useState } from "react";
import { Coin, Err, Stat } from "@/components/ui";
import { PricedIn } from "@/lib/api";
import { dur, pnlClass, short, usd } from "@/lib/format";

export type Copy = { mint: string; opened_at: string; closed_at?: string; cost_usd: number; us_usd: number; them_usd: number | null };
export type DayWallet = { address: string; us_usd: number; them_usd: number; closed: number; won: number; copies?: Copy[] };
export type Day = { date: string; us_usd: number; them_usd: number; closed: number; won: number; picks?: string[]; wallets?: DayWallet[] };
export type Calendar = {
  tz: string; delay: number; pick: string; n: number; today: string; days: Day[]; open_usd: number; open: number;
  picks_today: string[] | null; wallets?: { address: string; pnl_usd: number }[]; day?: Day; strict?: boolean; loose_us_usd?: number;
  priced_in?: PricedIn; // for the coins in day
  winners?: { address: string; us_usd: number; closed: number }[];
};

// What MonthGrid and DayDetail link up by: closing a day puts focus back on its cell.
const cellId = (date: string) => `day-${date}`;
export const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const pad = (n: number) => String(n).padStart(2, "0");
const key = (y: number, m: number, d: number) => `${y}-${pad(m + 1)}-${pad(d)}`;

// The shown month and its days. Today comes only from the API: a date computed here
// would be baked in when the page is pre-rendered at build time, and hydration keeps
// those stale attributes.
export function useMonth(today: string, days: Day[] | undefined) {
  const [month, setMonth] = useState<{ y: number; m: number } | null>(null);
  const at = (d: string) => ({ y: Number(d.slice(0, 4)), m: Number(d.slice(5, 7)) - 1 });
  // Opens on the last month with results, so a new month doesn't look like missing data.
  const cur = month ?? at(days?.at(-1)?.date ?? today);
  const prefix = `${cur.y}-${pad(cur.m + 1)}`;
  const monthDays = (days ?? []).filter((d) => d.date.startsWith(prefix));
  const step = (n: number) => {
    const d = new Date(Date.UTC(cur.y, cur.m + n, 1));
    setMonth({ y: d.getUTCFullYear(), m: d.getUTCMonth() });
  };
  const name = new Date(Date.UTC(cur.y, cur.m, 1)).toLocaleDateString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });
  return { cur, name, monthDays, step, moved: prefix !== today.slice(0, 7), last: prefix >= today.slice(0, 7), reset: () => setMonth(at(today)) };
}

export function monthTotals(monthDays: Day[]) {
  const us = monthDays.reduce((s, d) => s + d.us_usd, 0);
  const them = monthDays.reduce((s, d) => s + d.them_usd, 0);
  const green = monthDays.filter((d) => d.us_usd > 0).length;
  const best = monthDays.reduce<Day | null>((b, d) => (!b || d.us_usd > b.us_usd ? d : b), null);
  const worst = monthDays.reduce<Day | null>((b, d) => (!b || d.us_usd < b.us_usd ? d : b), null);
  return { us, them, green, best, worst };
}

const kept = (us: number, them: number) =>
  us > 0 && them > 0 ? `we kept ${Math.round((us / them) * 100)}%` : `us minus them ${usd(us - them, true)}`;

export function keptHint(us: number, them: number) {
  return `them ${usd(them, true)}, ${kept(us, them)}`;
}

// MonthSummary is the month's total, and how much of their result reached us.
export function MonthSummary({ monthDays }: { monthDays: Day[] }) {
  if (!monthDays.length) return <div className="cal-sum"><span className="muted">No trades closed this month</span></div>;
  const { us, them } = monthTotals(monthDays);
  const max = Math.max(Math.abs(us), Math.abs(them), 0.01);
  const bar = (v: number, cls: string) => <i className={`${cls} ${v < 0 ? "down" : ""}`} style={{ width: `${(Math.abs(v) / max) * 100}%` }} />;
  const k = kept(us, them);
  return (
    <div className="cal-sum">
      <div className={`hero-value ${pnlClass(us)}`}>{usd(us, true)}</div>
      <div className="versus">
        <span>Us</span>{bar(us, "us")}<b>{usd(us, true)}</b>
        <span>Them</span>{bar(them, "them")}<b>{usd(them, true)}</b>
        <span className="sub">{k[0].toUpperCase() + k.slice(1)}</span>
      </div>
    </div>
  );
}

export function MonthGrid({ days, today, month, sel, onSelect, children }: {
  days: Day[]; today: string; month: ReturnType<typeof useMonth>; sel: string | null; onSelect: (d: string | null) => void;
  children?: React.ReactNode;
}) {
  const { cur, name: monthName, monthDays, step, moved, last, reset } = month;
  const byDate = useMemo(() => new Map(days.map((d) => [d.date, d])), [days]);
  const maxAbs = Math.max(1, ...monthDays.map((d) => Math.abs(d.us_usd)));
  const first = new Date(Date.UTC(cur.y, cur.m, 1)).getUTCDay();
  const count = new Date(Date.UTC(cur.y, cur.m + 1, 0)).getUTCDate();
  const cells: (number | null)[] = [...Array(first).fill(null), ...Array.from({ length: count }, (_, i) => i + 1)];
  while (cells.length % 7) cells.push(null);
  const weeks = Array.from({ length: cells.length / 7 }, (_, i) => {
    const wk = cells.slice(i * 7, i * 7 + 7);
    const wkDays = wk.map((d) => (d ? byDate.get(key(cur.y, cur.m, d)) : undefined)).filter(Boolean) as Day[];
    const dates = wk.filter((d) => d !== null);
    return { wk, traded: wkDays.length > 0, us: wkDays.reduce((s, d) => s + d.us_usd, 0), them: wkDays.reduce((s, d) => s + d.them_usd, 0),
      span: dates.length > 1 ? `${dates[0]} to ${dates[dates.length - 1]}` : String(dates[0]) };
  });
  return (
    <>
      <div className="cal-head">
        <h3 aria-live="polite">{monthName}</h3>
        {moved && <button type="button" className="btn" onClick={reset}>Today</button>}
        <button type="button" className="btn icon" onClick={() => step(-1)} aria-label="Previous month"><Chevron d="M14.5 6 8.5 12l6 6" /></button>
        <button type="button" className="btn icon" onClick={() => step(1)} disabled={last} aria-label="Next month"><Chevron d="m9.5 6 6 6-6 6" /></button>
      </div>
      {children}
      <div className="cal" role="group" aria-label={`P&L for ${monthName}`}>
        <div className="cal-row cal-dow" aria-hidden="true">
          {WEEKDAYS.map((d) => <div key={d}>{d}</div>)}
          <div className="cal-week">Week</div>
        </div>
        {weeks.map((w, i) => (
            <div className="cal-row" key={i}>
              {w.wk.map((d, j) => {
                if (!d) return <div key={j} className="cal-cell" />;
                const k = key(cur.y, cur.m, d);
                const x = byDate.get(k);
                const label = x ? `${fmtDay(k)}: us ${usd(x.us_usd, true)}, them ${usd(x.them_usd, true)}, ${x.closed} copies closed, ${x.won} won`
                  : `${fmtDay(k)}: no copies closed`;
                return (
                  <button key={j} id={cellId(k)} type="button" aria-label={label} title={label} aria-pressed={sel === k} aria-current={k === today ? "date" : undefined}
                    onClick={() => onSelect(sel === k ? null : k)} disabled={k > today}
                    className={`cal-cell${x ? (x.us_usd >= 0 ? " won" : " lost") : ""}${k === today ? " today" : ""}${sel === k ? " sel" : ""}`}
                    style={x ? tint(x.us_usd, maxAbs) : undefined}>
                    <span className="cal-day">{d}</span>
                    {x && <span className="cal-pnl"><span className="full">{usd(x.us_usd, true)}</span><span className="compact">{compact(x.us_usd)}</span></span>}
                    {x && <span className="cal-n">them {usd(x.them_usd, true)}</span>}
                  </button>
                );
              })}
              <div className="cal-cell cal-week">
                {w.traded && <><span className={pnlClass(w.us)}><span className="sr">Week, us </span>{usd(w.us, true)}</span><span className="cal-n">them {usd(w.them, true)}</span></>}
              </div>
            </div>
        ))}
      </div>
      {/* Phones have no room for the week column, so it folds away here. */}
      {monthDays.length > 0 && (
        <details className="cal-weeks">
          <summary>Weekly totals</summary>
          <div className="table-wrap"><table>
            <thead><tr><th>{monthName.split(" ")[0]}</th><th className="num">Them</th><th className="num">Us</th></tr></thead>
            <tbody>
              {weeks.filter((w) => w.traded).map((w) => (
                <tr key={w.span}><td>{w.span}</td><td className="num muted">{usd(w.them, true)}</td><td className={`num ${pnlClass(w.us)}`}>{usd(w.us, true)}</td></tr>
              ))}
            </tbody>
          </table></div>
        </details>
      )}
    </>
  );
}

// One day's closed copies, as a tab per trader (one tab when showing a single wallet).
export function DayDetail({ date, day, pricedIn, error, name, note, onClose, size = "$25 copies", themHint = "their trades, scaled to $25" }: {
  date: string; day?: Day; pricedIn?: PricedIn; error?: string | null; name: (a: string) => string; note?: React.ReactNode; onClose: () => void;
  size?: string; themHint?: string; // what "us" and "them" mean, for the stat hints
}) {
  const ws = day?.wallets ?? [];
  const [tab, setTab] = useState(0);
  const us = ws.reduce((s, w) => s + w.us_usd, 0);
  const them = ws.reduce((s, w) => s + w.them_usd, 0);
  const w = ws[Math.min(tab, ws.length - 1)];
  // It opens below the calendar, off screen on a phone: bring it into view once its trades are in.
  const card = useRef<HTMLDivElement>(null);
  const shown = useRef(false);
  useEffect(() => {
    if (!day || shown.current) return;
    shown.current = true;
    const still = matchMedia("(prefers-reduced-motion: reduce)").matches;
    card.current?.scrollIntoView({ block: "nearest", behavior: still ? "auto" : "smooth" });
  }, [day]);
  const close = () => { onClose(); document.getElementById(cellId(date))?.focus(); };
  return (
    <div className="card day-detail" ref={card} role="region" aria-label={`Trades closed ${fmtDay(date)}`}>
      <div className="cal-head">
        <h3 role="status">{fmtDay(date)}{ws.length > 0 && <>: us <span className={pnlClass(us)}>{usd(us, true)}</span>, them <span className={pnlClass(them)}>{usd(them, true)}</span></>}</h3>
        <button type="button" className="btn" onClick={close}>Close</button>
      </div>
      {!day && error && <Err error={error} />}
      {day && note && <div className="sub" style={{ marginBottom: 12 }}>{note}</div>}
      {!day ? !error && <div className="empty">Loading...</div> : ws.length === 0 ? <div className="empty">No copies closed this day.</div> : (
        <>
          {ws.length > 1 && (
            <div className="tabs" role="group" aria-label="Traders this day">
              {ws.map((x, i) => (
                <button key={x.address} type="button" aria-pressed={x === w} className={x === w ? "on" : ""} onClick={() => setTab(i)}>
                  <span className="muted">#{i + 1}</span> {name(x.address)} <span className={pnlClass(x.us_usd)}>{usd(x.us_usd, true)}</span>
                </button>
              ))}
            </div>
          )}
          <div>
            <div className="grid stats" style={{ marginBottom: 16 }}>
              <Stat label="Us" value={usd(w.us_usd, true)} tone={w.us_usd} hint={`our ${size}`} />
              <Stat label="Them" value={usd(w.them_usd, true)} tone={w.them_usd} hint={themHint} />
              <Stat label="Us minus them" value={usd(w.us_usd - w.them_usd, true)} hint="what copying late cost or gained" />
              <Stat label="Closed" value={`${w.won} of ${w.closed} won`} hint={short(w.address)} />
            </div>
            <div className="table-wrap">
              <table>
                <thead><tr><th>Token</th><th className="num">Held</th><th className="num hide-sm">In</th><th className="num">Them</th><th className="num">Us</th><th className="num hide-sm">Us minus them</th></tr></thead>
                <tbody>
                  {(w.copies ?? []).map((c) => (
                    <tr key={c.mint + c.opened_at}>
                      <td><Coin mint={c.mint} pricedIn={pricedIn} /></td>
                      <td className="num muted">{c.closed_at ? dur((Date.parse(c.closed_at) - Date.parse(c.opened_at)) / 1000) : "-"}</td>
                      <td className="num hide-sm muted">{usd(c.cost_usd)}</td>
                      <td className={`num ${pnlClass(c.them_usd)}`}>{c.them_usd == null ? "-" : usd(c.them_usd, true)}</td>
                      <td className={`num ${pnlClass(c.us_usd)}`}>{usd(c.us_usd, true)}</td>
                      <td className="num hide-sm muted">{c.them_usd == null ? "-" : usd(c.us_usd - c.them_usd, true)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        </>
      )}
    </div>
  );
}

// Day color grows with the size of the day's result (square root, so small days still show).
export function tint(pnl: number, maxAbs: number) {
  const a = 8 + Math.round(30 * Math.sqrt(Math.min(Math.abs(pnl) / maxAbs, 1)));
  return { background: `color-mix(in srgb, var(${pnl >= 0 ? "--good" : "--critical"}) ${a}%, var(--surface-1))` };
}

// Phone-width cells: at most 5 characters, no dollar sign (+0.42, -7.5, +124, +1.2k).
export function compact(n: number) {
  const a = Math.abs(n);
  if (a < 0.005) return "0";
  return `${n < 0 ? "-" : "+"}${a >= 999500 ? `${(a / 1e6).toFixed(1)}M` : a >= 9950 ? `${Math.round(a / 1000)}k` : a >= 999.5 ? `${(a / 1000).toFixed(1)}k` : a >= 9.95 ? Math.round(a) : a >= 0.995 ? a.toFixed(1) : a.toFixed(2)}`;
}

export function Chevron({ d }: { d: string }) {
  return (
    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d={d} />
    </svg>
  );
}

export function fmtDay(d: string) {
  return new Date(`${d}T12:00:00Z`).toLocaleDateString("en-US", { weekday: "short", month: "short", day: "numeric", timeZone: "UTC" });
}
