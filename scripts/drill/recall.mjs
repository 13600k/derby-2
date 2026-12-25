// An agent on Chat Completions that loses the model's reasoning in a tool loop.
// The server's own record of its last prompt shows what the model got to read.
import { agents, attempt, check, done, inside, keys, record, rested, ssh } from './lib.mjs';
const tools = [{ type: 'function', function: { name: 'get_weather', description: 'Tells the weather in a city.', parameters: { type: 'object', properties: { city: { type: 'string' } }, required: ['city'] } } }];
const chat = async (key, messages) => {
  const r = await fetch(`${agents}/v1/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'drill-c', max_tokens: 700, temperature: 0, tools, messages }) });
  const m = (await r.json()).choices?.[0]?.message ?? {};
  return { m, row: await record(r.headers.get('x-derby2-request-id')), prompt: JSON.parse(await ssh(`curl -s http://${inside('llama-c')}:8080/slots`))[0].prompt ?? '' };
};

await rested();
await attempt('recall', async () => {
  let messages, first;
  for (const city of ['Paris', 'Oslo', 'Rome', 'Lima']) { // a small model doesn't call a tool every time
    messages = [{ role: 'user', content: `What is the weather in ${city}? Use the tool.` }];
    first = await chat(keys.shared, messages);
    if (first.m.tool_calls?.length && first.m.reasoning_content) break;
  }
  const { reasoning_content: thought = '', reasoning, ...said } = first.m, part = thought.trim().slice(0, 80);
  check('the model reasons and calls the tool', said.tool_calls?.length > 0 && part.length > 20, `"${part}", then ${said.tool_calls?.[0]?.function.name}(${said.tool_calls?.[0]?.function.arguments})`);
  messages = [...messages, said, { role: 'tool', tool_call_id: said.tool_calls[0].id, content: 'Sunny, 21 degrees.' }];
  const next = await chat(keys.shared, messages);
  check('the agent sends only the call back, and the model still reads its reasoning', next.prompt.includes(part) && next.row.detail.recalled === 1, `put back in ${next.row.detail.recalled}; the answer: ${next.m.content}`);
  check('nothing of the router’s own is in the prompt', next.prompt && !/derby|d2r|drb/i.test(next.prompt), `${next.prompt.length} characters`);
  const other = await chat(keys.other, messages);
  check('another API key with the same conversation gets none of it', other.prompt && !other.prompt.includes(part) && !other.row.detail.recalled, `put back in ${other.row.detail.recalled}`);
  const again = await chat(keys.shared, [...messages, { role: 'assistant', content: next.m.content }, { role: 'user', content: 'Thanks. /no_think' }]);
  check('the conversation goes on afterwards', again.row.status === 200 && again.row.detail.attempts.length === 1, `${again.row.detail.attempts.length} attempt: ${again.m.content}`);
});
done();
