/* Starts the real program in an empty folder with fake providers behind it. */
import { test as base, expect, type Page } from '@playwright/test';
import { spawn, type ChildProcess } from 'node:child_process';
import { mkdtempSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const bin = join(import.meta.dirname, '../../bin');
export const password = 'a password for tests';

const port = () => new Promise<number>((done) => { const s = createServer().listen(0, '127.0.0.1', () => { const p = (s.address() as { port: number }).port; s.close(() => done(p)); }); });
async function up(url: string) {
  for (let i = 0; i < 100; i++) {
    if (await fetch(url).then((r) => r.ok, () => false)) return;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`${url} did not start`);
}

export type Rig = {
  admin: string; agents: string; code: string; fakes: string[];
  mode(fake: number, model: string, mode: string, retry?: string): Promise<unknown>;
  /** Makes a fake a program that says how busy it is, changes what it says, or gives it a strict rule. */
  become(fake: number, what: { as?: string; model?: string; slots?: number; window?: number; running?: number; waiting?: number; unload?: number; rule?: string }): Promise<unknown>;
  ask(key: string, body: object, headers?: Record<string, string>): Promise<Response>;
  api<T = Record<string, never>>(method: string, path: string, body?: unknown): Promise<T>;
};

async function start(): Promise<[Rig, () => void]> {
  const dir = mkdtempSync(join(tmpdir(), 'derby2-e2e-'));
  const running: ChildProcess[] = [];
  const fakes: string[] = [];
  for (const name of ['north', 'south', 'east', 'west']) {
    const p = await port();
    running.push(spawn(join(bin, 'fakellm'), ['-addr', `127.0.0.1:${p}`, '-name', name, '-delay', '2ms'], { stdio: 'ignore' }));
    fakes.push(`http://127.0.0.1:${p}`);
  }
  const llamas = [await port(), await port()].map((p) => `127.0.0.1:${p}`); // fakes 4 and 5 share a cache folder
  running.push(spawn(join(bin, 'fakellm'), ['-addr', `127.0.0.1:${await port()}`, '-delay', '2ms', '-llamas', llamas.join()], { stdio: 'ignore' }));
  fakes.push(...llamas.map((l) => `http://${l}`));
  const a = await port(), b = await port();
  const main = spawn(join(bin, 'derby2'), [], { stdio: ['ignore', 'ignore', 'pipe'], env: { DERBY2_DATA: join(dir, 'data'), DERBY2_KEY_FILE: join(dir, 'keys/master.key'), DERBY2_AGENT_ADDR: `127.0.0.1:${a}`, DERBY2_ADMIN_ADDR: `127.0.0.1:${b}`, DERBY2_DRAIN: '1s' } });
  running.push(main);
  let log = '';
  main.stderr!.on('data', (d) => { log += d; });
  const admin = `http://127.0.0.1:${b}`, agents = `http://127.0.0.1:${a}`;
  await Promise.all([up(`${admin}/health`), up(`${agents}/health`), ...fakes.map((f) => up(`${f}/health`))]);
  let cookie = '';
  const rig: Rig = {
    admin, agents, fakes, code: /code=([A-Z0-9-]+)/.exec(log)![1]!,
    mode: (i, model, mode, retry) => fetch(`${fakes[i]}/_control?model=${model}&mode=${encodeURIComponent(mode)}${retry === undefined ? '' : `&retry_after=${retry}`}`),
    become: (i, what) => fetch(`${fakes[i]}/_control?${new URLSearchParams(Object.entries(what).map(([k, v]) => [k, String(v)]))}`),
    ask: async (key, body, headers = {}) => { const r = await fetch(`${agents}/v1/messages`, { method: 'POST', headers: { 'x-api-key': key, 'content-type': 'application/json', ...headers }, body: JSON.stringify({ max_tokens: 200, ...body }) }); await r.text(); return r; },
    api: async (method, path, body) => {
      const r = await fetch(`${admin}/api${path}`, { method, headers: { 'content-type': 'application/json', cookie }, body: body === undefined ? undefined : JSON.stringify(body) });
      const set = r.headers.get('set-cookie');
      if (set) cookie = set.split(';')[0]!;
      const v = await r.json();
      if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${JSON.stringify(v)}`);
      return v;
    },
  };
  return [rig, () => { running.forEach((p) => p.kill('SIGKILL')); rmSync(dir, { recursive: true, force: true }); }];
}

const o = (v: unknown) => ({ v, source: 'override' });

/** Endpoints, models, keys and a bit of everything in the log. */
export async function populate(rig: Rig) {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await rig.api('PUT', '/settings', { ...(await rig.api<{ settings: object }>('GET', '/state')).settings, fetch_directory: false });
  const names = ['Anthropic key', 'OpenRouter', 'GPU box, vLLM', 'Mac mini, llama.cpp'];
  const eps: string[] = [];
  for (const [i, name] of names.entries()) eps.push((await rig.api<{ id: string }>('POST', '/endpoints', { name, kind: ['anthropic', 'openrouter', 'vllm', 'llamacpp'][i], base_url: `${rig.fakes[i]}/v1`, formats: i === 0 ? ['messages'] : ['chat', 'messages'], auth: i < 2 ? 'x-api-key' : 'none', enabled: true, secret: i < 2 ? `sk-example-${i}abcd` : undefined })).id);
  const caps = (ctx: number, image: boolean, tools: boolean, cost: number) => ({ context_window: o(ctx), max_output_tokens: o(ctx / 4), input_modalities: o(image ? ['text', 'image'] : ['text']), tools: o(true), parallel_tool_calls: o(tools), structured_output: o(true), reasoning: o(true), reasoning_efforts: o(tools ? ['low', 'medium', 'high'] : ['low', 'high']), prompt_cache: o(true), price_input: o(cost), price_output: o(cost * 5) });
  const member = (i: number, model: string, c: object) => ({ endpoint_id: eps[i], model, enabled: true, override: c });
  await rig.api('POST', '/models', { id: 'coder', aliases: ['claude-coder'], description: 'Main model for coding agents.', placement: 'order', stickiness: 'cache', hold_seconds: 0, members: [member(0, 'sonnet', caps(1_000_000, true, true, 3)), member(1, 'sonnet', caps(200_000, true, true, 3.3)), member(2, 'qwen', caps(131_072, false, true, 0)), member(3, 'qwen', caps(131_072, false, false, 0))] });
  await rig.api('POST', '/models', { id: 'small', placement: 'load', stickiness: 'cache', hold_seconds: 30, members: [member(2, 'mini', caps(65_536, false, true, 0)), member(3, 'mini', caps(32_768, false, true, 0))] });
  const key = (await rig.api<{ key: string }>('POST', '/keys', { name: 'Laptop agents', loop: 'flag' })).key;
  await rig.api('POST', '/keys', { name: 'CI runner', loop: 'stop', limits: { models: ['small'], requests_per_minute: 60, spend_per_day: 5 } });
  const say = (text: string, model = 'coder') => ({ model, messages: [{ role: 'user', content: text }] });
  const cc = (s: string, agent?: string) => ({ 'user-agent': 'claude-cli/2.1.0 (external, cli)', 'x-claude-code-session-id': s, ...(agent ? { 'x-claude-code-agent-id': agent, 'x-claude-code-parent-agent-id': 'main' } : {}) });
  for (let i = 0; i < 14; i++) await rig.ask(key, say(`Task ${i}`), cc(`session-${i % 3}`, i % 4 === 3 ? `helper-${i}` : undefined));
  await Promise.all([1, 2, 3].map((i) => rig.ask(key, say(`Small ${i}`, 'small'))));
  const turns: object[] = [{ role: 'user', content: 'Go' }];
  for (let i = 0; i < 4; i++) turns.push({ role: 'assistant', content: [{ type: 'tool_use', id: `t${i}`, name: 'read_file', input: { path: 'a.go' } }] }, { role: 'user', content: [{ type: 'tool_result', tool_use_id: `t${i}`, content: 'not found' }] });
  await rig.ask(key, { model: 'coder', messages: turns }, cc('session-1'));
  await rig.mode(0, 'sonnet', 'rate-limit', '95');
  await rig.ask(key, say('Moves on'), cc('session-4'));
  await rig.mode(1, 'sonnet', 'quota');
  await rig.ask(key, say('Moves twice'), cc('session-5'));
  await rig.ask(key, say('Unknown', 'nope'));
  await new Promise((r) => setTimeout(r, 800));
  return { key, eps };
}

export const test = base.extend<{ rig: Rig; problems: string[] }>({
  // eslint-disable-next-line no-empty-pattern
  rig: async ({}, use) => { const [rig, stop] = await start(); await use(rig); stop(); },
  /** Anything the browser complains about, blocked styles and scripts included. */
  problems: [async ({ page }, use) => {
    const list: string[] = [];
    page.on('console', (m) => { if (m.type() === 'error' || m.type() === 'warning') list.push(m.text()); });
    page.on('pageerror', (e) => list.push(String(e)));
    await use(list);
    expect(list.filter((t) => !/status of (401|403|404|422)/.test(t))).toEqual([]);
  }, { auto: true }],
});
export async function signIn(page: Page, rig: Rig) {
  await page.goto(rig.admin);
  await page.getByLabel('Password').fill(password);
  await page.getByRole('button', { name: 'Sign in' }).click();
  await expect(page.locator('main#main h1')).toBeAttached();
}
export { expect };
