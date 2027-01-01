"use client";
import { Confirm, Facts, useStale } from "@/app/executor/parts";
import { Score, evidence, useApi } from "@/lib/api";
import { ago, num, pct, spct, usd } from "@/lib/format";
import { scoreParts } from "./score";
import s from "./wallets.module.css";

// Checks are the auto-promotion rules (internal/rotation) we can see from stored scores,
// at their default settings and +2s.
export function Checks({ s14, s30, quiet }: { s14?: Score; s30?: Score; quiet?: boolean }) {
  const e14 = evidence(s14), e30 = evidence(s30), copy = scoreParts(s14)?.copy;
  // undefined: not recorded, so neither passed nor failed.
  const checks: [ok: boolean | undefined, text: string][] = [
    [s30 && s30.active_days >= 14, s30 ? `${num(s30.active_days, 1)} days watched, needs 14` : "Days watched"],
    [s14 && s14.closed >= 10, s14 ? `${s14.closed} closed copies in 14 days, needs 10` : "Closed copies in 14 days"],
    [e14 && e14.days >= 7, e14 ? `Closed copies from ${e14.days} different days, needs 7` : "Closed copies from different days"],
    [s14 && s14.pnl_usd > 0, s14 ? `${usd(s14.pnl_usd, true)} paper profit in 14 days` : "Paper profit in 14 days"],
    [s30 && s30.pnl_usd > 0, s30 ? `${usd(s30.pnl_usd, true)} paper profit in 30 days` : "Paper profit in 30 days"],
    [s14 && !s14.lucky_trade && s14.pnl_ex_best_usd > 0, s14 ? `${usd(s14.pnl_ex_best_usd, true)} without its best trade${s14.lucky_trade ? ", relies on one lucky trade" : ""}` : "Profit without its best trade"],
    [e14 && e14.exBestDay > 0, e14 ? `${usd(e14.exBestDay, true)} without its best day` : "Profit without its best day"],
    [e30 && e30.lowerRoi > 0, e30 ? `${spct(e30.lowerRoi / 100, 1)} per trade on a cautious estimate, needs above 0` : "Cautious profit estimate per trade"],
    [copy === undefined ? undefined : copy > 0, copy === undefined ? "Score from our copies" : `Score from our copies ${num(copy)}, needs to be above 0`],
    [s14 && s14.max_drawdown < 0.25, s14 ? `${pct(s14.max_drawdown, 0)} worst drop, needs under 25%` : "Worst drop"],
    [e14 && s14 && e14.stale <= 0.1 * s14.positions, e14 ? `${e14.stale} of ${s14?.positions} copies have an old price, needs 10% or less` : "Copies with an old price"],
    [!quiet, quiet ? "We miss some of its trades: bots flood its address" : "We get its trades on the full live feed"],
  ];
  const met = checks.filter(([ok]) => ok).length, unknown = checks.filter(([ok]) => ok === undefined).length;
  return (
    <>
      <p><b>{met} of {checks.length} checks passed{unknown > 0 && `, ${unknown} unknown`}</b>, copying 2 seconds late. {s14 ? `Scored ${ago(s14.computed_at)}.` : "Not scored yet."}</p>
      <ul className={s.checks}>
        {checks.map(([ok, text]) => (
          <li key={text}>
            <svg width="16" height="16" viewBox="0 0 16 16" role="img" aria-label={ok === undefined ? "Unknown" : ok ? "Passed" : "Not passed"} className={ok === undefined ? "muted" : ok ? "pos" : "neg"}>
              <path d={ok === undefined ? "M4 8h8" : ok ? "M3 8.5 6.5 12 13 4.5" : "M4 4l8 8M12 4l-8 8"} fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
            <span>{text}{ok === undefined && <span className="muted">: unknown</span>}</span>
          </li>
        ))}
      </ul>
      <p>Good past trades are not enough on their own. Automatic promotion needs this paper-copy evidence and a passed forward test, which is not shown here.</p>
    </>
  );
}

type Exec = { mode: string; kill_switch: boolean; size_usd: number };

// MakeLive asks before the auto-trader starts copying a wallet, with its record and
// whether real money would move. Nothing can be confirmed until both are fresh.
export function MakeLive({ name, s14, s30, quiet, stale, onConfirm, onClose }: {
  name: string; s14?: Score; s30?: Score; quiet?: boolean; stale: boolean; onConfirm: () => void; onClose: () => void;
}) {
  const { data, error, updatedAt } = useApi<Exec>("executor?limit=1", 5000);
  const execStale = useStale(updatedAt, error, 20000);
  const real = data?.mode === "live";
  return (
    <Confirm title={`Make ${name} live?`} action="Make live" danger={real} disabled={!data || execStale || stale} onConfirm={onConfirm} onClose={onClose}>
      <Checks s14={s14} s30={s30} quiet={quiet} />
      <Facts rows={[
        ["Trades with", !data ? "Checking..." : real ? <span key="m" className="neg">Real money</span> : "Paper only"],
        ["Per trade", usd(data?.size_usd)],
        ["Starts", !data ? "-" : data.kill_switch ? "When buying is resumed" : "With its next buy"],
      ]} />
      {(stale || error || execStale) && <p role="alert">{error ? `Could not check the auto-trader: ${error}.` : "These numbers are old."} Wait for a fresh update.</p>}
    </Confirm>
  );
}
