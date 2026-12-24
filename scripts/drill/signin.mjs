import { writeFileSync } from 'node:fs';
import { admin, dir, secret } from './env.mjs';
const r = await fetch(admin + '/api/login', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ password: secret('pass') }) });
const [name, value] = r.headers.get('set-cookie').split(';')[0].split(/=(.*)/s);
writeFileSync(`${dir}/cookies.json`, JSON.stringify([{ name, value }]), { mode: 0o600 });
