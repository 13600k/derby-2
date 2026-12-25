import type { Field, Request, Status } from './api';

const plain = new Intl.NumberFormat('en-US');
const short = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 });
export const num = (n: number) => plain.format(n);
export const compact = (n: number) => (Math.abs(n) < 10_000 ? plain.format(Math.round(n)) : short.format(n));
export const percent = (n: number) => `${Math.round(n * 100)}%`;
export const size = (n: number) => (n < 1e9 ? `${num(Math.round(n / 1e6))} MB` : `${(n / 1e9).toFixed(1)} GB`);
export const money = (n: number) => (n === 0 ? '$0' : n < 0.01 ? `$${n.toPrecision(2)}` : `$${n.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`);
export const ms = (n: number) => (n <= 0 ? '' : n < 1000 ? `${Math.round(n)} ms` : n < 60_000 ? `${(n / 1000).toFixed(1)} s` : `${Math.floor(n / 60_000)} min ${Math.round((n % 60_000) / 1000)} s`);
export const count = (n: number, one: string, many = one + 's') => `${num(n)} ${n === 1 ? one : many}`;

export function until(t: string, now: number) {
  const s = Math.max(0, Math.round((Date.parse(t) - now) / 1000));
  if (s < 3600) return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
  if (s < 86_400) return `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} min`;
  return count(Math.round(s / 86_400), 'day');
}
export function ago(t: string, now = Date.now()) {
  const s = Math.max(0, Math.round((now - Date.parse(t)) / 1000));
  if (s < 10) return 'just now';
  if (s < 60) return `${s} s ago`;
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86_400) return `${Math.floor(s / 3600)} h ago`;
  return new Date(t).toLocaleDateString(undefined, { day: 'numeric', month: 'short' });
}
export const clock = (t: string) => new Date(t).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit' });
export const moment = (t: string) => new Date(t).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });

export const reasons: Record<string, string> = {
  rate_limit: 'Rate limited', quota: 'Credit or quota used up', overloaded: 'Overloaded', auth: 'Key rejected', not_found: 'Model not found',
  unreachable: 'Can’t be reached', no_first_token: 'Too slow to start', stalled: 'Stopped midway', server_error: 'Server error',
  too_long: 'Conversation too long', policy: 'Refused by the provider', reasoning_rejected: 'Earlier reasoning refused',
  bad_request: 'Request not accepted', all_resting: 'No member available', denied: 'Agent’s key no longer valid', limited: 'Key limit reached',
  loop: 'Stopped, going in circles', agent_left: 'Agent hung up', vectors_differ: 'Different vectors',
  session_expired: 'Session ran out', member_lost: 'Member lost the video', cancelled: 'Stopped by the agent',
};
export const reason = (c: string) => reasons[c] ?? c;

export const formats: Record<string, string> = { chat: 'Chat Completions', responses: 'Responses', messages: 'Anthropic Messages', gemini: 'Gemini' };
export const services: Record<string, string> = {
  embeddings: 'Embeddings', rerank: 'Rerank', transcriptions: 'Transcriptions', translations: 'Audio translations', speech: 'Speech', images: 'Images', image_edits: 'Image edits',
  realtime: 'Realtime', videos: 'Videos', video_edits: 'Video edits', video_extensions: 'Video extensions',
};
export const apiName = (a: string) => formats[a] ?? services[a] ?? (a === 'completions' ? 'Completions' : a);

/** What a member turned out to want of a conversation. Everything else it refuses is the name of a setting. */
const rules: Record<string, string> = {
  tool_ids: 'Tool call IDs need exactly nine letters or digits, so others are replaced.',
  'tool_ids.plain': 'Tool call IDs may only be short and plain, so others are replaced.',
  'messages.system': 'Instructions are only allowed at the start, so later ones become marked user messages.',
  'messages.order': 'The user and the assistant have to take turns, so messages in a row are joined.',
  'messages.reasoning': 'It takes no earlier reasoning, so that is left out.',
  'messages.no_reasoning': 'It wants the reasoning of every earlier step. A short note stands in for what is missing.',
  'messages.notes': 'It takes no note in place of missing reasoning, so thinking is turned off then.',
};
/** Sorts what a member doesn't accept into names of settings and rules in words. */
export const adapted = (names: string[]) => ({ settings: names.filter((n) => !rules[n]), rules: names.flatMap((n) => rules[n] ?? []) });

/** What a model that is not a language model worked on, in words. */
export function work(r: Request): string {
  const u = r.detail.used ?? {};
  return [
    u.texts && count(u.texts, 'text'), u.documents && count(u.documents, 'document'), u.seconds && `${ms(u.seconds * 1000)} of ${r.api.startsWith('video') ? 'video' : 'audio'}`,
    u.characters && count(u.characters, 'character'), u.images && count(u.images, 'picture'),
  ].filter(Boolean).join(', ');
}
export const sources: Record<string, string> = { catalog: 'models.dev', reported: 'the endpoint', tested: 'a live test', override: 'your own value' };

export function show(f: Field, v: unknown): string {
  if (v === undefined || v === null) return 'unknown';
  if (typeof v === 'boolean') return v ? 'yes' : 'no';
  if (Array.isArray(v)) return v.length ? v.join(', ') : 'none';
  if (typeof v === 'object' && 'min' in v && 'max' in v) return v.min === v.max ? String(v.min) : `${v.min} to ${v.max}`;
  if (typeof v === 'number') return f.kind === 'int' ? num(v) : String(v);
  return String(v);
}

/** One line on why a member is not serving, without its countdown. */
export const trouble = (s: Status) => (s.state === 'off' && !s.class ? 'Switched off' : s.state === 'testing' && !s.class ? 'Checking' : reason(s.class));
