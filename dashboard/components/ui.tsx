"use client";
import { useEffect, useId, useMemo, useState } from "react";
import Link from "next/link";
import { LiveFill, PricedIn, Trade, unpriced } from "@/lib/api";
import { num, pnlClass, short, usd } from "@/lib/format";
import { STATUS_HELP, STATUS_LABEL, help as helpFor } from "@/lib/glossary";

// Term underlines a word and explains it: on hover, or on tap since phones can't hover.
export function Term({ help, children }: { help: string; children: React.ReactNode }) {
  const id = useId();
  return (
    <>
      <button type="button" className="term" title={help} popoverTarget={id}>{children}</button>
      <span id={id} popover="auto" className="help">{help}</span>
    </>
  );
}

// Hero is the one number a page is about, with what changed under it.
export function Hero({ label, value, children }: { label: string; value: React.ReactNode; children?: React.ReactNode }) {
  return (
    <section className="hero" aria-label={label}>
      <div className="hero-label">{label}</div>
      <div className="hero-value">{value}</div>
      {children}
    </section>
  );
}

// Mark is what an open position would make if sold now, saying so when its price is missing or old.
export function Mark({ p }: { p: { mark_pnl_usd?: number; mark_stale?: boolean } }) {
  if (p.mark_pnl_usd == null) return <span className="muted">no price</span>;
  return <><span className={pnlClass(p.mark_pnl_usd)}>{usd(p.mark_pnl_usd, true)}</span>{p.mark_stale && <span className="muted"> old price</span>}</>;
}

export function Stat({ label, value, hint, tone, help }: { label: string; value: React.ReactNode; hint?: React.ReactNode; tone?: number; help?: string }) {
  return (
    <div className="card stat">
      <div className="label">{help ? <Term help={help}>{label}</Term> : label}</div>
      <div className={`value ${tone !== undefined ? pnlClass(tone) : ""}`}>{value}</div>
      {hint && <div className="hint">{hint}</div>}
    </div>
  );
}

// Err covers both ways a page can be wrong: no data at all, or numbers that stopped
// updating. Pass everything useApi returns (<Err {...api} />) to get the second one.
const OLD_MS = 3 * 60_000;
export function Err({ error, updatedAt }: { error: string | null; updatedAt?: number | null }) {
  const [now, setNow] = useState(0);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 15_000);
    return () => clearInterval(t);
  }, []);
  if (updatedAt && (error || now - updatedAt > OLD_MS)) {
    const at = new Date(updatedAt).toLocaleString([], { weekday: "short", hour: "numeric", minute: "2-digit" });
    return (
      <div className="err old" role="status">
        Old numbers, last updated {at}. {error ? `Refreshing failed: ${error}. ` : ""}Trying again on its own.
      </div>
    );
  }
  if (!error) return null;
  return <div className="err" role="alert">Could not load data: {error}. Is the API running? Start it with <span className="mono">make up</span>.</div>;
}

export function Seg<T extends string | number>({ value, options, onChange }: {
  value: T; options: { v: T; label: string; title?: string }[]; onChange: (v: T) => void;
}) {
  return (
    <div className="seg" role="group">
      {options.map((o) => (
        <button key={String(o.v)} type="button" className={o.v === value ? "on" : ""} aria-pressed={o.v === value} title={o.title} onClick={() => onChange(o.v)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

export type Col<T> = {
  key: string;
  label: string;
  // Plain-language explanation shown on hover over the column header.
  help?: string;
  num?: boolean;
  // Hidden on phone widths so the key numbers stay on screen.
  hideSm?: boolean;
  sort?: (r: T) => number | string;
  render: (r: T) => React.ReactNode;
};

export function Table<T>({ rows, cols, initialSort, empty = "Nothing yet", rowKey, loading }: {
  rows: T[]; cols: Col<T>[]; initialSort?: { key: string; desc: boolean }; empty?: React.ReactNode; rowKey: (r: T) => string; loading?: boolean;
}) {
  const [sort, setSort] = useState(initialSort);
  const sorted = useMemo(() => {
    const c = cols.find((x) => x.key === sort?.key);
    if (!c?.sort || !sort) return rows;
    const f = c.sort;
    return [...rows].sort((a, b) => {
      const x = f(a), y = f(b);
      const r = x < y ? -1 : x > y ? 1 : 0;
      return sort.desc ? -r : r;
    });
  }, [rows, cols, sort]);
  if (!rows.length) return <div className="empty">{loading ? "Loading..." : empty}</div>;
  return (
    <div className="table-wrap">
      <table>
        <thead>
          <tr>
            {cols.map((c) => (
              <th key={c.key} className={`${c.num ? "num" : ""} ${c.sort ? "sortable" : ""} ${c.hideSm ? "hide-sm" : ""}`} title={c.help}
                aria-sort={sort?.key === c.key ? (sort.desc ? "descending" : "ascending") : undefined}>
                {c.sort ? (
                  <button type="button" onClick={() => setSort({ key: c.key, desc: sort?.key === c.key ? !sort.desc : true })}>
                    <span className={c.help ? "term" : ""}>{c.label}</span>{sort?.key === c.key && <span aria-hidden="true">{sort.desc ? " ↓" : " ↑"}</span>}
                  </button>
                ) : <span className={c.help ? "term" : ""}>{c.label}</span>}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {sorted.map((r) => (
            <tr key={rowKey(r)}>
              {cols.map((c) => (
                <td key={c.key} className={`${c.num ? "num" : ""} ${c.hideSm ? "hide-sm" : ""}`}>{c.render(r)}</td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// WalletName shows a wallet by its label ("dash") instead of 4ESz..EAau, linking to its page.
export function WalletName({ addr, names }: { addr: string; names: Map<string, string> }) {
  const n = names.get(addr);
  return (
    <Link href={`/wallets/${addr}`} title={addr}>
      {n ? <b>{n}</b> : <span className="mono">{short(addr)}</span>}
    </Link>
  );
}

// Coin links a coin to its pump.fun page, and says what it is priced in when that isn't SOL.
export function Coin({ mint, pricedIn }: { mint: string; pricedIn?: PricedIn }) {
  const token = pricedIn?.[mint];
  return (
    <>
      <a className="mono" href={`https://pump.fun/coin/${mint}`} target="_blank" rel="noreferrer">{short(mint)}</a>
      {token && <span className="priced" title={helpFor("pricedIn")}> priced in {token}</span>}
    </>
  );
}

// TradeSol is how much SOL a wallet's trade was worth.
export function TradeSol({ t }: { t: Trade }) {
  return unpriced(t) ? <span className="muted" title="We couldn't work out this trade's price in SOL">-</span> : num(t.sol_amount, 3);
}

// TxLink opens a transaction on Solscan. An exit we only noticed by checking a balance has none.
export function TxLink({ sig }: { sig?: string }) {
  if (!sig) return "-";
  if (sig.startsWith("exit-check:")) {
    return <span className="muted" title="They no longer hold this token but we saw no sell (moved to another account, or sold on an exchange we don't read). Treated as a full exit.">exit found by balance check</span>;
  }
  return <a className="mono muted" href={`https://solscan.io/tx/${sig}`} target="_blank" rel="noreferrer">{short(sig)}</a>;
}

export function StatusBadge({ status, title = STATUS_HELP[status] }: { status: string; title?: string }) {
  return <span className={`badge ${status === "paused" ? "bench" : status}`} title={title}>{STATUS_LABEL[status] ?? status}</span>;
}

// The auto-trader's orders, described the same way wherever they are listed.
export function OrderStatus({ f }: { f: LiveFill }) {
  const badge = <span className={`badge ${f.status === "failed" ? "failed" : ""}`} title={f.error}>{f.status}</span>;
  return f.signature ? <a href={`https://solscan.io/tx/${f.signature}`} target="_blank" rel="noreferrer">{badge}</a> : badge;
}
export const orderSide = (f: LiveFill) => `${f.side}${f.reason !== "copy" ? ` (${f.reason.replace(/_/g, " ")})` : ""}`;
export const orderDelay = (f: LiveFill) =>
  f.filled_at ? `${((new Date(f.filled_at).getTime() - new Date(f.target_at).getTime()) / 1000).toFixed(1)}s` : "-";
