import { api, check, done } from './lib.mjs';
const s = (await api('GET', '/state')).body, m = Object.fromEntries(s.models.find((x) => x.id === 'local').members.map((x) => [s.endpoints.find((e) => e.id === x.endpoint_id).name.slice(-1), x]));
const want = { 'drill-move': [m.A, m.B], 'drill-one': [m.B], 'drill-large': [m.A, m.C], 'drill-ab': [m.A, m.B], 'drill-ba': [m.B, m.A], 'drill-c': [m.C], 'drill-image': [{ ...m.C, override: { input_modalities: { v: ['text', 'image'], source: 'override' } } }] };
for (const [id, members] of Object.entries(want)) {
  if (s.models.some((x) => x.id === id)) continue;
  const r = await api('POST', '/models', { id, aliases: id === 'drill-ab' ? ['claude-drill'] : [], name: '', description: '', placement: 'order', stickiness: 'cache', hold_seconds: id === 'drill-large' ? 0 : 30, window: id === 'drill-large' ? 'largest' : 'smallest', members: members.map((x) => ({ ...x, id: '' })) });
  check(`model ${id}`, r.status === 200, JSON.stringify(r.body));
}
// Keys that earlier runs of revoke.mjs and keyboard.mjs left behind.
for (const k of s.keys.filter((k) => ['drill revoke', 'keyboard only'].includes(k.name))) {
  if (!k.revoked) await api('POST', `/keys/${k.id}/revoke`);
  const r = await api('DELETE', `/keys/${k.id}`);
  if (r.status !== 200) check(`remove the key ${k.name}`, false, JSON.stringify(r.body));
}
done();
