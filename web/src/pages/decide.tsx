import { useQuery } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import { call, enc, get, isPlan, memberName, type Format, type Model, type Request, type Session, type Status } from '../api';
import { ago, formats, num, services, until } from '../format';
import { A, Button, Check, Condition, Empty, NumberInput, Page, Problem, Runner, Select, useNow, useShared } from '../ui';

type Place = {
  member: string; name: string; model: string; state: 'first' | 'next' | 'full' | 'small' | 'resting' | 'lacking' | 'different' | 'off';
  why: string; api: Format | ''; changes: string[]; short: boolean; status: Status;
};
type Choice = { order: Place[]; until: string | null; error: string };

/** Why a member has its place, if it would get the request, and if it comes after others. */
const rules: Record<string, [string, string]> = {
  order: ['The first in your order that can take it', 'The next in your order'],
  load: ['It has the fewest running requests', 'It has the next fewest running requests'],
  fastest: ['It was the quickest lately', 'It was the next quickest lately'],
  cheapest: ['It has the lowest price', 'It has the next lowest price'],
  loaded: ['Its model is loaded, unlike that of a server before it', 'Its model is loaded, unlike that of a server before it'],
  home: ['The conversation is there already', 'The conversation is there already'],
  group: ['It can get at the conversation’s cache', 'It can get at the conversation’s cache'],
  filled: ['Others keep it busy, but nobody else can take the request', 'Only if nobody else can, because others keep it busy'],
  small: ['The conversation is probably too long for it, but nobody else can take it', 'Only if nobody else can, because the conversation is probably too long for it'],
  plan: ['It rests, but nobody else can take the request. Claude Code then shows what Anthropic says', ''],
};
const ownLogin = 'Claude Code with its own login';
const adjusted = ' (adjusted for this member)';

/** A value once it stopped changing, so that typing a number doesn't ask for each digit. */
function useSettled<T>(value: T) {
  const [settled, set] = useState(value);
  useEffect(() => { const t = setTimeout(() => set(value), 300); return () => clearTimeout(t); }, [value]);
  return settled;
}

export function Decide({ id }: { id: string }) {
  const { state } = useShared();
  const model = state.models.find((m) => m.id === id);
  if (!model) return <Page title="No such model"><p><A to="/models">See all models</A></p></Page>;
  return (
    <Page title="Who would answer?" intro={<>A request to <A to={`/models/${enc(id)}`}>{id}</A>, if it came now. No model gets one. Your own servers are only asked how busy they are.</>}>
      {model.members.length ? <Asked model={model} /> : <Empty title="Nobody serves this model yet"><p>Add a member so agents get an answer.</p></Empty>}
    </Page>
  );
}

function Asked({ model }: { model: Model }) {
  const { state } = useShared();
  const talks = !model.type, plan = model.members.some((m) => isPlan(state.endpoints.find((e) => e.id === m.endpoint_id)));
  const [session, setSession] = useState(''), [api, setApi] = useState<Format>(), [typed, setTyped] = useState<number>();
  const [needs, setNeeds] = useState({ tools: true, images: false, json: false, effort: '', login: false });
  const recent = useQuery({ queryKey: ['requests', 'sessions'], queryFn: get<{ sessions: Session[] }>('/sessions'), enabled: talks }).data?.sessions.filter((s) => s.model === model.id).slice(0, 20) ?? [];
  const past = useQuery({ queryKey: ['requests', 'session', session], queryFn: get<{ requests: Request[] }>(`/requests?limit=20&session=${enc(session)}`), enabled: !!session }).data?.requests ?? [];

  // A conversation brings its API and its length along. What the person sets counts more.
  const last = past.find((r) => !r.agent) ?? past[0], length = last ? last.input + last.cache_read + last.cache_write + last.output : 0;
  const format = api ?? (last?.api && last.api in formats ? last.api as Format : plan ? 'messages' : 'chat');
  const question = { model: model.id, api: format, session, tokens: useSettled(typed ?? length), ...needs, login: needs.login && format === 'messages' };
  const seen = [model, model.members.map((m) => [state.status[m.id]?.state, state.status[m.id]?.active])];
  const { data, error, isFetching, refetch } = useQuery({ queryKey: ['decide', question, seen], queryFn: () => call<Choice>('POST', '/decide', question), placeholderData: (p) => p });

  const first = data?.order.find((p) => p.state === 'first');
  const levels = state.fields.find((f) => f.key === 'reasoning_efforts')?.options ?? [];
  return (
    <>
      {talks && (
        <section>
          <h2>The request</h2>
          <div className="asked">
            <Select label="API" value={format} onChange={(v) => setApi(v as Format)} options={(['chat', 'responses', 'messages'] as const).map((f) => [f, formats[f]!])} />
            <Select label="Conversation" value={session} onChange={(v) => { setSession(v); setApi(undefined); setTyped(undefined); }}
              options={[['', 'A new one'], ...recent.map((s): [string, string] => [s.id, [s.client || 'Unknown client', ago(s.last), ...s.members.slice(-1).flatMap((m) => memberName(state, m)?.name ?? [])].join(', ')])]} />
            <NumberInput key={last?.id ?? ''} label="Length in tokens" value={typed ?? length} onChange={setTyped} placeholder="Short" />
            <Select label="Reasoning" value={needs.effort} onChange={(effort) => setNeeds({ ...needs, effort })} options={[['', 'Not set'], ...levels.map((l): [string, string] => [l, l])]} />
          </div>
          <div className="choices">
            <Check label="Uses tools" checked={needs.tools} onChange={(tools) => setNeeds({ ...needs, tools })} />
            <Check label="Has pictures" checked={needs.images} onChange={(images) => setNeeds({ ...needs, images })} />
            <Check label="Wants a fixed JSON format" checked={needs.json} onChange={(json) => setNeeds({ ...needs, json })} />
            {plan && format === 'messages' && <Check label={`Comes from ${ownLogin}`} checked={needs.login} onChange={(login) => setNeeds({ ...needs, login })} />}
          </div>
        </section>
      )}
      <section>
        <div className="heading">
          <h2 aria-live="polite">{first ? `${first.name} would get it` : data?.until ? 'Nobody is free, so it would wait' : data ? 'The agent would get an error' : ''}</h2>
          <Button onClick={() => refetch()} busy={isFetching}>Look again</Button>
        </div>
        <Problem>{error?.message}</Problem>
        {data?.until && <Waits until={data.until} full={data.order.some((p) => p.state === 'full')} />}
        {data?.error && <p className="sentence said">{data.error}</p>}
        {data && <ol className="placing" aria-label="Members">{data.order.map((p, i) => <Row key={p.member} model={model} place={p} n={i + 1} api={talks ? format : ''} />)}</ol>}
      </section>
    </>
  );
}

function Waits({ until: t, full }: { until: string; full: boolean }) {
  const now = useNow();
  return <p className="sentence">{full ? 'It gets the next free place.' : <>The router tries again in <span className="num">{until(t, now)}</span>.</>}</p>;
}

function Row({ model, place: p, n, api }: { model: Model; place: Place; n: number; api: string }) {
  const { state } = useShared();
  const m = model.members.find((x) => x.id === p.member), s = p.status;
  const asked = p.state === 'first' || p.state === 'next', running = s.active + s.others, room = m?.max_concurrent || m?.slots;
  const left = p.changes.filter((c) => !c.endsWith(adjusted)), other = p.changes.filter((c) => c.endsWith(adjusted)).map((c) => c.slice(0, -adjusted.length));
  return (
    <li>
      {asked ? <span className="cloth">{n}</span> : <span className="dash"><span aria-hidden="true">–</span><span className="hidden">Left out</span></span>}
      <Runner endpoint={state.endpoints.find((e) => e.id === m?.endpoint_id)} sub={<span className="mono">{p.model}</span>} dim={!asked} />
      <div>
        {p.state === 'first' ? <span className="title">Would get it</span> : p.state === 'next' ? <span>Next, if that fails</span> : p.state === 'full' ? <span>Full</span> : p.state === 'small' ? <span>Too small</span>
          : p.state === 'lacking' ? <span>{p.why === ownLogin ? `Only for ${ownLogin}` : `Can’t do ${services[p.why]?.toLowerCase() ?? p.why}`}</span> : <Condition s={s} />}
        {asked && <span className="sub">{rules[p.why]?.[p.state === 'first' ? 0 : 1]}</span>}
        {p.state === 'small' && <span className="sub">It gets a summary of the earlier turns if no larger member is free in time</span>}
        {running > 0 && <span className="sub">{num(running)}{room ? ` of ${num(room)}` : ''} running{s.others > 0 && (s.active ? `, ${num(s.others)} from elsewhere` : running > 1 ? ', all from elsewhere' : ', from elsewhere')}</span>}
        {asked && s.loaded === false && <span className="sub">Its model has to be loaded first</span>}
        {p.short && <span className="sub">Gets a summary of the earlier turns, to make them fit</span>}
        {asked && api && p.api && p.api !== api && <span className="sub">Translated to {formats[p.api]}</span>}
        {left.length > 0 && <span className="sub">Leaves out <span className="mono">{left.join(', ')}</span></span>}
        {other.length > 0 && <span className="sub">Adjusts <span className="mono">{other.join(', ')}</span></span>}
      </div>
    </li>
  );
}
