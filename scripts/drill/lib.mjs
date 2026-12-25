import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { admin, agents, address, host, secret } from './env.mjs';
export { admin, agents, address };
export const keys = JSON.parse(secret('keys.json'));
const cookies = JSON.parse(secret('cookies.json'));
export const cookie = cookies.map((c) => `${c.name}=${c.value}`).join('; ');
export const api = async (method, path, body, headers = {}) => { const r = await fetch(admin + '/api' + path, { method, headers: { cookie, 'content-type': 'application/json', ...headers }, body: body && JSON.stringify(body) }); return { status: r.status, body: await r.json().catch(() => null) }; };
export const ssh = async (cmd) => (await promisify(execFile)('ssh', [host, cmd], { maxBuffer: 1e8 })).stdout;
export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
export const state = async () => (await api('GET', '/state')).body;
const put = async (path, body) => { const r = await api('PUT', path, body); if (r.status !== 200) throw new Error(JSON.stringify(r.body)); };
/** Puts llama A and B into a cache group, or takes them out. */
export const group = async (cache_group, save_every_turn = false) => { for (const e of (await state()).endpoints.filter((e) => /llama [AB]$/.test(e.name))) await put(`/endpoints/${e.id}`, { ...e, cache_group, save_every_turn }); };
export const change = async (id, fn) => { const s = await state(), m = s.models.find((x) => x.id === id); fn(m, (x) => s.endpoints.find((e) => e.id === x.endpoint_id).name); await put(`/models/${id}`, m); };
/** Inside a command for ssh: the address of a test server, which has no port open to the outside. */
export const inside = (n) => `$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' derby2-${n})`;
/** Starts a stopped test server and waits until it answers. */
export const up = (n) => ssh(`docker start ${n} >/dev/null; for i in $(seq 60); do ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${n}); curl -sf -m 1 http://$ip:8080/health >/dev/null && break; sleep 0.3; done`);
/** The log's record of a request, which is written a moment after the reply. */
export const record = async (id) => { for (let i = 0; i < 50; i++) { const q = await api('GET', `/requests/${id}`); if (q.status === 200) return q.body.request ?? q.body; await sleep(100); } throw new Error(`no record of ${id}`); };
export const rested = async () => { for (const e of (await state()).endpoints) await api('POST', `/endpoints/${e.id}/clear`); };
let failed = 0;
const t0 = Date.now();
export const check = (name, ok, detail = '') => { if (!ok) failed++; console.log(`${ok ? 'pass' : 'FAIL'} ${((Date.now() - t0) / 1000).toFixed(1).padStart(5)}s  ${name}${detail ? `  [${String(detail).replace(/\s+/g, ' ').slice(0, 260)}]` : ''}`); };
export const attempt = async (name, fn) => { try { await fn(); } catch (e) { check(name, false, e?.stack?.slice(0, 500) ?? e); } };
export const done = () => process.exit(failed ? 1 : 0);
