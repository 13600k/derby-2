import { api, check, done } from './lib.mjs';
const s = (await api('GET', '/state')).body, m = Object.fromEntries(s.models.find((x) => x.id === 'local').members.map((x) => [s.endpoints.find((e) => e.id === x.endpoint_id).name.slice(-1), x]));
const want = { 'drill-ab': [m.A, m.B], 'drill-ba': [m.B, m.A], 'drill-c': [m.C], 'drill-image': [{ ...m.C, override: { input_modalities: { v: ['text', 'image'], source: 'override' } } }] };
for (const [id, members] of Object.entries(want)) {
  if (s.models.some((x) => x.id === id)) continue;
  const r = await api('POST', '/models', { id, aliases: id === 'drill-ab' ? ['claude-drill'] : [], name: '', description: '', placement: 'order', stickiness: 'cache', hold_seconds: 30, members: members.map((x) => ({ ...x, id: '' })) });
  check(`model ${id}`, r.status === 200, JSON.stringify(r.body));
}
done();
