// node agent.mjs claude|codex MODEL SECONDS [extra args]
import { spawn } from 'node:child_process';
import { mkdirSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dir } from './env.mjs';
import { agents, check, done, keys } from './lib.mjs';
const [which, model, secs, ...extra] = process.argv.slice(2);
const home = `${dir}/home-${which}`, work = `${dir}/work-${which}`;
mkdirSync(home + '/.codex', { recursive: true }); mkdirSync(work, { recursive: true });
writeFileSync(work + '/note.txt', 'The locker number is 7319.\n');
writeFileSync(home + '/.codex/config.toml', `model = "${model}"\nmodel_provider = "derby2"\n\n[model_providers.derby2]\nname = "derby-2"\nbase_url = "${agents}/v1"\nenv_key = "DERBY2_KEY"\nwire_api = "responses"\nmodel_catalog_url = "${agents}/v1/models"\n`);
const ask = 'Read the file note.txt in this folder and tell me the locker number in it.';
const env = { PATH: process.env.PATH, HOME: home, TERM: 'dumb', LANG: 'en_US.UTF-8' };
const [cmd, args, more] = which === 'claude'
  ? ['claude', ['-p', ask, '--allowedTools', 'Read', '--output-format', 'json', ...extra], { CLAUDE_CONFIG_DIR: home + '/.claude', ANTHROPIC_BASE_URL: agents, ANTHROPIC_AUTH_TOKEN: keys.shared, ANTHROPIC_MODEL: model, ANTHROPIC_DEFAULT_HAIKU_MODEL: model, CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1' }]
  : [fileURLToPath(new URL('node_modules/.bin/codex', import.meta.url)), ['exec', '--skip-git-repo-check', '-s', 'read-only', ...extra, ask], { CODEX_HOME: home + '/.codex', DERBY2_KEY: keys.shared }];
const p = spawn(cmd, args, { cwd: work, env: { ...env, ...more }, stdio: ['ignore', 'pipe', 'pipe'] });
let out = '', err = ''; p.stdout.on('data', (d) => (out += d)); p.stderr.on('data', (d) => (err += d));
const timer = setTimeout(() => { err += '\n[stopped by the drill: out of time]'; p.kill(); }, secs * 1000);
const code = await new Promise((r) => p.on('close', r)); clearTimeout(timer);
let text = out; try { const j = JSON.parse(out); text = `${j.result} (turns ${j.num_turns}, error ${j.is_error})`; } catch {}
check(`${which} reads a file and answers through ${model}`, code === 0 && /7319/.test(text), text.slice(-240));
if (code !== 0 || !/7319/.test(text)) console.log('  exit', code, '\n  stderr:', err.slice(-900), '\n  stdout:', out.slice(-600));
done();
