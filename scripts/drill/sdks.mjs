import OpenAI from 'openai';
import Anthropic from '@anthropic-ai/sdk';
import { agents, attempt, check, done, keys } from './lib.mjs';
const oai = new OpenAI({ baseURL: agents + '/v1', apiKey: keys.shared, maxRetries: 0 }), ant = new Anthropic({ baseURL: agents, apiKey: keys.shared, maxRetries: 0 });
const schema = { type: 'object', properties: { city: { type: 'string' } }, required: ['city'] };
// The test model is tiny. Without temperature 0 it sometimes names another city.
const q = 'What is the capital of France? One word. /no_think';
await attempt('model lists', async () => {
  const a = (await oai.models.list()).data, b = (await ant.models.list()).data;
  check('both SDKs list the model', a[0].id === 'local' && b[0].id === 'local', `${b[0].display_name}, max_input_tokens ${b[0].max_input_tokens}`);
});
await attempt('chat', async () => { const r = await oai.chat.completions.create({ model: 'local', temperature: 0, messages: [{ role: 'user', content: q }], max_tokens: 200 }); check('OpenAI chat', /paris/i.test(r.choices[0].message.content), JSON.stringify(r.usage)); });
await attempt('chat stream', async () => {
  let text = '', usage;
  for await (const c of await oai.chat.completions.create({ model: 'local', temperature: 0, stream: true, stream_options: { include_usage: true }, messages: [{ role: 'user', content: q }], max_tokens: 200 })) { text += c.choices[0]?.delta?.content ?? ''; usage ??= c.usage; }
  check('OpenAI chat, streaming', /paris/i.test(text) && usage?.total_tokens > 0, JSON.stringify(usage));
});
await attempt('chat tools', async () => {
  const r = await oai.chat.completions.create({ model: 'local', temperature: 0, messages: [{ role: 'user', content: 'Use the weather tool for Oslo. /no_think' }], tools: [{ type: 'function', function: { name: 'weather', description: 'Current weather in a city', parameters: schema } }], max_tokens: 300 });
  const c = r.choices[0].message.tool_calls?.[0];
  check('OpenAI chat, tool call', c?.function.name === 'weather' && /oslo/i.test(JSON.parse(c.function.arguments).city), c?.function.arguments);
});
await attempt('responses', async () => {
  const a = await oai.responses.create({ model: 'local', temperature: 0, input: 'My lucky number is 47. Reply OK. /no_think', max_output_tokens: 300 });
  const s = oai.responses.stream({ model: 'local', temperature: 0, previous_response_id: a.id, input: 'What is my lucky number? Only the number. /no_think', max_output_tokens: 300 });
  let events = 0; for await (const _ of s) events++;
  const b = await s.finalResponse();
  check('OpenAI Responses, continued by ID, streaming', b.output_text.includes('47') && b.status === 'completed', `${events} events, "${b.output_text}"`);
});
await attempt('responses tools', async () => {
  const r = await oai.responses.create({ model: 'local', temperature: 0, input: 'Use the weather tool for Oslo. /no_think', tools: [{ type: 'function', name: 'weather', description: 'Current weather in a city', parameters: schema, strict: false }], max_output_tokens: 300 });
  const c = r.output.find((o) => o.type === 'function_call');
  check('OpenAI Responses, tool call', /oslo/i.test(c?.arguments ?? ''), c?.arguments);
});
await attempt('messages', async () => {
  const s = ant.messages.stream({ model: 'local', temperature: 0, max_tokens: 300, messages: [{ role: 'user', content: q }] });
  const m = await s.finalMessage();
  check('Anthropic Messages, streaming', /paris/i.test(m.content.map((c) => c.text ?? '').join('')) && m.stop_reason === 'end_turn', JSON.stringify(m.usage));
});
await attempt('messages tools', async () => {
  const tools = [{ name: 'weather', description: 'Current weather in a city', input_schema: schema }], messages = [{ role: 'user', content: 'What is the weather in Oslo? Use the tool. /no_think' }];
  const m = await ant.messages.create({ model: 'local', temperature: 0, max_tokens: 300, messages, tools });
  const c = m.content.find((b) => b.type === 'tool_use');
  check('Anthropic Messages, tool call', /oslo/i.test(c?.input?.city ?? '') && m.stop_reason === 'tool_use', JSON.stringify(c?.input));
  messages.push({ role: 'assistant', content: m.content }, { role: 'user', content: [{ type: 'tool_result', tool_use_id: c.id, content: 'Snow, -3 degrees' }] });
  const n = await ant.messages.create({ model: 'local', temperature: 0, max_tokens: 300, messages, tools });
  check('Anthropic Messages, tool result used', /snow|-3/i.test(n.content.map((b) => b.text ?? '').join('')), n.content.map((b) => b.text ?? b.type).join(' '));
});
await attempt('count', async () => { const n = await ant.messages.countTokens({ model: 'local', messages: [{ role: 'user', content: q }] }); check('Anthropic count_tokens', n.input_tokens > 5 && n.input_tokens < 60, n.input_tokens); });
await attempt('too long', async () => {
  const e = await ant.messages.create({ model: 'local', temperature: 0, max_tokens: 50, messages: [{ role: 'user', content: 'word '.repeat(60000) }] }).catch((e) => e);
  check('a prompt no member can hold gives the API’s own error', e.status === 400 && /prompt is too long/i.test(e.message), e.message);
  const f = await oai.responses.create({ model: 'local', input: 'word '.repeat(60000) }).catch((e) => e);
  check('and the same for Responses', f.status === 400 && f.code === 'context_length_exceeded', f.message);
});
done();
