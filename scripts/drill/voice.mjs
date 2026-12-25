// Voice conversations with the servers of compose.testrig-voice.yml and OpenAI's
// SDK. It kills the server a conversation is on, between turns and midway through
// a reply. Run it with "clean" to take its model and endpoints out again.
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import OpenAI from 'openai';
import { OpenAIRealtimeWebSocket } from 'openai/realtime/websocket';
import { agents, api, attempt as step, check, done, keys, sleep, ssh, state, up } from './lib.mjs';

const names = ['voice A', 'voice B'], model = 'drill-voice';
const box = (name) => `derby2-${name.replace(' ', '-').toLowerCase()}`;
const must = async (...a) => { const r = await api(...a); if (r.status !== 200) throw new Error(`${a[0]} ${a[1]}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };
if (!(await ssh(`docker ps -aq -f name=${box(names[0])}`)).trim()) { console.log('skipped: there are no voice servers, see compose.testrig-voice.yml'); process.exit(); }
let s = await state();
if (process.argv[2] === 'clean') {
  if (s.models.some((m) => m.id === model)) await must('DELETE', `/models/${model}`);
  for (const e of s.endpoints.filter((e) => names.includes(e.name))) await must('DELETE', `/endpoints/${e.id}`);
  console.log('gone');
  process.exit();
}
for (const name of names) {
  if (s.endpoints.some((e) => e.name === name)) continue;
  const { found } = await must('POST', '/detect', { address: `${box(name).slice(7)}:8080` });
  check(`${name} is recognised as a voice server`, found.services.includes('realtime'), `${found.kind}: ${found.services}`);
  await must('POST', '/endpoints', { name, kind: found.kind, base_url: found.base_url, auth: found.auth, formats: found.formats ?? [], services: found.services, enabled: true });
}
s = await state();
const endpoint = (name) => s.endpoints.find((e) => e.name === name);
if (!s.models.some((m) => m.id === model)) {
  const offers = (await must('GET', `/endpoints/${endpoint('voice A').id}/models`)).models;
  await must('POST', '/models', { id: model, type: 'realtime', placement: 'order', stickiness: 'none', hold_seconds: 0, members: names.map((n) => ({ endpoint_id: endpoint(n).id, model: offers[0].id, enabled: true })) });
}
s = await state();
const member = (name) => s.models.find((m) => m.id === model).members.find((m) => m.endpoint_id === endpoint(name).id);
const nameOf = (id) => names.find((n) => member(n).id === id) ?? id;
const back = async (...l) => { await Promise.all(l.map((n) => up(box(n)))); for (const n of l) await api('POST', `/endpoints/${endpoint(n).id}/clear`); };
const kill = (n) => ssh(`docker kill ${box(n)}`);
const speech = (text) => { const f = `${tmpdir()}/derby2-voice.wav`; execFileSync('say', ['-o', f, '--data-format=LEI16@24000', text]); const b = readFileSync(f); return b.subarray(b.indexOf('data') + 8); };

/** A part of the drill. It begins with both servers up, and hangs up whatever happens. */
const open = [];
const attempt = async (name, run) => { await back(...names); await step(name, run); for (const t of open.splice(0)) t.rt.close(); await sleep(300); };

/** A conversation through OpenAI's SDK. */
async function talk(key = keys.shared, more = {}) {
  const ai = new OpenAI({ baseURL: `${agents.replace('http', 'ws')}/v1`, apiKey: key, dangerouslyAllowBrowser: true }); // it takes http for https
  const rt = new OpenAIRealtimeWebSocket({ model, dangerouslyAllowBrowser: true }, ai);
  const t = { rt, events: [], errors: [], closed: null };
  open.push(t);
  rt.on('error', (e) => t.errors.push(e.error?.code ?? e.message));
  rt.on('event', (e) => t.events.push(e));
  rt.socket.addEventListener('close', (e) => { t.closed = e.code; });
  /** Waits for an event of a type that came after the first n. */
  t.next = async (type, n = 0, most = 90_000) => { for (const end = Date.now() + most; Date.now() < end; await sleep(10)) { const e = t.events.slice(n).find((x) => x.type === type); if (e) return e; if (t.closed !== null || t.errors.length) break; } throw new Error(`no ${type} after ${t.events.slice(n).map((e) => e.type).filter((x, i, l) => x !== l[i - 1]).join(' ')}; errors ${t.errors}; closed ${t.closed}`); };
  /** Asks something and returns the complete answer, also when it needs a second start. */
  t.ask = async (text, response, midway) => {
    let n = t.events.length;
    if (typeof text === 'string') rt.send({ type: 'conversation.item.create', item: { type: 'message', role: 'user', content: [{ type: 'input_text', text }] } });
    else { for (let i = 0; i < text.length; i += 48_000) rt.send({ type: 'input_audio_buffer.append', audio: text.subarray(i, i + 48_000).toString('base64') }); rt.send({ type: 'input_audio_buffer.commit' }); }
    rt.send({ type: 'response.create', ...(response && { response }) });
    const all = [];
    if (midway) await midway(n);
    for (;;) {
      const r = (await t.next('response.done', n)).response;
      all.push(r.status);
      n = t.events.findIndex((e) => e.type === 'response.done' && e.response.id === r.id) + 1;
      if (r.status === 'completed') return { statuses: all, text: r.output.flatMap((i) => i.content ?? []).map((c) => c.text ?? c.transcript ?? '').join(''), id: r.id };
      if (all.length > 3) throw new Error(`it never answered: ${JSON.stringify(r.status_details)}`);
    }
  };
  t.sound = (id) => Buffer.concat(t.events.filter((e) => e.type === 'response.output_audio.delta' && e.response_id === id).map((e) => Buffer.from(e.delta, 'base64')));
  await t.next('session.created', 0, 40_000);
  rt.send({ type: 'session.update', session: { type: 'realtime', instructions: 'You are a friendly assistant. Answer in one short sentence.', output_modalities: ['text'], ...more } });
  await t.next('session.updated');
  return t;
}
/** The newest entries of the log, oldest first, with who answered and who was tried. */
const log = async (since) => (await must('GET', `/requests?limit=50&model=${model}`)).requests.filter((r) => Date.parse(r.at) >= since).reverse().map((r) => ({ by: nameOf(r.member), tries: r.detail.attempts.map((a) => `${a.name}: ${a.class || 'answered'}`).join(', '), class: r.class, input: r.input, output: r.output, session: r.session }));

try {
  await attempt('member tests', async () => {
    for (const n of names) {
      const r = await must('POST', `/members/${member(n).id}/test`, {});
      check(`${n} passes its test`, r.works, r.works ? r.tests.map((t) => `${t.name}: ${t.result}`).join(', ') : r.problem);
    }
  });

  await attempt('a conversation that loses its server', async () => {
    const start = Date.now(), t = await talk();
    const hello = await t.ask('My horse is called Comet, and he is grey. Please remember that.');
    check('OpenAI’s SDK holds a conversation', hello.text.length > 0, hello.text);
    const heard = await t.ask(speech('What is the name of my horse?'));
    check('it understands speech, and what was said before', /comet/i.test(heard.text), heard.text);

    await kill('voice A');
    const after = await t.ask('What is the name of my horse?');
    check('killed between turns: the other server goes on and knows it', /comet/i.test(after.text) && after.statuses.length === 1, `${after.statuses} ${after.text}`);
    const colour = await t.ask('Which colour does he have?');
    check('and the next turn works too', /gr[ea]y/i.test(colour.text), colour.text);
    check('the agent’s connection stayed open, without errors', t.closed === null && t.errors.length === 0 && t.events.filter((e) => e.type === 'session.created').length === 1, `closed ${t.closed}, errors ${t.errors}`);
    t.rt.close();
    await sleep(1500);
    const l = await log(start);
    check('the log shows who answered each turn', l.map((r) => r.by).join() === 'voice A,voice A,voice B,voice B' && new Set(l.map((r) => r.session)).size === 1, l.map((r) => r.tries).join(' | '));
  });

  await attempt('a reply that is cut off', async () => {
    const start = Date.now(), t = await talk(keys.shared, { instructions: 'You tell long stories for children. Every answer has at least thirty sentences.' });
    let pieces = 0;
    const cut = await t.ask('Tell me the whole story of a grey horse called Comet, from his birth to his old age.', undefined, async (n) => {
      await t.next('response.output_text.delta', n);
      await kill('voice A');
      pieces = t.events.slice(n).filter((e) => e.type === 'response.output_text.delta').length;
    });
    check('killed midway: the reply is ended as failed, and the other server answers again', cut.statuses.join() === 'failed,completed' && cut.text.length > 200, `${cut.statuses} after ${pieces} pieces, then ${cut.text.length} characters: ${cut.text}`);
    const last = await t.ask('What is the horse in your story called?');
    check('and it knows what the conversation is about', /comet/i.test(last.text), last.text);
    check('on the same connection', t.closed === null && t.errors.length === 0, `closed ${t.closed}, errors ${t.errors}`);
    t.rt.close();
    await sleep(1500);
    const l = await log(start);
    check('the log shows the broken reply and who took over', l.map((r) => `${r.by} ${r.class || 'ok'}`).join() === 'voice A unreachable,voice B ok,voice B ok', l.map((r) => `${r.by} ${r.class || 'ok'} (${r.tries})`).join(' | '));
  });

  await attempt('sound', async () => {
    const t = await talk(keys.shared, { output_modalities: ['audio'] });
    const r = await t.ask('Say exactly this: The horse runs along the river.'), pcm = t.sound(r.id);
    let loud = 0;
    for (let i = 0; i + 1 < pcm.length; i += 2) loud = Math.max(loud, Math.abs(pcm.readInt16LE(i)));
    // What it says can't be checked: this small model is hard to understand, also without the router.
    check('it answers with sound', pcm.length > 48_000 && loud > 1000, `${(pcm.length / 48_000).toFixed(1)} s, loudest ${loud}`);
    t.rt.close();
  });

  await attempt('two conversations', async () => {
    const start = Date.now(), a = await talk(), b = await talk();
    const [x, y] = await Promise.all([a.ask('My number is seven. Say OK.'), b.ask('My number is three. Say OK.')]);
    const [p, q] = await Promise.all([a.ask('What is my number? Answer with the number.'), b.ask('What is my number? Answer with the number.')]);
    check('two at once, each on a server of its own', /7|seven/i.test(p.text) && /3|three/i.test(q.text), `${x.text} ${p.text} | ${y.text} ${q.text}`);
    const none = await talk().then(() => 'let in', (e) => String(e.message));
    check('a third is refused, because both servers are full', none !== 'let in', none);
    a.rt.close(); b.rt.close();
    await sleep(1500);
    const l = await log(start);
    check('the log agrees', new Set(l.filter((r) => !r.class).map((r) => `${r.session} ${r.by}`)).size === 2, l.map((r) => `${r.by} ${r.class}`).join(' | '));
    const c = await talk();
    check('a place is free again after hanging up', (await c.ask('Say OK.')).text.length > 0);
    c.rt.close();
  });

  await attempt('revoking a key', async () => {
    const k = await must('POST', '/keys', { name: 'drill voice', loop: 'flag' }), t = await talk(k.key);
    await t.ask('Say OK.');
    await must('POST', `/keys/${k.id}/revoke`, {});
    for (let i = 0; i < 40 && t.closed === null; i++) await sleep(50);
    check('it ends the conversation at once', t.closed !== null, `closed with ${t.closed}, errors ${t.errors}`);
    const again = await talk(k.key).then(() => 'let in', () => 'refused');
    check('and the key opens no other', again === 'refused', again);
  });

  await attempt('the last server', async () => {
    const t = await talk();
    await t.ask('Say OK.');
    await kill('voice A'); await kill('voice B');
    const e = await t.ask('Are you there?').then((r) => r.text, (e) => String(e.message));
    for (let i = 0; i < 40 && t.closed === null; i++) await sleep(50);
    check('without any server the agent gets an error and is hung up', t.closed !== null && t.errors.length > 0, e);
  });
} finally {
  await back(...names);
}
done();
