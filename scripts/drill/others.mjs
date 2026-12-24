// Embeddings, reranking, transcription and speech with the servers of
// compose.testrig-media.yml. It kills some, and swaps one for another model.
import { execFileSync, spawn } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import OpenAI, { toFile } from 'openai';
import { host } from './env.mjs';
import { agents, api, attempt, check, done, keys, record, ssh, state, up } from './lib.mjs';

const box = (name) => `derby2-${name.replace(' ', '-').toLowerCase()}`;
const want = {
  'drill-embed': ['embedding', ['embed A', 'embed B', 'embed X']], 'drill-rerank': ['rerank', ['rerank A', 'rerank B']],
  'drill-speech': ['speech', ['speech A', 'speech B']], 'drill-listen': ['transcription', ['whisper A', 'whisper B']],
};
const names = Object.values(want).flatMap(([, l]) => l);
const must = async (...a) => { const r = await api(...a); if (r.status !== 200) throw new Error(`${a[0]} ${a[1]}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };

/* Set up what is not there yet, the way the web UI does it. */
let s = await state();
const models = {};
await Promise.all(names.map(async (name) => {
  if (s.endpoints.some((e) => e.name === name)) return;
  const { found } = await must('POST', '/detect', { address: `${box(name).slice(7)}:8080` });
  await must('POST', '/endpoints', { name, kind: found.kind, base_url: found.base_url, auth: found.auth, formats: found.formats ?? [], services: found.services, enabled: true });
}));
s = await state();
const endpoint = (name) => s.endpoints.find((e) => e.name === name);
for (const [id, [type, members]] of Object.entries(want)) {
  if (s.models.some((m) => m.id === id)) continue;
  for (const n of members) models[n] ??= (await must('GET', `/endpoints/${endpoint(n).id}/models`)).models[0].id;
  await must('POST', '/models', { id, type, placement: 'order', stickiness: 'none', hold_seconds: 0, members: members.map((n) => ({ endpoint_id: endpoint(n).id, model: models[n], enabled: true })) });
}
s = await state();
const member = (name) => s.models.flatMap((m) => m.members).find((m) => m.endpoint_id === endpoint(name).id);
const rested = (...l) => Promise.all(l.map((n) => api('POST', `/endpoints/${endpoint(n).id}/clear`)));
const kill = (...l) => ssh(`docker kill ${l.map(box).join(' ')}`);
/** Kills a server once it works on something. Its own machine watches the CPU time, so that a slow network can't make the kill late. */
const killBusy = async (name, start) => {
  const watch = `f=/sys/fs/cgroup/system.slice/docker-$(docker inspect -f '{{.Id}}' ${box(name)}).scope/cpu.stat; used() { awk '/^usage_usec/{print $2}' $f; }; a=$(used) || exit 1; echo set; for i in $(seq 3000); do [ $(($(used) - a)) -gt 400000 ] && break; sleep 0.02; done; docker kill ${box(name)}`;
  const p = spawn('ssh', [host, watch], { stdio: ['ignore', 'pipe', 'inherit'] }), closed = new Promise((r) => p.once('close', r));
  await Promise.race([new Promise((r) => p.stdout.once('data', r)), closed]);
  const running = start().then((x) => x, (e) => e);
  await closed;
  return running;
};
/** What the log says about each member that was tried. */
const tries = async (r) => (await record(r.response.headers.get('x-request-id'))).detail.attempts.map((a) => `${a.name}: ${a.class || 'answered'}`).join(', ');
const back = async (...l) => { await Promise.all(l.map((n) => up(box(n)))); await rested(...l); };
const test = async (name) => (await api('POST', `/members/${member(name).id}/test`, {})).body;
const by = (r) => s.endpoints.find((e) => e.id === s.models.flatMap((m) => m.members).find((m) => m.id === r.headers.get('x-derby2-member'))?.endpoint_id)?.name ?? r.headers.get('x-derby2-member');

const ai = new OpenAI({ baseURL: `${agents}/v1`, apiKey: keys.shared, maxRetries: 0 }); // no help from the SDK
const embed = async (input, extra = {}) => { const { data, response } = await ai.embeddings.create({ model: 'drill-embed', input, ...extra }).withResponse(); return { all: data.data.map((d) => d.embedding), usage: data.usage, response }; };
const alike = (a, b) => { let d = 0, x = 0, y = 0; for (let i = 0; i < a.length; i++) { d += a[i] * b[i]; x += a[i] ** 2; y += b[i] ** 2; } return a.length === b.length ? d / Math.sqrt(x * y) : 0; };
const file = `${tmpdir()}/derby2-drill.wav`;
execFileSync('say', ['-o', file, '--data-format=LEI16@16000', 'The seven horses left the stable before sunrise.']);
const audio = () => toFile(readFileSync(file), 'horses.wav');
const long = `${tmpdir()}/derby2-drill-long.wav`; // a minute or more, and small
execFileSync('say', ['-o', long, '--data-format=ulaw@8000', 'The seven horses left the stable before sunrise. They ran along the river until they reached the old mill. '.repeat(12)]);
const rank = (documents, extra = {}) => ai.post('/rerank', { body: { model: 'drill-rerank', query: 'Which animal runs fast?', documents, ...extra } });

await rested(...names);
try {
  await attempt('member tests', async () => {
    await must('POST', '/start-over', { model: 'drill-embed' });
    const first = await test('embed A'), [b, x, ...rest] = await Promise.all(['embed B', 'embed X', 'rerank A', 'rerank B', 'speech A', 'speech B', 'whisper A', 'whisper B'].map(test));
    check('every server passes its test', [first, b, ...rest].every((r) => r.works), [first, b, ...rest].map((r) => r.works ? r.tests.map((t) => `${t.name}: ${t.result}`).join(', ') : r.problem).join(' | '));
    check('except the one with another embedding model', !x.works && x.class === 'vectors_differ', x.problem);
    const st = (await state()).status;
    check('the quantized one counts as the same model', st[member('embed B').id].alike > 0.98 && st[member('embed X').id].state === 'different', `B ${st[member('embed B').id].alike}, X ${st[member('embed X').id].alike}`);
  });
  await attempt('each API', async () => {
    const e = await embed(['A horse', 'A pony', 'A spreadsheet']);
    check('embeddings through the OpenAI SDK', e.all.length === 3 && e.all[0].length === 384 && alike(e.all[0], e.all[1]) > alike(e.all[0], e.all[2]) && e.usage.prompt_tokens > 5, `${by(e.response)}, ${JSON.stringify(e.usage)}`);
    const plain = await embed('A horse', { encoding_format: 'float' });
    check('as numbers too', alike(plain.all[0], e.all[0]) > 0.999);
    const r = await rank(['A snail crosses the road.', 'A cheetah sprints after its prey.', 'Tax forms are due in April.'], { top_n: 2, return_documents: true });
    check('reranking', r.results.length === 2 && r.results[0].index === 1 && JSON.stringify(r.results[0].document).includes('cheetah'), JSON.stringify(r.results));
    const t = await ai.audio.transcriptions.create({ model: 'drill-listen', file: await audio() });
    check('transcription', /seven horses/i.test(t.text), t.text);
    const srt = await ai.audio.transcriptions.create({ model: 'drill-listen', file: await audio(), response_format: 'srt' });
    check('as subtitles', /^1\r?\n00:00:0/.test(String(srt)), srt);
    let live = '';
    for await (const ev of await ai.audio.transcriptions.create({ model: 'drill-listen', file: await audio(), stream: true })) if (ev.type === 'transcript.text.done') live = ev.text;
    check('streamed', /seven horses/i.test(live), live);
    const en = await ai.audio.translations.create({ model: 'drill-listen', file: await audio() });
    check('translation into English', /horses/i.test(en.text), en.text);
    const v = await ai.audio.speech.create({ model: 'drill-speech', voice: 'F2', input: 'Seven horses.' }), sound = Buffer.from(await v.arrayBuffer());
    check('speech, in a format that both servers have', sound.length > 10_000 && sound.subarray(0, 4).toString() === 'RIFF' && v.headers.get('content-type') === 'audio/wav', `${sound.length} bytes, ${v.headers.get('content-type')}`);
    const no = await ai.audio.speech.create({ model: 'drill-speech', voice: 'F2', input: 'Hi', response_format: 'mp3' }).catch((e) => e);
    check('a format that no server has is refused with the ones there are', no.status === 400 && /wav/.test(no.message), no.message);
    const wrong = await ai.chat.completions.create({ model: 'drill-embed', messages: [{ role: 'user', content: 'Hi' }] }).catch((e) => e);
    check('chatting with an embedding model names the right API', wrong.status === 400 && /\/v1\/embeddings/.test(wrong.message), wrong.message);
  });
  await attempt('models', async () => {
    const l = (await (await fetch(`${agents}/v1/models`, { headers: { authorization: `Bearer ${keys.shared}` } })).json()).data, m = (id) => l.find((x) => x.id === id);
    check('/v1/models says what each is for', Object.entries(want).every(([id, [type]]) => m(id).derby2.type === type), JSON.stringify(m('drill-embed').derby2).slice(0, 250));
  });
  await attempt('a server dies', async () => {
    const texts = Array.from({ length: 60 }, (_, i) => `Horse number ${i} came in at place ${i % 7}. ` + 'It ran along the river and past the old mill. '.repeat(35)), whole = await embed(texts);
    const got = await killBusy('embed A', () => embed(texts));
    check('embed A killed in the middle of a batch: every vector is right', got.all?.length === texts.length && got.all.every((v, i) => alike(v, whole.all[i]) > 0.98), got.all ? by(got.response) : got.message);
    const story = await tries(got);
    check('and the log shows the switch', /^embed A: (?!answered).*embed B: answered$/.test(story), story);
    const next = await embed(texts.slice(0, 5));
    check('the next request goes to the other one at once', by(next.response) === 'embed B' && next.all.every((v, i) => alike(v, whole.all[i]) > 0.98), by(next.response));
    const [heard] = await Promise.all([killBusy('whisper A', async () => ai.audio.transcriptions.create({ model: 'drill-listen', file: await toFile(readFileSync(long), 'long.wav') }).withResponse()), kill('speech A', 'rerank A')]);
    const switched = heard.data ? await tries(heard) : heard.message;
    check('whisper A killed while it listens: the other one answers', /horses/i.test(heard.data?.text ?? '') && /^whisper A: (?!answered).*whisper B: answered$/.test(switched), `${switched}: ${heard.data?.text.length} characters`);
    const [v, r] = await Promise.all([ai.audio.speech.create({ model: 'drill-speech', voice: 'F2', input: 'Seven horses.' }), rank(['A snail', 'A cheetah'])]);
    check('speech and reranking go on as well', by(v) === 'speech B' && r.results[0].index === 1, `${by(v)}, ${JSON.stringify(r.results[0])}`);
  });
  await attempt('the trap', async () => {
    await kill('embed B');
    const e = await embed('A horse').catch((x) => x);
    check('with A and B gone, the other model still doesn’t answer', e.status >= 500 && !e.all, `${e.status} ${e.message}`);
    await back('embed B');
  });
  await attempt('a swapped model', async () => {
    // Another model starts under embed B's name, as after a wrong restart.
    const before = await embed('A horse');
    check('embed B answers before', by(before.response) === 'embed B', by(before.response));
    await ssh(`docker stop -t 1 derby2-embed-b >/dev/null; net=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}' derby2-embed-x); docker run -d --rm --name derby2-embed-swap --network $net --network-alias embed-b --cap-drop ALL --memory 1g --cpus 2 -v $HOME/derby2/models:/models:ro ghcr.io/ggml-org/llama.cpp:server -m /models/minilm-q8.gguf --embeddings --pooling mean -t 2 --host 0.0.0.0 --port 8080 --alias bge-small-q4 >/dev/null`);
    await up('derby2-embed-swap');
    const e = await embed('A horse').catch((x) => x);
    check('its first answer is caught', !e.all && e.status >= 500, `${e.status} ${e.message}`);
    await rested('embed B');
    const again = await embed('A horse').catch((x) => x);
    check('and so is the next', !again.all, `${again.status} ${again.message}`);
  });
} finally {
  await ssh('docker rm -f derby2-embed-swap >/dev/null 2>&1; true');
  await back('embed A', 'embed B', 'whisper A', 'speech A', 'rerank A');
}
await attempt('afterwards', async () => {
  const e = await embed('A horse');
  check('with the right model back, all is well', by(e.response) === 'embed A', by(e.response));
  const b = await test('embed B');
  check('embed B counts again', b.works, b.problem);
});
done();
