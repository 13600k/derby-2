// What can be checked of videos without a video model: a server that makes none
// is found out by its test, and an agent is told so. No video is made.
import { agents, api, attempt, check, done, keys, state } from './lib.mjs';

const must = async (...a) => { const r = await api(...a); if (r.status !== 200) throw new Error(`${a[0]} ${a[1]}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };
const id = 'drill-video', name = 'no videos here';
const clean = async () => {
  const s = await state();
  if (s.models.some((m) => m.id === id)) await must('DELETE', `/models/${id}`);
  for (const e of s.endpoints.filter((e) => e.name === name)) await must('DELETE', `/endpoints/${e.id}`);
};
const call = async (method, path, body) => {
  const r = await fetch(`${agents}/v1/videos${path}`, { method, headers: { authorization: `Bearer ${keys.shared}`, 'content-type': 'application/json' }, body: body && JSON.stringify(body) });
  return { status: r.status, body: await r.json() };
};
await clean();
try {
  await attempt('a server that makes no videos', async () => {
    await must('POST', '/endpoints', { name, kind: 'custom', base_url: 'http://llama-a:8080/v1', auth: 'none', formats: [], services: ['videos'], enabled: true });
    const e = (await state()).endpoints.find((e) => e.name === name);
    await must('POST', '/models', { id, type: 'video', placement: 'order', stickiness: 'none', hold_seconds: 0, members: [{ endpoint_id: e.id, model: 'none', enabled: true }] });
    const m = (await state()).models.find((m) => m.id === id).members[0];
    const t = await must('POST', `/members/${m.id}/test`, {});
    check('its test says so', !t.works, t.problem);
    const made = await call('POST', '', { model: id, prompt: 'A horse runs along a river.' });
    check('the agent gets an error, not a job', made.status >= 400 && made.body.error?.message, `${made.status} ${made.body.error?.code}: ${made.body.error?.message}`);
    const list = await call('GET', '');
    check('no job is left behind', list.status === 200 && list.body.data.every((v) => v.model !== id), `${list.status}, ${list.body.data?.length} jobs`);
    const none = await call('GET', '/video_unknown');
    check('an unknown job is not found', none.status === 404 && none.body.error.code === 'video_not_found', `${none.status} ${none.body.error?.code}`);
  });
} finally {
  await clean();
}
done();
