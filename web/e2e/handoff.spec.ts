import { join } from 'node:path';
import { expect, password, signIn, test } from './rig';

const o = (v: unknown) => ({ v, source: 'override' });
const words = (n: number) => 'some words '.repeat(n);

test('a conversation moves between own servers, and the pages say how', async ({ page, rig }) => {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await rig.api('PUT', '/settings', { ...(await rig.api<{ settings: object }>('GET', '/state')).settings, fetch_directory: false });
  const eps: string[] = [];
  for (const [i, name] of ['Llama one', 'Llama two'].entries()) eps.push((await rig.api<{ id: string }>('POST', '/endpoints', { name, kind: 'llamacpp', base_url: `${rig.fakes[4 + i]}/v1`, formats: ['chat'], auth: 'none', enabled: true })).id);
  await rig.api('POST', '/models', { id: 'local', placement: 'order', stickiness: 'cache', hold_seconds: 0, members: [100_000, 4000].map((n, i) => ({ endpoint_id: eps[i], model: 'ok', enabled: true, override: { context_window: o(n) } })) });
  const { key } = await rig.api<{ key: string }>('POST', '/keys', { name: 'Agents', loop: 'flag' });
  const shot = (name: string) => page.screenshot({ path: join(import.meta.dirname, `../../test-results/shots/handoff-${name}.png`) });
  await signIn(page, rig);

  // Put both servers into one cache group.
  for (const i of [0, 1]) {
    await page.goto(`${rig.admin}/endpoints/${eps[i]}`);
    await page.getByRole('button', { name: 'Edit' }).click();
    await page.getByText('Shared cache').click();
    await expect(page.getByLabel(/Save every conversation/)).toBeHidden();
    await page.getByLabel('Cache group').fill('gpu shelf');
    if (i === 0) await page.getByLabel(/Save every conversation/).check();
    if (i === 0) await shot('group');
    await page.getByRole('button', { name: 'Save changes' }).click();
    await expect(page.getByRole('dialog')).toBeHidden();
    await expect(page.locator('.facts')).toContainText(i ? 'gpu shelf, with Llama one' : 'No other server is in this group yet');
  }
  // Without a group there is nothing to save.
  await page.goto(`${rig.admin}/endpoints/${eps[0]}`);
  await page.getByRole('button', { name: 'Edit' }).click();
  await expect(page.getByLabel(/Save every conversation/)).toBeChecked();
  await page.getByRole('button', { name: 'Cancel' }).click();

  await page.goto(`${rig.admin}/models/local`);
  const told = page.getByRole('row', { name: 'Context window' }).getByRole('cell').first();
  await expect(told).toContainText('4,000');
  await page.getByLabel('Context window agents are told').selectOption({ label: 'The largest' });
  await expect(told).toContainText('100,000');
  await expect(page.getByText('it summarises the earlier turns first')).toBeVisible();
  await expect(page.getByText('except for the context window')).toBeVisible();
  await shot('model');

  const talk = (session: string, messages: object[], more = {}) => rig.ask(key, { model: 'local', messages, ...more }, { 'x-derby2-session': session });
  const user = (content: string) => ({ role: 'user', content }), agent = (content: string) => ({ role: 'assistant', content });
  const latest = async (name: string) => {
    await page.goto(`${rig.admin}/traffic`);
    await page.getByRole('button', { name: /Details of the request/ }).first().click();
    await expect(page.getByText('Request ID')).toBeVisible();
    await page.waitForTimeout(250);
    await shot(name);
    return page.getByRole('dialog');
  };
  await talk('one', [user(words(500))]);
  await rig.mode(4, '', 'overloaded');
  await talk('one', [user(words(500)), agent('Hello'), user('More')]);
  await expect.poll(async () => (await rig.api<{ requests: unknown[] }>('GET', '/requests?limit=9')).requests.length).toBe(2);
  await expect(await latest('moved')).toContainText(/Its cache moved here: [\d,]+ tokens in \d+ ms/);

  await talk('two', [...Array.from({ length: 40 }, (_, i) => [user(`${i} ${words(40)}`), agent('Fine')]).flat(), user('And now?')]);
  await expect.poll(async () => (await rig.api<{ requests: unknown[] }>('GET', '/requests?limit=9')).requests.length).toBe(3);
  await expect(await latest('shortened')).toContainText(/Summarised the first \d+ turns to make them fit/);
  await expect(page.getByRole('dialog')).toContainText('Shortened');

  await rig.api('POST', `/endpoints/${eps[0]}/clear`);
  await rig.mode(4, '', 'cut+long');
  await rig.mode(5, '', 'long');
  await talk('three', [user('Count')], { stream: true });
  await expect.poll(async () => (await rig.api<{ requests: unknown[] }>('GET', '/requests?limit=9')).requests.length).toBe(4);
  const last = await latest('resumed');
  await expect(last).toContainText('Stopped midway');
  await expect(last).toContainText('Went on with the reply where the last member stopped');

  await page.setViewportSize({ width: 390, height: 844 });
  await latest('resumed-phone');
  await page.goto(`${rig.admin}/endpoints/${eps[0]}`);
  await expect(page.locator('.facts')).toContainText('saved conversation');
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await page.screenshot({ path: join(import.meta.dirname, '../../test-results/shots/handoff-endpoint-phone.png'), fullPage: true });

  await page.goto(`${rig.admin}/settings`);
  await page.getByLabel('Space for saved caches, in GB').fill('25');
  await page.getByRole('button', { name: 'Save settings' }).click();
  await expect(page.getByText('Saved.')).toBeVisible();
  expect((await rig.api<{ settings: { cache_gb: number } }>('GET', '/state')).settings.cache_gb).toBe(25);
});
