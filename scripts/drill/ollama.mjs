// A real Ollama on this computer, through a router of its own. Ollama has to have
// qwen3:0.6b. The drill makes a copy of it with a larger window, and deletes that
// again.   DERBY2_OLLAMA=127.0.0.1:11434 node ollama.mjs
import { attempt, check, done } from './check.mjs';
import { start } from './local.mjs';
const at = process.env.DERBY2_OLLAMA, small = 'qwen3:0.6b', large = 'derby2-drill-16k';
if (!at) { console.log('skipped: DERBY2_OLLAMA is not set'); process.exit(0); }
const own = async (method, path, body) => { const r = await fetch(`http://${at}${path}`, { method, body: body && JSON.stringify(body) }), t = await r.text(); try { return JSON.parse(t); } catch { return t; } };
const loaded = async () => Object.fromEntries((await own('GET', '/api/ps')).models.map((m) => [m.name.replace(':latest', ''), m.context_length]));
const unload = async () => { for (const m of Object.keys(await loaded())) await own('POST', '/api/generate', { model: m, keep_alive: 0 }); for (let i = 0; i < 50 && Object.keys(await loaded()).length; i++) await new Promise((r) => setTimeout(r, 100)); };

const { agents, api, record, key } = await start(18430), one = await key('one'), two = await key('two');
const paths = { chat: 'chat/completions', messages: 'messages', responses: 'responses' };
const send = async (format, body, k = one) => {
  const t = Date.now(), r = await fetch(`${agents}/v1/${paths[format]}`, { method: 'POST', headers: { authorization: `Bearer ${k}`, 'content-type': 'application/json' }, body: JSON.stringify(body) }), v = await r.json();
  return { status: r.status, v, row: await record(r.headers.get('x-derby2-request-id')), ms: Date.now() - t };
};
const tools = [{ type: 'function', function: { name: 'get_weather', description: 'Tells the weather in a city.', parameters: { type: 'object', properties: { city: { type: 'string' } }, required: ['city'] } } }];

await attempt('ollama', async () => {
  await own('POST', '/api/create', { model: large, from: small, parameters: { num_ctx: 16384 }, stream: false });
  await unload();
  const { found } = await api('POST', '/detect', { address: at }), told = Object.fromEntries(found.models.map((m) => [m.id.replace(':latest', ''), m.reported.context_window?.v]));
  const e = await api('POST', '/endpoints', { ...found, name: 'Ollama', enabled: true });
  const model = (id, ...names) => api('POST', '/models', { id, placement: 'order', stickiness: 'none', hold_seconds: 0, members: names.map((model) => ({ endpoint_id: e.id, model, enabled: true })) });
  await model('local', small); await model('either', large, small);
  const ahead = async (id) => (await api('POST', '/decide', { model: id, api: 'chat', tools: false })).order;

  const cold = (await ahead('local'))[0];
  check('it is known that no model is loaded, and asking loads none', found.kind === 'ollama' && cold.status.loaded === false && !Object.keys(await loaded()).length, `loaded: ${cold.status.loaded}`);
  const hello = await send('chat', { model: 'local', max_tokens: 300, messages: [{ role: 'user', content: 'Say hello. /no_think' }] }), now = await loaded();
  check('the window it was given is the one it gets', hello.status === 200 && told[small] > 0 && now[small] === told[small], `told before loading: ${told[small]}, after: ${now[small]}; ${hello.ms} ms with loading`);
  const [first, second] = await ahead('either'), got = await send('chat', { model: 'either', max_tokens: 300, messages: [{ role: 'user', content: 'Say hello. /no_think' }] }), did = got.row.detail.attempts.map((a) => a.model).join(', ');
  check('a loaded model goes before one that isn’t', first.model === small && first.why === 'loaded' && second.status.loaded === false && did === small, `${second.model} is first in the order, but ${did} answered in ${got.ms} ms`);

  const long = `The code word is heron. ${Array.from({ length: 900 }, (_, i) => `Item ${i} is worth ${(i * 7) % 97} points.`).join(' ')} What is the code word?`;
  for (const format of Object.keys(paths)) {
    const r = await send(format, { model: 'local', [format === 'responses' ? 'input' : 'messages']: format === 'responses' ? long : [{ role: 'user', content: long }], ...(format === 'messages' && { max_tokens: 50 }) });
    check(`${format}: a conversation that is too long is refused, not cut`, r.status === 400 && /context|too long/i.test(JSON.stringify(r.v)), `${r.status} ${JSON.stringify(r.v.error)}`);
  }

  // Chat and Messages would cut a long one, so that goes to the third API.
  for (const [name, api, start] of [['a short conversation', 'chat', []], ['a long one', 'responses', [{ role: 'system', content: 'You are a helpful assistant. ' + Array.from({ length: 150 }, (_, i) => `Rule ${i}: be kind and brief.`).join(' ') }]]]) {
    let messages, r;
    for (const city of ['Paris', 'Oslo', 'Rome', 'Lima']) { // a small model doesn't call a tool every time
      messages = [...start, { role: 'user', content: `What is the weather in ${city}? Use the tool.` }];
      r = await send('chat', { model: 'local', max_tokens: 900, temperature: 0, tools, messages });
      if (r.v.choices?.[0]?.message.tool_calls?.length) break;
    }
    const { reasoning, reasoning_content = reasoning, ...said } = r.v.choices[0].message;
    messages = [...messages, said, { role: 'tool', tool_call_id: said.tool_calls?.[0].id, content: 'Sunny, 21 degrees.' }];
    const body = { model: 'local', max_tokens: 900, temperature: 0, tools, messages }, mine = await send('chat', body), other = await send('chat', body, two);
    const more = mine.v.usage?.prompt_tokens - other.v.usage?.prompt_tokens, by = mine.row.detail.attempts.at(-1).api;
    check(`${name}: the model gets its reasoning back in a tool loop`, reasoning_content?.length > 20 && mine.row.detail.recalled === 1 && !other.row.detail.recalled && more > 10 && by === api, `through ${by}, ${more} tokens more than for another API key, for ${reasoning_content?.length} characters: ${mine.v.choices?.[0].message.content}`);
  }
});
await own('DELETE', '/api/delete', { model: large });
done();
