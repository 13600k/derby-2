// On real servers: a reply that is cut off and finished elsewhere, agents that
// want the same slot, and a long conversation on a server that is too small.
import Anthropic from '@anthropic-ai/sdk';
import { agents, attempt, check, done, group, keys, record, rested, sleep, ssh, up } from './lib.mjs';
const ant = new Anthropic({ baseURL: agents, apiKey: keys.shared, maxRetries: 0 });
const head = (s) => ({ headers: s });
const stream = async (body, headers, on = () => {}) => {
  const t = Date.now(), s = ant.messages.stream({ max_tokens: 400, temperature: 0, ...body }, head(headers));
  let first = 0;
  s.on('text', (_, all) => { first ||= Date.now() - t; on(all); });
  const m = await s.finalMessage(), text = m.content.map((c) => c.text ?? '').join('');
  return { ms: Date.now() - t, first, text, m, row: await record(s.response.headers.get('x-derby2-request-id')), short: s.response.headers.get('x-derby2-shortened') };
};
const names = (r) => r.row.detail.attempts.map((a) => `${a.name}${a.class ? ` ${a.class}` : ''}${a.resumed ? ' went on' : ''}`).join(', then ');
const only = process.argv[2];
const part = (name, fn) => (!only || only === name) && attempt(name, fn);

await part('cut', async () => {
  await group('drill');
  const q = [{ role: 'user', content: 'Write the numbers from 1 to 80 in order, separated by single spaces. Write nothing else. /no_think' }];
  const whole = await stream({ model: 'drill-move', messages: q, max_tokens: 600 }, { 'x-derby2-session': `whole-${Date.now()}` });
  let killed;
  try {
    const r = await stream({ model: 'drill-move', messages: q, max_tokens: 600 }, { 'x-derby2-session': `cut-${Date.now()}` }, (all) => { if (!killed && / 12 /.test(all)) killed = ssh('docker kill derby2-llama-a'); });
    const same = r.text === whole.text;
    check('a server killed midway: another one finishes the reply', killed && r.row.detail.attempts.length === 2 && r.row.detail.attempts[1].resumed && same, `${names(r)}; ${same ? 'the same text as without a break' : 'different text'}: ${r.text.slice(0, 70)} … ${r.text.slice(-30)}`);
  } finally { await killed; await up('derby2-llama-a'); await rested(); }
});

await part('queue', async () => {
  const s = `queue-${Date.now()}`, order = [];
  const ask = (name, headers) => stream({ model: 'drill-one', max_tokens: 80, messages: [{ role: 'user', content: `${name}: write one short paragraph about horses. /no_think` }] }, { 'x-derby2-session': s, ...headers }).then((r) => { order.push(name); return r; });
  const all = [];
  for (let i = 1; i <= 4; i++) { all.push(ask(`helper ${i}`, { 'x-derby2-agent': `h${i}`, 'x-derby2-parent': 'main' })); await sleep(150); }
  all.push(ask('main', {}));
  const rs = await Promise.all(all);
  check('one slot, five requests: the main agent goes before its waiting helpers', order[1] === 'main' && rs.every((r) => r.text), `${order.join(', ')}; the last waited ${rs.at(-2).row.detail.waited_ms} ms`);
});

await part('long', async () => {
  const facts = Array.from({ length: 24 }, (_, i) => [{ role: 'user', content: `Report ${i + 1}. ${Array.from({ length: 95 }, (_, k) => `Stall ${k + 1} holds ${(k * 7 + i * 13) % 90 + 10} bales.`).join(' ')}${i === 4 ? ' The vet is Dr. Okafor.' : ''} Reply OK. /no_think` }, { role: 'assistant', content: 'OK' }]).flat();
  facts.splice(6, 0, { role: 'user', content: 'The gate code is 7319. Remember it. /no_think' }, { role: 'assistant', content: 'OK' });
  const messages = [...facts, { role: 'user', content: 'What is the gate code? Reply with the number only. /no_think' }], who = { 'x-derby2-session': `long-${Date.now()}` };
  await ssh('docker stop -t 1 derby2-llama-a');
  try {
    const r = await stream({ model: 'drill-large', messages }, who), a = r.row.detail.attempts.at(-1), size = JSON.stringify(messages).length;
    check('a long conversation is answered by the small server', a.name === 'llama C' && a.shortened?.parts > 0, `${size} characters; ${names(r)}; ${JSON.stringify(a.shortened)}; ${r.ms} ms; header ${r.short}; read ${r.m.usage.input_tokens} tokens`);
    const sent = JSON.parse(await ssh("curl -s http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' derby2-llama-c):8080/slots"))[0].prompt ?? '';
    check('what the user said in a short message is passed on word for word', sent.includes('The gate code is 7319. Remember it.') && sent.includes('What is the gate code?'), `${sent.length} characters sent`);
    // Whether such a small model reads it right is no pass or fail either.
    console.log(`note: the small model ${/7319/.test(r.text) ? 'read it right' : 'misread it'}  [${r.text.slice(0, 80)}]`);
    messages.push({ role: 'assistant', content: r.text }, { role: 'user', content: 'What is the name of the vet? Reply with the name only. /no_think' });
    const n = await stream({ model: 'drill-large', messages }, who), b = n.row.detail.attempts.at(-1);
    check('the next turn uses the same summary', b.shortened?.parts === 0 && n.m.usage.cache_read_input_tokens > 100, `${n.ms} ms, ${n.m.usage.cache_read_input_tokens} tokens from cache`);
    // Depends on the model that writes the summary, so it is no pass or fail.
    console.log(`note: a name in the middle of a long message was ${/okafor/i.test(n.text) ? 'kept' : 'lost'} by the model's summary  [${n.text.slice(0, 80)}]`);
  } finally { await up('derby2-llama-a'); await rested(); }
});
await group('');
done();
