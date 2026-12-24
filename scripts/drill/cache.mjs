// Moves a long conversation between two real llama.cpp servers that share a
// folder, with and without the router's cache moves.
import Anthropic from '@anthropic-ai/sdk';
import { agents, api, attempt, check, done, keys, ssh } from './lib.mjs';
const ant = new Anthropic({ baseURL: agents, apiKey: keys.shared, maxRetries: 0 });
const state = async () => (await api('GET', '/state')).body;
const group = async (cache_group, save_every_turn) => { for (const e of (await state()).endpoints.filter((e) => /llama [AB]/.test(e.name))) { const r = await api('PUT', `/endpoints/${e.id}`, { ...e, cache_group, save_every_turn }); if (r.status !== 200) throw new Error(JSON.stringify(r.body)); } };
const order = async (first) => { const m = (await state()).models.find((x) => x.id === 'drill-ab'), s = await state(), n = (x) => s.endpoints.find((e) => e.id === x.endpoint_id).name; m.members.sort((a, b) => (n(b) === first) - (n(a) === first)); m.stickiness = 'none'; const r = await api('PUT', '/models/drill-ab', m); if (r.status !== 200) throw new Error(JSON.stringify(r.body)); };
const up = (n) => ssh(`docker start ${n} >/dev/null; for i in $(seq 60); do ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${n}); curl -sf -m 1 http://$ip:8080/health >/dev/null && break; sleep 0.3; done`);
let n = 0;
const talk = () => { const id = `${Date.now()}-${n++}`; return [{ role: 'user', content: `Notes ${id}. ` + Array.from({ length: 230 }, (_, i) => `Item ${i} is worth ${(i * 7 + n) % 97} points.`).join(' ') + ' The code word is heron. Reply OK. /no_think' }]; };
const say = async (messages, text) => {
  if (text) messages.push({ role: 'user', content: text });
  const t = Date.now(), { data: r, response } = await ant.messages.create({ model: 'drill-ab', max_tokens: 60, temperature: 0, messages }).withResponse(), ms = Date.now() - t, words = r.content.map((c) => c.text ?? '').join('').trim(); messages.push({ role: 'assistant', content: words });
  const id = response.headers.get('x-derby2-request-id'); let row; // the log is written a moment after the reply
  for (let i = 0; i < 30 && !row; i++) { const q = await api('GET', `/requests/${id}`); if (q.status === 200) row = q.body.request ?? q.body; else await new Promise((r) => setTimeout(r, 100)); }
  const a = row.detail.attempts.at(-1);
  return { ms, words, by: a.name, cached: r.usage.cache_read_input_tokens, all: r.usage.input_tokens + (r.usage.cache_read_input_tokens ?? 0), move: a.cache };
};
const ask = 'What is the code word? One word. /no_think', show = (r) => `${r.by}, ${r.ms} ms, ${r.cached} of ${r.all} tokens from cache, ${r.move ? `${r.move.how} in ${r.move.ms} ms` : 'no move'}: "${r.words}"`;
try {
  await attempt('without', async () => { await group('', false); await order('llama A'); const m = talk(); await say(m); await order('llama B'); const r = await say(m, ask); check('without a cache group the other server reads it all again', r.by === 'llama B' && r.cached < 100, show(r)); });
  await attempt('moved', async () => { await group('drill', false); await order('llama A'); const m = talk(); await say(m); await order('llama B'); const r = await say(m, ask); check('with one, the cache moves', r.by === 'llama B' && r.cached > 2000 && r.move?.how === 'moved' && /heron/i.test(r.words), show(r)); });
  await attempt('crash', async () => { await group('drill', true); await order('llama A'); const m = talk(); await say(m); await new Promise((r) => setTimeout(r, 2500)); await ssh('docker kill derby2-llama-a'); const r = await say(m, ask); check('a killed server’s conversation continues from its copy', r.by === 'llama B' && r.cached > 2000 && r.move?.how === 'restored' && /heron/i.test(r.words), show(r)); });
} finally { await up('derby2-llama-a'); await group('', false); await order('llama A'); }
console.log((await ssh("docker exec derby2-llama-b sh -c 'ls -la /cache | tail -n +2 && du -sh /cache'")).trim());
done();
