import { join } from 'node:path';
import type { Page } from '@playwright/test';
import { expect, password, signIn, test, type Rig } from './rig';

const shot = (page: Page, name: string, fullPage = true) => page.screenshot({ path: join(import.meta.dirname, `../../test-results/shots/${name}.png`), fullPage });
const model = 'qwen3-coder';
const names = ['Mac mini, llama.cpp', 'GPU box, vLLM', 'Studio, Ollama', 'OpenRouter'];

/** Three servers of different programs and a paid endpoint, all with the same model. */
async function house(rig: Rig) {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await rig.api('PUT', '/settings', { ...(await rig.api<{ settings: object }>('GET', '/state')).settings, fetch_directory: false });
  await rig.become(0, { as: 'llamacpp', model, slots: 4 });
  await rig.become(1, { as: 'vllm', model });
  await rig.become(2, { as: 'ollama', model, window: 4096 });
  const eps: string[] = [];
  for (const [i, name] of names.entries()) eps.push((await rig.api<{ id: string }>('POST', '/endpoints', { name, kind: ['llamacpp', 'vllm', 'ollama', 'openrouter'][i], base_url: `${rig.fakes[i]}/v1`, formats: ['chat'], auth: i === 3 ? 'bearer' : 'none', enabled: true, secret: i === 3 ? 'sk-example-abcd' : undefined })).id);
  await rig.api('POST', '/models', { id: 'coder', placement: 'order', stickiness: 'cache', hold_seconds: 0, members: eps.map((endpoint_id, i) => ({ endpoint_id, model, enabled: true, ...(i === 0 ? { max_concurrent: 4 } : {}) })) });
  const { key } = await rig.api<{ key: string }>('POST', '/keys', { name: 'Agents', loop: 'flag' });
  const chat = async (body: object) => {
    const r = await fetch(`${rig.agents}/v1/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'coder', ...body }) });
    const v = await r.json();
    expect(r.status, JSON.stringify(v)).toBe(200);
    return v.choices[0].message as { content: string; tool_calls: { id: string }[]; reasoning?: string; reasoning_content?: string };
  };
  return { eps, key, chat };
}
const row = (page: Page, name: string) => page.locator('table.card').getByRole('row', { name });
const asks = (rig: Rig, n: number) => expect.poll(async () => (await rig.api<{ requests: unknown[] }>('GET', '/requests?limit=50')).requests.length).toBe(n);

test('a server with a small window is pointed out until someone raises it', async ({ page, rig }) => {
  await house(rig);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/coder`);
  const note = page.locator('.note'), again = page.getByRole('button', { name: 'Check again' });
  await expect(note).toContainText('Studio, Ollama gives this model room for only 4,096 tokens');
  await expect(note).toContainText('OLLAMA_CONTEXT_LENGTH');
  await expect(page.getByRole('row', { name: 'Context window' })).toContainText('4,096');
  await shot(page, 'lessons-window-wide');
  await again.focus();
  await page.keyboard.press('Enter');
  await expect(again).not.toHaveAttribute('aria-busy');
  await expect(again).toBeFocused(); // pressing it must not throw the keyboard back to the top
  await expect(note).toBeVisible();

  await page.setViewportSize({ width: 390, height: 844 });
  await page.emulateMedia({ colorScheme: 'dark' });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await shot(page, 'lessons-window-phone');
  await rig.become(2, { window: 65_536 });
  await again.click();
  await expect(note).toHaveCount(0);
  await expect(page.getByRole('row', { name: 'Context window' })).toContainText('65,536');
});

test('the model page shows the load that others make', async ({ page, rig }) => {
  const { chat } = await house(rig);
  await rig.become(0, { running: 4 });
  await rig.become(1, { running: 9, waiting: 2 });
  await rig.become(2, { unload: 1 });
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/coder`);
  expect((await chat({ messages: [{ role: 'user', content: 'Hi' }] })).content).toBe('Hello from east'); // it loads the model
  await rig.become(2, { unload: 1 });
  await rig.api('POST', '/decide', { model: 'coder', api: 'chat' });
  await expect(row(page, names[0]!)).toContainText('4 from elsewhere');
  await expect(row(page, names[1]!)).toContainText('9 from elsewhere');
  await expect(row(page, names[2]!)).toContainText('Not loaded', { timeout: 10_000 });
  await shot(page, 'lessons-load');
});

test('a member’s own rules are told in words', async ({ page, rig }) => {
  const { chat } = await house(rig);
  await rig.become(0, { rule: 'system-first' });
  expect((await chat({ messages: [{ role: 'user', content: 'Hi' }, { role: 'assistant', content: 'Hello' }, { role: 'system', content: 'Be brief.' }, { role: 'user', content: 'Go on' }] })).content).toBe('Hello from north');
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/coder`);
  await page.getByRole('button', { name: `Settings for ${names[0]}` }).click();
  await expect(page.getByRole('dialog')).toContainText('Instructions are only allowed at the start');
  await expect(page.getByRole('dialog')).not.toContainText('messages.system');
  await page.waitForTimeout(250);
  await shot(page, 'lessons-rules', false);
});

test('reasoning that an agent lost is put back, unless switched off', async ({ page, rig }) => {
  const { chat } = await house(rig);
  const tools = [{ type: 'function', function: { name: 'read_file', parameters: { type: 'object', properties: { path: { type: 'string' } } } } }];
  const loop = async (what: string) => {
    await rig.mode(0, '', 'think-tool');
    const messages: object[] = [{ role: 'user', content: what }], { reasoning, reasoning_content, ...said } = await chat({ tools, messages });
    expect(reasoning ?? reasoning_content).toBeTruthy();
    await rig.mode(0, '', 'ok');
    await chat({ tools, messages: [...messages, said, { role: 'tool', tool_call_id: said.tool_calls[0]!.id, content: 'package a' }] });
  };
  await loop('Read a.go');
  await asks(rig, 2);
  await signIn(page, rig);
  const latest = async () => {
    await page.goto(`${rig.admin}/traffic`);
    await page.getByRole('button', { name: /Details of the request/ }).first().click();
    await expect(page.getByText('Request ID')).toBeVisible();
    return page.getByRole('dialog');
  };
  await expect(await latest()).toContainText('Reasoning put backIn 1 earlier answer');
  await page.waitForTimeout(250);
  await shot(page, 'lessons-recalled', false);

  await page.goto(`${rig.admin}/settings`);
  const remember = page.getByLabel(/Remember reasoning/);
  await expect(remember).toBeChecked();
  await remember.uncheck();
  await page.getByRole('button', { name: 'Save settings' }).click();
  await expect(page.getByText('Saved.')).toBeVisible();
  await shot(page, 'lessons-settings');
  expect((await rig.api<{ settings: { forget_reasoning: boolean } }>('GET', '/state')).settings.forget_reasoning).toBe(true);
  await loop('Read b.go');
  await asks(rig, 4);
  await expect(await latest()).not.toContainText('Reasoning put back');
});

test('who would answer, and why', async ({ page, rig }) => {
  const { chat } = await house(rig);
  await rig.mode(3, '', 'rate-limit', '95');
  await rig.become(0, { running: 4 });
  await rig.become(1, { waiting: 1 });
  await rig.become(2, { rule: 'mistral' });
  // OpenRouter is only asked once the others are out of the way, and then rests.
  const members = async (change: (m: { enabled: boolean }, i: number) => void) => {
    const m = (await rig.api<{ models: { id: string; members: { enabled: boolean }[] }[] }>('GET', '/state')).models.find((x) => x.id === 'coder')!;
    m.members.forEach(change);
    await rig.api('PUT', '/models/coder', m);
  };
  await members((m, i) => { m.enabled = i === 3; });
  await fetch(`${rig.agents}/v1/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${(await rig.api<{ key: string }>('POST', '/keys', { name: 'Once', loop: 'flag' })).key}`, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'coder', messages: [{ role: 'user', content: 'Hi' }] }) });
  await members((m) => { m.enabled = true; });
  await rig.become(1, { running: 3, waiting: 0 });
  await rig.become(2, { unload: 1 });

  // By keyboard alone, from the model's page.
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/coder`);
  await page.getByRole('link', { name: 'Who would answer?' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Who would answer?');
  await expect(page.getByRole('link', { name: 'Models', exact: true })).toHaveAttribute('aria-current', 'page');
  const heading = page.locator('.heading h2'), line = (name: string) => page.locator('.placing > li').filter({ hasText: name });
  await expect(heading).toHaveText('GPU box, vLLM would get it');
  await expect(page.locator('.placing > li')).toHaveText([/^1GPU box/, /^2Studio/, /^3Mac mini/, /^–Left outOpenRouter/]);
  await expect(line('GPU box')).toContainText('The first in your order that can take it');
  await expect(line('GPU box')).toContainText('3 running, all from elsewhere');
  await expect(line('Studio')).toContainText('Its model has to be loaded first');
  await expect(line('Mac mini')).toContainText('Only if nobody else can, because others keep it busy');
  await expect(line('Mac mini')).toContainText('4 of 4 running, all from elsewhere');
  await expect(line('OpenRouter')).toContainText(/Rate limited, back in 1:\d\d/);

  await page.getByLabel('API').focus();
  await page.keyboard.press('a'); // Anthropic Messages
  await expect(line('GPU box')).toContainText('Translated to Chat Completions');
  await page.keyboard.press('Tab');
  await expect(page.getByLabel('Conversation')).toBeFocused();
  await page.keyboard.press('Tab');
  await page.keyboard.type('100000');
  await expect(line('Studio')).toContainText('because the conversation is probably too long for it');
  await expect(page.locator('.placing > li').nth(2)).toContainText('Studio');
  const again = page.getByRole('button', { name: 'Look again' });
  for (let i = 0; i < 9 && !await again.evaluate((b) => b === document.activeElement); i++) await page.keyboard.press('Tab');
  await rig.become(0, { running: 1 });
  await page.waitForTimeout(900); // what a server said counts for less than a second
  await page.keyboard.press('Enter');
  await expect(heading).toHaveText('Mac mini, llama.cpp would get it');
  await expect(again).toBeFocused();

  for (const [size, width, height] of [['wide', 1440, 900], ['phone', 390, 844]] as const) for (const scheme of ['light', 'dark'] as const) {
    await page.setViewportSize({ width, height });
    await page.emulateMedia({ colorScheme: scheme });
    await page.waitForTimeout(150);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${size} scrolls sideways`).toBe(true);
    await shot(page, `lessons-decide-${size}-${scheme}`);
  }

  // The real request goes where the page said, and its conversation can be chosen then.
  await page.setViewportSize({ width: 1440, height: 900 });
  expect((await chat({ messages: [{ role: 'user', content: 'Something to do' }] })).content).toBe('Hello from north');
  await expect(page.getByLabel('Conversation').locator('option')).toHaveCount(3, { timeout: 10_000 });
  await page.getByLabel('Conversation').selectOption({ index: 1 });
  await expect(line('Mac mini')).toContainText('The conversation is there already');
  await expect(page.getByLabel('API')).toHaveValue('chat');
  expect(Number(await page.getByLabel('Length in tokens').inputValue())).toBeGreaterThan(5);
  await expect(line('GPU box')).not.toContainText('Translated');

  await page.getByLabel('Conversation').selectOption({ label: 'A new one' });
  await members((m, i) => { m.enabled = i === 3; });
  await page.reload();
  await expect(heading).toHaveText('The agent would get an error');
  await expect(page.locator('.said')).toContainText('No member of "coder" can take this request right now');
  await expect(line('Mac mini')).toContainText('Switched off');
  await shot(page, 'lessons-decide-error');
});

test('a Claude plan only answers Claude Code, and the page says so', async ({ page, rig }) => {
  await rig.api('POST', '/setup', { code: rig.code, password });
  const { id } = await rig.api<{ id: string }>('POST', '/endpoints', { name: 'My plan', kind: 'claude-code', base_url: 'https://api.anthropic.com/v1', formats: ['messages'], auth: 'agent', enabled: true });
  await rig.api('POST', '/models', { id: 'claude-sonnet-5-6', placement: 'order', stickiness: 'cache', members: [{ endpoint_id: id, model: 'claude-sonnet-5-6', enabled: true }] });
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/claude-sonnet-5-6?decide`);
  await expect(page.locator('.placing')).toContainText('Only for Claude Code with its own login');
  await page.getByLabel('Comes from Claude Code with its own login').check();
  await expect(page.locator('.heading h2')).toHaveText('My plan would get it');
  await page.getByLabel('API').selectOption('chat');
  await expect(page.getByLabel('Comes from Claude Code')).toHaveCount(0);
  await expect(page.locator('.heading h2')).toHaveText('The agent would get an error');
});
