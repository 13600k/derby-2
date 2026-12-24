// Moves a long conversation between two real llama.cpp servers that share a
// folder, with and without the router's cache moves.
import Anthropic from '@anthropic-ai/sdk';
import { agents, attempt, change, check, done, group, keys, record, ssh, up } from './lib.mjs';
const ant = new Anthropic({ baseURL: agents, apiKey: keys.shared, maxRetries: 0 });
const order = (first) => change('drill-move', (m, name) => { m.members.sort((a, b) => (name(b) === first) - (name(a) === first)); m.stickiness = 'none'; });
let n = 0;
const talk = () => { const id = `${Date.now()}-${n++}`; return [{ role: 'user', content: `Notes ${id}. ` + Array.from({ length: 230 }, (_, i) => `Item ${i} is worth ${(i * 7 + n) % 97} points.`).join(' ') + ' The code word is heron. Reply OK. /no_think' }]; };
const say = async (messages, text) => {
  if (text) messages.push({ role: 'user', content: text });
  const t = Date.now(), { data: r, response } = await ant.messages.create({ model: 'drill-move', max_tokens: 60, temperature: 0, messages }).withResponse(), ms = Date.now() - t, words = r.content.map((c) => c.text ?? '').join('').trim(); messages.push({ role: 'assistant', content: words });
  const row = await record(response.headers.get('x-derby2-request-id'));
  const a = row.detail.attempts.at(-1);
  return { ms, words, by: a.name, cached: r.usage.cache_read_input_tokens, all: r.usage.input_tokens + (r.usage.cache_read_input_tokens ?? 0), move: a.cache };
};
const ask = 'What is the code word? One word. /no_think', show = (r) => `${r.by}, ${r.ms} ms, ${r.cached} of ${r.all} tokens from cache, ${r.move ? `${r.move.how} in ${r.move.ms} ms` : 'no move'}: "${r.words}"`;
try {
  await attempt('without', async () => { await group(''); await order('llama A'); const m = talk(); await say(m); await order('llama B'); const r = await say(m, ask); check('without a cache group the other server reads it all again', r.by === 'llama B' && r.cached < 100, show(r)); });
  await attempt('moved', async () => { await group('drill'); await order('llama A'); const m = talk(); await say(m); await order('llama B'); const r = await say(m, ask); check('with one, the cache moves', r.by === 'llama B' && r.cached > 2000 && r.move?.how === 'moved' && /heron/i.test(r.words), show(r)); });
  await attempt('crash', async () => { await group('drill', true); await order('llama A'); const m = talk(); await say(m); await new Promise((r) => setTimeout(r, 2500)); await ssh('docker kill derby2-llama-a'); const r = await say(m, ask); check('a killed server’s conversation continues from its copy', r.by === 'llama B' && r.cached > 2000 && r.move?.how === 'restored' && /heron/i.test(r.words), show(r)); });
} finally { await up('derby2-llama-a'); await group(''); await order('llama A'); }
console.log((await ssh("docker exec derby2-llama-b sh -c 'ls -la /cache | tail -n +2 && du -sh /cache'")).trim());
done();
