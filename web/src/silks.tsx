import { useId } from 'react';
import type { Endpoint } from './api';

/* Every endpoint wears its own colours, like a jockey's silks, so you can see who
   served what on any page. Pattern and colours both differ, and the name is
   always beside or behind it, so nothing depends on telling colours apart. */

const cloth = { red: '#d5293c', yellow: '#f3c33c', blue: '#1f5fcf', green: '#12875d', orange: '#ee7a22', purple: '#7440ac', pink: '#ef8db9', black: '#22262b', white: '#ffffff', sky: '#6fc2ec' };
type Cloth = keyof typeof cloth;
const pairs: [Cloth, Cloth][] = [
  ['yellow', 'blue'], ['red', 'white'], ['green', 'yellow'], ['purple', 'sky'], ['orange', 'black'], ['blue', 'pink'], ['white', 'red'], ['pink', 'black'], ['black', 'yellow'], ['sky', 'red'],
  ['yellow', 'black'], ['red', 'yellow'], ['green', 'white'], ['purple', 'yellow'], ['orange', 'white'], ['blue', 'yellow'], ['white', 'blue'], ['pink', 'green'], ['black', 'white'], ['sky', 'purple'],
];
const patterns = ['hoops', 'halves', 'chevron', 'sash', 'spots', 'quarters', 'stripes', 'diamond', 'cross', 'band'] as const;
export type Silk = { a: string; b: string; pattern: (typeof patterns)[number] };

const hash = (s: string) => {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return h >>> 0;
};

/** Endpoints keep their colours for as long as those added before them exist. */
export function silksFor(endpoints: Pick<Endpoint, 'id'>[]): Map<string, Silk> {
  const out = new Map<string, Silk>();
  const usedPairs = new Set<number>(), usedPatterns = new Set<number>();
  const free = (used: Set<number>, start: number, n: number) => {
    if (used.size >= n) used.clear();
    let i = start % n;
    while (used.has(i)) i = (i + 1) % n;
    used.add(i);
    return i;
  };
  for (const e of endpoints) {
    const h = hash(e.id);
    const [a, b] = pairs[free(usedPairs, h, pairs.length)]!;
    out.set(e.id, { a: cloth[a], b: cloth[b], pattern: patterns[free(usedPatterns, h >>> 8, patterns.length)]! });
  }
  return out;
}

function Pattern({ p, b }: { p: Silk['pattern']; b: string }) {
  switch (p) {
    case 'hoops': return <path fill={b} d="M6 10.500h12v2.600H6zM6 15.700h12v2.600H6z" />;
    case 'halves': return <path fill={b} d="M12 6h7v18h-7z" />;
    case 'chevron': return <path fill={b} d="M5 11.500l7 5 7-5v4.500l-7 5-7-5z" />;
    case 'sash': return <path fill={b} d="M5 7h4.800L19 19v5h-1z" />;
    case 'spots': return <g fill={b}><circle cx="9.500" cy="11" r="1.500" /><circle cx="14.500" cy="11" r="1.500" /><circle cx="12" cy="15" r="1.500" /><circle cx="9.500" cy="19" r="1.500" /><circle cx="14.500" cy="19" r="1.500" /></g>;
    case 'quarters': return <path fill={b} d="M12 6h7v9h-7zM5 15h7v9H5z" />;
    case 'stripes': return <path fill={b} d="M8.300 6h2v18h-2zM13.700 6h2v18h-2z" />;
    case 'diamond': return <path fill={b} d="M12 9l4 5.500-4 5.500-4-5.500z" />;
    case 'cross': return <path fill={b} d="M5 7h3.600L19 20v4h-1.500L5 10zM19 7h-3.600L5 20v4h1.500L19 10z" />;
    case 'band': return <path fill={b} d="M5 12h14v5H5z" />;
  }
}

export function Silks({ silk, size = 24, dim = false }: { silk?: Silk; size?: number; dim?: boolean }) {
  const id = useId();
  const s = silk ?? { a: '#9aa5a1', b: '#c9d1ce', pattern: 'band' as const };
  return (
    <svg className={dim ? 'silks dim' : 'silks'} width={size} height={size} viewBox="0 0 24 24" aria-hidden="true">
      <defs><clipPath id={id}><path d="M8.500 7h7l2 3v12.500h-11V10z" /></clipPath></defs>
      <path className="edge" fill={s.b} d="M8.500 7 3 12.500l2.300 3.700L7 14.500V9.500zM15.500 7l5.500 5.500-2.300 3.700-1.700-1.700V9.500z" />
      <g clipPath={`url(#${id})`}><path fill={s.a} d="M5 6h14v18H5z" /><Pattern p={s.pattern} b={s.b} /></g>
      <path className="edge" fill="none" d="M8.500 7h7l2 3v12.500h-11V10z" />
      <path className="edge" fill={s.a} d="M8.700 5.600a3.300 4 0 0 1 6.600 0z" />
      <path className="edge" fill={s.b} d="M8.700 5.600h9v-1l-2.500-.5z" />
    </svg>
  );
}
