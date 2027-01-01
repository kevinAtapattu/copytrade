"use client";
import { useEffect, useId, useRef, useState } from "react";
import { ago } from "@/lib/format";
import s from "./parts.module.css";

// useStale: the shown data is older than maxAgeMs, or the last refresh failed.
export function useStale(updatedAt: number | null, error: string | null, maxAgeMs: number) {
  const [, redraw] = useState(0);
  useEffect(() => {
    const t = setInterval(() => redraw((n) => n + 1), 5000);
    return () => clearInterval(t);
  }, []);
  return updatedAt !== null && (error !== null || Date.now() - updatedAt > maxAgeMs);
}

const since = (ms: number) => ago(new Date(ms).toISOString());

// Freshness says how old the numbers are, and speaks up when they can't be trusted.
export function Freshness({ updatedAt, error, stale, reload }: {
  updatedAt: number | null; error: string | null; stale: boolean; reload: () => void;
}) {
  if (!error && !stale) return updatedAt === null ? null : <p className={s.fresh}>Updated {since(updatedAt)}</p>;
  return (
    <div className={`${s.notice} ${s.warn}`} role="alert">
      <span>
        {updatedAt === null ? <b>Could not load this page.</b> : <b>These numbers are old, from {since(updatedAt)}.</b>}
        {error ? ` ${error}` : " Waiting for a new answer."}
      </span>
      <button type="button" className={s.quiet} onClick={reload}>Try again</button>
    </div>
  );
}

// Notice stays until it is dismissed, so a failed action can't be missed.
export function Notice({ bad, children, onDismiss }: { bad?: boolean; children: React.ReactNode; onDismiss: () => void }) {
  return (
    <div className={`${s.notice} ${bad ? s.bad : ""}`} role={bad ? "alert" : "status"}>
      <span>{children}</span>
      <button type="button" className={s.quiet} onClick={onDismiss}>Dismiss</button>
    </div>
  );
}

// Facts is a plain list of label and value, one per line.
export function Facts({ rows }: { rows: [label: string, value: React.ReactNode][] }) {
  return <dl className={s.facts}>{rows.map(([k, v]) => <div key={k}><dt>{k}</dt><dd>{v}</dd></div>)}</dl>;
}

// Confirm shows the evidence for a decision before it is made. Cancel comes first, so it gets the focus.
export function Confirm({ title, action, danger, disabled, children, onConfirm, onClose }: {
  title: string; action: string; danger?: boolean; disabled?: boolean; children: React.ReactNode;
  onConfirm: () => void; onClose: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const id = useId();
  useEffect(() => { if (!ref.current?.open) ref.current?.showModal(); }, []);
  return (
    <dialog ref={ref} className={s.dialog} aria-labelledby={id} onClose={onClose}>
      <h3 id={id}>{title}</h3>
      {children}
      <div className={s.actions}>
        <button type="button" className={s.action} onClick={() => ref.current?.close()}>Cancel</button>
        <button type="button" className={`${s.action} ${danger ? s.danger : s.primary}`} disabled={disabled}
          onClick={() => { onConfirm(); ref.current?.close(); }}>{action}</button>
      </div>
    </dialog>
  );
}
