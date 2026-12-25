import { join } from 'node:path';
import type { Page } from '@playwright/test';
import { expect, password, signIn, test, type Rig } from './rig';

const shot = (page: Page, name: string) => page.screenshot({ path: join(import.meta.dirname, `../../test-results/shots/${name}.png`), fullPage: true });

/** Two servers, a voice model and a video model. */
async function live(rig: Rig) {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await rig.api('PUT', '/settings', { ...(await rig.api<{ settings: object }>('GET', '/state')).settings, fetch_directory: false });
  const eps: string[] = [];
  for (const [i, name] of ['Desk', 'Attic'].entries()) {
    const { found } = await rig.api<{ found: object }>('POST', '/detect', { address: rig.fakes[i] });
    eps.push((await rig.api<{ id: string }>('POST', '/endpoints', { ...found, name, enabled: true })).id);
  }
  const price = { price_second: { v: 0.1, source: 'override' } };
  await rig.api('POST', '/models', { id: 'operator', type: 'realtime', placement: 'order', stickiness: 'none', members: eps.map((endpoint_id) => ({ endpoint_id, model: 'm-voice', enabled: true })) });
  await rig.api('POST', '/models', { id: 'studio', type: 'video', placement: 'order', stickiness: 'none', members: eps.map((endpoint_id) => ({ endpoint_id, model: 'm-video', enabled: true, override: price })) });
  const key = (await rig.api<{ key: string }>('POST', '/keys', { name: 'Film agent', loop: 'flag' })).key;
  return { key };
}

/** Asks one question by voice API and returns the last event. */
const talk = (rig: Rig, key: string) => new Promise<string>((done, fail) => {
  const ws = new WebSocket(`${rig.agents.replace('http', 'ws')}/v1/realtime?model=operator`, ['realtime', `openai-insecure-api-key.${key}`]);
  ws.onerror = () => fail(new Error('the conversation broke'));
  ws.onmessage = (m) => {
    const e = JSON.parse(String(m.data));
    if (e.type === 'session.created') {
      ws.send(JSON.stringify({ type: 'conversation.item.create', item: { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'Hello' }] } }));
      ws.send(JSON.stringify({ type: 'response.create' }));
    }
    if (e.type === 'response.done') { ws.close(); done(e.response.status); }
  };
});

test('voice and video models show what is going on', async ({ page, rig }) => {
  const { key } = await live(rig);
  expect(await talk(rig, key)).toBe('completed');
  await rig.mode(0, '', 'slow-first');
  const made = await fetch(`${rig.agents}/v1/videos`, { method: 'POST', headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'studio', prompt: 'A horse on a beach', seconds: '4' }) });
  expect(made.status).toBe(200);
  const { id } = await made.json();
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints`);
  await page.getByRole('link', { name: /Desk/ }).click();
  for (const service of ['Realtime', 'Videos', 'Video edits']) await expect(page.locator('dl.facts')).toContainText(service);
  await page.goto(`${rig.admin}/models`);
  await expect(page.getByRole('row', { name: /operator/ })).toContainText('Realtime voice');
  await expect(page.getByRole('row', { name: /studio/ })).toContainText('Video');

  // A video in the making.
  await fetch(`${rig.agents}/v1/videos/${id}`, { headers: { authorization: `Bearer ${key}` } });
  await page.goto(`${rig.admin}/models/studio`);
  const making = page.getByRole('region', { name: 'Being made' });
  await expect(making).toContainText('Desk');
  await expect(making).toContainText('40%');
  await expect(making).toContainText('Film agent');
  await expect(page.locator('table.requests')).toContainText('Being made');
  await expect(page.locator('table.requests')).not.toContainText('$0');
  await expect(page.locator('main')).not.toContainText('A horse on a beach');
  await expect(page.getByLabel('How long they stay there')).toHaveCount(0);
  for (const size of ['wide', 'phone'] as const) for (const scheme of ['light', 'dark'] as const) {
    await page.setViewportSize(size === 'wide' ? { width: 1440, height: 900 } : { width: 390, height: 844 });
    await page.emulateMedia({ colorScheme: scheme });
    for (const name of ['studio', 'operator']) {
      await page.goto(`${rig.admin}/models/${name}`);
      await expect(page.locator('table.caps')).toContainText(name === 'studio' ? 'Continues videos' : 'Notices when someone stops talking');
      if (name === 'studio') await expect(making).toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${name} scrolls sideways`).toBe(true);
      await shot(page, `live-${name}-${size}-${scheme}`);
    }
  }
  await page.setViewportSize({ width: 1440, height: 900 });

  // It is done, without a reload.
  await page.goto(`${rig.admin}/models/studio`);
  await expect(making).toBeVisible();
  await rig.mode(0, '', 'ok');
  await fetch(`${rig.agents}/v1/videos/${id}`, { headers: { authorization: `Bearer ${key}` } });
  await expect(making).toHaveCount(0, { timeout: 15_000 });
  await expect(page.locator('table.requests')).toContainText('4.0 s of video');
  await expect(page.locator('table.requests')).toContainText('$0.40');

  const dialog = page.getByRole('dialog');
  await page.getByRole('button', { name: 'Settings for Desk' }).click();
  await expect(dialog.getByLabel('Videos at the same time')).toBeVisible();
  await expect(dialog.getByLabel('Within the answer, seconds')).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Test it now' }).click();
  await expect(dialog.getByRole('list', { name: 'Test results' })).toContainText('No video was made');
  await dialog.getByRole('button', { name: 'Close' }).click();

  await page.goto(`${rig.admin}/models/operator`);
  await expect(page.getByLabel('Where new conversations go')).toBeVisible();
  await page.getByRole('button', { name: 'Settings for Attic' }).click();
  await expect(dialog.getByLabel('Conversations at the same time')).toBeVisible();
  await dialog.getByRole('button', { name: 'Test it now' }).click();
  await expect(dialog.getByRole('list', { name: 'Test results' })).toContainText('Holds a conversation');
  await shot(page, 'live-voice-test');
  await dialog.getByRole('button', { name: 'Close' }).click();

  await page.goto(`${rig.admin}/keys`);
  await page.getByRole('button', { name: 'Setup' }).first().click();
  await dialog.getByRole('button', { name: 'OpenAI SDK' }).click();
  for (const [name, text] of [['operator', 'realtime.connect'], ['studio', 'videos']] as const) {
    if (name !== 'operator') await dialog.getByLabel('Model').selectOption(name);
    await expect(dialog.locator('pre')).toContainText(text);
  }
  await shot(page, 'live-setup');
});
