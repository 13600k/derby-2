import { join } from 'node:path';
import type { Page } from '@playwright/test';
import { expect, password, signIn, test, type Rig } from './rig';

const shot = (page: Page, name: string) => page.screenshot({ path: join(import.meta.dirname, `../../test-results/shots/${name}.png`), fullPage: true });
const types: [string, string][] = [['rerank', 'ranker'], ['transcription', 'listener'], ['speech', 'voice'], ['image', 'painter']];

/** Two servers that can do everything, and one model of each type but embeddings. */
async function others(rig: Rig) {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await rig.api('PUT', '/settings', { ...(await rig.api<{ settings: object }>('GET', '/state')).settings, fetch_directory: false });
  const eps: string[] = [];
  for (const [i, name] of ['Desk', 'Attic'].entries()) {
    const { found } = await rig.api<{ found: object }>('POST', '/detect', { address: rig.fakes[i] });
    eps.push((await rig.api<{ id: string }>('POST', '/endpoints', { ...found, name, enabled: true })).id);
  }
  for (const [type, id] of types) await rig.api('POST', '/models', { id, type, placement: 'order', stickiness: 'none', members: eps.map((endpoint_id) => ({ endpoint_id, model: `m-${type}`, enabled: true })) });
  const key = (await rig.api<{ key: string }>('POST', '/keys', { name: 'Indexer', loop: 'flag' })).key;
  const ask = (path: string, body: object | FormData) => fetch(rig.agents + path, { method: 'POST', headers: { authorization: `Bearer ${key}`, ...(body instanceof FormData ? {} : { 'content-type': 'application/json' }) }, body: body instanceof FormData ? body : JSON.stringify(body) }).then(async (r) => { await r.arrayBuffer(); return r.status; });
  return { eps, key, ask };
}

test('an embedding model leaves out a member with other vectors', async ({ page, rig }) => {
  const { ask } = await others(rig);
  await fetch(`${rig.fakes[1]}/_control?space=another`);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints`);
  await page.getByRole('link', { name: /Desk/ }).click();
  await expect(page.locator('dl.facts')).toContainText('Embeddings');
  await expect(page.locator('dl.facts')).toContainText('Image edits');

  await page.goto(`${rig.admin}/models?add`);
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name your agents will use').fill('search');
  await dialog.getByLabel('What it is for').selectOption({ label: 'Embeddings' });
  await dialog.getByLabel('The endpoint’s model').fill('bge');
  await dialog.getByRole('button', { name: /as typed/ }).click();
  await dialog.getByRole('button', { name: 'Make model' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('search');
  await expect(page.getByLabel('How long they stay there')).toHaveCount(0);
  await expect(page.getByLabel('Context window agents are told')).toHaveCount(0);
  await expect(page.getByText('The first member that answers sets')).toBeVisible();

  await page.getByRole('button', { name: 'Add member' }).click();
  await expect(dialog.getByLabel('Endpoint', { exact: true })).toHaveValue(/ep_/);
  await dialog.getByLabel('Endpoint', { exact: true }).selectOption({ label: 'Attic' });
  await dialog.getByLabel('The endpoint’s model').fill('bge');
  await dialog.getByRole('button', { name: /as typed/ }).click();
  await dialog.getByRole('button', { name: 'Add member' }).click();
  await expect(dialog).toBeHidden();

  // Testing the first sets the vectors, and the second doesn't match them.
  await page.getByRole('button', { name: 'Settings for Desk' }).click();
  await expect(dialog.getByLabel('API to use')).toHaveCount(0);
  await expect(dialog.getByLabel('Silent thinking, seconds')).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Test it now' }).click();
  await expect(dialog.getByRole('list', { name: 'Test results' })).toContainText('Gives vectors');
  await dialog.getByRole('button', { name: 'Close' }).click();
  await page.getByRole('button', { name: 'Settings for Attic' }).click();
  await dialog.getByRole('button', { name: 'Test it now' }).click();
  await expect(dialog.getByRole('alert')).toContainText('not those of the other members');
  await shot(page, 'others-different');
  await dialog.getByRole('button', { name: 'Close' }).click();
  const row = (name: string) => page.locator('table.card').getByRole('row', { name });
  await expect(row('Attic')).toContainText('Different vectors');
  await expect(row('Desk')).toContainText('100%');
  await expect(page.getByRole('row', { name: /Numbers per vector/ })).toContainText('8');
  await expect(page.locator('main')).toContainText('bge on Desk');
  await shot(page, 'others-embedding');
  await page.goto(rig.admin);
  await expect(page.getByRole('heading', { level: 1 })).toContainText('need');
  await expect(page.locator('.issues')).toContainText('Its vectors are not those of the other members');

  expect(await ask('/v1/embeddings', { model: 'search', input: ['one', 'two', 'three'] })).toBe(200);
  await page.goto(`${rig.admin}/models/search`);
  await page.getByRole('button', { name: /Details of the request/ }).first().click();
  await expect(dialog).toContainText('3 texts');
  await expect(dialog).toContainText('Embeddings');
  await shot(page, 'others-request');
  await dialog.getByRole('button', { name: 'Close' }).click();

  await page.getByRole('button', { name: 'Start over' }).click();
  await dialog.getByRole('button', { name: 'Start over' }).click();
  await expect(page.getByText('The first member that answers sets')).toBeVisible();
  await expect(row('Attic')).toContainText('Ready');
});

test('each type shows what counts for it', async ({ page, rig }) => {
  const { eps, ask } = await others(rig);
  const audio = new FormData();
  audio.set('model', 'listener');
  audio.set('file', new Blob([wav()], { type: 'audio/wav' }), 'a.wav');
  expect(await Promise.all([
    ask('/v1/rerank', { model: 'ranker', query: 'q', documents: ['a', 'b'] }), ask('/v1/audio/transcriptions', audio),
    ask('/v1/audio/speech', { model: 'voice', input: 'Hello', voice: 'alloy' }), ask('/v1/images/generations', { model: 'painter', prompt: 'A horse' }),
  ])).toEqual([200, 200, 200, 200]);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models`);
  for (const [type, id] of types) {
    const label = { rerank: 'Reranking', transcription: 'Speech to text', speech: 'Text to speech', image: 'Images' }[type]!;
    await expect(page.getByRole('row', { name: new RegExp(id) })).toContainText(label);
  }
  await page.goto(`${rig.admin}/traffic`);
  for (const did of ['2 documents', 'of audio', '5 characters', '1 picture']) await expect(page.locator('table.requests')).toContainText(did);

  const fields = { ranker: 'Documents in one request', listener: 'Transcript formats', voice: 'Audio formats', painter: 'Edits pictures' };
  for (const size of ['wide', 'phone'] as const) for (const scheme of ['light', 'dark'] as const) {
    await page.setViewportSize(size === 'wide' ? { width: 1440, height: 900 } : { width: 390, height: 844 });
    await page.emulateMedia({ colorScheme: scheme });
    for (const [id, field] of Object.entries(fields)) {
      await page.goto(`${rig.admin}/models/${id}`);
      await expect(page.locator('table.caps')).toContainText(field);
      await expect(page.locator('table.caps')).not.toContainText('Tool');
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${id} scrolls sideways`).toBe(true);
      await shot(page, `others-${id}-${size}-${scheme}`);
    }
    await page.goto(`${rig.admin}/endpoints/${eps[0]}`); // one table for each type
    for (const [i, title] of ['Reranking', 'Speech to text', 'Text to speech', 'Images'].entries()) {
      await expect(page.locator('main h3').nth(i)).toHaveText(title);
      await expect(page.locator('table.caps').nth(i)).toContainText(Object.values(fields)[i]!);
      await expect(page.locator('table.caps').nth(i).locator('thead th')).toHaveCount(2);
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'the endpoint scrolls sideways').toBe(true);
    await shot(page, `others-endpoint-${size}-${scheme}`);
    await page.goto(`${rig.admin}/traffic`);
    await expect(page.locator('table.requests')).toBeVisible();
    await shot(page, `others-traffic-${size}-${scheme}`);
  }

  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto(`${rig.admin}/keys`);
  await page.getByRole('button', { name: 'Setup' }).first().click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'OpenAI SDK' }).click();
  for (const [id, text] of [['ranker', '/rerank'], ['listener', 'audio.transcriptions.create'], ['voice', 'audio.speech'], ['painter', 'images.generate']] as const) {
    await dialog.getByLabel('Model').selectOption(id);
    await expect(dialog.locator('pre')).toContainText(text);
  }
  await shot(page, 'others-setup');
});

/** A tenth of a second of silence. */
function wav() {
  const n = 1600, b = Buffer.alloc(44 + n * 2);
  b.write('RIFF', 0); b.writeUInt32LE(36 + n * 2, 4); b.write('WAVEfmt ', 8); b.writeUInt32LE(16, 16); b.writeUInt16LE(1, 20); b.writeUInt16LE(1, 22);
  b.writeUInt32LE(16000, 24); b.writeUInt32LE(32000, 28); b.writeUInt16LE(2, 32); b.writeUInt16LE(16, 34); b.write('data', 36); b.writeUInt32LE(n * 2, 40);
  return b;
}
