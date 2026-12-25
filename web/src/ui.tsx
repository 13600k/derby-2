import { createContext, useContext, useEffect, useId, useMemo, useRef, useState, type ButtonHTMLAttributes, type ReactNode } from 'react';
import { memberName, type Endpoint, type Model, type State, type Status } from './api';
import { count, reason, trouble, until } from './format';
import { Silks, silksFor, type Silk } from './silks';

/* Paths */

const listeners = new Set<() => void>();
export function go(to: string) {
  history.pushState(null, '', to);
  window.scrollTo(0, 0);
  listeners.forEach((f) => f());
}
export function usePath() {
  const [, set] = useState(0);
  useEffect(() => {
    const f = () => set((n) => n + 1);
    listeners.add(f);
    addEventListener('popstate', f);
    return () => { listeners.delete(f); removeEventListener('popstate', f); };
  }, []);
  return { path: location.pathname, query: new URLSearchParams(location.search) };
}
export function A({ to, children, ...rest }: { to: string; children: ReactNode; className?: string; 'aria-current'?: 'page' | undefined; onClick?: () => void }) {
  return (
    <a href={to} {...rest} onClick={(e) => {
      rest.onClick?.();
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button) return;
      e.preventDefault();
      go(to);
    }}>{children}</a>
  );
}

/* The router's state, shared by every page */

const Ctx = createContext<{ state: State; silks: Map<string, Silk> } | null>(null);
export function StateProvider({ state, children }: { state: State; children: ReactNode }) {
  const ids = state.endpoints.map((e) => e.id).join();
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const silks = useMemo(() => silksFor(state.endpoints), [ids]);
  return <Ctx.Provider value={{ state, silks }}>{children}</Ctx.Provider>;
}
export function useShared() {
  const v = useContext(Ctx);
  if (!v) throw new Error('no state');
  return v;
}

let ticking = new Set<(n: number) => void>();
setInterval(() => ticking.forEach((f) => f(Date.now())), 1000);
/** The time, renewed every second while something counts down. */
export function useNow(active = true) {
  const [now, set] = useState(Date.now());
  useEffect(() => {
    if (!active) return;
    set(Date.now());
    ticking.add(set);
    return () => { ticking.delete(set); };
  }, [active]);
  return now;
}

/* Icons, drawn on a 16 px grid */

const shapes = {
  clock: <><circle cx="8" cy="8" r="6" /><path d="M8 4.500V8l2.300 1.800" /></>,
  stop: <><circle cx="8" cy="8" r="6" /><path d="m5.800 5.800 4.400 4.400m0-4.400-4.400 4.400" /></>,
  check: <path d="m3 8.500 3.300 3.300L13 4.800" />,
  look: <><circle cx="7" cy="7" r="4.300" /><path d="m10.300 10.300 3.200 3.200" /></>,
  up: <path d="m4 9.500 4-4 4 4" />,
  down: <path d="m4 6.500 4 4 4-4" />,
  move: <path d="M2.500 5h9L9 2.500M13.500 11h-9L7 13.500" />,
  loop: <path d="M12.800 6.500A5 5 0 1 0 13 9.500M13 3v3.700H9.300" />,
  copy: <><rect x="5.500" y="5.500" width="8" height="8" rx="1.500" /><path d="M10.500 5.500v-1.500a1.500 1.500 0 0 0-1.500-1.500H4A1.500 1.500 0 0 0 2.500 4v5A1.500 1.500 0 0 0 4 10.500h1.500" /></>,
  close: <path d="m4 4 8 8m0-8-8 8" />,
  menu: <path d="M2.500 4.500h11M2.500 8h11m-11 3.500h11" />,
  limit: <path d="M3.500 3v10M13 8H6.500m2.500-2.500L6.500 8 9 10.500" />,
  fold: <path d="M3 8h10M8 1.500v4M6 4l2 2 2-2M8 14.500v-4M6 12l2-2 2 2" />,
  shield: <path d="M8 2.300 13 4v4c0 3-2.200 4.800-5 5.700C5.200 12.800 3 11 3 8V4z" />,
};
export const Icon = ({ name, label }: { name: keyof typeof shapes; label?: string }) => (
  <svg className="icon" width="16" height="16" viewBox="0 0 16 16" role={label ? 'img' : undefined} aria-label={label} aria-hidden={label ? undefined : true}>{shapes[name]}</svg>
);

/* Controls */

/** While it is busy, it does nothing but keeps the keyboard's focus, which a disabled button would lose. */
export function Button({ kind = 'plain', busy, children, onClick, ...rest }: ButtonHTMLAttributes<HTMLButtonElement> & { 'data-first'?: boolean;  kind?: 'main' | 'plain' | 'quiet' | 'danger'; busy?: boolean }) {
  return <button type="button" {...rest} className={`button ${kind} ${rest.className ?? ''}`} onClick={(e) => (busy ? e.preventDefault() : onClick?.(e))} aria-disabled={busy || undefined} aria-busy={busy || undefined}>{children}</button>;
}

export function Field({ label, hint, children, wide }: { label: string; hint?: ReactNode; children: (id: string, hintId?: string) => ReactNode; wide?: boolean }) {
  const id = useId();
  return (
    <div className={wide ? 'field wide' : 'field'}>
      <label htmlFor={id}>{label}</label>
      {children(id, hint ? id + 'h' : undefined)}
      {hint && <p className="hint" id={id + 'h'}>{hint}</p>}
    </div>
  );
}
export function Input({ label, hint, value, onChange, wide, ...rest }: { label: string; hint?: ReactNode; value: string; onChange: (v: string) => void; wide?: boolean; type?: string; placeholder?: string; autoFocus?: boolean; autoComplete?: string; required?: boolean; inputMode?: 'numeric' | 'decimal'; spellCheck?: boolean; minLength?: number; min?: number; step?: string; className?: string }) {
  return <Field label={label} hint={hint} wide={wide}>{(id, h) => <input id={id} aria-describedby={h} spellCheck={false} {...rest} value={value} onChange={(e) => onChange(e.target.value)} />}</Field>;
}
/** A number where empty means "no limit" or "the default". */
export function NumberInput({ value, onChange, ...rest }: { label: string; hint?: ReactNode; value: number; onChange: (n: number) => void; placeholder?: string; step?: string }) {
  const [text, set] = useState(value ? String(value) : '');
  return <Input {...rest} type="number" min={0} step={rest.step ?? '1'} inputMode="decimal" value={text} onChange={(v) => { set(v); onChange(Number(v) || 0); }} />;
}
export function Select({ label, hint, value, onChange, options, bare }: { label: string; hint?: ReactNode; value: string; onChange: (v: string) => void; options: [string, string][]; bare?: boolean }) {
  const select = (id?: string, h?: string) => (
    <select id={id} aria-describedby={h} aria-label={bare ? label : undefined} value={value} onChange={(e) => onChange(e.target.value)}>
      {options.map(([v, t]) => <option key={v} value={v}>{t}</option>)}
    </select>
  );
  return bare ? select() : <Field label={label} hint={hint}>{select}</Field>;
}
export function Check({ label, hint, checked, onChange }: { label: ReactNode; hint?: ReactNode; checked: boolean; onChange: (v: boolean) => void }) {
  const id = useId();
  return (
    <div className="check">
      <input id={id} type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} aria-describedby={hint ? id + 'h' : undefined} />
      <div><label htmlFor={id}>{label}</label>{hint && <p className="hint" id={id + 'h'}>{hint}</p>}</div>
    </div>
  );
}
export function Segments({ label, value, onChange, options }: { label: string; value: string; onChange: (v: string) => void; options: [string, string][] }) {
  return (
    <div className="segments" role="group" aria-label={label}>
      {options.map(([v, t]) => <button key={v} type="button" aria-pressed={v === value} onClick={() => onChange(v)}>{t}</button>)}
    </div>
  );
}

export function Dialog({ title, onClose, children, wide }: { title: ReactNode; onClose: () => void; children: ReactNode; wide?: boolean }) {
  const ref = useRef<HTMLDialogElement>(null);
  const id = useId();
  useEffect(() => {
    const d = ref.current!, before = document.activeElement;
    if (!d.open) d.showModal();
    d.querySelector<HTMLElement>('form .body input:not([type=checkbox]), form .body select, [data-first]')?.focus();
    // React has removed the dialog by the time this runs, so the browser can't return the focus itself.
    return () => { if (before instanceof HTMLElement && before.isConnected) before.focus(); };
  }, []);
  return (
    <dialog ref={ref} className={wide ? 'wide' : ''} aria-labelledby={id} onCancel={(e) => { e.preventDefault(); onClose(); }}
      onMouseDown={(e) => { if (e.target === e.currentTarget) onClose(); }}>
      <div className="sheet">
        <header><h2 id={id}>{title}</h2><Button kind="quiet" className="only" onClick={onClose} aria-label="Close"><Icon name="close" /></Button></header>
        {children}
      </div>
    </dialog>
  );
}
export const Problem = ({ children }: { children?: ReactNode }) => (children ? <p className="problem" role="alert"><Icon name="stop" /><span>{children}</span></p> : null);

/** Asks once more before something that can't be undone. */
export function Confirm({ title, action, children, onClose, onConfirm, busy, error }: { title: string; action: string; children: ReactNode; onClose: () => void; onConfirm: () => void; busy: boolean; error: string }) {
  return (
    <Dialog title={title} onClose={onClose}>
      <div className="body">{children}<Problem>{error}</Problem></div>
      <footer><Button onClick={onClose} data-first>Keep it</Button><Button kind="danger" busy={busy} onClick={onConfirm}>{action}</Button></footer>
    </Dialog>
  );
}

export function Copy({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [done, set] = useState('');
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
    } catch { // browsers only offer the clipboard on https and localhost
      const t = document.createElement('textarea');
      t.value = text;
      (document.querySelector('dialog[open]') ?? document.body).append(t);
      t.select();
      const ok = document.execCommand('copy');
      t.remove();
      if (!ok) return set('Select the text and copy it yourself');
    }
    set('Copied');
    setTimeout(() => set(''), 2000);
  };
  return <Button onClick={copy}><Icon name={done === 'Copied' ? 'check' : 'copy'} /><span aria-live="polite">{done || label}</span></Button>;
}
export const Code = ({ children }: { children: string }) => <div className="code"><pre tabIndex={0}>{children}</pre><Copy text={children} /></div>;

export const Empty = ({ title, children }: { title: string; children?: ReactNode }) => <div className="empty"><h3>{title}</h3>{children}</div>;
export function Page({ title, children, actions, intro }: { title: ReactNode; children: ReactNode; actions?: ReactNode; intro?: ReactNode }) {
  return <><div className="top"><div><h1>{title}</h1>{intro && <p className="intro">{intro}</p>}</div>{actions && <div className="actions">{actions}</div>}</div>{children}</>;
}

/* Endpoints and members */

export function Runner({ endpoint, sub, dim }: { endpoint?: Endpoint; sub?: ReactNode; dim?: boolean }) {
  const { silks } = useShared();
  return <span className="runner"><Silks silk={endpoint && silks.get(endpoint.id)} dim={dim} /><span><span className="name">{endpoint?.name ?? 'Removed endpoint'}</span>{sub && <span className="sub">{sub}</span>}</span></span>;
}
export function ServedBy({ member }: { member: string }) {
  const { state } = useShared();
  return member ? <Runner endpoint={memberName(state, member)} /> : <span className="faint">nobody</span>;
}

/** A member's condition. Ready is plain text; only trouble gets a colour. */
export function Condition({ s, detail }: { s?: Status; detail?: boolean }) {
  const now = useNow(!!s?.until);
  if (!s) return <span className="faint">Unknown</span>;
  if (s.state === 'ready') return <span>Ready{s.loaded === false && <span className="sub">Not loaded</span>}</span>;
  const back = s.state === 'resting' && s.until;
  return (
    <span className={`condition ${s.state} ${s.state === 'different' || s.class === 'auth' || s.class === 'quota' ? 'bad' : ''}`}>
      <Icon name={s.state === 'off' || s.state === 'different' ? 'stop' : s.state === 'testing' ? 'look' : 'clock'} />
      <span>{trouble(s)}{s.state === 'testing' && s.class ? ', checking' : ''}{back && <>, <span className="num">{s.reset_at && Date.parse(s.reset_at) > Date.parse(s.until!) ? `resets in ${until(s.reset_at, now)}` : `${s.class === 'quota' ? 'checked again' : 'back'} in ${until(s.until!, now)}`}</span></>}
        {detail && s.message && <span className="sub">{s.message}</span>}</span>
    </span>
  );
}

/** A model's members side by side in order, the resting ones faded and marked. */
export function Runners({ model }: { model: Model }) {
  const { state, silks } = useShared();
  return (
    <ol className="runners" aria-label={count(model.members.length, 'member')}>
      {model.members.map((m) => {
        const e = state.endpoints.find((x) => x.id === m.endpoint_id), s = state.status[m.id];
        const well = s?.state === 'ready';
        const text = `${e?.name ?? 'Removed'}: ${well ? 'ready' : s ? (s.class ? reason(s.class) : trouble(s)).toLowerCase() : 'unknown'}`;
        return <li key={m.id} title={text}><Silks silk={e && silks.get(e.id)} size={28} dim={!well} />{!well && <Icon name={s?.state === 'off' || s?.state === 'different' ? 'stop' : 'clock'} />}<span className="hidden">{text}</span></li>;
      })}
    </ol>
  );
}
