import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { call, enc, get, known, useAction, type Attempt, type Request, type Session } from '../api';
import { ago, apiName, clock, compact, count, moment, money, ms, num, percent, reason, work } from '../format';
import { A, Button, Check, Dialog, Empty, Icon, Page, Problem, Runner, Segments, Select, ServedBy, go, useShared } from '../ui';

const loops: Record<string, string> = { flag: 'flagged', note: 'note added', stop: 'stopped' };

export function Outcome({ r }: { r: Request }) {
  const bad = r.class && r.class !== 'agent_left';
  return (
    <span className="outcome">
      {r.class ? <span className={bad ? 'condition bad' : 'faint'}>{bad && <Icon name="stop" />}<span>{reason(r.class)}</span></span> : <span>{r.stop === 'running' ? 'Being made' : 'Answered'}</span>}
      {r.tries > 1 && <span className="tag"><Icon name="move" />{count(r.tries, 'attempt')}</span>}
      {r.flags.includes('shortened') && <span className="tag"><Icon name="fold" />Shortened</span>}
      {r.flags.includes('loop') && <span className="tag"><Icon name="loop" />Loop</span>}
      {r.flags.includes('refusal') && <span className="tag"><Icon name="shield" />Refused</span>}
    </span>
  );
}
/** Zero is a price when the member is known to be free, and a gap in what is known otherwise. */
export function Cost({ cost, members }: { cost: number; members: string[] }) {
  const { state } = useShared();
  const free = members.length > 0 && members.every((id) => state.models.some((m) => m.members.some((x) => x.id === id && Object.keys(known(x)).some((k) => (m.type ? k.startsWith('price_') : k === 'price_input')))));
  return cost || free ? <>{money(cost)}</> : <span className="faint">unknown</span>;
}
const who = (r: Request) => (r.client || 'Unknown client') + (r.parent || r.agent ? ', subagent' : '');
/** Members send their own count last, so a reply that broke off has only an estimate. */
const about = (r: Request) => (r.flags.includes('estimated') ? 'about ' : '');
const inputOf = (r: { input: number; cache_read: number; cache_write?: number }) => r.input + r.cache_read + (r.cache_write ?? 0);

export function RequestTable({ list, without }: { list: Request[]; without?: 'model' }) {
  const [open, setOpen] = useState('');
  const typed = list.some((r) => work(r));
  return (
    <>
      <div className="scroll"><table className="requests">
        <thead><tr><th>Time</th>{!without && <th className="wide">Model</th>}<th>Served by</th><th>Outcome</th><th className="wide">Client</th><th className="r wide">First token</th><th className="r wide">Took</th><th className="r wide">{typed ? 'Worked on' : 'Tokens in'}</th><th className="r wide">{typed ? 'Tokens out' : 'Out'}</th><th className="r wide">Cost</th></tr></thead>
        <tbody>{list.map((r) => (
          <tr key={r.id} className="click" onClick={() => setOpen(r.id)}>
            <td><button type="button" className="link num" onClick={(e) => { e.stopPropagation(); setOpen(r.id); }} aria-label={`Details of the request at ${clock(r.at)}`}>{clock(r.at)}</button>{!without && <span className="sub narrow">{r.model}</span>}</td>
            {!without && <td className="wide">{r.model || <span className="faint">none</span>}</td>}
            <td><ServedBy member={r.member} /></td>
            <td><Outcome r={r} /></td>
            <td className="wide">{who(r)}</td>
            <td className="r wide">{ms(r.first_token_ms)}</td>
            <td className="r wide">{ms(r.duration_ms)}</td>
            {r.stop === 'running' ? <td className="wide" /> : work(r) ? <td className="r wide">{work(r)}{inputOf(r) > 0 && <span className="sub">{count(inputOf(r), 'token')}</span>}</td>
              : <td className="r wide">{about(r)}{compact(inputOf(r))}{r.cache_read > 0 && <span className="sub">{percent(r.cache_read / inputOf(r))} cached</span>}</td>}
            <td className="r wide">{(work(r) || r.stop === 'running') && !r.output ? '' : <>{about(r)}{compact(r.output)}</>}</td>
            <td className="r wide">{r.stop !== 'running' && <Cost cost={r.cost} members={r.member ? [r.member] : []} />}</td>
          </tr>
        ))}</tbody>
      </table></div>
      {open && <Detail id={open} onClose={() => setOpen('')} />}
    </>
  );
}

/** How a conversation got to this member, when that took more than sending it. */
function Moved({ a }: { a: Attempt }) {
  const c = a.cache, s = a.shortened;
  const notes = [
    a.resumed && 'Went on with the reply where the last member stopped',
    c?.how === 'moved' && `Its cache moved here: ${num(c.tokens)} tokens in ${ms(c.ms) || '0 ms'}`,
    c?.how === 'restored' && `Its cache was loaded from the saved copy: ${num(c.tokens)} tokens in ${ms(c.ms) || '0 ms'}`,
    c?.how === 'shared' && `Found ${num(c.tokens)} tokens in the shared cache`,
    c?.how === 'failed' && 'Its cache could not be moved, so the prompt was read again',
    s && !a.class && (s.parts ? `Summarised the first ${count(s.turns, 'turn')} to make them fit, in ${ms(s.duration_ms) || '0 ms'} and with ${count(s.tokens, 'token')}` : `The first ${count(s.turns, 'turn')} are replaced by the summary made earlier`),
  ].filter(Boolean);
  return <>{notes.map((n) => <span key={String(n)} className="sub">{n}</span>)}</>;
}

function Detail({ id, onClose }: { id: string; onClose: () => void }) {
  const { state } = useShared();
  const { data: r, error } = useQuery({ queryKey: ['request', id], queryFn: get<Request>(`/requests/${id}`) });
  const prompt = useAction();
  const [text, setText] = useState('');
  return (
    <Dialog wide title="Request" onClose={onClose}>
      <div className="body">
        <Problem>{error?.message}</Problem>
        {r && <>
          <div className="bar"><Outcome r={r} /><span className="faint num">{moment(r.at)}</span></div>
          {r.detail.message && <p className="said">{r.detail.message}</p>}
          <h3>What was tried</h3>
          {r.detail.attempts.length === 0 && <p className="hint">It never reached a member.</p>}
          <ol className="attempts">{r.detail.attempts.map((a, i) => (
            <li key={i}><Runner endpoint={state.endpoints.find((e) => e.id === a.endpoint) ?? { id: '', name: a.name } as never} sub={<><span className="mono">{a.model}</span> over {apiName(a.api)}</>} />
              <span>{a.class ? <span className="condition bad"><Icon name="stop" /><span>{reason(a.class)}{a.status > 0 && ` (${a.status})`}{a.message && <span className="sub">{a.message}</span>}</span></span> : <span>Answered</span>}<Moved a={a} /></span>
              <span className="r num">{ms(a.duration_ms)}{a.first_token_ms > 0 && <span className="sub">first token {ms(a.first_token_ms)}</span>}</span></li>
          ))}</ol>
          <dl className="facts">
            <div><dt>Model</dt><dd>{r.model || 'none'}</dd></div>
            <div><dt>API</dt><dd>{apiName(r.api)}</dd></div>
            <div><dt>API key</dt><dd>{state.keys.find((k) => k.id === r.key_id)?.name ?? 'Deleted key'}</dd></div>
            <div><dt>Client</dt><dd>{who(r)}</dd></div>
            {r.session && <div><dt>Conversation</dt><dd><A to={`/traffic?session=${enc(r.session)}`} onClick={onClose}>See all its requests</A></dd></div>}
            {work(r) && <div><dt>Worked on</dt><dd>{work(r)}</dd></div>}
            {(!work(r) && r.stop !== 'running' || inputOf(r) > 0) && <div><dt>Tokens in</dt><dd>{about(r)}{num(inputOf(r))}{r.cache_read > 0 && `, ${num(r.cache_read)} from cache`}{r.cache_write > 0 && `, ${num(r.cache_write)} written to it`}</dd></div>}
            {(!work(r) && r.stop !== 'running' || r.output > 0) && <div><dt>Tokens out</dt><dd>{about(r)}{num(r.output)}{r.reasoning > 0 && `, ${num(r.reasoning)} of them reasoning`}</dd></div>}
            {r.stop !== 'running' && <div><dt>Cost</dt><dd><Cost cost={r.cost} members={r.member ? [r.member] : []} /></dd></div>}
            <div><dt>{r.stop === 'running' ? 'Took to begin' : 'Took'}</dt><dd>{ms(r.duration_ms) || 'under 1 ms'}{r.detail.waited_ms > 0 && `, of which ${ms(r.detail.waited_ms)} waiting for a member`}</dd></div>
            {r.detail.recalled > 0 && <div><dt>Reasoning put back</dt><dd>In {count(r.detail.recalled, 'earlier answer')}</dd></div>}
            {r.detail.dropped.length > 0 && <div><dt>Settings left out</dt><dd className="mono">{r.detail.dropped.join(', ')}</dd></div>}
            {r.detail.loop && <div><dt>Loop</dt><dd>{r.detail.loop.kind === 'repeat' ? `${r.detail.loop.tool} gave the same result ${r.detail.loop.count} times` : `The same few calls came round ${r.detail.loop.count} times`} ({loops[state.keys.find((k) => k.id === r.key_id)?.loop ?? 'flag']})</dd></div>}
            <div><dt>Request ID</dt><dd className="mono">{r.id}</dd></div>
          </dl>
          {r.flags.includes('prompt') && !text && <p><Button busy={prompt.busy} onClick={async () => setText((await prompt.run(() => call<{ prompt: string }>('GET', `/requests/${id}/prompt`)))?.prompt ?? '')}>Show the logged prompt</Button></p>}
          <Problem>{prompt.error}</Problem>
          {text && <pre className="prompt" tabIndex={0}>{pretty(text)}</pre>}
        </>}
      </div>
    </Dialog>
  );
}
const pretty = (s: string) => { try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; } };

export function TrafficPage({ query }: { query: URLSearchParams }) {
  const { state } = useShared();
  const view = query.get('view') === 'sessions' ? 'sessions' : 'requests';
  const session = query.get('session') ?? '';
  const f = { model: query.get('model') ?? '', member: query.get('member') ?? '', key: query.get('key') ?? '', problems: query.get('problems') ?? '' };
  const to = (c: Record<string, string>) => {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries({ view: view === 'sessions' ? view : '', session, ...f, ...c })) if (v) q.set(k, v);
    go('/traffic' + (q.size ? `?${q}` : ''));
  };
  return (
    <Page title="Traffic" actions={<Segments label="Show" value={view} onChange={(v) => to({ view: v === 'sessions' ? v : '', session: '' })} options={[['requests', 'Requests'], ['sessions', 'Conversations']]} />}>
      {view === 'sessions' ? <Sessions /> : (
        <>
          <div className="filters">
            <Select bare label="Model" value={f.model} onChange={(model) => to({ model })} options={[['', 'All models'], ...state.models.map((m): [string, string] => [m.id, m.id])]} />
            <Select bare label="Member" value={f.member} onChange={(member) => to({ member })} options={[['', 'All members'], ...state.models.flatMap((m) => m.members.map((x): [string, string] => [x.id, `${state.endpoints.find((e) => e.id === x.endpoint_id)?.name} in ${m.id}`]))]} />
            <Select bare label="API key" value={f.key} onChange={(key) => to({ key })} options={[['', 'All keys'], ...state.keys.map((k): [string, string] => [k.id, k.name])]} />
            <Check label="Only problems" checked={!!f.problems} onChange={(v) => to({ problems: v ? '1' : '' })} />
            {session && <Button onClick={() => to({ session: '' })}>One conversation <Icon name="close" label="Show all" /></Button>}
          </div>
          <Log key={JSON.stringify([f, session])} filter={{ ...f, session }} />
        </>
      )}
    </Page>
  );
}

function Log({ filter }: { filter: Record<string, string> }) {
  const [limit, setLimit] = useState(100);
  const q = new URLSearchParams({ limit: String(limit) });
  for (const [k, v] of Object.entries(filter)) if (v) q.set(k, v);
  const { data, error } = useQuery({ queryKey: ['requests', q.toString()], queryFn: get<{ requests: Request[] }>(`/requests?${q}`), placeholderData: (p) => p });
  if (error) return <Problem>{error.message}</Problem>;
  if (!data) return null;
  if (!data.requests.length) return <Empty title="Nothing here yet"><p>Requests show up the moment they finish.</p></Empty>;
  return <><RequestTable list={data.requests} />{data.requests.length === limit && limit < 500 && <p className="more"><Button onClick={() => setLimit(500)}>Show older requests</Button></p>}</>;
}

function Sessions() {
  const { state } = useShared();
  const { data, error } = useQuery({ queryKey: ['requests', 'sessions'], queryFn: get<{ sessions: Session[] }>('/sessions') });
  if (error) return <Problem>{error.message}</Problem>;
  if (!data) return null;
  if (!data.sessions.length) return <Empty title="No conversations yet"><p>They show up here with their subagents.</p></Empty>;
  return (
    <div className="scroll"><table>
      <thead><tr><th>Last active</th><th>Client</th><th>Model</th><th>Served by</th><th className="r">Requests</th><th className="r wide">Subagents</th><th className="r wide">Moved</th><th className="r wide">Failed</th><th className="r wide">Tokens in</th><th className="r wide">Cost</th></tr></thead>
      <tbody>{data.sessions.map((s) => (
        <tr key={s.id} className="click" onClick={() => go(`/traffic?session=${enc(s.id)}`)}>
          <td><A to={`/traffic?session=${enc(s.id)}`}>{ago(s.last)}</A></td>
          <td>{s.client || 'Unknown client'}<span className="sub">{state.keys.find((k) => k.id === s.key_id)?.name ?? 'Deleted key'}{s.flagged > 0 && ', flagged'}</span></td>
          <td>{s.model}</td>
          <td><span className="stack">{s.members.filter(Boolean).map((m) => <ServedBy key={m} member={m} />)}</span></td>
          <td className="r">{num(s.requests)}</td>
          <td className="r wide">{num(Math.max(0, s.agents - 1))}</td>
          <td className="r wide">{num(s.moved)}</td>
          <td className="r wide">{num(s.failed)}</td>
          <td className="r wide">{compact(s.input)}{s.cache_read > 0 && <span className="sub">{percent(s.cache_read / s.input)} cached</span>}</td>
          <td className="r wide"><Cost cost={s.cost} members={s.members.filter(Boolean)} /></td>
        </tr>
      ))}</tbody>
    </table></div>
  );
}
