import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState, type FormEvent } from 'react';
import { call, enc, get, isPlan, known, labelOf, typeOf, typesFor, useAction, useChanges, type Endpoint, type Fact, type Field as CapField, type Film, type Found, type Member, type Model, type Test, type Type, type View } from '../api';
import { adapted, ago, compact, count, formats, moment, ms, num, percent, show, sources } from '../format';
import { RequestTable } from './traffic';
import { A, Button, Check, Condition, Confirm, Copy, Dialog, Empty, Field, Icon, Input, NumberInput, Page, Problem, Runner, Runners, Select, ServedBy, go, useShared } from '../ui';
import type { Request } from '../api';

const idShape = /^[A-Za-z0-9][A-Za-z0-9._:/-]*$/;

/** Lists what an endpoint offers, with a filter, and lets you pick one. Given a type, models of that type are shown first. */
export function Offers({ endpoint, chosen, type, onChoose }: { endpoint: string; chosen: string; type?: Type; onChoose: (id: string, type?: Type) => void }) {
  const { state } = useShared();
  const [filter, setFilter] = useState(''), [every, setEvery] = useState(false);
  const { data, error, isFetching } = useQuery({ queryKey: ['offers', endpoint], queryFn: get<{ models: Found[] }>(`/endpoints/${endpoint}/models`), enabled: !!endpoint, staleTime: 60_000 });
  const all = data?.models ?? [];
  const words = filter.toLowerCase().split(/\s+/).filter(Boolean);
  const fit = type === undefined ? all : all.filter((m) => m.type === type), few = !every && fit.length > 0 && fit.length < all.length;
  const hits = (few ? fit : all).filter((m) => words.every((w) => m.id.toLowerCase().includes(w) || m.name.toLowerCase().includes(w)));
  return (
    <div className="offers">
      <Input label="The endpoint’s model" value={filter} onChange={(v) => { setFilter(v); }} placeholder={all.length ? `Search ${count(few ? fit.length : all.length, 'model')}` : 'Type its name'} />
      {isFetching && !data && <p className="hint">Asking the endpoint for its models.</p>}
      {error && <p className="hint">The endpoint did not list its models: {error.message} You can type the exact name instead.</p>}
      <div className="picks" role="group" aria-label="Models">
        {hits.slice(0, 60).map((m) => {
          const size = m.reported.context_window?.v;
          return <button key={m.id} type="button" aria-pressed={m.id === chosen} onClick={() => onChoose(m.id, m.type)}><span className="mono">{m.id}</span>{m.type ? <span className="faint">{typeOf(state, m.type).name}</span> : typeof size === 'number' && <span className="faint num">{compact(size)} context</span>}</button>;
        })}
        {filter.trim() && !all.some((m) => m.id === filter.trim()) && <button type="button" aria-pressed={chosen === filter.trim()} onClick={() => onChoose(filter.trim())}><span>Use “<span className="mono">{filter.trim()}</span>” as typed</span></button>}
      </div>
      {few && <p className="hint">These look right for this. <Button kind="quiet" onClick={() => setEvery(true)}>Show all {num(all.length)}</Button></p>}
      {hits.length > 60 && <p className="hint">{num(hits.length - 60)} more. Search to narrow the list.</p>}
    </div>
  );
}

export const newMember = (endpoint_id: string, model: string) => ({ endpoint_id, model, enabled: true });

function EndpointChoice({ value, only, onChange }: { value: string; only?: Endpoint[]; onChange: (v: string) => void }) {
  const { state } = useShared();
  return <Select label="Endpoint" value={value} onChange={onChange} options={(only ?? state.endpoints).map((e) => [e.id, e.name])} />;
}

const examples: Record<Type, string> = { '': 'coder', embedding: 'search', rerank: 'ranker', transcription: 'listener', speech: 'voice', image: 'painter', realtime: 'operator', video: 'studio' };

export function NewModel({ onClose, endpoint, offer, guess }: { onClose: () => void; endpoint?: string; offer?: string; guess?: Type }) {
  const { state } = useShared();
  const { busy, error, setError, run } = useAction();
  const [typed, setId] = useState<string>(), [ep, setEp] = useState(endpoint ?? state.endpoints[0]?.id ?? ''), [pick, setPick] = useState(offer ?? '');
  const [wanted, setType] = useState(guess);
  const served = state.endpoints.find((e) => e.id === ep), plan = isPlan(served), id = typed ?? (plan ? pick : '');
  const types = typesFor(state, served), type = types.find((t) => t.id === wanted)?.id ?? types[0]?.id ?? '';
  if (!state.endpoints.length) return <Dialog title="Make a model" onClose={onClose}><div className="body"><p>A model needs an endpoint that serves it. Add one first.</p></div><footer><A to="/endpoints?add" className="button main">Add endpoint</A></footer></Dialog>;
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!idShape.test(id)) return setError('Use letters, digits and . _ : / - in the name.');
    if (!pick) return setError('Choose the endpoint’s model that will serve it.');
    if (await run(() => call('POST', '/models', { id, type, placement: 'order', stickiness: type ? 'none' : 'cache', hold_seconds: 30, members: [newMember(ep, pick)] }))) go(`/models/${enc(id)}`);
  };
  return (
    <Dialog title="Make a model" onClose={onClose}>
      <form onSubmit={submit}><div className="body">
        <Input label="Name your agents will use" value={id} onChange={setId} autoFocus required placeholder={examples[type]} hint={plan ? 'Claude Code asks for Anthropic’s own names, so keep this one. Make a model for each name you use.' : 'Agents send this as the model. You can move it to other endpoints later without telling them.'} />
        <EndpointChoice value={ep} onChange={(v) => { setEp(v); setPick(''); }} />
        {types.length > 1 && <Select label="What it is for" value={type} onChange={(v) => { setType(v as Type); if (!offer) setPick(''); }} options={types.map((t) => [t.id, t.name])} />}
        {offer && ep === endpoint ? <p>Served by <span className="mono">{offer}</span>.</p> : <Offers key={ep + type} endpoint={ep} type={type} chosen={pick} onChoose={setPick} />}
        <Problem>{error}</Problem>
      </div><footer><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={busy}>Make model</Button></footer></form>
    </Dialog>
  );
}

export function Models({ add }: { add: boolean }) {
  const { state } = useShared();
  const [adding, setAdding] = useState(add);
  return (
    <Page title="Models" intro="Each one is a name your agents call, and the endpoints that can answer it." actions={<Button kind="main" onClick={() => setAdding(true)}>Make model</Button>}>
      {adding && <NewModel onClose={() => setAdding(false)} />}
      {!state.models.length ? <Empty title="No models yet"><p>Make one to give your agents something to call.</p></Empty> : (
        <div className="scroll"><table>
          <thead><tr><th>Name</th><th>Members in order</th><th className="r">Ready</th><th className="r wide">Context</th><th className="r wide">Conversations</th></tr></thead>
          <tbody>{state.models.map((m) => {
            const v = state.merged[m.id];
            return (
              <tr key={m.id}>
                <td><A to={`/models/${enc(m.id)}`} className="title">{m.id}</A>{m.aliases.length > 0 && <span className="sub">also {m.aliases.join(', ')}</span>}{m.type && <span className="sub">{typeOf(state, m.type).name}</span>}</td>
                <td><Runners model={m} /></td>
                <td className="r">{v?.ready ?? 0} of {m.members.length}</td>
                <td className="r wide">{typeof v?.values.context_window === 'number' ? num(v.values.context_window) : typeOf(state, m.type).fields.includes('context_window') && <span className="faint">unknown</span>}</td>
                <td className="r wide">{!m.type && num(m.members.reduce((n, x) => n + (state.status[x.id]?.conversations ?? 0), 0))}</td>
              </tr>
            );
          })}</tbody>
        </table></div>
      )}
    </Page>
  );
}

const placements: [string, string, string][] = [
  ['order', 'In your order', 'New conversations go to the first member that is ready.'],
  ['load', 'Spread by load', 'New conversations go to the member with the fewest running requests.'],
  ['fastest', 'Fastest', 'New conversations go to the member with the quickest first token lately.'],
  ['cheapest', 'Cheapest', 'New conversations go to the member with the lowest price.'],
];
/** The same for models without conversations. */
const placementsOf = (m: Model) => (m.type && m.type !== 'realtime' ? placements.map(([v, t, h]): [string, string, string] => [v, t, h.replace('New conversations', 'Requests').replace('quickest first token lately', 'quickest answers lately')]) : placements);
const stickiness: [string, string, string][] = [
  ['cache', 'While its cache is warm', 'A conversation stays until the provider has probably forgotten its prompt, then goes back to your first choice.'],
  ['session', 'Until it ends', 'A conversation only moves when its member fails.'],
  ['none', 'Not at all', 'Every request is placed afresh. Prompt caches are rarely reused.'],
];

const windows: [string, string, string][] = [
  ['smallest', 'The smallest', 'Every member can take what agents send. Agents shorten long conversations themselves, in time.'],
  ['largest', 'The largest', 'When only a smaller member is available, it summarises the earlier turns first, which takes a while. What the user wrote is kept as far as possible, but other details can get lost. Larger members always get the whole conversation.'],
];

export function ModelPage({ id }: { id: string }) {
  const { state } = useShared();
  const { busy: deleting, error: problem, run } = useAction();
  const [dialog, setDialog] = useState<'' | 'member' | 'edit' | 'delete' | 'over'>(''), [editing, setEditing] = useState('');
  const { value: model, change: save, busy, error } = useChanges(state.models.find((m) => m.id === id), (m) => call('PUT', `/models/${enc(id)}`, m));
  if (!model) return <Page title="No such model"><p><A to="/models">See all models</A></p></Page>;
  const swap = (i: number, j: number) => {
    const l = [...model.members];
    [l[i], l[j]] = [l[j]!, l[i]!];
    void save({ members: l });
  };
  const ready = state.merged[id]?.ready ?? 0;
  const member = model.members.find((m) => m.id === editing);
  const talks = !model.type, spoken = model.type === 'realtime', vectors = model.type === 'embedding', places = placementsOf(model);

  return (
    <Page title={<span className="modelname">{model.id}</span>}
      intro={<>{model.description && <>{model.description} </>}{model.type && <>{typeOf(state, model.type).name}. </>}{count(model.members.length, 'member')}, {ready} ready.{model.aliases.length > 0 && <> Agents can also call it <span className="mono">{model.aliases.join(', ')}</span>.</>}</>}
      actions={<><Copy text={model.id} label="Copy name" /><Button onClick={() => setDialog('edit')}>Edit</Button></>}>
      <Problem>{error}</Problem>
      <section>
        <div className="heading"><h2>Members</h2>{model.members.length > 0 && <A to={`/models/${enc(id)}?decide`}>Who would answer?</A>}<Button kind="main" onClick={() => setDialog('member')}>Add member</Button></div>
        {!model.members.length ? <Empty title="Nobody serves this model yet"><p>Add a member so agents get an answer.</p></Empty> : (
          <div className="scroll"><table className="card">
            <thead><tr><th className="order">Order</th><th>Member</th><th>Condition</th><th className="r">Running</th>{talks ? <><th className="r wide">Conversations</th><th className="r wide">First token</th><th className="r wide">Tokens/s</th><th className="r wide">From cache</th></> : <><th className="r wide">{model.type === 'video' ? 'A video takes' : 'Answers in'}</th>{vectors && <th className="r">Alike</th>}</>}<th><span className="hidden">Actions</span></th></tr></thead>
            <tbody>{model.members.map((m, i) => {
              const s = state.status[m.id], e = state.endpoints.find((x) => x.id === m.endpoint_id);
              return (
                <tr key={m.id} className={m.enabled && e?.enabled ? '' : 'faded'}>
                  <td className="order"><span className="cloth">{i + 1}</span>
                    <span className="nudge"><button type="button" disabled={busy || i === 0} onClick={() => swap(i, i - 1)} aria-label={`Move ${e?.name} up`}><Icon name="up" /></button><button type="button" disabled={busy || i === model.members.length - 1} onClick={() => swap(i, i + 1)} aria-label={`Move ${e?.name} down`}><Icon name="down" /></button></span></td>
                  <td><Runner endpoint={e} sub={<span className="mono">{m.model}</span>} dim={s?.state !== 'ready'} /></td>
                  <td className="state"><Condition s={s} /></td>
                  <td className="r busy">{num(s?.active ?? 0)}{(m.max_concurrent || m.slots) > 0 && <span className="faint"> of {m.max_concurrent || m.slots}</span>}{!!s?.others && <span className="sub">{num(s.others)} from elsewhere</span>}{!!s?.waiting && <span className="sub">{num(s.waiting)} waiting</span>}</td>
                  {talks && <td className="r wide">{num(s?.conversations ?? 0)}</td>}
                  <td className="r wide">{s?.first_token_ms ? ms(s.first_token_ms) : <None />}</td>
                  {talks && <><td className="r wide">{s?.tokens_per_second ? num(Math.round(s.tokens_per_second)) : <None />}</td>
                    <td className="r wide">{s?.measured ? percent(s.cache_hit_rate) : <None />}</td></>}
                  {vectors && <td className="r">{typeof s?.alike === 'number' ? `${num(Math.max(0, Math.floor(s.alike * 1000) / 10))}%` : <span className="faint">not compared</span>}</td>}
                  <td className="r"><Button onClick={() => setEditing(m.id)} aria-label={`Settings for ${e?.name}`}>Settings</Button></td>
                </tr>
              );
            })}</tbody>
          </table></div>
        )}
        {vectors && <div className="ask below"><span className="hint">{model.reference
          ? <>Every member has to give the same vectors as {model.reference.from} did on {moment(model.reference.at)}, at least {percent(state.same_vectors)} alike. Others are left out, because a search index with mixed vectors finds the wrong things.</>
          : 'The first member that answers sets the vectors that all others have to match.'}</span>
          {model.reference && <Button onClick={() => setDialog('over')}>Start over</Button>}</div>}
      </section>
      {model.type === 'video' && <Making model={id} />}
      <section>
        <h2>Routing</h2>
        <div className="grid">
          <Select label={talks || spoken ? 'Where new conversations go' : 'Where requests go'} value={model.placement} onChange={(v) => save({ placement: v })} options={places.map(([v, t]) => [v, t])} hint={places.find((p) => p[0] === model.placement)?.[2]} />
          {talks && <Select label="How long they stay there" value={model.stickiness} onChange={(v) => save({ stickiness: v })} options={stickiness.map(([v, t]) => [v, t])} hint={stickiness.find((p) => p[0] === model.stickiness)?.[2]} />}
          <Select label="When every member is resting" value={String(model.hold_seconds)} onChange={(v) => save({ hold_seconds: Number(v) })} hint="Agents wait this long if a member will be back by then. Otherwise they get an error that says when to try again."
            options={[...new Set([0, 10, 30, 60, 120, model.hold_seconds])].sort((a, b) => a - b).map((n) => [String(n), n ? `Wait up to ${n} s` : 'Answer with an error at once'])} />
          {talks && <Select label="Context window agents are told" value={model.window || 'smallest'} onChange={(v) => save({ window: v as Model['window'] })} options={windows.map(([v, t]) => [v, t])} hint={windows.find((p) => p[0] === (model.window || 'smallest'))?.[2]} />}
        </div>
      </section>
      {model.members.length > 0 && <Told model={model} />}
      <Recent model={id} />

      {dialog === 'member' && <AddMember model={model} onClose={() => setDialog('')} />}
      {dialog === 'edit' && <EditModel model={model} onClose={() => setDialog('')} onDelete={() => setDialog('delete')} />}
      {dialog === 'delete' && <Confirm title={`Delete ${id}?`} action="Delete model" busy={deleting} error={problem} onClose={() => setDialog('')} onConfirm={async () => { if (await run(() => call('DELETE', `/models/${enc(id)}`))) go('/models'); }}><p>Agents that call it will get an error. Its endpoints and past requests stay.</p></Confirm>}
      {dialog === 'over' && <Confirm title="Start over with other vectors?" action="Start over" busy={deleting} error={problem} onClose={() => setDialog('')} onConfirm={async () => { if (await run(() => call('POST', '/start-over', { model: id }))) setDialog(''); }}>
        <p>Do this only if you moved to another embedding model on purpose. The next member that answers sets the new vectors, and all others have to match it.</p><p>Search indexes made with the old vectors stop working and have to be made again.</p></Confirm>}
      {member && <MemberSettings model={model} member={member} onClose={() => setEditing('')} />}
    </Page>
  );
}

/** Videos that are being made now. Their members keep a place for them. */
function Making({ model }: { model: string }) {
  const { state } = useShared();
  const { data } = useQuery({ queryKey: ['requests', 'videos'], queryFn: get<{ videos: Film[] }>('/videos'), refetchInterval: 3000 });
  const list = data?.videos.filter((v) => v.model === model) ?? [];
  if (!list.length) return null;
  return (
    <section aria-label="Being made">
      <h2>Being made</h2>
      <div className="scroll"><table>
        <thead><tr><th>Begun</th><th>Made by</th><th>Progress</th><th className="r wide">Length</th><th className="wide">API key</th></tr></thead>
        <tbody>{list.map((v) => (
          <tr key={v.id}><td className="num">{ago(v.at)}</td><td><ServedBy member={v.member} /></td>
            <td className="num">{v.state === 'queued' ? 'Waiting' : v.progress > 0 ? percent(v.progress / 100) : 'Begun'}</td>
            <td className="r wide">{v.seconds > 0 ? `${num(v.seconds)} s` : <span className="faint">not said</span>}</td>
            <td className="wide">{state.keys.find((k) => k.id === v.key_id)?.name ?? 'Deleted key'}</td></tr>
        ))}</tbody>
      </table></div>
    </section>
  );
}
const None = () => <span className="faint">none yet</span>;

/** The capability table: what is advertised, and which member sets each limit. */
function Told({ model }: { model: Model }) {
  const { state } = useShared();
  const { busy, error, run } = useAction();
  const [out, setOut] = useState<string[]>([]);
  const [all, setAll] = useState(false);
  const leave = out.filter((x) => model.members.some((m) => m.id === x));
  const { data } = useQuery({ queryKey: ['preview', model.id, leave.join(), state.now], queryFn: () => call<View>('POST', '/preview', { model: model.id, leave_out: leave }), enabled: leave.length > 0, placeholderData: (p) => p });
  const now = state.merged[model.id]!, view = leave.length && data ? data : now;
  const name = (m: Member) => state.endpoints.find((e) => e.id === m.endpoint_id)?.name ?? 'Removed';
  const facts = new Map(model.members.map((m) => [m.id, known(m)]));
  const main = ['context_window', 'max_output_tokens', 'input_modalities', 'tools', 'parallel_tool_calls', 'structured_output', 'reasoning', 'reasoning_efforts', 'prompt_cache', 'price_input', 'price_output'];
  const info = typeOf(state, model.type), own = model.type ? info.fields.flatMap((k) => state.fields.find((f) => f.key === k) ?? []) : state.fields.filter((f) => info.fields.includes(f.key));
  const rows = own.filter((f) => model.type || (all || main.includes(f.key)) && (all || now.values[f.key] !== undefined || model.members.some((m) => facts.get(m.id)![f.key])));
  let group = '';
  const untested = model.members.filter((m) => {
    const e = state.endpoints.find((x) => x.id === m.endpoint_id), s = state.status[m.id];
    if (!m.enabled || isPlan(e)) return false;
    return model.type ? !s?.measured && s?.state !== 'different' && !Object.keys(m.tested ?? {}).length : facts.get(m.id)!.tools === undefined;
  });
  return (
    <section>
      <div className="heading"><h2>What agents are told</h2>{!model.type && <Button kind="quiet" onClick={() => setAll(!all)}>{all ? 'Show the main ones' : `Show all ${own.length}`}</Button>}</div>
      <p className="hint">Only what holds for every member is advertised{model.window === 'largest' && ', except for the context window'}. Untick a member to see what would change without it. Nothing is saved.</p>
      {untested.length > 0 && <p className="ask"><span>{busy ? 'Testing. Small servers can take a minute.' : model.type ? `${untested.map(name).join(', ')} ${untested.length === 1 ? 'has' : 'have'} not answered anything yet.${model.type === 'image' ? ' A test makes one picture each, which providers charge for.' : model.type === 'video' ? ' A test only checks the server and the key. It makes no video.' : ''}` : `Not known yet whether ${untested.map(name).join(', ')} can call tools or reason.`}</span>
        <Button busy={busy} onClick={() => run(() => Promise.all(untested.map((m) => call<{ works: boolean; problem?: string }>('POST', `/members/${m.id}/test`))).then((l) => { const bad = l.find((r) => !r.works); if (bad) throw new Error(bad.problem); }))}>{untested.length === 1 ? 'Test it' : 'Test them'}</Button></p>}
      {model.members.map((m) => <SmallWindow key={m.id} member={m} />)}
      <Problem>{error}</Problem>
      <div className="scroll"><table className="caps">
        <thead><tr><th scope="col">Capability</th><th scope="col" className={leave.length ? 'told trial' : 'told'}>{leave.length ? 'Would advertise' : 'Advertised'}</th>
          {model.members.map((m) => {
            const e = state.endpoints.find((x) => x.id === m.endpoint_id);
            return <th scope="col" key={m.id}><label className="pick"><input type="checkbox" checked={!leave.includes(m.id)} onChange={(ev) => setOut(ev.target.checked ? leave.filter((x) => x !== m.id) : [...leave, m.id])} /><Runner endpoint={e} dim={leave.includes(m.id)} /></label></th>;
          })}</tr></thead>
        <tbody>{rows.map((f) => {
          const value = view.values[f.key], before = now.values[f.key];
          const changed = leave.length > 0 && JSON.stringify(value) !== JSON.stringify(before);
          const head = all && f.group !== group ? (group = f.group) : '';
          return [
            head && <tr key={'g' + head} className="group"><th scope="rowgroup" colSpan={2 + model.members.length}>{head}</th></tr>,
            <tr key={f.key}>
              <th scope="row">{labelOf(info, f)}</th>
              <td className={changed ? 'told changed' : 'told'}>{value === undefined ? <span className="faint">not advertised</span> : show(f, value)}{changed && <span className="sub">now {before === undefined ? 'not advertised' : show(f, before)}</span>}</td>
              {model.members.map((m) => {
                const x = facts.get(m.id)![f.key], limits = model.members.length > 1 && !leave.includes(m.id) && view.limited_by[f.key]?.includes(name(m));
                return <td key={m.id} className={leave.includes(m.id) ? 'faint' : ''} title={x && `From ${sources[x.source]}`}>{x ? show(f, x.v) : <span className="faint">unknown</span>}{limits && <Icon name="limit" label="sets the limit" />}</td>;
              })}
            </tr>,
          ];
        })}</tbody>
      </table></div>
      <p className="hint key"><Icon name="limit" /> This member sets the limit.</p>
    </section>
  );
}

/** Where to raise the context window of programs that set it low by themselves. */
const raise: Record<string, string> = {
  ollama: 'Raise OLLAMA_CONTEXT_LENGTH there and restart Ollama. If the model has num_ctx in its Modelfile, change that instead.',
  lmstudio: 'Raise the context length in the model’s load settings there and load it again.',
};
const roomy = 16_384;

/** Says so when a server gives a model less room than most agents need. */
function SmallWindow({ member }: { member: Member }) {
  const { state } = useShared();
  const { busy, error, run } = useAction();
  const e = state.endpoints.find((x) => x.id === member.endpoint_id), window = member.reported?.context_window?.v;
  if (!e || !raise[e.kind] || typeof window !== 'number' || window >= roomy) return null;
  return (
    <div className="ask"><span className="note"><Icon name="limit" /><span>{e.name} gives this model room for only {num(window)} tokens, which most agents fill quickly. {raise[e.kind]}</span></span>
      <Button busy={busy} onClick={() => run(() => call('POST', `/endpoints/${e.id}/refresh`))}>Check again</Button><Problem>{error}</Problem></div>
  );
}

function Recent({ model }: { model: string }) {
  const { data } = useQuery({ queryKey: ['requests', 'model', model], queryFn: get<{ requests: Request[] }>(`/requests?limit=10&model=${enc(model)}`) });
  return (
    <section>
      <div className="heading"><h2>Latest requests</h2><A to={`/traffic?model=${enc(model)}`}>See all</A></div>
      {data && (data.requests.length ? <RequestTable list={data.requests} without="model" /> : <p className="hint">Nothing has called this model yet.</p>)}
    </section>
  );
}

function AddMember({ model, onClose }: { model: Model; onClose: () => void }) {
  const { state } = useShared();
  const { busy, error, setError, run } = useAction();
  const able = state.endpoints.filter((e) => typesFor(state, e).some((t) => t.id === model.type));
  const unused = able.find((e) => !model.members.some((m) => m.endpoint_id === e.id));
  const [ep, setEp] = useState((unused ?? able[0])?.id ?? ''), [pick, setPick] = useState('');
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!pick) return setError('Choose a model first.');
    if (await run(() => call('PUT', `/models/${enc(model.id)}`, { ...model, members: [...model.members, newMember(ep, pick)] }))) onClose();
  };
  return (
    <Dialog title={`Add a member to ${model.id}`} onClose={onClose}>
      <form onSubmit={submit}><div className="body">
        <p>Choose the same model at another endpoint. {model.type ? 'Requests' : 'Conversations'} can then move there when a member fails.</p>
        {able.length ? <><EndpointChoice only={able} value={ep} onChange={(v) => { setEp(v); setPick(''); }} />
          <Offers key={ep} endpoint={ep} type={model.type} chosen={pick} onChoose={setPick} /></> : <p className="hint">None of your endpoints can do this. Add one that can first.</p>}
        <Problem>{error}</Problem>
      </div><footer><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={busy}>Add member</Button></footer></form>
    </Dialog>
  );
}

function EditModel({ model, onClose, onDelete }: { model: Model; onClose: () => void; onDelete: () => void }) {
  const { busy, error, setError, run } = useAction();
  const [id, setId] = useState(model.id), [aliases, setAliases] = useState(model.aliases.join(', ')), [description, setDescription] = useState(model.description);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const list = aliases.split(/[\s,]+/).filter(Boolean);
    if (![id, ...list].every((x) => idShape.test(x))) return setError('Use letters, digits and . _ : / - in names.');
    if (await run(() => call('PUT', `/models/${enc(model.id)}`, { ...model, id, aliases: list, description }))) { onClose(); if (id !== model.id) go(`/models/${enc(id)}`); }
  };
  return (
    <Dialog title={`Edit ${model.id}`} onClose={onClose}>
      <form onSubmit={submit}><div className="body">
        <Input label="Name your agents use" value={id} onChange={setId} required hint={id !== model.id ? 'Agents that use the old name will get an error. Add it as another name to keep them working.' : undefined} />
        <Input label="Other names" value={aliases} onChange={setAliases} placeholder="claude-coder, gpt-coder" hint="Separate them with commas. Claude Code’s model picker only shows names that contain “claude” or “anthropic”." />
        <Input label="Description" value={description} onChange={setDescription} spellCheck hint="Agents see it in the model list." />
        <Problem>{error}</Problem>
      </div><footer><Button kind="danger" className="far" onClick={onDelete}>Delete model</Button><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={busy}>Save changes</Button></footer></form>
    </Dialog>
  );
}

const testNames: Record<string, string> = { yes: 'works', no: 'does not work', unclear: 'unclear' };

function MemberSettings({ model, member, onClose }: { model: Model; member: Member; onClose: () => void }) {
  const { state } = useShared();
  const qc = useQueryClient();
  const { busy, error, run } = useAction();
  const test = useAction();
  const e = state.endpoints.find((x) => x.id === member.endpoint_id), s = state.status[member.id];
  const [m, setM] = useState(member);
  const [result, setResult] = useState<{ works: boolean; problem?: string; tests: Test[] }>();
  useEffect(() => { setM((x) => ({ ...x, catalog: member.catalog, reported: member.reported, tested: member.tested, rejects: member.rejects })); }, [member]);
  const set = (c: Partial<Member>) => setM({ ...m, ...c });
  const put = async (members: Member[]) => { if (await run(() => call('PUT', `/models/${enc(model.id)}`, { ...model, members }))) { void qc.invalidateQueries({ queryKey: ['preview'] }); onClose(); } };
  const below = { ...m.catalog, ...m.reported, ...m.tested }, { settings, rules } = adapted([...new Set([...m.rejects, ...(s?.learned ?? [])])]);
  const info = typeOf(state, model.type), usual = state.timers[model.type || 'language']!;
  const video = model.type === 'video', spoken = model.type === 'realtime';
  const timer = (k: keyof Member['timers'], label: string, hint: string) => <NumberInput label={`${label}, seconds`} value={m.timers[k]} onChange={(v) => set({ timers: { ...m.timers, [k]: v } })} placeholder={String(usual[k])} hint={hint} />;
  return (
    <Dialog wide title={<Runner endpoint={e} sub={<span className="mono">{member.model}</span>} />} onClose={onClose}>
      <div className="body">
        <div className="bar"><Condition s={s} detail={!result || result.works} />
          {isPlan(e) ? <span className="hint">Only Claude Code can test a plan. Send something from it, and the result shows here.</span> : <Button busy={test.busy} onClick={async () => setResult(await test.run(() => call('POST', `/members/${member.id}/test`)))}>{test.busy ? 'Testing, up to a minute' : 'Test it now'}</Button>}</div>
        <Problem>{test.error || (result && !result.works && result.problem)}</Problem>
        {result?.works && <ul className="tests" aria-label="Test results">{result.tests.map((t) => <li key={t.name} className={t.result}><Icon name={t.result === 'yes' ? 'check' : t.result === 'no' ? 'stop' : 'look'} /><span>{t.name}: {testNames[t.result]}{t.detail && <span className="sub">{t.detail}</span>}</span></li>)}</ul>}
        {settings.length > 0 && <p className="hint">Settings it does not accept, which the router leaves out: <span className="mono">{settings.join(', ')}</span></p>}
        {rules.length > 0 && <div className="hint"><p>How the router adapts conversations to it:</p><ul className="points">{rules.map((r) => <li key={r}>{r}</li>)}</ul></div>}

        <Check label="Use this member" checked={m.enabled} onChange={(v) => set({ enabled: v })} hint="Untick it to stop sending requests here. Running replies finish." />
        <div className="grid">
          <NumberInput label={video ? 'Videos at the same time' : spoken ? 'Conversations at the same time' : 'Requests at the same time'} value={m.max_concurrent} onChange={(v) => set({ max_concurrent: v })} placeholder={m.slots ? `${m.slots}, what the server has room for` : 'No limit'} hint={model.type ? 'More than this go to other members, or wait.' : 'More than this go to other members, or wait. Main agents go before their subagents, and conversations take turns.'} />
          {!model.type && <Select label="API to use" value={m.format} onChange={(v) => set({ format: v as Member['format'] })} hint="Automatic avoids translating when the member speaks the agent’s API." options={[['', 'Automatic'], ...(e?.formats ?? []).map((f): [string, string] => [f, formats[f] ?? f])]} />}
        </div>
        <h3>Waiting times</h3>
        <div className="grid">
          {timer('connect', 'Connecting', 'Then the next member is tried.')}
          {video ? timer('first_token', 'Taking a request', 'Making the video can take as long as it needs.') : model.type ? timer('first_token', 'Answer', 'Until the answer starts to arrive.') : <>{timer('first_token', 'First token', 'Raise it for slow servers with long prompts.')}
            {timer('thinking', 'Silent thinking', 'For models that reason without showing it.')}</>}
          {!video && timer('gap', model.type ? 'Within the answer' : 'Between tokens', 'Longer silence counts as a stall.')}
        </div>
        <details><summary>Correct what is known about it</summary>
          <p className="hint">Your values win over everything else. Leave a field empty to use what was found.</p>
          <div className="grid">{info.fields.flatMap((k) => state.fields.find((f) => f.key === k) ?? []).map((f) => <Override key={f.key} field={{ ...f, label: labelOf(info, f) }} fact={m.override[f.key]} below={below[f.key]} onChange={(v) => {
            const o = { ...m.override };
            if (v === undefined) delete o[f.key]; else o[f.key] = { v, source: 'override' };
            set({ override: o });
          }} />)}</div>
        </details>
        <Problem>{error}</Problem>
      </div>
      <footer><Button kind="danger" className="far" busy={busy} onClick={() => put(model.members.filter((x) => x.id !== m.id))}>Remove from {model.id}</Button><Button onClick={onClose}>Cancel</Button><Button kind="main" busy={busy} onClick={() => put(model.members.map((x) => (x.id === m.id ? m : x)))}>Save changes</Button></footer>
    </Dialog>
  );
}

function Override({ field, fact, below, onChange }: { field: CapField; fact?: Fact; below?: Fact; onChange: (v: unknown) => void }) {
  const found = below ? `${show(field, below.v)}, from ${sources[below.source]}` : 'unknown';
  const initial = fact === undefined ? '' : Array.isArray(fact.v) ? fact.v.join(', ') : String(fact.v);
  const [text, setText] = useState(initial);
  const set = (t: string) => {
    setText(t);
    const v = t.trim();
    if (!v) onChange(undefined);
    else if (field.kind === 'list') onChange(v.split(/[\s,]+/).filter(Boolean));
    else if (field.kind === 'int' || field.kind === 'number') { const n = Number(v.replace(/[,_\s]/g, '')); if (Number.isFinite(n)) onChange(n); }
    else onChange(v);
  };
  if (field.kind === 'bool') return <Select label={field.label} value={initial} onChange={(v) => onChange(v === '' ? undefined : v === 'true')} options={[['', `As found: ${below ? show(field, below.v) : 'unknown'}`], ['true', 'Yes'], ['false', 'No']]} />;
  return <Field label={field.label} hint={field.options ? `Any of: ${field.options.join(', ')}` : undefined}>{(id, h) => <input id={id} aria-describedby={h} value={text} placeholder={found} onChange={(e) => set(e.target.value)} />}</Field>;
}
