import { address, agents, attempt, check, done, keys } from './lib.mjs';
const urls = ['http://127.0.0.1:8421/api/state', 'http://169.254.169.254/latest/meta-data/', 'http://llama-b:8080/props', 'http://localhost:8420/health', `http://${address}:8421/`, 'http://[::1]:8420/', 'http://0x7f000001/', 'http://172.17.0.1/', 'http://[::ffff:127.0.0.1]/', 'http://10.0.0.1/', 'file:///keys/master.key', 'http://user:pw@127.0.0.1/', 'https://localtest.me/'];
await Promise.all(urls.map((url) => attempt(url, async () => {
  const r = await fetch(agents + '/v1/messages', { method: 'POST', headers: { 'x-api-key': keys.shared, 'content-type': 'application/json' }, body: JSON.stringify({ model: 'drill-image', max_tokens: 20, messages: [{ role: 'user', content: [{ type: 'image', source: { type: 'url', url } }, { type: 'text', text: 'Describe.' }] }] }) });
  const t = await r.text(), msg = JSON.parse(t).error?.message ?? t;
  check(`image link ${url}`, r.status === 400 && !/No member|n_ctx|"status":"ok"/.test(t), `${r.status} ${msg}`);
})));
const t0 = Date.now(), big = await fetch(agents + '/v1/messages', { method: 'POST', headers: { 'x-api-key': keys.shared, 'content-type': 'application/json' }, body: ' '.repeat(65 << 20) }).then((r) => r.status, (e) => e.cause?.code ?? String(e));
check('a 65 MB body is refused without reading it', [413, 'EPIPE', 'ECONNRESET', 'UND_ERR_SOCKET'].includes(big) && Date.now() - t0 < 5000, `${big} after ${Date.now() - t0} ms`);
done();
