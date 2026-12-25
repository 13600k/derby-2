import { useState, type FormEvent } from 'react';
import { call, isPlan, useAction, type Key, type Limits, type Type } from '../api';
import { ago, compact, moment, money, num } from '../format';
import { A, Button, Check, Code, Confirm, Copy, Dialog, Empty, Input, NumberInput, Page, Problem, Segments, Select, useShared } from '../ui';

export const loopChoices: [string, string][] = [['flag', 'Only flag it'], ['note', 'Tell the agent'], ['stop', 'Stop the agent']];
const noLimits: Limits = { models: [], requests_per_minute: 0, spend_per_day: 0, tokens_per_day: 0, conversations: 0, requests_per_session: 0, spend_per_session: 0 };

export function limitText(l: Limits) {
  return [
    l.models.length && `only ${l.models.join(', ')}`, l.requests_per_minute && `${num(l.requests_per_minute)} requests a minute`, l.spend_per_day && `${money(l.spend_per_day)} a day`,
    l.tokens_per_day && `${compact(l.tokens_per_day)} tokens a day`, l.conversations && `${num(l.conversations)} conversations at once`, l.requests_per_session && `${num(l.requests_per_session)} requests per conversation`,
    l.spend_per_session && `${money(l.spend_per_session)} per conversation`,
  ].filter(Boolean).join(', ');
}
const active = (k: Key) => !k.revoked && (!k.expires || Date.parse(k.expires) > Date.now());

export function Keys({ add }: { add: boolean }) {
  const { state } = useShared();
  const { busy, error, run } = useAction();
  const [dialog, setDialog] = useState<{ kind: 'edit' | 'setup' | 'revoke' | 'delete'; key?: Key; plain?: string } | null>(add ? { kind: 'edit' } : null);
  const close = () => setDialog(null);
  const k = dialog?.key;
  return (
    <Page title="API keys" intro="Any number of agents can share a key. Revoking it stops all of them at once." actions={<Button kind="main" onClick={() => setDialog({ kind: 'edit' })}>Create key</Button>}>
      {!state.keys.length ? <Empty title="No keys yet"><p>Agents need one to call your models.</p></Empty> : (
        <div className="scroll"><table>
          <thead><tr><th>Key</th><th>Condition</th><th className="wide">Limits</th><th className="r wide">Cost today</th><th className="r wide">Tokens today</th><th><span className="hidden">Actions</span></th></tr></thead>
          <tbody>{state.keys.map((x) => (
            <tr key={x.id} className={active(x) ? '' : 'faded'}>
              <td><span className="title">{x.name}</span><span className="sub mono">{x.hint}</span></td>
              <td>{x.revoked ? `Revoked ${ago(x.revoked)}` : !active(x) ? 'Expired' : x.running ? <span className="num">{num(x.running)} running</span> : 'Active'}{active(x) && x.expires && <span className="sub">until {moment(x.expires)}</span>}{x.log_prompts && <span className="sub">prompts are logged</span>}</td>
              <td className="wide">{limitText(x.limits) || <span className="faint">none</span>}</td>
              <td className="r wide">{money(x.spend_today)}</td>
              <td className="r wide">{compact(x.tokens_today)}</td>
              <td className="r"><span className="actions">{active(x) ? <><Button onClick={() => setDialog({ kind: 'setup', key: x })}>Setup</Button><Button onClick={() => setDialog({ kind: 'edit', key: x })}>Edit</Button><Button kind="danger" onClick={() => setDialog({ kind: 'revoke', key: x })}>Revoke</Button></> : <Button onClick={() => setDialog({ kind: 'delete', key: x })}>Delete</Button>}</span></td>
            </tr>
          ))}</tbody>
        </table></div>
      )}
      {dialog?.kind === 'edit' && <EditKey k={k} onClose={close} onMade={(key, plain) => setDialog({ kind: 'setup', key, plain })} />}
      {dialog?.kind === 'setup' && <Setup name={k!.name} plain={dialog.plain} onClose={close} />}
      {dialog?.kind === 'revoke' && <Confirm title={`Revoke ${k!.name}?`} action="Revoke key" busy={busy} error={error} onClose={close} onConfirm={async () => { if (await run(() => call('POST', `/keys/${k!.id}/revoke`))) close(); }}><p>Every agent that uses it stops now{k!.running ? `, including ${num(k!.running)} running ${k!.running === 1 ? 'request' : 'requests'}` : ''}. A revoked key can’t be brought back.</p></Confirm>}
      {dialog?.kind === 'delete' && <Confirm title={`Delete ${k!.name}?`} action="Delete key" busy={busy} error={error} onClose={close} onConfirm={async () => { if (await run(() => call('DELETE', `/keys/${k!.id}`))) close(); }}><p>Its past requests stay in the log without the key’s name.</p></Confirm>}
    </Page>
  );
}

export function EditKey({ k, onClose, onMade }: { k?: Key; onClose: () => void; onMade?: (k: Key, plain: string) => void }) {
  const { state } = useShared();
  const { busy, error, run } = useAction();
  const [name, setName] = useState(k?.name ?? ''), [limits, setLimits] = useState(k?.limits ?? noLimits), [loop, setLoop] = useState<string>(k?.loop ?? 'flag');
  const [log, setLog] = useState(k?.log_prompts ?? false), [expires, setExpires] = useState(k?.expires ? new Date(Date.parse(k.expires) - new Date().getTimezoneOffset() * 60_000).toISOString().slice(0, 16) : '');
  const [some, setSome] = useState((k?.limits.models.length ?? 0) > 0);
  const limit = (c: Partial<Limits>) => setLimits({ ...limits, ...c });
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body = { name, limits: { ...limits, models: some ? limits.models : [] }, loop, log_prompts: log, expires: expires ? new Date(expires).toISOString() : null };
    const r = await run(() => call<{ id: string; key?: string }>(k ? 'PUT' : 'POST', k ? `/keys/${k.id}` : '/keys', body));
    if (!r) return;
    if (r.key && onMade) onMade({ id: r.id, name } as Key, r.key); else onClose();
  };
  return (
    <Dialog title={k ? `Edit ${k.name}` : 'Create an API key'} onClose={onClose}>
      <form onSubmit={submit}><div className="body">
        <Input label="Name" value={name} onChange={setName} required autoFocus placeholder="Laptop agents" hint="Only for you, to tell keys apart." />
        <details open={!!k}><summary>Limits, all optional</summary>
          <Check label="Only some models" checked={some} onChange={setSome} />
          {some && <fieldset className="inset"><legend className="hidden">Models this key may use</legend>{state.models.map((m) => <Check key={m.id} label={m.id} checked={limits.models.includes(m.id)} onChange={(on) => limit({ models: on ? [...limits.models, m.id] : limits.models.filter((x) => x !== m.id) })} />)}</fieldset>}
          <div className="grid">
            <NumberInput label="Requests a minute" value={limits.requests_per_minute} onChange={(v) => limit({ requests_per_minute: v })} placeholder="No limit" />
            <NumberInput label="Conversations at once" value={limits.conversations} onChange={(v) => limit({ conversations: v })} placeholder="No limit" />
            <NumberInput label="Dollars a day" step="any" value={limits.spend_per_day} onChange={(v) => limit({ spend_per_day: v })} placeholder="No limit" />
            <NumberInput label="Tokens a day" value={limits.tokens_per_day} onChange={(v) => limit({ tokens_per_day: v })} placeholder="No limit" />
            <NumberInput label="Requests per conversation" value={limits.requests_per_session} onChange={(v) => limit({ requests_per_session: v })} placeholder="No limit" />
            <NumberInput label="Dollars per conversation" step="any" value={limits.spend_per_session} onChange={(v) => limit({ spend_per_session: v })} placeholder="No limit" />
          </div>
          <Input label="Stops working on" type="datetime-local" value={expires} onChange={setExpires} hint="Leave it empty for a key that doesn’t expire." />
        </details>
        <Select label="When an agent goes in circles" value={loop} onChange={setLoop} options={loopChoices} hint={loopHint(loop)} />
        <Check label="Log prompts" checked={log} onChange={setLog} hint="Keeps the full text of every request with this key, encrypted, for as long as the log is kept. Off by default." />
        <Problem>{error}</Problem>
      </div><footer><Button onClick={onClose}>Cancel</Button><Button kind="main" type="submit" busy={busy}>{k ? 'Save changes' : 'Create key'}</Button></footer></form>
    </Dialog>
  );
}
export const loopHint = (l: string) => ({ flag: 'The request goes through and is marked in the log.', note: 'The router adds a note to the end of the conversation, so the agent can change course.', stop: 'The agent gets an error that says why.' })[l];

const tools: [string, string][] = [['claude', 'Claude Code'], ['plan', 'Claude Code with a plan'], ['codex', 'Codex'], ['openai', 'OpenAI SDK'], ['anthropic', 'Anthropic SDK'], ['curl', 'curl']];

function Setup({ name, plain, onClose }: { name: string; plain?: string; onClose: () => void }) {
  const { state } = useShared();
  const plans = state.models.filter((m) => m.members.some((x) => isPlan(state.endpoints.find((e) => e.id === x.endpoint_id))));
  const [tool, setTool] = useState('claude'), [chosen, setModel] = useState('');
  const talk = state.models.filter((m) => !m.type);
  const usable = tool === 'plan' ? plans : tool === 'openai' ? state.models : talk, model = usable.find((m) => m.id === chosen)?.id ?? usable[0]?.id ?? 'MODEL';
  const base = (state.settings.public_url || `${location.protocol}//${location.hostname}:8420`).replace(/\/+$/, '').replace(/\/v1$/, '');
  const key = plain ?? 'YOUR_KEY', type = state.models.find((m) => m.id === model)?.type ?? '';
  const voice = state.merged[model]?.values.voices, file = state.merged[model]?.values.audio_formats;
  const first = (v: unknown, other: string) => (Array.isArray(v) && typeof v[0] === 'string' ? v[0] : other);
  const example: Record<Type, string> = {
    '': `reply = client.responses.create(model="${model}", input="Hello")\nprint(reply.output_text)`,
    embedding: `reply = client.embeddings.create(model="${model}", input=["A horse", "A stable"])\nprint(len(reply.data[0].embedding))`,
    rerank: `reply = client.post("/rerank", cast_to=object, body={\n    "model": "${model}",\n    "query": "Which animal is fast?",\n    "documents": ["A horse", "A snail"],\n})\nprint(reply["results"])`,
    transcription: `with open("speech.wav", "rb") as f:\n    reply = client.audio.transcriptions.create(model="${model}", file=f)\nprint(reply.text)`,
    speech: `with client.audio.speech.with_streaming_response.create(\n    model="${model}", voice="${first(voice, 'alloy')}", input="Hello", response_format="${first(file, 'mp3')}",\n) as reply:\n    reply.stream_to_file("hello.${first(file, 'mp3')}")`,
    realtime: `# pip install "openai[realtime]"
with client.realtime.connect(model="${model}") as talk:
    talk.session.update(session={"type": "realtime", "output_modalities": ["text"]})
    talk.conversation.item.create(item={
        "type": "message", "role": "user",
        "content": [{"type": "input_text", "text": "Hello"}],
    })
    talk.response.create()
    for event in talk:
        if event.type == "response.output_text.delta":
            print(event.delta, end="")
        elif event.type == "response.done":
            break`,
    video: `# OpenAI marks this part of its SDK as deprecated, because its own video
# service is gone. It still works here.
video = client.videos.create_and_poll(model="${model}", prompt="A horse on a beach")
if video.status == "completed":
    client.videos.download_content(video.id).write_to_file("horse.mp4")
else:
    print(video.error)`,
    image: `reply = client.images.generate(model="${model}", prompt="A horse at sunrise")\nopen("horse.png", "wb").write(base64.b64decode(reply.data[0].b64_json))`,
  };
  const text: Record<string, string> = {
    claude: `export ANTHROPIC_BASE_URL=${base}\nexport ANTHROPIC_AUTH_TOKEN=${key}\nexport ANTHROPIC_MODEL=${model}\nexport ANTHROPIC_DEFAULT_HAIKU_MODEL=${model}\nclaude`,
    plan: `export ANTHROPIC_BASE_URL=${base}\nexport ANTHROPIC_CUSTOM_HEADERS="x-derby2-key: ${key}"\nunset ANTHROPIC_AUTH_TOKEN ANTHROPIC_API_KEY\nclaude --model ${model}`,
    codex: `# ~/.codex/config.toml\nmodel = "${model}"\nmodel_provider = "derby2"\n\n[model_providers.derby2]\nname = "derby-2"\nbase_url = "${base}/v1"\nenv_key = "DERBY2_KEY"\nwire_api = "responses"\nmodel_catalog_url = "${base}/v1/models"\n\n# then, in your shell\n# export DERBY2_KEY=${key}`,
    openai: `${type === 'image' ? 'import base64\n' : ''}from openai import OpenAI\n\nclient = OpenAI(base_url="${base}/v1", api_key="${key}")\n${example[type]}`,
    anthropic: `from anthropic import Anthropic\n\nclient = Anthropic(base_url="${base}", api_key="${key}")\nreply = client.messages.create(\n    model="${model}",\n    max_tokens=1000,\n    messages=[{"role": "user", "content": "Hello"}],\n)\nprint(reply.content)`,
    curl: `curl ${base}/v1/chat/completions \\\n  -H "Authorization: Bearer ${key}" \\\n  -H "Content-Type: application/json" \\\n  -d '{"model": "${model}", "messages": [{"role": "user", "content": "Hello"}]}'`,
  };
  return (
    <Dialog wide title={plain ? `${name} is ready` : `Use ${name}`} onClose={onClose}>
      <div className="body">
        {plain ? <><p>Copy the key now. It is not shown again.</p><div className="secret"><code>{plain}</code><Copy text={plain} label="Copy key" /></div></> : <p>Put the key where it says YOUR_KEY. If you no longer have it, create a new one.</p>}
        <div className="heading"><Segments label="Tool" value={tool} onChange={setTool} options={tools.filter(([t]) => t !== 'plan' || plans.length > 0)} />
          {usable.length > 1 && <Select bare label="Model" value={model} onChange={setModel} options={usable.map((m) => [m.id, m.id])} />}</div>
        <Code>{text[tool]!}</Code>
        {tool === 'plan' && <p className="hint">Claude Code has to be signed in to your plan. If it isn’t, type <span className="mono">/login</span> in it once.</p>}
        {!state.settings.public_url && <p className="hint">The address is a guess from the one you use now. You can set the right one under <A to="/settings" onClick={onClose}>Settings</A>.</p>}
      </div>
      <footer><Button kind="main" onClick={onClose}>Done</Button></footer>
    </Dialog>
  );
}
