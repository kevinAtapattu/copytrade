"use client";
import { CartesianGrid, Line, LineChart as RLineChart, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { usd } from "@/lib/format";

export type Series = { key: string; label: string; color: string };

const day = (d: unknown) => new Date(`${d}T12:00:00Z`).toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" });
// Short axis money ($1.2K) leaves phones more room for the line.
const axisUsd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", notation: "compact", maximumFractionDigits: 1 });

// Multi-series line chart (one y-axis, USD). Rows are {x, [series.key]: number}.
export default function LineChart({ rows, series, height = 260 }: {
  rows: Record<string, number | string>[]; series: Series[]; height?: number;
}) {
  if (!rows.length) return <div className="empty" style={{ height }}>No closed or open positions yet</div>;
  return (
    <div role="group" aria-label={`Line chart, ${day(rows[0].x)} to ${day(rows[rows.length - 1].x)}: ${series.map((s) => s.label).join(", ")}`}>
      {series.length > 1 && (
        <div className="legend">
          {series.map((s) => (
            <span key={s.key}><i style={{ background: s.color }} />{s.label}</span>
          ))}
        </div>
      )}
      <ResponsiveContainer width="100%" height={height}>
        <RLineChart data={rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
          <CartesianGrid stroke="var(--grid)" vertical={false} />
          <XAxis dataKey="x" tickFormatter={day} tick={{ fill: "var(--text-muted)", fontSize: 12 }} stroke="var(--axis)" tickLine={false} minTickGap={24} />
          <YAxis tick={{ fill: "var(--text-muted)", fontSize: 12 }} stroke="var(--axis)" tickLine={false} axisLine={false}
            width={48} tickFormatter={(v) => axisUsd.format(Number(v))} />
          <ReferenceLine y={0} stroke="var(--axis)" />
          <Tooltip
            cursor={{ stroke: "var(--text-muted)", strokeWidth: 1 }}
            content={({ active, payload, label }) =>
              active && payload?.length ? (
                <div className="tip">
                  <div className="k">{day(label)}</div>
                  {series.map((s) => {
                    const p = payload.find((x) => x.dataKey === s.key);
                    return p ? (
                      <div className="r" key={s.key}>
                        <i style={{ background: s.color }} />
                        <b>{usd(Number(p.value), true)}</b>
                        <span>{s.label}</span>
                      </div>
                    ) : null;
                  })}
                </div>
              ) : null
            }
          />
          {series.map((s) => (
            <Line key={s.key} type="monotone" dataKey={s.key} stroke={s.color} strokeWidth={2} dot={false}
              activeDot={{ r: 4, stroke: "var(--surface-1)", strokeWidth: 2 }} connectNulls isAnimationActive={false} />
          ))}
        </RLineChart>
      </ResponsiveContainer>
    </div>
  );
}

// mergeSeries joins several {date,cum} series into chart rows keyed by date.
export function mergeSeries(input: Record<string, { date: string; cum: number }[] | undefined>) {
  const by = new Map<string, Record<string, number | string>>();
  for (const [key, pts] of Object.entries(input)) {
    for (const p of pts || []) {
      const row = by.get(p.date) || { x: p.date };
      row[key] = p.cum;
      by.set(p.date, row);
    }
  }
  return [...by.values()].sort((a, b) => String(a.x).localeCompare(String(b.x)));
}
