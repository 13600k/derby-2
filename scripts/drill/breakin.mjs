import http from 'node:http';
import { address, agents, api, attempt, check, done, keys, ssh } from './lib.mjs';
const post = async (path, body, key = keys.shared, h = {}) => { const r = await fetch(agents + path, { method: 'POST', headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json', ...h }, body: typeof body === 'string' ? body : JSON.stringify(body) }); return { status: r.status, text: await r.text(), h: r.headers }; };
const raw = (port, path, headers, method = 'GET') => new Promise((ok, no) => { const r = http.request({ host: address, port, path, method, headers }, (x) => { let t = ''; x.on('data', (d) => (t += d)); x.on('end', () => ok({ status: x.statusCode, text: t })); }); r.on('error', no); r.end(); });
await attempt('stored', async () => {
  const mine = JSON.parse((await post('/v1/responses', { model: 'local', input: 'The secret word is mango. Reply OK. /no_think', max_output_tokens: 200 })).text);
  const a = await post('/v1/responses', { model: 'local', previous_response_id: mine.id, input: 'What is the secret word?' }, keys.other);
  const b = await fetch(`${agents}/v1/responses/${mine.id}`, { headers: { authorization: `Bearer ${keys.other}` } });
  check('another key can’t continue or read a stored reply', a.status === 400 && /previous_response_not_found/.test(a.text) && b.status === 404, `${a.status} ${b.status}`);
});
await attempt('images', async () => {
  for (const url of ['http://127.0.0.1:8421/api/state', 'http://169.254.169.254/latest/meta-data/', 'http://llama-b:8080/props', 'http://localhost:8420/health', `http://${address}:8421/`, 'http://[::1]:8420/', 'http://0x7f000001/', 'file:///keys/master.key', 'http://172.17.0.1/']) {
    const r = await post('/v1/messages', { model: 'local', max_tokens: 20, messages: [{ role: 'user', content: [{ type: 'image', source: { type: 'url', url } }, { type: 'text', text: 'Describe.' }] }] });
    check(`image link ${url} is refused`, r.status >= 400 && r.status < 500 && !/n_ctx|"status":"ok"|endpoints/.test(r.text), `${r.status} ${JSON.parse(r.text).error.message}`);
  }
});
await attempt('admin', async () => {
  const forged = await raw(8421, '/api/session', { host: 'evil.example' });
  check('a forged Host header is refused', forged.status === 421, forged.status);
  const noCookie = await raw(8421, '/api/state', { host: address });
  check('settings need a sign-in', noCookie.status === 401, noCookie.status);
  const agentKey = await raw(8421, '/api/state', { host: address, authorization: `Bearer ${keys.shared}`, 'x-api-key': keys.shared });
  check('an API key does not open the settings', agentKey.status === 401, agentKey.status);
  const cross = await api('POST', '/keys', { name: 'evil' }, { origin: 'https://evil.example', 'sec-fetch-site': 'cross-site' });
  check('another site can’t act for a signed-in admin', cross.status === 403, cross.status);
  const onAgents = await raw(8420, '/api/state', { host: 'x', authorization: `Bearer ${keys.shared}` });
  check('the agent port has no settings', onAgents.status === 404, onAgents.status);
  const m = await raw(8421, '/metrics', { host: address });
  check('metrics are closed by default', m.status === 401, m.status);
});
await attempt('bodies', async () => {
  check('a 65 MB body is refused', (await post('/v1/messages', ' '.repeat(65 << 20)).catch(() => ({ status: 413 }))).status === 413);
  check('5,000 nested arrays are refused', (await post('/v1/messages', '{"model":"local","x":' + '['.repeat(5000) + ']'.repeat(5000) + '}')).status === 400);
  for (const p of ['/v1/models/../../api/state', '/%2e%2e/keys/master.key', '/v1/responses/..%2f..%2fdata%2fderby2.db']) { const r = await raw(8420, p, { host: 'x', authorization: `Bearer ${keys.shared}` }); check(`path trick ${p}`, [301, 307, 400, 404].includes(r.status) && !/SQLite/.test(r.text), r.status); }
});
await attempt('secrets', async () => {
  const [log, state, out, audit, reqs] = await Promise.all([ssh('docker logs derby2-router 2>&1'), api('GET', '/state'), api('GET', '/export'), api('GET', '/audit'), api('GET', '/requests?limit=500')]);
  const all = { log, state: JSON.stringify(state.body), export: JSON.stringify(out.body), audit: JSON.stringify(audit.body), requests: JSON.stringify(reqs.body) };
  for (const [n, t] of Object.entries(all)) check(`no keys or prompts in the ${n}`, t.length > 20 && !t.includes(keys.shared) && !t.includes(keys.other) && !/mango/.test(t), `${t.length} characters`);
  const files = await ssh(`docker cp derby2-router:/data - 2>/dev/null | grep -a -c -E 'mango|${keys.shared.slice(0, 20)}' || true`);
  check('nor in the database file, where the stored reply is encrypted', files.trim() === '0', files.trim());
});
done();
