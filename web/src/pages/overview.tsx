import { useQuery } from '@tanstack/react-query';
import { useState, type ReactNode } from 'react';
import { call, enc, get, typeOf, useAction, type Bucket, type Endpoint, type Request, type Status } from '../api';
import { Traffic } from '../chart';
import { count, money, num, percent, until } from '../format';
import { A, Button, Condition, Icon, Page, Problem, Runner, Runners, Segments, useNow, useShared } from '../ui';

type Issue = { key: string; bad: boolean; endpoint?: Endpoint; title: string; text: ReactNode; retry?: boolean; to?: [string, string] };

function whatToDo(s: Status, name: string, now: number): string {
  switch (s.class) {
    case 'auth': return 'Enter a new key. Requests go to other members until then.';
    case 'quota': return s.reset_at ? `The provider resets it in ${until(s.reset_at, now)}.` : `Add credit at ${name}. The router checks again every hour.`;
    case 'not_found': return 'The endpoint no longer offers this model under that name.';
    case 'unreachable': return 'The router keeps checking and brings it back when it answers.';
    default: return s.message || 'The router keeps checking and brings it back when it answers.';
  }
}

function useIssues(): Issue[] {
  const { state } = useShared();
  const now = useNow();
  const { data } = useQuery({ queryKey: ['requests', 'loops'], queryFn: get<{ requests: Request[] }>('/requests?problems=1&limit=100'), refetchInterval: 30_000 });
  const out: Issue[] = [];
  for (const m of state.models) {
    if (!m.members.length) out.push({ key: m.id, bad: true, title: `${m.id} has no members`, text: 'Agents that call it get an error.', to: [`/models/${enc(m.id)}`, 'Add a member'] });
    else if (!state.merged[m.id]?.ready) out.push({ key: m.id, bad: true, title: `No member of ${m.id} is available`, text: 'Agents get an error that tells them when to try again.', to: [`/models/${enc(m.id)}`, 'Open the model'] });
  }
  const seen = new Set<string>();
  for (const m of state.models) for (const x of m.members) {
    const s = state.status[x.id], e = state.endpoints.find((y) => y.id === x.endpoint_id);
    if (!s || !e || !e.enabled || !x.enabled || s.state === 'ready') continue;
    const lasting = ['auth', 'quota', 'not_found', 'unreachable'].includes(s.class) || s.state !== 'resting';
    const whole = s.class === 'auth' || s.class === 'quota' || s.class === 'unreachable';
    const key = e.id + s.class + (whole ? '' : x.model);
    if (!lasting || seen.has(key)) continue;
    seen.add(key);
    out.push({ key, bad: s.class === 'auth' || s.class === 'quota' || s.state === 'different', endpoint: e, title: '', text: whatToDo(s, e.name, now), retry: true, to: s.state === 'different' ? [`/models/${enc(m.id)}`, 'Open the model'] : [`/endpoints/${e.id}`, s.class === 'auth' ? 'Change the key' : 'Open'] });
  }
  const loops = (data?.requests ?? []).filter((r) => r.flags.includes('loop') && now - Date.parse(r.at) < 3_600_000);
  if (loops.length) out.push({ key: 'loops', bad: false, title: `${count(new Set(loops.map((r) => r.session)).size, 'conversation')} going in circles in the last hour`, text: 'The same tool calls keep coming back with the same results.', to: ['/guards', 'See which'] });
  if (state.lost_records) out.push({ key: 'lost', bad: true, title: `${count(state.lost_records, 'request')} missing from the log`, text: 'The database was too slow or full. The requests themselves went through.' });
  return out;
}

function Start() {
  const { state } = useShared();
  const steps: [string, string, boolean, string, string][] = [
    ['Add an endpoint', 'A provider key, or the address of your own model server.', state.endpoints.length > 0, '/endpoints?add', 'Add endpoint'],
    ['Make a model', 'Give it the name your agents will use, and choose who serves it.', state.models.some((m) => m.members.length), '/models?add', 'Make model'],
    ['Create an API key', 'You get the settings for Claude Code, Codex and the SDKs with it.', state.keys.length > 0, '/keys?add', 'Create key'],
  ];
  const next = steps.findIndex((s) => !s[2]);
  return (
    <ol className="steps">
      {steps.map(([title, text, done, to, label], i) => (
        <li key={title} className={done ? 'done' : i === next ? 'next' : ''}>
          <span className="mark">{done ? <Icon name="check" label="Done" /> : i + 1}</span>
          <div><h3>{title}</h3><p>{text}</p></div>
          {i === next && <A to={to} className="button main">{label}</A>}
        </li>
      ))}
    </ol>
  );
}

export function Overview() {
  const { state } = useShared();
  const issues = useIssues();
  const { run, busy, error } = useAction();
  const [hours, setHours] = useState('24'), [metric, setMetric] = useState<'requests' | 'cost'>('requests');
  const { data } = useQuery({ queryKey: ['summary', hours], queryFn: get<{ buckets: Bucket[]; step_seconds: number }>(`/summary?hours=${hours}`), refetchInterval: 30_000, placeholderData: (p) => p });
  const b = data?.buckets ?? [];
  const sum = (f: (x: Bucket) => number) => b.reduce((n, x) => n + f(x), 0);
  const total = sum((x) => x.requests), input = sum((x) => x.input);
  const ready = state.endpoints.length > 0 && state.keys.length > 0 && state.models.some((m) => m.members.length);
  if (!ready) return <Page title="Get your agents running" intro="Three steps, and they have one address that keeps working."><Start /></Page>;

  return (
    <Page title={issues.length ? `${issues.length === 1 ? 'One thing needs' : `${issues.length} things need`} attention` : 'Everything is running'}>
      <Problem>{error}</Problem>
      {issues.length > 0 && (
        <ul className="issues">
          {issues.map((i) => (
            <li key={i.key}>
              {i.endpoint ? <Runner endpoint={i.endpoint} sub={<Condition s={worst(state, i.endpoint.id)} />} /> : <span className={i.bad ? 'headline bad' : 'headline warn'}><Icon name={i.bad ? 'stop' : 'loop'} /><span>{i.title}</span></span>}
              <p>{i.text}</p>
              <span className="actions">
                {i.retry && i.endpoint && <Button busy={busy} onClick={() => run(() => call('POST', `/endpoints/${i.endpoint!.id}/clear`))}>Try it now</Button>}
                {i.to && <A to={i.to[0]} className="button plain">{i.to[1]}</A>}
              </span>
            </li>
          ))}
        </ul>
      )}
      <section>
        <h2>Models</h2>
        <ul className="fieldlist">
          {state.models.map((m) => {
            const talks = m.members.reduce((n, x) => n + (state.status[x.id]?.conversations ?? 0), 0);
            return (
              <li key={m.id}>
                <A to={`/models/${enc(m.id)}`} className="title">{m.id}</A>
                <Runners model={m} />
                <span className="num">{state.merged[m.id]?.ready ?? 0} of {m.members.length} ready</span>
                <span className="num faint">{m.type ? typeOf(state, m.type).name : count(talks, 'conversation')}</span>
              </li>
            );
          })}
        </ul>
      </section>
      <section>
        <div className="heading"><h2>Traffic</h2>
          <Segments label="Show" value={metric} onChange={(v) => setMetric(v as 'requests')} options={[['requests', 'Requests'], ['cost', 'Cost']]} />
          <Segments label="Period" value={hours} onChange={setHours} options={[['1', '1 hour'], ['24', '24 hours'], ['168', '7 days'], ['720', '30 days']]} />
        </div>
        <p className="sentence">
          {total === 0 ? 'No requests in this period.' : <>
            <b>{num(total)}</b> {total === 1 ? 'request' : 'requests'}, <b>{num(sum((x) => x.moved))}</b> moved to another member, <b>{num(sum((x) => x.failed))}</b> failed.
            {input > 0 && <> <b>{percent(sum((x) => x.cache_read) / input)}</b> of the input came from cache.</>} Cost: <b>{money(sum((x) => x.cost))}</b>.</>}
        </p>
        {total > 0 && data && <Traffic buckets={b} step={data.step_seconds} metric={metric} />}
      </section>
    </Page>
  );
}

const rank = { off: 4, different: 3, testing: 2, resting: 1, ready: 0 };
/** The condition that says most about an endpoint: its member in the worst state. */
export function worst(state: { models: { members: { id: string; endpoint_id: string }[] }[]; status: Record<string, Status> }, endpoint: string): Status | undefined {
  let out: Status | undefined;
  for (const m of state.models) for (const x of m.members) {
    const s = state.status[x.id];
    if (x.endpoint_id === endpoint && s && (!out || rank[s.state] > rank[out.state])) out = s;
  }
  return out;
}
