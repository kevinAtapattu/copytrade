"use client";
import Link from "next/link";
import { useParams } from "next/navigation";
import { useState } from "react";
import LineChart, { mergeSeries } from "@/components/LineChart";
import { Confirm, Facts, Freshness, Notice, useStale } from "@/app/executor/parts";
import p from "@/app/executor/parts.module.css";
import { Calendar, DayDetail, MonthGrid, fmtDay, keptHint, monthTotals, useMonth } from "@/components/PnlCalendar";
import { Hero, Seg, Stat, Table, Term } from "@/components/ui";
import { CompareRow, CompareSummary, Point, Rotation, Score, SimPosition, SimTrade, Trade, Wallet, evidence, useApi } from "@/lib/api";
import { ago, dur, num, pct, pnlClass, price, short, spct, ssol, time, usd } from "@/lib/format";
import { STATUS_HELP, STATUS_LABEL, help } from "@/lib/glossary";
import { Checks, MakeLive } from "../MakeLive";
import { VERDICT, copyOnly, copyTone, missing, noHistory, scoreParts, verdictWhy } from "../score";
import { useWalletActions } from "../useWalletActions";
import w from "../wallets.module.css";

type Detail = {
  wallet: Wallet; scores: Score[]; score_history: Record<string, Score[]>; equity: Record<string, Point[]>;
  trades: (Trade & { price: number; sims: Record<string, SimTrade> })[]; positions: SimPosition[]; rotations: Rotation[] | null;
  compare: CompareRow[] | null; compare_summary: CompareSummary;
};

const DELAYS = [2, 10, 60];

export default function WalletDetail() {
  const { address } = useParams<{ address: string }>();
  const { data, error, updatedAt, reload } = useApi<Detail>(`wallets/${address}`);
  const stale = useStale(updatedAt, error, 60000);
  const { busy, problems, dismiss, done, clearDone, setStatus, remove, add } = useWalletActions(reload);
  const [ask, setAsk] = useState<"live" | "remove" | null>(null);
  const [delay, setDelay] = useState(2);
  const s = (d: number, win: number) => data?.scores?.find((x) => x.delay_s === d && x.window_days === win);
  const rows = mergeSeries({ us: data?.equity?.[String(delay)] });
  const name = data?.wallet.label || short(address);
  const status = data?.wallet.status;
  const working = busy.includes(address);
  const now = s(delay, 14), ev = evidence(now), h = scoreParts(now), month = scoreParts(s(delay, 30));
  const only = copyOnly(data?.scores ?? []);
  const cs = data?.compare_summary, k = String(delay), copied = cs?.copied?.[k] ?? 0;

  return (
    <>
      <div className={w.head}>
        <div>
          <h2>{data ? name : "Wallet"}</h2>
          {data && status && <p><span className={`badge ${status === "paused" ? "bench" : status}`} title={STATUS_HELP[status]}>{STATUS_LABEL[status] ?? status}</span> {data.wallet.last_trade_at ? `Last trade ${ago(data.wallet.last_trade_at)}, found` : "Found"} by {data.wallet.source}</p>}
          <a className="mono addr muted" href={`https://solscan.io/account/${address}`} target="_blank" rel="noreferrer" title="Open on Solscan">{address}</a>
        </div>
        <div className={w.buttons}>
          {(status === "bench" || status === "paused") && <button type="button" className={`${p.action} ${p.primary}`} disabled={working} onClick={() => setAsk("live")}>{working ? "Working..." : "Make live"}</button>}
          {status === "live" && <button type="button" className={`${p.action} ${p.danger}`} disabled={working} onClick={() => setStatus(address, name, "bench")}>{working ? "Stopping..." : "Stop live"}</button>}
          {status === "dropped" && <button type="button" className={p.action} disabled={working} onClick={() => add(address)}>{working ? "Working..." : "Watch again"}</button>}
          <Link className={p.action} href={`/history?wallet=${address}`}>P&amp;L history</Link>
          <Link className={p.action} href="/wallets">All wallets</Link>
        </div>
      </div>
      {Object.entries(problems).map(([key, text]) => <Notice key={key} bad onDismiss={() => dismiss(key)}>{text}</Notice>)}
      {done && <Notice onDismiss={clearDone}>{done}</Notice>}
      {(stale || error) && <Freshness {...{ updatedAt, error, stale, reload }} />}

      <div className={w.top}>
        <div className={w.heroes}>
          <Hero label={`If you copied only them, last ${only ? num(only.days, 0) : 30} days`} value={!data ? "-" : !only?.copies ? <span className="muted">{only ? "No copies" : "Not estimated"}</span> : <span className={copyTone(only)}>{usd(only.pnl_usd, true, 0)}</span>}>
            {only && <div className={w.verdict}><b>{VERDICT[only.verdict]}.</b> {verdictWhy(only)}</div>}
            {!stale && !error && <Freshness {...{ updatedAt, error, stale, reload }} />}
          </Hero>
          {!!month?.days && <Hero label="They made, last 30 days" value={<span className={pnlClass(month.pnlSol)}>{ssol(month.pnlSol)}</span>}>
            <div className="sub">Their own money, before fees. Not our profit. <Link href={`/history?wallet=${address}`} className="link">See each day</Link></div>
          </Hero>}
        </div>
      </div>
      {!!only?.copies && <section className={p.section} aria-label="How the estimate adds up">
        <p className={w.assume}>An estimate, not a result: {usd(only.size_usd, false, 0)} on every coin they bought, at a price {pct(only.premium, 0)} worse than theirs because we are {only.delay_s}s late, sold 3% worse when they sold, after all fees. Coins they never sold count as worthless.</p>
        <div className={w.pair}>
          <Facts rows={[
            ["Without the best coin", <span key="b" className={pnlClass(only.pnl_ex_best_usd)}>{usd(only.pnl_ex_best_usd, true, 0)}</span>],
            [`In the last ${num(only.days / 2, 0)} days`, <span key="l" className={pnlClass(only.late_usd)}>{usd(only.late_usd, true, 0)}</span>],
            ["Average per copy", <span key="r" className={pnlClass(only.roi)}>{spct(only.roi, 1)}</span>],
            ["Coins copied", only.coins],
          ]} />
          <Facts rows={[
            ["They usually hold for", only.hold_s ? dur(only.hold_s) : "-"],
            ["Sold within a minute", pct(only.fast_share, 0)],
            ["First buyer of the coin", pct(only.launch_share, 0)],
            ["Coins left out", only.left_out],
          ]} />
        </div>
        <div className={`sub ${w.after}`}>{only.partial && "No full scan of this wallet, so some trades may be missing. "}Left out: coins priced in another token, or bought before our record starts.</div>
      </section>}
      <div className={w.top}>
        <h3 className={w.title}>Our paper copies</h3>
        <Seg value={delay} onChange={setDelay} options={DELAYS.map((d) => ({ v: d, label: `+${d}s`, title: help("delay") }))} />
      </div>
      {data && !rows.length && !now?.positions && <p className="sub">No paper copies yet.</p>}
      {(!data || rows.length > 0 || !!now?.positions) && <section className={p.section} aria-label="Our result">
        <div className={w.split}>
          <Facts rows={[
            ["Made in 14 days", <span key="m" className={pnlClass(now?.pnl_usd)}>{usd(now?.pnl_usd, true)}</span>],
            ["Without best trade", <span key="x" className={pnlClass(now?.pnl_ex_best_usd)}>{usd(now?.pnl_ex_best_usd, true)}</span>],
            ["Without best day", ev ? <span key="d" className={pnlClass(ev.exBestDay)}>{usd(ev.exBestDay, true)}</span> : "Unknown"],
            ["Copies that won", now?.closed ? `${pct(now.win_rate, 0)} of ${now.closed} closed` : "None closed yet"],
            ["Worst drop", pct(now?.max_drawdown, 0)],
            ["Average per token, us", copied ? <span key="u" className={pnlClass(cs!.our_avg_pct[k])}>{spct(cs!.our_avg_pct[k])}</span> : "No copies yet"],
            ["Average per token, them", copied ? <span key="t" className={pnlClass(cs!.their_same_pct[k])}>{spct(cs!.their_same_pct[k])}</span> : "-"],
          ]} />
          <div>
            <div className={w.label} style={{ marginBottom: 8 }}>Paper profit, last 30 days</div>
            {data ? <LineChart rows={rows} series={[{ key: "us", label: `+${delay}s`, color: "var(--series-1)" }]} height={240} /> : <div className="empty">{error ? "Not loaded" : "Loading..."}</div>}
          </div>
        </div>
      </section>}

      {data && (
        <section className={p.section}>
          <h3><Term help={help("score")}>Current score</Term>: {h?.total === undefined ? "not enough data" : <span className={pnlClass(h.total)}>{num(h.total)}</span>}</h3>
          <div className="sub">
            {h?.provisional && <><b>Provisional:</b> {missing(h).join(", ")}. </>}
            Uses our paper copies and their own past trades at +{delay}s, 14-day window.
          </div>
          <div className={w.pair}>
            <Facts rows={[
              ["Score from their past trades", h?.history === undefined ? "Not counted" : num(h.history)],
              ["Their profit, before fees", h?.days ? <span key="p" className={pnlClass(h.pnlSol)}>{ssol(h.pnlSol)}</span> : noHistory(h)],
              ["Won and lost, per coin per day", h?.days ? `${h.wins} won, ${h.losses} lost` : "-"],
              ["Days with results", h?.days || "-"],
              ["Sales we could not count", h?.days || h?.gaps ? num(h.gaps) : "-"],
            ]} />
            <Facts rows={[
              ["Score from our paper copies", h?.copy === undefined ? "Not enough copies" : num(h.copy)],
              ["Our paper profit, after fees", now?.positions ? <span key="c" className={pnlClass(now.pnl_usd)}>{usd(now.pnl_usd, true)}</span> : "No copies"],
              ["Paper copies", now?.positions ?? 0],
            ]} />
          </div>
        </section>
      )}

      {data && status !== "dropped" && (
        <section className={`${p.section} ${w.ready}`}>
          <h3>{status === "live" ? "Does it still deserve to be live?" : "Is it ready to go live?"}</h3>
          <Checks s14={s(2, 14)} s30={s(2, 30)} />
        </section>
      )}

      <WalletCalendar key={delay} address={address} name={name} delay={delay} />

      <details className={`${p.section} ${p.more}`}>
        <summary>Them vs us, per token</summary>
        <div className="sub" style={{ marginBottom: 10 }}>
          Their return on each token from their own buys and sells, next to our $25 paper copy at each delay (after delay, fees and slippage).
          Open positions are marked at the latest price.
        </div>
        <div className="grid stats" style={{ marginBottom: 12 }}>
          {DELAYS.map((d) => {
            const cs = data?.compare_summary, k = String(d), n = cs?.copied?.[k] ?? 0;
            return (
              <Stat key={d} label={`Avg per token at +${d}s`}
                value={n ? <><span className={pnlClass(cs!.their_same_pct[k])}>{spct(cs!.their_same_pct[k])}</span> <span className="muted">vs</span> <span className={pnlClass(cs!.our_avg_pct[k])}>{spct(cs!.our_avg_pct[k])}</span></> : "-"}
                hint={n ? `them vs us over ${n} copied tokens` : "no copies yet"} />
            );
          })}
          <Stat label="Tokens they traded" value={String(data?.compare_summary?.tokens ?? 0)}
            hint={`their avg ${spct(data?.compare_summary?.their_avg_pct)} on all of them`} />
        </div>
        <Table rows={data?.compare ?? []} rowKey={(r) => r.mint} empty="No pump.fun trades from this wallet yet" cols={[
          { key: "at", label: "Their buy", sort: (r) => r.first_buy_at, render: (r) => time(r.first_buy_at) },
          { key: "mint", label: "Token", render: (r) => <a className="mono" href={`https://pump.fun/coin/${r.mint}`} target="_blank" rel="noreferrer">{short(r.mint)}</a> },
          { key: "in", label: "They spent", num: true, sort: (r) => r.their_sol_in, render: (r) => `${num(r.their_sol_in, 2)} SOL` },
          { key: "them", label: "Them", num: true, sort: (r) => r.their_pct,
            render: (r) => <><b className={pnlClass(r.their_pct)}>{spct(r.their_pct)}</b>{r.their_open && <span className="muted"> holding</span>}</> },
          ...DELAYS.map((d) => ({
            key: `u${d}`, label: `Us +${d}s`, num: true, sort: (r: CompareRow) => r.ours?.[String(d)]?.pnl_pct ?? -1e9,
            render: (r: CompareRow) => {
              const c = r.ours?.[String(d)];
              if (!c) return <span className="muted" title="Not copied: skipped (late, non-SOL, migrated) or still pending">-</span>;
              return <span title={`${usd(c.pnl_usd, true)} on ${num(c.cost_sol, 3)} SOL`}><span className={pnlClass(c.pnl_pct)}>{spct(c.pnl_pct)}</span>{c.open && <span className="muted"> open</span>}</span>;
            },
          })),
        ]} initialSort={{ key: "at", desc: true }} />
      </details>
      <details className={`${p.section} ${p.more}`}>
        <summary>Their trades and our paper copies</summary>
        <Table rows={data?.trades ?? []} rowKey={(t) => t.signature} empty="No trades seen yet" cols={[
          { key: "at", label: "Time", render: (t) => time(t.received_at) },
          { key: "side", label: "Side", render: (t) => <span className={t.side === "buy" ? "pos" : "neg"}>{t.side}</span> },
          { key: "mint", label: "Token", render: (t) => <a className="mono" href={`https://pump.fun/coin/${t.mint}`} target="_blank" rel="noreferrer">{short(t.mint)}</a> },
          { key: "sol", label: "Their SOL", num: true, render: (t) => t.pool === "nonsol" ? <span className="muted" title="Paid in another coin, not SOL">-</span> : num(t.sol_amount, 3) },
          { key: "px", label: "Their price", num: true, render: (t) => <span className="mono">{price(t.price)}</span> },
          ...DELAYS.map((d) => ({
            key: `s${d}`, label: `+${d}s fill`, num: true,
            render: (t: Detail["trades"][number]) => {
              const x = t.sims?.[String(d)];
              if (!x) return <span className="muted">pending</span>;
              if (x.skipped) return <span className="muted" title={x.skip_reason}>skip</span>;
              const gap = t.price ? (x.fill_price / t.price - 1) * (t.side === "buy" ? 1 : -1) : 0;
              return (
                <span title={`slippage ${x.slippage_pct.toFixed(2)}%, pump fee ${x.pump_fee_sol.toFixed(5)} SOL`}>
                  <span className="mono">{price(x.fill_price)}</span> <span className={pnlClass(-gap)}>{gap >= 0 ? "+" : ""}{(gap * 100).toFixed(1)}%</span>
                </span>
              );
            },
          })),
          { key: "sig", label: "Tx", render: (t) => <a className="mono muted" href={`https://solscan.io/tx/${t.signature}`} target="_blank" rel="noreferrer">{short(t.signature)}</a> },
        ]} />
        <div className="sub" style={{ marginTop: 8 }}>Percent = how much worse our all-in price was than theirs (fees + delay + slippage).</div>
      </details>
      <details className={`${p.section} ${p.more}`}>
        <summary>Our paper positions, last 30 days</summary>
        <Table rows={data?.positions ?? []} rowKey={(p) => p.id} initialSort={{ key: "opened", desc: true }} cols={[
          { key: "d", label: "Delay", sort: (p) => p.delay_s, render: (p) => `+${p.delay_s}s` },
          { key: "mint", label: "Token", render: (p) => <span className="mono">{short(p.mint)}</span> },
          { key: "opened", label: "Opened", sort: (p) => p.opened_at, render: (p) => time(p.opened_at) },
          { key: "st", label: "Status", render: (p) => p.status },
          { key: "pnl", label: "Realized", num: true, sort: (p) => (p.proceeds_sol - p.cost_sol) * p.sol_usd,
            render: (p) => p.status === "open" ? <span className="muted">open</span> :
              <span className={pnlClass(p.proceeds_sol - p.cost_sol)}>{usd((p.proceeds_sol - p.cost_sol) * p.sol_usd, true)}</span> },
        ]} />
      </details>
      <details className={`${p.section} ${p.more}`}>
        <summary>Status history</summary>
        <Table rows={data?.rotations ?? []} rowKey={(r) => String(r.id)} empty="No status changes" cols={[
          { key: "at", label: "When", render: (r) => time(r.at) },
          { key: "ch", label: "Change", render: (r) => `${STATUS_LABEL[r.from_status] ?? r.from_status} to ${STATUS_LABEL[r.to_status] ?? r.to_status}` },
          { key: "why", label: "Reason", render: (r) => <span className="muted">{r.reason}</span> },
        ]} />
      </details>
      {status && status !== "dropped" && (
        <button type="button" className={`${p.action} ${w.remove}`} disabled={working} onClick={() => setAsk("remove")}>Stop tracking this wallet</button>
      )}

      {ask === "live" && (
        <MakeLive name={name} s14={s(2, 14)} s30={s(2, 30)} stale={stale} onConfirm={() => setStatus(address, name, "live")} onClose={() => setAsk(null)} />
      )}
      {ask === "remove" && (
        <Confirm title={`Stop tracking ${name}?`} action="Remove" danger onConfirm={() => remove(address, name)} onClose={() => setAsk(null)}>
          <p>{status === "live" ? "The auto-trader stops copying it too. " : ""}Its history is kept, and you can add it again later.</p>
        </Confirm>
      )}
    </>
  );
}

// Their day-by-day P&L next to ours, the same numbers the P&L calendar shows for one wallet.
function WalletCalendar({ address, name, delay }: { address: string; name: string; delay: number }) {
  const [sel, setSel] = useState<string | null>(null);
  const q = `calendar?delay=${delay}&wallet=${address}`;
  const { data, error, updatedAt, reload } = useApi<Calendar>(q, 60000);
  const stale = useStale(updatedAt, error, 180000);
  const { data: detail, error: detailError } = useApi<Calendar>(sel ? `${q}&date=${sel}` : null, 60000);
  const today = data?.today ?? "";
  const month = useMonth(today, data?.days);
  const { us, them, green, best, worst } = monthTotals(month.monthDays);
  const n = month.monthDays.length;
  return (
    <>
      <section className={p.section}>
        <h3>Daily P&amp;L: them vs us</h3>
        <div className="sub" style={{ marginBottom: 12 }}>
          <b>Them</b> is {name}&apos;s own trades, scaled to $25. <b>Us</b> is our $25 copy {delay}s late, after fees.
          Only closed copies count. Pick a day for its trades.
        </div>
        {(stale || error) && <Freshness {...{ updatedAt, error, stale, reload }} />}
        {!data ? !error && <div className="empty">Loading...</div> : !data.days?.length ? (
          <div className="empty">No paper copy has closed yet. <Link href={`/history?wallet=${address}`} className="link">See what {name} made each day</Link></div>
        ) : (
          <>
            <div className="grid stats" style={{ margin: "12px 0" }}>
              <Stat label={`${month.name}, them`} value={usd(them, true)} tone={them} hint={n ? `on ${n} day${n > 1 ? "s" : ""} with closes` : "no closes yet"} />
              <Stat label={`${month.name}, us`} value={usd(us, true)} tone={us} hint={n ? keptHint(us, them) : " "} />
              <Stat label="Green days (us)" value={n ? `${green} of ${n}` : "-"} hint={best && worst ? `best ${usd(best.us_usd, true)} ${fmtDay(best.date)}, worst ${usd(worst.us_usd, true)}` : " "} />
              <Stat label="Still open" value={usd(data.open_usd, true)} tone={data.open_usd} hint={`${data.open ?? 0} copies, not counted yet`} />
            </div>
            <MonthGrid days={data.days ?? []} today={today} month={month} sel={sel} onSelect={setSel} />
          </>
        )}
      </section>
      {sel && detailError && <div className={p.section} role="alert">Could not load this day: {detailError}</div>}
      {sel && (detail || !detailError) && <div className={w.day}><DayDetail key={`${sel}${q}`} date={sel} day={detail?.day} name={() => name} onClose={() => setSel(null)} /></div>}
    </>
  );
}
