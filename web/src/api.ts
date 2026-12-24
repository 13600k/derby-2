import { useQuery, useQueryClient, QueryClient } from '@tanstack/react-query';
import { useCallback, useRef, useState } from 'react';

export type Format = 'chat' | 'responses' | 'messages' | 'gemini';
export type Fact = { v: unknown; source: 'catalog' | 'reported' | 'tested' | 'override' };
export type Facts = Record<string, Fact>;

export type Endpoint = {
  id: string; name: string; kind: string; base_url: string; formats: Format[]; auth: string;
  secret_hint: string; headers: Record<string, string>; enabled: boolean; tested: boolean; cache_group: string; save_every_turn: boolean;
};
/** Whether it is a Claude plan, which Claude Code uses with its own login. */
export const isPlan = (e?: Endpoint) => e?.auth === 'agent';
export type Timers = { connect: number; first_token: number; thinking: number; gap: number };
export type Member = {
  id: string; endpoint_id: string; model: string; enabled: boolean; max_concurrent: number; slots: number; format: Format | '';
  timers: Timers; rejects: string[]; catalog: Facts; reported: Facts; tested: Facts; override: Facts;
};
export type Model = {
  id: string; aliases: string[]; name: string; description: string; placement: string; stickiness: string;
  hold_seconds: number; window: '' | 'smallest' | 'largest'; members: Member[]; created: string;
};
export type Limits = {
  models: string[]; requests_per_minute: number; spend_per_day: number; tokens_per_day: number;
  conversations: number; requests_per_session: number; spend_per_session: number;
};
export type Key = {
  id: string; name: string; hint: string; created: string; expires: string | null; revoked: string | null;
  limits: Limits; loop: 'flag' | 'note' | 'stop'; log_prompts: boolean;
  spend_today: number; tokens_today: number; running: number;
};
export type Settings = {
  public_url: string; allowed_hosts: string[]; store_replies: boolean; reply_days: number; log_days: number;
  fetch_directory: boolean; otlp_endpoint: string; metrics_public: boolean; cache_gb: number;
};
export type Status = {
  state: 'ready' | 'resting' | 'testing' | 'off'; class: string; message: string; since: string | null;
  until: string | null; reset_at: string | null; active: number; waiting: number; conversations: number; first_token_ms: number;
  tokens_per_second: number; cache_hit_rate: number; success_rate: number; measured: boolean; learned: string[];
};
export type Field = {
  key: string; label: string; group: string; kind: 'bool' | 'int' | 'number' | 'list' | 'text'; rule: string; options?: string[];
};
export type Kind = { id: string; name: string; base_url: string; formats: Format[]; auth: string; own: boolean };
export type View = {
  values: Record<string, unknown>; limited_by: Record<string, string[]>; unknown: Record<string, string[]>; ready: number;
};
export type State = {
  version: string; started: string; now: string; endpoints: Endpoint[]; models: Model[]; keys: Key[]; settings: Settings;
  status: Record<string, Status>; merged: Record<string, View>; fields: Field[]; kinds: Kind[]; timers: Timers; lost_records: number;
  cache: Record<string, { files: number; bytes: number; kinds: number }>;
};
export type Attempt = {
  member: string; endpoint: string; name: string; model: string; api: string; start: string; first_token_ms: number;
  duration_ms: number; status: number; class: string; message: string; resumed?: boolean;
  cache?: { how: 'moved' | 'restored' | 'shared' | 'failed'; tokens: number; ms: number };
  shortened?: { turns: number; parts: number; duration_ms: number; tokens: number };
};
export type Request = {
  id: string; at: string; key_id: string; model: string; api: string; session: string; agent: string; parent: string;
  client: string; member: string; status: number; class: string; stop: string; duration_ms: number; first_token_ms: number;
  input: number; cache_read: number; cache_write: number; output: number; reasoning: number; cost: number; tries: number;
  flags: string[];
  detail: { attempts: Attempt[]; dropped: string[]; message: string; waited_ms: number; loop: { kind: string; tool: string; count: number } | null };
};
export type Session = {
  id: string; key_id: string; client: string; model: string; first: string; last: string; requests: number; agents: number;
  failed: number; moved: number; flagged: number; members: string[]; input: number; cache_read: number; output: number; cost: number;
};
export type Bucket = { at: string; requests: number; failed: number; moved: number; input: number; cache_read: number; output: number; cost: number };
export type Found = { id: string; name: string; reported: Facts; rejects: string[] };
export type Detected = { kind: string; base_url: string; auth: string; formats: Format[]; models: Found[] };
export type Test = { name: string; result: 'yes' | 'no' | 'unclear'; detail: string };

export class Refused extends Error {
  constructor(public status: number, message: string) { super(message); }
}

export async function call<T = unknown>(method: string, path: string, body?: unknown): Promise<T> {
  let res: Response;
  try {
    res = await fetch('/api' + path, {
      method,
      headers: body === undefined ? {} : { 'content-type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch {
    throw new Refused(0, 'The router can’t be reached. Check that it is running.');
  }
  const v = await res.json().catch(() => ({}));
  if (!res.ok) throw new Refused(res.status, v?.error ?? `The router answered with status ${res.status}.`);
  return v as T;
}

export const client = new QueryClient({
  defaultOptions: { queries: { retry: (n, e) => n < 2 && !(e instanceof Refused && e.status >= 400 && e.status < 500), staleTime: 2000 } },
});

export const get = <T,>(path: string) => () => call<T>('GET', path);
export const useSession = () => useQuery({ queryKey: ['session'], queryFn: get<{ signed_in: boolean; needs_setup: boolean; version: string }>('/session') });
export const useRouter = () => useQuery({ queryKey: ['state'], queryFn: get<State>('/state'), refetchInterval: 30_000 });

/** Runs one change at a time, keeps its error for display, and reloads what the page shows. */
export function useAction() {
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const run = useCallback(async <T,>(fn: () => Promise<T>): Promise<T | undefined> => {
    setBusy(true);
    setError('');
    try {
      const v = await fn();
      await qc.invalidateQueries({ queryKey: ['state'] });
      return v;
    } catch (e) {
      if (e instanceof Refused && e.status === 401) void qc.invalidateQueries({ queryKey: ['session'] });
      setError(e instanceof Error ? e.message : String(e));
      return undefined;
    } finally {
      setBusy(false);
    }
  }, [qc]);
  return { busy, error, setError, run };
}

/**
 * For settings that are saved as soon as they are changed. A change shows at once.
 * Saves go out one after the other, each with everything changed so far, so that
 * quick changes can't undo each other.
 */
export function useChanges<T extends object>(saved: T | undefined, send: (v: T) => Promise<unknown>) {
  const { busy, error, run } = useAction();
  const [draft, setDraft] = useState<Partial<T>>({});
  const now = useRef({ saved, send, draft, count: 0, saving: false });
  now.current.saved = saved;
  now.current.send = send;
  const change = async (c: Partial<T>) => {
    const s = now.current;
    s.count++;
    setDraft(s.draft = { ...s.draft, ...c });
    if (s.saving) return; // the loop below picks it up
    s.saving = true;
    for (let sent = 0, ok = true; ok && sent !== s.count;) {
      sent = s.count;
      ok = await run(async () => { await s.send({ ...s.saved!, ...s.draft }); return true; }) ?? false;
    }
    await new Promise((r) => setTimeout(r)); // until the page has what was saved, or the old value would flash up
    s.saving = false;
    setDraft(s.draft = {});
  };
  return { value: saved && { ...saved, ...draft }, change, busy, error };
}

const layers = ['catalog', 'reported', 'tested', 'override'] as const;
/** What is known about a member, the strongest source winning. */
export const known = (m: Member): Facts => Object.assign({}, ...layers.map((l) => m[l] ?? {}));
export const enc = encodeURIComponent;
export const memberName = (s: State, id: string) => {
  for (const m of s.models) for (const x of m.members) if (x.id === id) return s.endpoints.find((e) => e.id === x.endpoint_id);
  return undefined;
};
