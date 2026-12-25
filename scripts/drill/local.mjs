// A router on this computer, for drills that need no other machine. It lives in a
// temporary folder and ends with the drill. Needs `make build` first.
import { spawn } from 'node:child_process';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
export const dir = mkdtempSync(join(tmpdir(), 'derby2-drill-'));
export const start = async (port) => {
  const agents = `http://127.0.0.1:${port}`, admin = `http://127.0.0.1:${port + 1}`;
  const router = spawn(fileURLToPath(new URL('../../bin/derby2', import.meta.url)), [], { stdio: ['ignore', 'ignore', 'pipe'], env: { DERBY2_DATA: join(dir, 'data'), DERBY2_KEY_FILE: join(dir, 'keys/master.key'), DERBY2_AGENT_ADDR: `127.0.0.1:${port}`, DERBY2_ADMIN_ADDR: `127.0.0.1:${port + 1}`, DERBY2_DRAIN: '1s' } });
  process.on('exit', () => router.kill());
  const code = await new Promise((ok, no) => { let l = ''; router.stderr.on('data', (d) => { const m = /code=([A-Z0-9-]+)/.exec((l += d)); if (m) ok(m[1]); }); router.on('exit', () => no(new Error(l))); });
  let cookie = '';
  const api = async (method, path, body) => { const r = await fetch(admin + '/api' + path, { method, headers: { 'content-type': 'application/json', cookie }, body: body && JSON.stringify(body) }); cookie = r.headers.get('set-cookie')?.split(';')[0] ?? cookie; const j = await r.json(); if (!r.ok) throw new Error(`${path}: ${JSON.stringify(j)}`); return j; };
  for (let i = 0; i < 50 && !(await fetch(admin + '/health').then((r) => r.ok, () => false)); i++) await new Promise((r) => setTimeout(r, 100));
  await api('POST', '/setup', { code, password: 'only-for-this-drill-1' });
  const record = async (id) => { for (let i = 0; i < 50; i++) { const q = await api('GET', `/requests/${id}`).catch(() => null); if (q) return q.request ?? q; await new Promise((r) => setTimeout(r, 100)); } throw new Error(`no record of ${id}`); };
  return { agents, admin, api, record, key: async (name) => (await api('POST', '/keys', { name })).key };
};
