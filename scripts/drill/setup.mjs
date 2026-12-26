import { createRequire } from 'node:module';
import { execFileSync } from 'node:child_process';
import { writeFileSync } from 'node:fs';
import { admin as base, dir, host, secret } from './env.mjs';
const { chromium } = createRequire(new URL('../../web/', import.meta.url))('@playwright/test');
const pass = secret('pass');
const code = /code=([A-Z0-9-]+)/.exec(execFileSync('ssh', [host, 'docker logs derby2-router 2>&1 | grep code= || true']).toString())?.[1] ?? '';
const b = await chromium.launch({ channel: 'chrome' });
const ctx = await b.newContext({ viewport: { width: 1440, height: 900 } });
const p = await ctx.newPage();
p.setDefaultTimeout(30000);
const bad = [];
p.on('console', (m) => m.type() === 'error' && bad.push(m.text()));
const t0 = Date.now(), say = (s) => console.log(((Date.now() - t0) / 1000).toFixed(1).padStart(5), s);
await p.goto(base);
if (await p.getByRole('heading', { name: 'Sign in to derby-2' }).or(p.getByRole('heading', { name: 'Set up derby-2' })).textContent() === 'Set up derby-2') {
await p.getByLabel('Setup code').fill(code);
await p.getByLabel('Choose a password').fill(pass);
await p.getByLabel('The same password again').fill(pass);
await p.getByRole('button', { name: 'Set password' }).click();
await p.getByRole('link', { name: 'Add endpoint' }).waitFor();
} else {
  await p.getByLabel('Password').fill(pass);
  await p.getByRole('button', { name: 'Sign in' }).click();
}
await p.locator('main#main h1').waitFor();
say('password set');
for (const [i, n] of ['a', 'b', 'c'].entries()) {
  await p.goto(base + '/endpoints?add');
  await p.getByLabel('Provider').selectOption('');
  await p.getByLabel('Address').fill(`llama-${n}:8080`);
  await p.getByRole('button', { name: 'Look it up' }).click();
  await p.getByText(/^Found/).waitFor();
  say(await p.getByText(/^Found/).textContent());
  await p.getByLabel('Name').fill(`llama ${n.toUpperCase()}`);
  await p.locator('dialog').getByRole('button', { name: 'Add endpoint' }).click();
  await p.getByRole('heading', { name: `llama ${n.toUpperCase()}`, level: 1 }).waitFor();
  await p.goto(base + (i === 0 ? '/models?add' : '/models/local'));
  if (i > 0) await p.getByRole('button', { name: 'Add member' }).click();
  const d = p.locator('dialog');
  await d.getByLabel('Endpoint', { exact: true }).selectOption({ label: `llama ${n.toUpperCase()}` });
  await d.locator('.picks button').first().click();
  if (i === 0) await d.getByLabel('Name your agents will use').fill('local');
  await d.getByRole('button', { name: i === 0 ? 'Make model' : 'Add member' }).click();
  await d.waitFor({ state: 'detached' });
  await p.getByRole('heading', { name: 'local' }).waitFor();
}
await p.waitForTimeout(500);
await p.screenshot({ path: `${dir}/model.png`, fullPage: true });
await p.getByRole('button', { name: 'Settings for llama A' }).click();
await p.getByRole('button', { name: 'Test it now' }).click();
await p.getByRole('list', { name: 'Test results' }).waitFor({ timeout: 90000 });
say('test: ' + (await p.locator('.tests li').allTextContents()).join(' | '));
await p.screenshot({ path: `${dir}/member-test.png` });
await p.getByRole('button', { name: 'Close' }).click();
const keys = {};
for (const name of ['shared', 'other']) {
  await p.goto(base + '/keys?add');
  await p.getByLabel('Name').fill(name);
  await p.locator('dialog').getByRole('button', { name: 'Create key' }).click();
  keys[name] = await p.locator('.secret code').textContent();
}
writeFileSync(`${dir}/keys.json`, JSON.stringify(keys), { mode: 0o600 });
writeFileSync(`${dir}/cookies.json`, JSON.stringify(await ctx.cookies()), { mode: 0o600 });
say('keys made; console errors: ' + (bad.length ? bad.join('; ') : 'none'));
await b.close();
