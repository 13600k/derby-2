// The real Claude Code and Codex with all their tools, a local router, and a
// stand-in model that reliably calls a tool. It shows that tool calls and their
// results survive the trip, which a small model is too weak to show.
// Needs `make build` first. Uses nothing outside a temporary folder.
import { spawn } from 'node:child_process';
import http from 'node:http';
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { dir, start } from './local.mjs';
const here = (p) => fileURLToPath(new URL(p, import.meta.url)), procs = [], M = 18422, seen = [];

const model = http.createServer((q, s) => { let b = ''; q.on('data', (d) => (b += d)); q.on('end', () => {
  if (q.method === 'GET') { s.setHeader('content-type', 'application/json'); return s.end('{"object":"list","data":[{"id":"scripted"}]}'); }
  if (!JSON.parse(b).messages) { s.statusCode = q.url.endsWith('/chat/completions') ? 400 : 404; return s.end('{"error":{"message":"messages is required"}}'); } // the router looks up what a server offers
  const r = JSON.parse(b), names = (r.tools ?? []).map((t) => t.function?.name), last = r.messages.at(-1), text = typeof last.content === 'string' ? last.content : JSON.stringify(last.content);
  seen.push({ path: q.url, tools: names, last: last.role });
  const send = (delta, finish_reason = null) => s.write(`data: ${JSON.stringify({ id: 'x', object: 'chat.completion.chunk', created: 1, model: 'scripted', choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
  s.writeHead(200, { 'content-type': 'text/event-stream' });
  const call = last.role === 'tool' ? null : names.includes('exec_command') ? ['exec_command', { cmd: 'cat note.txt' }] : names.includes('Read') ? ['Read', { file_path: join(dir, 'work-claude/note.txt') }] : null;
  if (call) { const a = JSON.stringify(call[1]); send({ role: 'assistant', tool_calls: [{ index: 0, id: 'call_1', type: 'function', function: { name: call[0], arguments: a.slice(0, 5) } }] }); send({ tool_calls: [{ index: 0, function: { arguments: a.slice(5) } }] }); send({}, 'tool_calls'); }
  else { send({ role: 'assistant', content: 'The tool said: ' }); send({ content: /locker number is \d+/.exec(text)?.[0] ?? 'nothing useful' }); send({}, 'stop'); }
  s.end(`data: ${JSON.stringify({ id: 'x', object: 'chat.completion.chunk', created: 1, model: 'scripted', choices: [], usage: { prompt_tokens: 100, completion_tokens: 10, total_tokens: 110 } })}\n\ndata: [DONE]\n\n`);
}); }).listen(M, '127.0.0.1');

const { agents, api, key: make } = await start(18420);
process.on('exit', () => procs.forEach((p) => p.kill()));
const e = await api('POST', '/endpoints', { name: 'scripted', kind: 'custom', base_url: `http://127.0.0.1:${M}/v1`, formats: ['chat'], auth: 'none', enabled: true });
await api('POST', '/models', { id: 'scripted', aliases: ['claude-scripted'], name: '', description: '', placement: 'order', stickiness: 'cache', hold_seconds: 0, members: [{ id: '', endpoint_id: e.id, model: 'scripted', enabled: true, override: { context_window: { v: 200000, source: 'override' }, tools: { v: true, source: 'override' } } }] });
const key = await make('drill');

const ask = 'Read the file note.txt in this folder and tell me the locker number in it.';
const run = (which, cmd, args, env) => new Promise((ok) => {
  const home = join(dir, 'home-' + which), work = join(dir, 'work-' + which); mkdirSync(join(home, '.codex'), { recursive: true }); mkdirSync(work); writeFileSync(join(work, 'note.txt'), 'The locker number is 7319.\n');
  writeFileSync(join(home, '.codex/config.toml'), `model = "scripted"\nmodel_provider = "derby2"\n\n[model_providers.derby2]\nname = "derby-2"\nbase_url = "${agents}/v1"\nenv_key = "DERBY2_KEY"\nwire_api = "responses"\nmodel_catalog_url = "${agents}/v1/models"\n`);
  const p = spawn(cmd, args, { cwd: work, env: { PATH: process.env.PATH, HOME: home, TERM: 'dumb', ...env(home) }, stdio: ['ignore', 'pipe', 'pipe'] }); procs.push(p);
  let out = '', err = ''; p.stdout.on('data', (d) => (out += d)); p.stderr.on('data', (d) => (err += d)); const t = Date.now(), timer = setTimeout(() => p.kill(), 50000);
  p.on('close', (c) => { clearTimeout(timer); const good = c === 0 && /7319/.test(out); console.log(`${good ? 'pass' : 'FAIL'} ${((Date.now() - t) / 1000).toFixed(1).padStart(5)}s  ${which} calls a tool and gets its result  [${out.trim().replace(/\s+/g, ' ').slice(-160)}]`); if (!good) console.log('  exit', c, err.slice(-1200)); ok(good); });
});
const good = await Promise.all([
  run('codex', here('node_modules/.bin/codex'), ['exec', '--skip-git-repo-check', '-s', 'read-only', '--strict-config', ask], (h) => ({ CODEX_HOME: join(h, '.codex'), DERBY2_KEY: key })),
  run('claude', 'claude', ['-p', ask, '--allowedTools', 'Read'], (h) => ({ CLAUDE_CONFIG_DIR: join(h, '.claude'), ANTHROPIC_BASE_URL: agents, ANTHROPIC_AUTH_TOKEN: key, ANTHROPIC_MODEL: 'claude-scripted', ANTHROPIC_DEFAULT_HAIKU_MODEL: 'claude-scripted', CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1' })),
]);
for (const s of seen) console.log(`      model saw ${s.tools.length} tools, last message from ${s.last}`);
const codex = seen.find((s) => s.tools.includes('exec_command')); console.log('      Codex tools:', codex?.tools.join(', '));
model.close(); process.exit(good.every(Boolean) ? 0 : 1);
