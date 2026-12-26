import { join } from 'node:path';
import { expect, password, populate, signIn, test } from './rig';

test('from first start to an answered request', async ({ page, rig }) => {
  await page.goto(rig.admin);
  await expect(page.getByRole('heading', { name: 'Set up derby-2' })).toBeVisible();
  await page.getByLabel('Setup code').fill(rig.code.toLowerCase());
  await page.getByLabel('Choose a password').fill(password);
  await page.getByLabel('The same password again').fill(password);
  await page.getByRole('button', { name: 'Set password' }).click();

  await page.getByRole('link', { name: 'Add endpoint' }).click();
  await page.getByLabel('Provider').selectOption({ label: 'My own server, or another address' });
  await page.getByLabel('Address').fill(rig.fakes[0]!);
  await page.getByRole('button', { name: 'Look it up' }).click();
  await expect(page.getByText('with 2 models')).toBeVisible();
  await page.getByLabel('Name').fill('Test box');
  await page.getByRole('button', { name: 'Add endpoint' }).last().click();

  await expect(page.getByRole('heading', { name: 'Test box' })).toBeVisible();
  await expect(page.locator('table.caps thead th')).toHaveText(['Capability', 'ok', 'tool']);
  await expect(page.getByRole('row', { name: 'Replies that follow a schema' })).toHaveCount(0);
  await page.getByRole('link', { name: 'Models page' }).click();
  await expect(page.locator('.intro')).toContainText('These are the logical models that derby-2 serves.');
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Name your agents will use').fill('team/coder');
  await dialog.getByRole('button', { name: /^ok/ }).click();
  await dialog.getByRole('button', { name: 'Make model' }).click();
  await expect(page.getByRole('heading', { name: 'team/coder' })).toBeVisible();

  await page.getByRole('button', { name: 'Settings for Test box' }).click();
  await page.getByRole('button', { name: 'Test it now' }).click();
  await expect(page.getByRole('list', { name: 'Test results' })).toBeVisible({ timeout: 20_000 });
  await page.getByRole('button', { name: 'Close' }).click();

  // What the test found shows on the endpoint's page too, without a reload.
  await page.getByRole('link', { name: 'Endpoints' }).click();
  await page.getByRole('link', { name: /Test box/ }).click();
  await expect(page.locator('table.caps thead th')).toHaveText(['Capability', 'ok']);
  await expect(page.getByRole('row', { name: 'Replies that follow a schema' })).toContainText('no');

  await page.getByRole('link', { name: 'API keys' }).click();
  await page.getByRole('button', { name: 'Create key' }).click();
  await page.getByLabel('Name').fill('Laptop');
  await page.getByRole('button', { name: 'Create key' }).last().click();
  const key = (await page.locator('.secret code').textContent())!;
  expect(key).toMatch(/^d2_/);
  await page.getByRole('button', { name: 'Copy key' }).click();
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(key);
  await expect(page.locator('pre')).toContainText('ANTHROPIC_MODEL=team/coder');
  await page.getByRole('button', { name: 'Done' }).click();

  await page.getByRole('link', { name: 'Traffic' }).click();
  await expect(page.getByText('Nothing here yet')).toBeVisible();
  expect((await rig.ask(key, { model: 'team/coder', messages: [{ role: 'user', content: '<img src=x onerror=alert(1)>' }] }, { 'user-agent': '<b>bold</b>/1' })).status).toBe(200);
  await expect(page.getByRole('row', { name: /team\/coder.*Test box.*Answered/ })).toBeVisible(); // it arrives without a reload
  expect(await page.locator('main b').count()).toBe(0);

  await page.getByRole('link', { name: 'API keys' }).click();
  await page.getByRole('button', { name: 'Revoke' }).click();
  await page.getByRole('button', { name: 'Revoke key' }).click();
  await expect(page.getByText(/^Revoked/)).toBeVisible();
  expect((await rig.ask(key, { model: 'team/coder', messages: [{ role: 'user', content: 'Hi' }] })).status).toBe(401);
});

test('a model page answers who serves and what is promised', async ({ page, rig }) => {
  await populate(rig);
  await signIn(page, rig);
  await expect(page.getByRole('heading', { level: 1 })).toContainText('need');
  await page.getByRole('link', { name: 'coder', exact: true }).click();
  const row = (name: string) => page.getByRole('row', { name });
  await expect(row('Anthropic key').first()).toContainText('Rate limited, back in 1:');
  await expect(row('OpenRouter').first()).toContainText('Credit or quota used up');
  await expect(row('Context window')).toContainText('131,072');
  await page.getByRole('checkbox', { name: /GPU box/ }).uncheck();
  await page.getByRole('checkbox', { name: /Mac mini/ }).uncheck();
  await expect(row('Context window').getByRole('cell').first()).toContainText('200,000');
  await expect(row('Accepts').getByRole('cell').first()).toContainText('text, image');

  // By keyboard alone: put the third member first, change its limit, and leave.
  await page.getByRole('button', { name: 'Move GPU box, vLLM up' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.locator('table.card tbody tr').nth(1)).toContainText('GPU box');
  await page.getByRole('button', { name: 'Settings for GPU box, vLLM' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('dialog')).toBeVisible();
  await page.getByLabel('Requests at the same time').focus();
  await page.keyboard.type('4');
  await page.keyboard.press('Escape');
  await expect(page.getByRole('dialog')).toBeHidden();
  await expect(page.getByRole('button', { name: 'Settings for GPU box, vLLM' })).toBeFocused();
  await page.keyboard.press('Enter');
  await page.getByLabel('Requests at the same time').fill('4');
  await page.getByRole('button', { name: 'Save changes' }).focus();
  await page.keyboard.press('Enter');
  await expect(row('GPU box').first()).toContainText('0 of 4');
});

test('an endpoint shows what its models can do, side by side', async ({ page, rig }) => {
  const { eps } = await populate(rig);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints/${eps[2]}`);
  const table = page.locator('table.caps'), heads = table.locator('thead th'), list = page.getByRole('group', { name: 'Models' });
  const pick = (name: string) => list.getByRole('button', { name });
  await expect(heads).toHaveText(['Capability', 'qwen', 'mini']); // the ones in use, though the server doesn't list them
  await expect(pick('qwen')).toHaveAttribute('aria-pressed', 'true');
  await expect(pick('tool')).toHaveAttribute('aria-pressed', 'false');
  await expect(table.getByRole('row', { name: 'Prompt caching' })).toContainText('yes');

  // Someone's own values belong to a logical model, not to the endpoint.
  await expect(table).not.toContainText('131,072');
  await expect(page.getByText('Values you corrected in coder and small')).toBeVisible();

  // Picking a model only shows it. It is added to a logical model over there.
  await pick('tool').click();
  await expect(heads).toHaveText(['Capability', 'qwen', 'mini', 'tool']);
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await page.getByRole('button', { name: 'Remove mini from the table' }).focus();
  await page.keyboard.press('Enter');
  await expect(heads).toHaveText(['Capability', 'qwen', 'tool']);
  await expect(pick('mini')).toHaveAttribute('aria-pressed', 'false');
  expect(await page.evaluate(() => document.activeElement !== document.body), 'the keyboard is thrown back to the top').toBe(true);
  await pick('qwen').click();
  await expect(heads).toHaveText(['Capability', 'tool']);
  await expect(page.getByText('Values you corrected')).toHaveCount(0);

  await expect(table).not.toContainText('Accepted settings');
  await page.getByRole('button', { name: 'Show all 24' }).click();
  await expect(table.getByRole('row', { name: 'Accepted settings' })).toContainText('temperature');
  await expect(table.getByRole('row', { name: 'Knowledge cutoff' })).toContainText('unknown');
  await page.getByRole('button', { name: 'Show the main ones' }).click();
  await expect(table).not.toContainText('Accepted settings');
});

test('an endpoint may have one name for two models', async ({ page, rig }) => {
  const { eps } = await populate(rig);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints/${eps[1]}`); // like OpenRouter, it has a list of its own for videos
  await expect(page.getByText('Nothing is known yet about sonnet. To find out, test it as a member of a logical model.')).toBeVisible();
  await expect(page.locator('table.caps')).toHaveCount(0);
  const list = page.getByRole('group', { name: 'Models' });
  await list.getByRole('button', { name: /^tool.*Video/ }).click();
  await expect(list.locator('[aria-pressed=true]')).toHaveText(['toolVideo', 'sonnet']);
  await expect(page.locator('table.caps')).toHaveCount(1);
  await expect(page.getByRole('row', { name: /^Continues videos/ })).toBeVisible();
  await page.getByLabel('Its models').fill('nothing like it');
  await expect(page.getByText('It has no model with that name.')).toBeVisible();
});

test('an endpoint that is gone still shows the models in use', async ({ page, rig }) => {
  const long = 'some-maker/a-model-with-quite-a-long-name-preview:extended';
  await rig.api('POST', '/setup', { code: rig.code, password });
  const { id } = await rig.api<{ id: string }>('POST', '/endpoints', { name: 'Old box', kind: 'llamacpp', base_url: 'http://127.0.0.1:1/v1', formats: ['chat'], auth: 'none', enabled: true });
  await rig.api('POST', '/models', { id: 'coder', placement: 'order', stickiness: 'cache', members: [{ endpoint_id: id, model: long, enabled: true }] });
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints/${id}`);
  await expect(page.getByText('The endpoint did not list its models')).toBeVisible();
  await expect(page.getByText('type the exact name')).toHaveCount(0);
  await expect(page.locator('table.caps thead th')).toHaveText(['Capability', long]);
  await expect(page.locator('table.caps').getByRole('row', { name: 'Prompt caching' })).toContainText('yes');

  await page.setViewportSize({ width: 390, height: 844 }); // a long name must not push its button off a phone
  const remove = page.getByRole('button', { name: `Remove ${long} from the table` });
  expect(await page.locator('.scroll:has(.caps)').evaluate((s) => s.scrollWidth <= s.clientWidth + 1), 'one column is wider than a phone').toBe(true);
  await remove.click();
  await expect(page.locator('table.caps')).toHaveCount(0);
});

const pages: [string, string][] = [['overview', '/'], ['models', '/models'], ['model', '/models/coder'], ['endpoints', '/endpoints'], ['traffic', '/traffic'], ['conversations', '/traffic?view=sessions'], ['guards', '/guards'], ['keys', '/keys'], ['settings', '/settings']];

for (const [size, width] of [['wide', 1440], ['phone', 390]] as const) for (const scheme of ['light', 'dark'] as const) {
  test(`pages fit: ${size}, ${scheme}`, async ({ page, rig }) => {
    const { eps } = await populate(rig);
    await page.setViewportSize({ width, height: size === 'phone' ? 844 : 900 });
    await page.emulateMedia({ colorScheme: scheme });
    const shot = (name: string) => page.screenshot({ path: join(import.meta.dirname, `../../test-results/shots/${name}-${size}-${scheme}.png`), fullPage: !name.startsWith('dialog') });
    await page.goto(rig.admin);
    await expect(page.getByRole('button', { name: 'Sign in' })).toBeVisible();
    await shot('signin');
    await signIn(page, rig);
    for (const [name, path] of [...pages, ['endpoint', `/endpoints/${eps[1]}`] as [string, string]]) {
      await page.goto(rig.admin + path);
      await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
      await page.evaluate(() => document.fonts.ready);
      await page.waitForTimeout(250);
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${name} scrolls sideways`).toBe(true);
      if (size === 'phone') { // everything but the comparison table must fit without sideways scrolling
        const cut = await page.evaluate(() => [...document.querySelectorAll('.scroll')].filter((s) => !s.querySelector('.caps') && s.scrollWidth > s.clientWidth + 1).length);
        expect(cut, `${name} has a table that is cut off`).toBe(0);
      }
      await shot(name);
    }
    await page.goto(rig.admin + '/models/coder');
    await page.getByRole('button', { name: /Settings for OpenRouter/ }).click();
    await page.waitForTimeout(250);
    await shot('dialog-member');
    await page.goto(rig.admin + '/keys?add');
    await page.getByLabel('Name').fill('Phone agents');
    await page.getByRole('button', { name: 'Create key' }).last().click();
    await expect(page.locator('.secret')).toBeVisible();
    await page.waitForTimeout(250);
    await shot('dialog-key');
    await page.goto(rig.admin + '/traffic?problems=1');
    await page.getByRole('button', { name: /Details of the request/ }).nth(1).click();
    await expect(page.getByText('Request ID')).toBeVisible();
    await page.waitForTimeout(250);
    await shot('dialog-request');
  });
}

test('a Claude plan is set up without a key', async ({ page, rig }) => {
  const shot = (name: string) => join(import.meta.dirname, `../../test-results/shots/${name}.png`);
  await rig.api('POST', '/setup', { code: rig.code, password });
  await signIn(page, rig);
  await page.goto(`${rig.admin}/endpoints?add`);
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Provider').selectOption('claude-code');
  await expect(dialog.getByLabel('Key')).toHaveCount(0);
  await expect(dialog).toContainText('never stores');
  await page.screenshot({ path: shot('plan-add') });
  await dialog.getByRole('button', { name: 'Add endpoint' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toContainText('Claude plan');
  await expect(page.locator('dl.facts')).toContainText('Claude Code’s own login');

  await page.goto(`${rig.admin}/models?add`);
  await dialog.getByLabel('The endpoint’s model').fill('claude-sonnet-5-6');
  await dialog.getByRole('button', { name: /claude-sonnet-5-6/ }).first().click();
  await expect(dialog.getByLabel('Name your agents will use')).toHaveValue('claude-sonnet-5-6');
  await page.screenshot({ path: shot('plan-model') });
  await dialog.getByRole('button', { name: 'Make model' }).click();
  await page.getByRole('button', { name: /^Settings for Claude plan/ }).click();
  await expect(dialog).toContainText('Only Claude Code can test');
  await expect(dialog.getByRole('button', { name: 'Test it now' })).toHaveCount(0);
  await dialog.getByRole('button', { name: 'Cancel' }).click();

  await page.goto(`${rig.admin}/endpoints`);
  await page.getByRole('link', { name: /Claude plan/ }).click();
  await page.getByRole('button', { name: 'Edit' }).click();
  await expect(dialog.getByLabel('Address')).toHaveCount(0);
  await dialog.getByLabel('Name').fill('My plan');
  await dialog.getByRole('button', { name: 'Save changes' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toContainText('My plan');

  await page.goto(`${rig.admin}/keys?add`);
  await dialog.getByLabel('Name').fill('Laptop');
  await dialog.getByRole('button', { name: 'Create key' }).click();
  await dialog.getByRole('button', { name: 'Claude Code with a plan' }).click();
  const code = dialog.locator('pre');
  await expect(code).toContainText(/ANTHROPIC_CUSTOM_HEADERS="x-derby2-key: d2_/);
  await expect(code).toContainText('unset ANTHROPIC_AUTH_TOKEN ANTHROPIC_API_KEY');
  await expect(code).toContainText('claude --model claude-sonnet-5-6');
  await page.screenshot({ path: shot('plan-key') });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.screenshot({ path: shot('plan-key-phone') });
});

test('the admin password changes only when it was typed the same twice', async ({ page, rig }) => {
  await rig.api('POST', '/setup', { code: rig.code, password });
  await signIn(page, rig);
  await page.goto(`${rig.admin}/settings`);
  const fresh = 'another password for tests';
  await page.getByLabel('Current password').fill(password);
  await page.getByLabel('New password', { exact: true }).fill(fresh);
  await page.getByLabel('The new password again').fill(fresh + 's');
  await page.getByRole('button', { name: 'Change password' }).click();
  await expect(page.getByText('The two new passwords are different.')).toBeVisible();
  await page.getByLabel('The new password again').fill(fresh);
  await page.getByRole('button', { name: 'Change password' }).click();
  await expect(page.getByText('Password changed.')).toBeVisible();
  await rig.api('POST', '/login', { password: fresh });
  await expect(rig.api('POST', '/login', { password })).rejects.toThrow('403');
});

test('quick changes to a model are all kept', async ({ page, rig }) => {
  await populate(rig);
  await signIn(page, rig);
  await page.goto(`${rig.admin}/models/coder`);
  const saves: string[] = [];
  await page.route('**/api/models/coder', async (route) => { // a slow line to the router
    saves.push(route.request().postData()!);
    await new Promise((r) => setTimeout(r, 400));
    await route.continue();
  });
  const stay = page.getByLabel('How long they stay there'), start = page.getByLabel('Where new conversations go');
  await expect(stay).toHaveValue('cache');
  await stay.focus();
  await page.keyboard.type('Until');
  await expect(stay).toHaveValue('session', { timeout: 200 }); // at once, not when the router has answered
  await start.selectOption('load');
  await page.getByLabel('When every member is resting').selectOption('60');
  await expect(start).toHaveValue('load', { timeout: 200 });
  await expect.poll(async () => { const m = (await rig.api<{ models: { id: string; stickiness: string; placement: string; hold_seconds: number }[] }>('GET', '/state')).models.find((x) => x.id === 'coder')!; return [m.stickiness, m.placement, m.hold_seconds].join(); }, { timeout: 8000 }).toBe('session,load,60');
  await expect(stay).toHaveValue('session');
  await expect(start).toHaveValue('load');
  expect(saves.length).toBeLessThan(5);
});

test('the bundled font is really used', async ({ page, rig }) => {
  await page.goto(rig.admin);
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  const used = await page.evaluate(() => [getComputedStyle(document.querySelector('h1')!).fontFamily, document.fonts.check("15px 'Archivo Variable'")]);
  expect(used).toEqual(['"Archivo Variable", system-ui, sans-serif', true]);
});
