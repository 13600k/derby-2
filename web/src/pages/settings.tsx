import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useRef, useState, type FormEvent } from 'react';
import { call, get, useAction, type Settings } from '../api';
import { moment } from '../format';
import { Button, Check, Confirm, Input, NumberInput, Page, Problem, Segments, useShared } from '../ui';

export type Theme = 'system' | 'light' | 'dark';
export const theme = (): Theme => (localStorage.getItem('theme') as Theme) ?? 'system';
export function applyTheme(t: Theme) {
  if (t === 'system') { localStorage.removeItem('theme'); delete document.documentElement.dataset.theme; } else { localStorage.setItem('theme', t); document.documentElement.dataset.theme = t; }
}

export function SettingsPage() {
  const { state } = useShared();
  const { busy, error, run } = useAction();
  const [v, setV] = useState(state.settings), [hosts, setHosts] = useState(state.settings.allowed_hosts.join(', ')), [saved, setSaved] = useState(false);
  const set = (c: Partial<Settings>) => { setSaved(false); setV({ ...v, ...c }); };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setSaved(!!(await run(() => call('PUT', '/settings', { ...v, allowed_hosts: hosts.split(/[\s,]+/).filter(Boolean) }))));
  };
  return (
    <Page title="Settings">
      <form onSubmit={submit} className="settings">
        <section><h2>Addresses</h2>
          <Input label="Address agents use" value={v.public_url} onChange={(public_url) => set({ public_url })} placeholder={`${location.protocol}//${location.hostname}:8420`} hint="Used in the setup instructions for your keys." />
          <Input label="Extra names for this page" value={hosts} onChange={(x) => { setSaved(false); setHosts(x); }} placeholder="router.example.com" hint="IP addresses, names without a dot, and names ending in .ts.net, .local, .lan or .internal always work. Others are refused, which protects you from malicious sites." />
        </section>
        <section><h2>What is kept</h2>
          <NumberInput label="Days to keep the request log" value={v.log_days} onChange={(log_days) => set({ log_days })} hint="Prompts are not in it, unless you turn that on for a key." />
          <Check label="Keep replies for the Responses API" checked={v.store_replies} onChange={(store_replies) => set({ store_replies })} hint="Agents that continue a reply by its ID need this. Kept encrypted." />
          {v.store_replies && <NumberInput label="Days to keep replies" value={v.reply_days} onChange={(reply_days) => set({ reply_days })} />}
          <Check label="Remember reasoning for agents that lose it" checked={!v.forget_reasoning} onChange={(on) => set({ forget_reasoning: !on })} hint="Many agents on Chat Completions don’t send a model’s reasoning back. Some models then refuse to go on, or do worse. It is kept in memory for 6 hours after its last use, never on disk." />
          <NumberInput label="Space for saved caches, in GB" value={v.cache_gb} onChange={(cache_gb) => set({ cache_gb })} placeholder="10" hint="For each cache group of llama.cpp servers. The oldest are overwritten first. After a restart of the router, older files can take the same space once more." />
        </section>
        <section><h2>Outside services</h2>
          <Check label="Download model facts from models.dev once a day" checked={v.fetch_directory} onChange={(fetch_directory) => set({ fetch_directory })} hint="Fills in context sizes, features and prices. Nothing about you or your models is sent." />
          <Input label="Send traces to" value={v.otlp_endpoint} onChange={(otlp_endpoint) => set({ otlp_endpoint })} placeholder="http://collector:4318" hint="An OpenTelemetry collector that takes OTLP over HTTP. Leave it empty to send nothing." />
          <Check label="Let anyone on the network read /metrics" checked={v.metrics_public} onChange={(metrics_public) => set({ metrics_public })} hint="For Prometheus. The page shows model and member names with counts, never prompts or keys." />
        </section>
        <Problem>{error}</Problem>
        <p className="save"><Button kind="main" type="submit" busy={busy}>Save settings</Button><span role="status">{saved && 'Saved.'}</span></p>
      </form>
      <Look /><Password /><Backup /><Audit />
    </Page>
  );
}

function Look() {
  const [t, setT] = useState(theme());
  return <section><h2>Appearance</h2><Segments label="Appearance" value={t} onChange={(x) => { applyTheme(x as Theme); setT(x as Theme); }} options={[['system', 'Like the system'], ['light', 'Light'], ['dark', 'Dark']]} /></section>;
}

function Password() {
  const { busy, error, setError, run } = useAction();
  const [old, setOld] = useState(''), [next, setNext] = useState(''), [again, setAgain] = useState(''), [done, setDone] = useState(false);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setDone(false);
    if (next !== again) return setError('The two new passwords are different.');
    if (await run(() => call('POST', '/password', { old, new: next }))) { setOld(''); setNext(''); setAgain(''); setDone(true); }
  };
  return (
    <section><h2>Admin password</h2>
      <form onSubmit={submit}><div className="grid">
        <input type="text" name="username" autoComplete="username" value="admin" readOnly hidden />
        <Input label="Current password" type="password" value={old} onChange={setOld} required autoComplete="current-password" />
        <Input label="New password" type="password" value={next} onChange={setNext} required minLength={10} autoComplete="new-password" hint="At least 10 characters. Everyone else is signed out." />
        <Input label="The new password again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />
      </div><Problem>{error}</Problem><p className="save"><Button type="submit" busy={busy}>Change password</Button><span role="status">{done && 'Password changed.'}</span></p></form>
    </section>
  );
}

function Backup() {
  const { busy, error, setError, run } = useAction();
  const qc = useQueryClient();
  const file = useRef<HTMLInputElement>(null);
  const [data, setData] = useState<{ name: string; body: unknown }>(), [done, setDone] = useState(false);
  return (
    <section><h2>Copy these settings</h2>
      <p>The file holds endpoints, models and settings. It holds no keys, so you enter those again on another machine.</p>
      <p className="save"><a className="button plain" href="/api/export" download="derby2-settings.json">Export</a><Button onClick={() => file.current!.click()}>Import</Button><span role="status">{done && 'Imported.'}</span></p>
      <input ref={file} type="file" accept="application/json,.json" hidden aria-label="Settings file" onChange={async (e) => {
        const f = e.target.files?.[0];
        e.target.value = '';
        setDone(false);
        if (!f) return;
        try { setData({ name: f.name, body: JSON.parse(await f.text()) }); setError(''); } catch { setError(`${f.name} is not a settings file.`); }
      }} />
      {!data && <Problem>{error}</Problem>}
      {data && <Confirm title="Replace the current settings?" action="Import" busy={busy} error={error} onClose={() => { setData(undefined); setError(''); }} onConfirm={async () => { if (await run(() => call('POST', '/import', data.body))) { setData(undefined); setDone(true); void qc.invalidateQueries(); } }}><p>{data.name} replaces all endpoints, models and settings. API keys stay as they are.</p></Confirm>}
    </section>
  );
}

function Audit() {
  const { data } = useQuery({ queryKey: ['audit'], queryFn: get<{ at: string; actor: string; action: string; target: string }[]>('/audit') });
  return (
    <section><h2>Changes</h2>
      <details><summary>Show the last {data?.length ?? 200}</summary>
        <div className="scroll"><table><thead><tr><th>When</th><th>What</th><th>Which</th><th>From</th></tr></thead>
          <tbody>{data?.map((a, i) => <tr key={i}><td className="num">{moment(a.at)}</td><td>{a.action}</td><td>{a.target}</td><td className="mono">{a.actor}</td></tr>)}</tbody></table></div>
      </details>
    </section>
  );
}
