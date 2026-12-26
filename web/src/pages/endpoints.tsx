import { useQueryClient } from '@tanstack/react-query';
import { useRef, useState, type FormEvent } from 'react';
import { call, enc, foundOut, isPlan, useAction, type Detected, type Endpoint, type Format, type Member, type Model, type Offer, type Service, type State, type Type } from '../api';
import { count, formats, num, services, size } from '../format';
import { worst } from './overview';
import { Specs, fieldsOf } from '../specs';
import { Offers, same, useOffers } from './models';
import { A, Button, Check, Condition, Confirm, Dialog, Empty, Icon, Input, Page, Problem, Runner, Select, go, useShared } from '../ui';

const listing = new Intl.ListFormat('en');
/** The APIs of an endpoint, by name. */
const apisOf = (e: { formats: Format[] | null; services?: Service[] | null }) => [...(e.formats ?? []).map((f) => formats[f] ?? f), ...(e.services ?? []).map((s) => services[s] ?? s)];
const auths: [string, string][] = [['bearer', 'Authorization: Bearer'], ['x-api-key', 'x-api-key'], ['x-goog-api-key', 'x-goog-api-key'], ['none', 'No key needed']];

export function Endpoints({ add }: { add: boolean }) {
  const { state } = useShared();
  const [adding, setAdding] = useState(add);
  const kind = (id: string) => state.kinds.find((k) => k.id === id)?.name ?? id;
  return (
    <Page title="Endpoints" intro="The providers and servers your real models come from. Add new ones here, and open one to see what its models can do." actions={<Button kind="main" onClick={() => setAdding(true)}>Add endpoint</Button>}>
      {adding && <AddEndpoint onClose={() => setAdding(false)} />}
      {!state.endpoints.length ? <Empty title="No endpoints yet"><p>Add a provider key or the address of your own server.</p></Empty> : (
        <div className="scroll"><table>
          <thead><tr><th>Endpoint</th><th>Condition</th><th className="wide">Type</th><th className="wide">Key</th><th>Serves</th></tr></thead>
          <tbody>{state.endpoints.map((e) => {
            const used = state.models.filter((m) => m.members.some((x) => x.endpoint_id === e.id));
            const s = worst(state, e.id);
            return (
              <tr key={e.id} className={e.enabled ? '' : 'faded'}>
                <td><A to={`/endpoints/${e.id}`} className="title"><Runner endpoint={e} sub={<span className="mono">{e.base_url.replace(/^https?:\/\//, '')}</span>} dim={!e.enabled} /></A></td>
                <td>{!e.enabled ? <span className="faint">Switched off</span> : s ? <Condition s={s} /> : <span className="faint">Not in use</span>}{!answered(state, e) && <span className="sub">Not tested live yet</span>}</td>
                <td className="wide">{kind(e.kind)}</td>
                <td className="wide">{e.secret_hint ? <span className="mono">{e.secret_hint}</span> : <span className="faint">{isPlan(e) ? 'Claude Code’s login' : 'none'}</span>}</td>
                <td>{used.length ? used.map((m, i) => <span key={m.id}>{i > 0 && ', '}<A to={`/models/${enc(m.id)}`}>{m.id}</A></span>) : <span className="faint">nothing yet</span>}</td>
              </tr>
            );
          })}</tbody>
        </table></div>
      )}
    </Page>
  );
}

/** Whether a real reply has ever come back from it. */
const answered = (state: State, e: Endpoint) => e.tested || state.models.some((m) => m.members.some((x) => x.endpoint_id === e.id && state.status[x.id]?.measured && state.status[x.id]!.success_rate > 0));

/** Takes an address and key, finds out what is there, then asks for a name. */
function AddEndpoint({ onClose }: { onClose: () => void }) {
  const { state } = useShared();
  const look = useAction(), save = useAction();
  const [kind, setKind] = useState('anthropic'), [address, setAddress] = useState(''), [secret, setSecret] = useState('');
  const [found, setFound] = useState<Detected>(), [warning, setWarning] = useState(''), [name, setName] = useState('');
  const known = state.kinds.find((k) => k.id === kind && k.base_url), own = !known, plan = known?.auth === 'agent';
  const label = (id: string) => state.kinds.find((k) => k.id === id)?.name ?? id;
  const free = (n: string) => { let out = n; for (let i = 2; state.endpoints.some((e) => e.name.toLowerCase() === out.toLowerCase()); i++) out = `${n} ${i}`; return out; };
  const find = async (e: FormEvent) => {
    e.preventDefault();
    if (plan) {
      const { id, base_url, formats, auth } = known;
      const r = await look.run(() => call<{ id: string }>('POST', '/endpoints', { name: free('Claude plan'), kind: id, base_url, formats, auth, enabled: true }));
      if (r) go(`/endpoints/${r.id}`);
      return;
    }
    const r = await look.run(() => call<{ found: Detected; problem?: string }>('POST', '/detect', { address: known ? known.base_url : address, secret }));
    if (!r) return;
    const f = { ...r.found, kind: known ? known.id : r.found.kind };
    if (known && !apisOf(f).length) { f.formats = known.formats ?? []; f.services = known.services ?? []; }
    setFound(f); setWarning(r.problem ?? '');
    let host = '';
    try { host = new URL(f.base_url).hostname; } catch { /* the name is only a suggestion */ }
    setName(free(known ? known.name : f.kind === 'custom' ? host : `${label(f.kind)} on ${host}`));
  };
  const add = async (e: FormEvent) => {
    e.preventDefault();
    const r = await save.run(() => call<{ id: string }>('POST', '/endpoints', { name, kind: found!.kind, base_url: found!.base_url, formats: found!.formats ?? [], services: found!.services ?? [], auth: found!.auth, enabled: true, secret: secret || undefined }));
    if (r) go(`/endpoints/${r.id}`);
  };
  if (!found) return (
    <Dialog title="Add an endpoint" onClose={onClose}>
      <form onSubmit={find}><div className="body">
        <Select label="Provider" value={kind} onChange={setKind} options={[['', 'My own server, or another address'], ...state.kinds.filter((k) => k.base_url).map((k): [string, string] => [k.id, k.name])]} />
        {own && <Input label="Address" value={address} onChange={setAddress} required autoFocus placeholder="http://gpu-box:8000" hint="vLLM, SGLang, llama.cpp, whisper.cpp, Ollama, LM Studio and anything that speaks OpenAI’s, Anthropic’s or Gemini’s API." />}
        {plan ? <>
          <p>For your own Claude Code, signed in with Pro, Max or another plan. It sends its login with each request, and the router passes both on to Anthropic unchanged. When the plan’s limit is used up, the model’s next member answers.</p>
          <p>The router never stores the login, and other agents can’t use this endpoint. The login does travel through the router, so reach it over HTTPS or a private network such as Tailscale.</p>
        </> : <Input label="Key" type="password" value={secret} onChange={setSecret} required={!own} autoComplete="off" placeholder={own ? 'Leave empty if it needs none' : ''} hint="Stored encrypted. It is never shown again, not even here." />}
        <Problem>{look.error}</Problem>
      </div><footer><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={look.busy}>{plan ? 'Add endpoint' : look.busy ? 'Looking' : 'Look it up'}</Button></footer></form>
    </Dialog>
  );
  return (
    <Dialog title="Add an endpoint" onClose={onClose}>
      <form onSubmit={add}><div className="body">
        <p>Found <b>{label(found.kind)}</b> with {count(found.models.length, 'model')}. {apisOf(found).length ? <>It offers {listing.format(apisOf(found))}.</> : 'It offers no API the router knows.'}</p>
        <Problem>{warning}</Problem>
        <Input label="Name" value={name} onChange={setName} required autoFocus hint="Shown in logs and next to its silks." />
        <Problem>{save.error}</Problem>
      </div><footer><Button onClick={() => setFound(undefined)}>Back</Button><Button kind="main" type="submit" busy={save.busy} disabled={!apisOf(found).length}>Add endpoint</Button></footer></form>
    </Dialog>
  );
}

export function EndpointPage({ id }: { id: string }) {
  const { state } = useShared();
  const qc = useQueryClient();
  const { busy, error, run } = useAction();
  const [dialog, setDialog] = useState<'' | 'edit' | 'delete'>('');
  const e = state.endpoints.find((x) => x.id === id);
  if (!e) return <Page title="No such endpoint"><p><A to="/endpoints">See all endpoints</A></p></Page>;
  const s = worst(state, id);
  const members = state.models.flatMap((m) => m.members.filter((x) => x.endpoint_id === id).map((x) => ({ m, x })));
  return (
    <Page title={<Runner endpoint={e} />} intro={<><span className="mono">{e.base_url}</span></>}
      actions={<>{s && s.state !== 'ready' && <Button busy={busy} onClick={() => run(() => call('POST', `/endpoints/${id}/clear`))}>Try it now</Button>}<Button onClick={() => setDialog('edit')}>Edit</Button></>}>
      <Problem>{error}</Problem>
      <dl className="facts">
        <div><dt>Condition</dt><dd>{!e.enabled ? 'Switched off' : s ? <Condition s={s} detail /> : 'Not in use'}</dd></div>
        <div><dt>Type</dt><dd>{state.kinds.find((k) => k.id === e.kind)?.name ?? e.kind}</dd></div>
        <div><dt>APIs</dt><dd>{apisOf(e).join(', ')}</dd></div>
        <div><dt>Key</dt><dd>{e.secret_hint ? <span className="mono">{e.secret_hint}</span> : isPlan(e) ? 'Claude Code’s own login, never stored' : 'none'}</dd></div>
        {e.cache_group && <div><dt>Shared cache</dt><dd><Shared e={e} /></dd></div>}
        <div><dt>Tested live</dt><dd>{answered(state, e) ? 'Yes' : isPlan(e) ? 'Not yet. Send something from Claude Code. Setup under API keys shows how.' : 'Not yet. Open one of its members and test it.'}</dd></div>
      </dl>
      <section>
        <h2>In use</h2>
        {!members.length ? <p className="hint">No logical model uses this endpoint yet. {state.models.length ? <>Add it to one on the <A to="/models">Models page</A>.</> : <>Make one on the <A to="/models?add">Models page</A>.</>}</p> : (
          <div className="scroll"><table><thead><tr><th>Model</th><th>Its name here</th><th>Condition</th><th className="r">Running</th></tr></thead>
            <tbody>{members.map(({ m, x }) => <tr key={x.id}><td><A to={`/models/${enc(m.id)}`} className="title">{m.id}</A></td><td className="mono">{x.model}</td><td><Condition s={state.status[x.id]} /></td><td className="r">{num(state.status[x.id]?.active ?? 0)}</td></tr>)}</tbody></table></div>
        )}
      </section>
      <Offered endpoint={id} members={members} />
      {dialog === 'edit' && <EditEndpoint e={e} onClose={() => setDialog('')} onDelete={() => setDialog('delete')} onSaved={() => { void qc.invalidateQueries({ queryKey: ['offers', id] }); setDialog(''); }} />}
      {dialog === 'delete' && <Confirm title={`Delete ${e.name}?`} action="Delete endpoint" busy={busy} error={error} onClose={() => setDialog('')} onConfirm={async () => { if (await run(() => call('DELETE', `/endpoints/${id}`))) go('/endpoints'); }}>
        <p>{members.length ? `It is removed from ${members.map((x) => x.m.id).join(', ')}${isPlan(e) ? '' : ', and its key is erased'}.` : isPlan(e) ? 'No model uses it.' : 'Its key is erased.'}</p></Confirm>}
    </Page>
  );
}

/** What its models can do, side by side. It begins with the ones in use, or with all if they are few. */
function Offered({ endpoint, members }: { endpoint: string; members: { m: Model; x: Member }[] }) {
  const { state } = useShared();
  const section = useRef<HTMLElement>(null);
  const [picked, setPicked] = useState<Pick<Offer, 'id' | 'type'>[]>(), [all, setAll] = useState(false);
  const used = [...new Map(members.map(({ m, x }): [string, Offer] => [m.type + ' ' + x.model, { id: x.model, name: '', type: m.type, reported: x.reported, rejects: x.rejects, facts: foundOut(x) }])).values()];
  const { offers } = useOffers(endpoint, used);
  const start = used.length ? used : offers.length <= 4 ? offers : [];
  const shown = (picked ?? start).flatMap((p) => offers.find((o) => same(o, p)) ?? []);
  const toggle = (id: string, type: Type = '') => { const it = { id, type }; setPicked(shown.some((o) => same(o, it)) ? shown.filter((o) => !same(o, it)) : [...shown, it]); };
  const blank = shown.filter((o) => !Object.keys(o.facts).length);
  // Types have different fields. Language models have no rows until something is known about one.
  const tables = state.types.map((t) => ({ t, list: shown.filter((o) => o.type === t.id) })).filter(({ t, list }) => list.some((o) => t.id || !blank.includes(o)));
  const corrected = [...new Set(members.filter(({ m, x }) => Object.keys(x.override ?? {}).length > 0 && shown.some((o) => same(o, { id: x.model, type: m.type }))).map(({ m }) => m.id))];
  return (
    <section ref={section} tabIndex={-1} aria-labelledby="offered">
      <div className="heading"><h2 id="offered">What it offers</h2>{tables.some(({ t }) => !t.id) && <Button kind="quiet" onClick={() => setAll(!all)}>{all ? 'Show the main ones' : `Show all ${fieldsOf(state, '').length}`}</Button>}</div>
      <p className="hint">Choose models to compare what they can do.</p>
      <Offers endpoint={endpoint} used={used} chosen={(id, type = '') => shown.some((o) => same(o, { id, type }))} onChoose={toggle} />
      {tables.map(({ t, list }) => (
        <div key={t.id} className="specs">
          {tables.length > 1 && <h3>{t.name}</h3>}
          <Specs type={t.id} all={all} columns={list.map((o) => ({
            key: o.id, facts: o.facts,
            head: <span className="column"><span className="mono">{o.id}</span><Button kind="quiet" className="only" aria-label={`Remove ${o.id} from the table`} onClick={() => { section.current?.focus({ preventScroll: true }); toggle(o.id, o.type); }}><Icon name="close" /></Button></span>,
          }))} />
        </div>
      ))}
      {blank.length > 0 && <p className="hint">Nothing is known yet about {listing.format(blank.map((o) => o.id))}. To find out, test {blank.length === 1 ? 'it as a member' : 'them as members'} of a logical model.</p>}
      {corrected.length > 0 && <p className="hint">Values you corrected in {corrected.map((id, i) => <span key={id}>{i > 0 && (i === corrected.length - 1 ? ' and ' : ', ')}<A to={`/models/${enc(id)}`}>{id}</A></span>)} count only there, so they don’t show here.</p>}
    </section>
  );
}

const sharing = ['llamacpp', 'vllm', 'sglang'];

/** Which servers a conversation can move to with its cache, and what is saved. */
function Shared({ e }: { e: Endpoint }) {
  const { state } = useShared();
  const others = state.endpoints.filter((x) => x.id !== e.id && x.cache_group === e.cache_group && x.kind === e.kind);
  const use = state.cache[e.cache_group];
  if (!others.length) return <>{e.cache_group}<span className="sub">No other server is in this group yet, so nothing can move.</span></>;
  return (
    <>{e.cache_group}, with {others.map((x) => x.name).join(', ')}
      {use && use.kinds > 1 && <span className="sub">Its servers differ in model file, quantization or version. Caches only move between equal ones.</span>}
      {use && use.files > 0 && <span className="sub">{count(use.files, 'saved conversation')}, {size(use.bytes)} of {num(state.settings.cache_gb || 10)} GB</span>}
      {e.save_every_turn && <span className="sub">Saved after every turn</span>}</>
  );
}

function EditEndpoint({ e, onClose, onDelete, onSaved }: { e: Endpoint; onClose: () => void; onDelete: () => void; onSaved: () => void }) {
  const { state } = useShared();
  const { busy, error, setError, run } = useAction();
  const [v, setV] = useState(e), [secret, setSecret] = useState('');
  const [headers, setHeaders] = useState(Object.entries(e.headers).map(([k, x]) => `${k}: ${x}`).join('\n'));
  const set = (c: Partial<Endpoint>) => setV({ ...v, ...c });
  const submit = async (ev: FormEvent) => {
    ev.preventDefault();
    const h: Record<string, string> = {};
    for (const line of headers.split('\n').filter((l) => l.trim())) {
      const i = line.indexOf(':');
      if (i < 1) return setError(`“${line}” is not a header. Write it as Name: value.`);
      h[line.slice(0, i).trim()] = line.slice(i + 1).trim();
    }
    if (await run(() => call('PUT', `/endpoints/${e.id}`, { ...v, cache_group: sharing.includes(v.kind) ? v.cache_group.trim() : '', save_every_turn: v.kind === 'llamacpp' && v.save_every_turn, headers: h, secret: secret ? secret : v.auth === 'none' && e.auth !== 'none' ? '' : undefined }))) onSaved();
  };
  return (
    <Dialog title={`Edit ${e.name}`} onClose={onClose}>
      <form onSubmit={submit}><div className="body">
        <Input label="Name" value={v.name} onChange={(name) => set({ name })} required />
        {!isPlan(e) && <Input label="Key" type="password" value={secret} onChange={setSecret} autoComplete="off" placeholder={e.secret_hint ? `Keep ${e.secret_hint}` : 'None'} hint="Leave it empty to keep the current one." />}
        <Check label="Use this endpoint" checked={v.enabled} onChange={(enabled) => set({ enabled })} hint="Untick it to stop sending requests here." />
        {sharing.includes(v.kind) && <details open={!!e.cache_group}><summary>Shared cache</summary>
          <Input label="Cache group" value={v.cache_group} onChange={(cache_group) => set({ cache_group, save_every_turn: v.save_every_turn && !!cache_group.trim() })} placeholder="None" hint={v.kind === 'llamacpp'
            ? <>Give the same name to servers that run the same model file and share the folder of <span className="mono">--slot-save-path</span>. Conversations then move between them without being read again. The files in it contain what was said.</>
            : 'Give the same name to servers that run the same model and use one cache store, such as LMCache. The router then prefers them for each other’s conversations.'} />
          {v.kind === 'llamacpp' && !!v.cache_group.trim() && <Check label="Save every conversation after each turn" checked={v.save_every_turn} onChange={(save_every_turn) => set({ save_every_turn })} hint="Conversations then survive a crash of this server. Everyone who can read the folder can read them. Long ones take hundreds of megabytes each." />}
        </details>}
        {!isPlan(e) && <details><summary>Address and APIs</summary>
          <Input label="Address" value={v.base_url} onChange={(base_url) => set({ base_url })} required hint="Up to and including the version, such as /v1. If the server changes, enter its key again." />
          <Select label="Type" value={v.kind} onChange={(kind) => set({ kind })} options={state.kinds.filter((k) => k.auth !== 'agent').map((k) => [k.id, k.name])} />
          <Select label="How the key is sent" value={v.auth} onChange={(auth) => set({ auth })} options={auths} />
          <fieldset><legend>APIs it speaks</legend>{(Object.keys(formats) as Format[]).map((f) => <Check key={f} label={formats[f]} checked={!!v.formats?.includes(f)} onChange={(on) => set({ formats: on ? [...(v.formats ?? []), f] : v.formats.filter((x) => x !== f) })} />)}
            {(Object.keys(services) as Service[]).map((s) => <Check key={s} label={services[s]} checked={!!v.services?.includes(s)} onChange={(on) => set({ services: on ? [...(v.services ?? []), s] : (v.services ?? []).filter((x) => x !== s) })} />)}</fieldset>
          <div className="field"><label htmlFor="headers">Extra headers</label><textarea id="headers" rows={3} value={headers} onChange={(x) => setHeaders(x.target.value)} spellCheck={false} placeholder="X-Team: agents" /><p className="hint">One per line. They are shown here in full, so put secrets in the key field.</p></div>
        </details>}
        <Problem>{error}</Problem>
      </div><footer><Button kind="danger" className="far" onClick={onDelete}>Delete endpoint</Button><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={busy}>Save changes</Button></footer></form>
    </Dialog>
  );
}
