// Someone else keeps a real server busy, past the router. New conversations go to
// another one meanwhile, and so does one that was there already.
import { agents, api, attempt, check, done, inside, keys, record, rested, sleep, ssh, state } from './lib.mjs';
const say = async (session, messages) => {
  const t = Date.now(), r = await fetch(`${agents}/v1/messages`, { method: 'POST', headers: { 'x-api-key': keys.shared, 'content-type': 'application/json', 'x-derby2-session': session }, body: JSON.stringify({ model: 'drill-ab', max_tokens: 40, temperature: 0, messages }) });
  const m = await r.json(), row = await record(r.headers.get('x-derby2-request-id'));
  return { text: m.content?.map((c) => c.text ?? '').join('').trim(), by: row.detail.attempts.map((a) => a.name + (a.class ? ` ${a.class}` : '')).join(', then '), ms: Date.now() - t };
};
const user = (content) => ({ role: 'user', content: content + ' /no_think' }), id = Date.now();
const ahead = async () => { const { body } = await api('POST', '/decide', { model: 'drill-ab', api: 'messages', tools: false }); return { all: body.order.map((p) => `${p.name} ${p.state} ${p.why}`).join(', '), first: body.order[0].name, a: body.order.find((p) => p.name === 'llama A') }; };
const slots = async () => JSON.parse(await ssh(`curl -s http://${inside('llama-a')}:8080/slots`));

await rested();
await attempt('load', async () => {
  const quiet = await ahead();
  check('an idle server: the first in the order would get it', quiet.first === 'llama A' && quiet.a.status.others === 0, quiet.all);
  const talk = [user('Say hello.')], one = await say(`home-${id}`, talk);
  check('and does', one.by === 'llama A', `${one.by}, ${one.ms} ms: ${one.text}`);

  const other = ssh(`timeout 18 curl -sN http://${inside('llama-a')}:8080/v1/chat/completions -H 'content-type: application/json' -d '{"stream":true,"ignore_eos":true,"max_tokens":20000,"messages":[{"role":"user","content":"Count to ten thousand."}]}' | tail -c 200 >/dev/null; true`);
  for (let i = 0; i < 40 && !(await slots())[0].is_processing; i++) await sleep(100);
  const busy = await ahead();
  check('someone else fills it: it would only be asked if nobody else can', busy.first === 'llama B' && busy.a.why === 'filled' && busy.a.status.others === 1, busy.all);
  const fresh = await say(`new-${id}`, [user('Say hello.')]);
  check('a new conversation goes to the other server at once', fresh.by === 'llama B' && fresh.ms < 5000, `${fresh.by}, ${fresh.ms} ms: ${fresh.text}`);
  const moved = await say(`home-${id}`, [...talk, { role: 'assistant', content: one.text }, user('And goodbye.')]);
  check('one that was there already moves', moved.by === 'llama B', `${moved.by}, ${moved.ms} ms: ${moved.text}`);
  const s = await state(), m = s.models.find((x) => x.id === 'drill-ab').members[0];
  check('the web UI is told', s.status[m.id].others === 1, `${s.status[m.id].others} from elsewhere`);

  await other;
  const t = Date.now();
  let free = await ahead();
  while (free.first !== 'llama A' && Date.now() - t < 40000) { await sleep(500); free = await ahead(); }
  check('once that is over, the first in the order is first again', free.first === 'llama A', `after ${((Date.now() - t) / 1000).toFixed(1)} s: ${free.all}`);
  const back = await say(`back-${id}`, [user('Say hello.')]);
  check('and gets the next new conversation', back.by === 'llama A', `${back.by}, ${back.ms} ms: ${back.text}`);
});
done();
