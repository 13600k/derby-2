import OpenAI from 'openai'; import Anthropic from '@anthropic-ai/sdk';
import { agents, api, check, done, keys, sleep } from './lib.mjs';
const made = (await api('POST', '/keys', { name: 'drill revoke' })).body, key = made.key ?? made.secret ?? made.plain;
if (!key) { console.log('unexpected reply fields:', Object.keys(made)); process.exit(1); }
const oai = new OpenAI({ baseURL: agents + '/v1', apiKey: key }), ant = new Anthropic({ baseURL: agents, apiKey: key }), ask = 'Count from 1 to 2000, one number per line. /no_think';
const seen = [0, 0], ended = [0, 0], why = ['', ''];
const loop = async (i, turn) => { for (;;) { try { await turn(() => seen[i]++); } catch (e) { why[i] = `${e.status ?? ''} ${e.message}`; if (e.status === 401) { ended[i] = Date.now(); return; } } } };
const both = [loop(0, async (hit) => { for await (const e of await oai.responses.create({ model: 'drill-c', input: ask, max_output_tokens: 3000, stream: true })) { hit(); if (e.type === 'error') throw new Error(e.message); } }),
  loop(1, async (hit) => { for await (const _ of ant.messages.stream({ model: 'drill-ab', max_tokens: 3000, messages: [{ role: 'user', content: ask }] })) hit(); })];
for (let i = 0; i < 200 && (seen[0] < 30 || seen[1] < 30); i++) await sleep(100);
check('two agents share one key and both are mid-reply', seen[0] >= 30 && seen[1] >= 30, seen.join(' and ') + ' events');
const id = made.id ?? (await api('GET', '/state')).body.keys.find((k) => k.name === 'drill revoke' && !k.revoked).id, t = Date.now();
const r = await api('POST', `/keys/${id}/revoke`, {});
await Promise.race([Promise.all(both), sleep(20000)]);
check('revoking it stops both', r.status === 200 && ended[0] && ended[1], `${ended.map((e) => (e ? e - t + ' ms' : 'still running')).join(' and ')}; ${why[0]} | ${why[1]}`);
const other = await fetch(agents + '/v1/models', { headers: { authorization: `Bearer ${keys.shared}` } });
check('another key still works', other.status === 200, other.status);
done();
