// One llama.cpp container for this drill alone. It starts a server for each model
// when one is asked for, and its template refuses a system message in the middle,
// like those of newer Qwen models. Both are gone afterwards, it and its model.
import { agents, api, attempt, check, done, keys, record, sleep, ssh, state } from './lib.mjs';
const name = 'derby2-strict', gguf = 'Qwen3-0.6B-Q4_K_M';
const template = `{%- for m in messages %}{%- if m.role == 'system' and not loop.first %}{{- raise_exception('System message must be at the beginning.') }}{%- endif %}{{- '<|im_start|>' + m.role + '\\n' + m.content + '<|im_end|>\\n' }}{%- endfor %}{%- if add_generation_prompt %}{{- '<|im_start|>assistant\\n<think>\\n\\n</think>\\n\\n' }}{%- endif %}`;
const quote = (s) => `'${s.replaceAll("'", `'\\''`)}'`;
const ask = async (path) => JSON.parse(await ssh(`curl -s "http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${name}):8080${path}"`));
const loaded = async () => (await ask('/models')).data.find((m) => m.id === gguf)?.status.value;
const must = async (...a) => { const r = await api(...a); if (r.status !== 200) throw new Error(`${a.slice(0, 2).join(' ')}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };
const clean = async () => {
  const s = await state();
  if (s.models.some((m) => m.id === 'drill-strict')) await api('DELETE', '/models/drill-strict');
  for (const e of s.endpoints.filter((e) => e.name === 'strict')) await api('DELETE', `/endpoints/${e.id}`);
  await ssh(`docker rm -f ${name} >/dev/null 2>&1; true`);
};
const chat = async (messages) => {
  const t = Date.now(), r = await fetch(`${agents}/v1/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${keys.shared}`, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'drill-strict', max_tokens: 40, temperature: 0, messages }) });
  const v = await r.json(), row = await record(r.headers.get('x-derby2-request-id'));
  return { status: r.status, text: v.choices?.[0]?.message.content ?? JSON.stringify(v), tries: row.detail.attempts.map((a) => a.class || 'answered').join(', then '), ms: Date.now() - t };
};

await clean();
await attempt('strict', async () => {
  await ssh(`docker run -d --name ${name} --network derby2_default -v ~/derby2/models:/models:ro --cpus 4 --memory 2g --cap-drop ALL --security-opt no-new-privileges ghcr.io/ggml-org/llama.cpp:server --models-dir /models -c 4096 -np 2 -t 4 --jinja --chat-template ${quote(template)} --host 0.0.0.0 --port 8080`);
  for (let i = 0; i < 60; i++) { if (await ask('/health').then((h) => h.status === 'ok', () => false)) break; await sleep(500); }
  const { found } = await must('POST', '/detect', { address: `${name}:8080` });
  check('the router finds a server that has several models', found?.kind === 'llamacpp' && found.models.some((m) => m.id === gguf), `${found?.kind}: ${found?.models.map((m) => m.id).join(', ')}`);
  const e = await must('POST', '/endpoints', { ...found, name: 'strict', enabled: true });
  await must('POST', '/models', { id: 'drill-strict', placement: 'order', stickiness: 'cache', hold_seconds: 0, members: [{ endpoint_id: e.id, model: gguf, enabled: true }] });

  const before = (await must('POST', '/decide', { model: 'drill-strict', api: 'chat', tools: false })).order[0];
  check('it is known not to be loaded, and asking doesn’t load it', before.state === 'first' && before.status.loaded === false && await loaded() === 'unloaded', `loaded: ${before.status.loaded}, the server says ${await loaded()}`);
  const talk = [{ role: 'user', content: 'Hello.' }, { role: 'assistant', content: 'Hello!' }, { role: 'system', content: 'From now on, answer in capital letters.' }, { role: 'user', content: 'What is the capital of France?' }];
  const loud = (s) => /[A-Z]{3}/.test(s) && s === s.toUpperCase();
  const one = await chat(talk), plain = await chat(talk.filter((m) => m.role !== 'system'));
  check('a late system message is refused once and then rewritten', one.status === 200 && one.tries === 'bad_request, then answered', `${one.tries}, ${one.ms} ms with loading`);
  check('the model reads it, and does what it says', loud(one.text) && !loud(plain.text), `with it: ${one.text} Without: ${plain.text}`);
  const two = await chat([...talk, { role: 'assistant', content: one.text }, { role: 'user', content: 'And of Italy?' }]);
  check('from then on it goes through at once', two.status === 200 && two.tries === 'answered', `${two.tries}, ${two.ms} ms: ${two.text}`);
  const s = await state(), m = s.models.find((x) => x.id === 'drill-strict').members[0];
  check('the server never rested for it', s.status[m.id].state === 'ready' && s.status[m.id].learned.includes('messages.system'), `${s.status[m.id].state}, learned: ${s.status[m.id].learned.join(', ')}`);

  const other = ssh(`ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${name}); for i in 1 2; do timeout 8 curl -sN http://$ip:8080/v1/chat/completions -H 'content-type: application/json' -d '{"model":"${gguf}","stream":true,"ignore_eos":true,"max_tokens":3000,"messages":[{"role":"user","content":"Count."}]}' >/dev/null & done; wait; true`);
  await sleep(3500);
  const busy = (await must('POST', '/decide', { model: 'drill-strict', api: 'chat', tools: false })).order[0];
  check('requests that others send to it are counted', busy.status.loaded === true && busy.status.others === 2, `loaded: ${busy.status.loaded}, ${busy.status.others} from elsewhere, ${busy.why}`);
  await other;
});
await clean();
check('the container is gone', (await ssh(`docker ps -a --format '{{.Names}}'`)).split('\n').every((n) => n !== name));
done();
