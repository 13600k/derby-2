import Anthropic from '@anthropic-ai/sdk';
import { agents, api, attempt, check, done, group, keys, sleep, ssh } from './lib.mjs';
const ant = new Anthropic({ baseURL: agents, apiKey: keys.shared, maxRetries: 0 }); // no help from the SDK
const box = { 'llama A': 'derby2-llama-a', 'llama B': 'derby2-llama-b' }, st = (await api('GET', '/state')).body, names = Object.fromEntries(st.models.flatMap((m) => m.members).map((m) => [m.id, st.endpoints.find((e) => e.id === m.endpoint_id).name]));
const by = (r) => { const h = r.headers.get('x-derby2-member') ?? ''; return names[h] ?? /llama [ABC]/.exec(h)?.[0] ?? h; };
const up = (n) => ssh(`docker start ${n} >/dev/null; for i in $(seq 60); do ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${n}); curl -sf -m 1 http://$ip:8080/health >/dev/null && { echo healthy; break; }; sleep 0.3; done`);
const say = (m) => m.content.map((c) => c.text ?? '').join('').trim();
await group(''); // in a cache group the other server would finish the reply
try {
  await attempt('between turns', async () => {
    const messages = [{ role: 'user', content: 'Remember: the code word is heron. Reply OK. /no_think' }];
    const a = await ant.messages.create({ model: 'drill-ab', max_tokens: 100, messages }).withResponse(), first = by(a.response);
    messages.push({ role: 'assistant', content: say(a.data) }, { role: 'user', content: 'What is the code word? One word. /no_think' });
    await ssh(`docker kill ${box[first]}`);
    const t = Date.now(), b = await ant.messages.create({ model: 'drill-ab', max_tokens: 100, messages }).withResponse(), second = by(b.response);
    check('server killed between turns: the next turn is answered by the other one', first !== second && /heron/i.test(say(b.data)), `${first} then ${second} in ${Date.now() - t} ms: "${say(b.data)}"`);
    check('and the killed server comes back', (await up(box[first])).trim() === 'healthy');
  });
  await attempt('midway', async () => {
    let first = '', n = 0, error;
    for (let i = 0; i < 30 && first !== 'llama A'; i++) { const r = await ant.messages.create({ model: 'drill-ab', max_tokens: 20, messages: [{ role: 'user', content: `Say hi ${i} /no_think` }] }).withResponse(); first = by(r.response); if (first !== 'llama A') await sleep(1000); }
    check('new conversations go back to the first choice once it is well', first === 'llama A', first);
    const ask = { model: 'drill-ab', max_tokens: 1500, messages: [{ role: 'user', content: 'Count from 1 to 400, one number per line. /no_think' }] };
    const s = await ant.messages.create({ ...ask, stream: true }).withResponse(); const serving = by(s.response); let t = 0, killed;
    try { for await (const _ of s.data) if (++n === 40) { t = Date.now(); killed = ssh(`docker kill ${box[serving]}`); } } catch (e) { error = e; }
    check('server killed midway: the agent gets a clear error, not silence', n >= 40 && error, `${serving}, after ${n} events and ${Date.now() - t} ms: ${error?.message}`);
    await killed;
    const r = await ant.messages.create({ ...ask, max_tokens: 60 }).withResponse();
    check('and its retry is answered by the other one', by(r.response) !== serving && /1\W+2\W+3/.test(say(r.data)), `${by(r.response)}: ${say(r.data).slice(0, 80)}`);
  });
} finally { await Promise.all(Object.values(box).map(up)); }
await attempt('log', async () => {
  const s = (await api('GET', '/state')).body, name = (id) => { const m = s.models.flatMap((x) => x.members).find((x) => x.id === id); return s.endpoints.find((e) => e.id === m?.endpoint_id)?.name; };
  const r = (await api('GET', '/requests?limit=40')).body, rows = (r.requests ?? r.rows ?? r).filter((x) => x.model === 'drill-ab');
  const moved = rows.find((x) => x.detail.attempts.length > 1 && x.status === 200), cut = rows.find((x) => x.class && x.output > 0 || x.class === 'stalled');
  check('the log shows the switch', !!moved, JSON.stringify(moved?.detail.attempts.map((a) => [name(a.member), a.class || 'answered', a.message])));
  check('and the reply that broke', !!cut, `${name(cut?.member)}: ${cut?.class}, ${cut?.detail.message}`);
});
done();
