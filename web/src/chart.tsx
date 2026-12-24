import { useEffect, useRef, useState } from 'react';
import type { Bucket } from './api';
import { compact, count, money, num } from './format';

type Series = { name: string; color: string; of: (b: Bucket) => number };
const requests: Series[] = [
  { name: 'Answered at once', color: 'var(--chart-1)', of: (b) => Math.max(0, b.requests - b.failed - b.moved) },
  { name: 'Moved to another member', color: 'var(--chart-2)', of: (b) => Math.min(b.moved, b.requests - b.failed) },
  { name: 'Failed', color: 'var(--chart-3)', of: (b) => b.failed },
];
const cost: Series[] = [{ name: 'Cost', color: 'var(--chart-1)', of: (b) => b.cost }];

function ticks(top: number, whole: boolean) {
  if (top <= 0) return [0, 1];
  const raw = top / 3, p = 10 ** Math.floor(Math.log10(raw));
  let step = [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw)!;
  if (whole) step = Math.max(1, Math.round(step));
  const out = [0];
  while (out[out.length - 1]! < top) out.push(Number((out[out.length - 1]! + step).toPrecision(12)));
  return out;
}

const height = 200, left = 46, bottom = 24, topGap = 8;

export function Traffic({ buckets, step, metric }: { buckets: Bucket[]; step: number; metric: 'requests' | 'cost' }) {
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const [at, setAt] = useState(-1);
  useEffect(() => {
    const o = new ResizeObserver(([e]) => setWidth(e!.contentRect.width));
    o.observe(box.current!);
    return () => o.disconnect();
  }, []);
  const series = metric === 'cost' ? cost : requests;
  const say = (n: number) => (metric === 'cost' ? money(n) : num(n));
  const total = (b: Bucket) => series.reduce((n, s) => n + s.of(b), 0);
  const marks = ticks(Math.max(...buckets.map(total), 0), metric === 'requests');
  const top = marks[marks.length - 1]!;
  const plot = Math.max(0, width - left), band = plot / Math.max(1, buckets.length);
  const bar = Math.min(24, Math.max(1, band - 2));
  const y = (v: number) => topGap + (height - topGap - bottom) * (1 - v / top);
  const day = step >= 12 * 3600;
  const label = (t: string) => { const d = new Date(t); return day ? d.toLocaleDateString(undefined, { day: 'numeric', month: 'short' }) : d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' }); };
  const least = buckets.length / Math.max(2, Math.floor(plot / 90));
  const every = [1, 2, 4, 6, 8, 12, 16, 24].find((n) => n >= least) ?? Math.ceil(least);
  const b = buckets[at];
  const wide = (t: string) => new Date(t).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });

  return (
    <figure className="chart">
      {series.length > 1 && <ul className="legend">{series.map((s) => <li key={s.name}><svg width="10" height="10" aria-hidden="true"><rect width="10" height="10" rx="2" fill={s.color} /></svg>{s.name}</li>)}</ul>}
      <div className="plot" ref={box}>
        {width > 0 && (
          <svg width={width} height={height} role="img" tabIndex={0} aria-label={`${metric === 'cost' ? 'Cost' : 'Requests'} over time. Use the arrow keys to read each bar.`}
            onPointerMove={(e) => { const x = e.clientX - e.currentTarget.getBoundingClientRect().left - left; setAt(x < 0 ? -1 : Math.min(buckets.length - 1, Math.floor(x / band))); }}
            onPointerLeave={() => setAt(-1)} onBlur={() => setAt(-1)}
            onKeyDown={(e) => {
              const d = e.key === 'ArrowRight' ? 1 : e.key === 'ArrowLeft' ? -1 : 0;
              if (d) { e.preventDefault(); setAt((i) => (i < 0 ? buckets.length - 1 : Math.min(buckets.length - 1, Math.max(0, i + d)))); }
            }}>
            {marks.map((m) => <g key={m}><line x1={left} x2={width} y1={y(m)} y2={y(m)} className={m === 0 ? 'base' : 'grid'} /><text x={left - 8} y={y(m) + 4} textAnchor="end">{metric === 'cost' ? `$${m}` : compact(m)}</text></g>)}
            {at >= 0 && <rect className="hover" x={left + at * band} y={topGap} width={band} height={height - topGap - bottom} />}
            {buckets.map((k, i) => {
              let sum = 0;
              const x = left + i * band + (band - bar) / 2;
              const parts = series.filter((s) => s.of(k) > 0);
              return <g key={k.at}>{parts.map((s, n) => {
                const from = y(sum); sum += s.of(k);
                const last = n === parts.length - 1, to = y(sum), h = Math.max(1, from - to - (n ? 2 : 0)), r = last ? Math.min(4, bar / 2, h) : 0;
                const base = to + h;
                return <path key={s.name} fill={s.color} d={`M${x} ${base}V${to + r}q0 ${-r} ${r} ${-r}H${x + bar - r}q${r} 0 ${r} ${r}V${base}z`} />;
              })}
              {i % every === 0 && (i === 0 || (i + 0.5) * band + 30 <= plot) && <text x={left + (i + 0.5) * band} y={height - 6} textAnchor={i === 0 ? 'start' : 'middle'}>{label(k.at)}</text>}</g>;
            })}
          </svg>
        )}
        {b && (
          <div className="tip" role="status" style={{ left: Math.min(Math.max(0, left + (at + 0.5) * band - 90), Math.max(0, width - 190)) }}>
            <strong>{wide(b.at)}</strong>
            {series.map((s) => <span key={s.name}><svg width="10" height="10" aria-hidden="true"><rect width="10" height="10" rx="2" fill={s.color} /></svg>{s.name}<b>{say(s.of(b))}</b></span>)}
            {metric === 'requests' && <span className="faint">{compact(b.input + b.output)} tokens, {money(b.cost)}</span>}
          </div>
        )}
      </div>
      <details><summary>Show as a table</summary>
        <div className="scroll"><table><thead><tr><th>From</th><th className="r">Requests</th><th className="r">Moved</th><th className="r">Failed</th><th className="r wide">Tokens in</th><th className="r wide">Tokens out</th><th className="r">Cost</th></tr></thead>
          <tbody>{buckets.filter((k) => k.requests).map((k) => <tr key={k.at}><td>{wide(k.at)}</td><td className="r">{num(k.requests)}</td><td className="r">{num(k.moved)}</td><td className="r">{num(k.failed)}</td><td className="r wide">{num(k.input)}</td><td className="r wide">{num(k.output)}</td><td className="r">{money(k.cost)}</td></tr>)}</tbody></table></div>
        {!buckets.some((k) => k.requests) && <p className="hint">{count(0, 'request')} in this period.</p>}
      </details>
    </figure>
  );
}
