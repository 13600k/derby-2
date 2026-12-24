# Stage 1: LLM Core Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** One container that agents call with Responses, Messages or Chat Completions, which spreads each logical model over several endpoints, survives their failures, and is configured in a web UI.

**Architecture:** Each API format has a codec that converts to and from one internal format (`dialect.Request`, `dialect.Event`). The router picks a member, forwards the body untouched when formats match or re-encoded when they don't, and reads the reply through the member's stream decoder either way, so timers, usage and guards work the same for both. Config lives in SQLite and is served from an immutable in-memory snapshot, so a database fault cannot stop requests.

**Tech Stack:** Go 1.27 (`net/http`, `encoding/json/v2`), `modernc.org/sqlite`, `golang.org/x/crypto` (Argon2id). React 19, TypeScript, Vite. No other Go dependencies in this stage.

**Spec:** `docs/superpowers/specs/2026-12-23-derby-2-design.md`

> **Finished on 2026-12-23.** The code moved on from some interfaces written here, mainly `Codec` in Task 2 and the types in Tasks 8 to 10. Where they differ, the code is right. Results are in `docs/stage-1-report.md`.

## Global Constraints

- Module path `github.com/13600k/derby-2`. Binary and container `derby2`. Response and request headers start with `x-derby2-`.
- Agents on port 8420, admin UI and API on port 8421.
- Timer defaults: connect 5 s, first token 2 min, silent thinking 10 min, gap between tokens 60 s. Provider pings are not tokens.
- Hold when every member is resting: up to 30 s.
- Loop flag: the same tool call with the same result 4 times. Default action: flag only.
- Prompts are never stored unless a key has prompt logging on, or a Responses client asks for a stored reply (encrypted, 7 days, can be turned off).
- Refusals are returned as they are, logged, and never count against a member. A marked refusal stays marked after translation.
- Unknown capability means not advertised. Smallest limit wins.
- An agent's credentials are never forwarded. Provider credentials never appear in logs, errors, exports or API replies.
- Nothing belonging to `derby` is opened. On hightide: only `~/derby2`, `derby2-*`, no sudo.

## Review Focus

1. **The agent hangs up mid-reply.** The member's request is cancelled at once and the member is not marked as failing. (Task 9)
2. **A member answers 200 and then sends an error as its first stream event.** Nothing reached the agent, so the next member takes over. (Task 9)
3. **A tool call has no arguments, no ID, or a duplicate ID.** The agent still gets valid JSON (`{}`) and a unique ID that is the same every time that turn is translated. (Tasks 3, 5)
4. **`retry-after` is an HTTP date, negative, or a week long.** It is parsed, floored at 1 s, and shown in the UI instead of silently parking a member forever. (Task 6)
5. **The router restarts while agents are working.** Rest states and conversation placement survive, so warm caches and cooldowns are kept. (Task 9)

## Cache move check (done 2026-12-23, hightide)

Two llama.cpp servers with the same Qwen3 0.6B Q8 file and a shared `--slot-save-path` folder:

- Saving on A and restoring on B worked: 4,450 of 4,477 prompt tokens reused, 1.1 s instead of 19.4 s for the first read.
- **A Q4 server also loaded the Q8 cache, with no error.** llama.cpp does not check, so stage 2 must compare model file, quantization and build before moving a cache.
- The file was 511 MB for 4,455 tokens and owned by root. Stage 2 needs a size limit and a clean-up path.
- An oversized request returns HTTP 400 with type `exceed_context_size_error`, `n_prompt_tokens` and `n_ctx`.

---

### Task 1: Internal format and stream plumbing

**Files:** Create `go.mod`, `internal/dialect/types.go`, `internal/dialect/sse.go`, `internal/dialect/jsonx.go`; tests beside each.

**Interfaces — produces:**
- `type Format string` with `Chat, Responses, Messages, Gemini`
- `type Request struct` (System, Turns, Tools, ToolChoice, ParallelTools, MaxTokens, sampling fields, Stop, Reasoning, Output, Stream, Store, PreviousID, CacheKey), `Turn{Role, Blocks}`, `Block{Kind, Text, Media, Call, Result, Thinking, Cache}`
- `type Event struct{Kind EventKind; Index int; Block *Block; Delta string; Usage *Usage; Stop *Stop; Err *APIError}`
- `type Response struct{ID, Model string; Blocks []Block; Stop Stop; Usage Usage}`, `func Collect([]Event) *Response`
- `func NewSSEReader(r io.Reader, maxLine int) *SSEReader`, `Next() (SSE, error)`; `SSE{Event, Data, Raw}`
- `func ReplaceModel(body []byte, model string) ([]byte, error)`, `func EditTop(body []byte, set map[string]any, drop []string) ([]byte, error)`, `func CheckDepth(body []byte, max int) error`

- [x] Tests: `ReplaceModel` leaves every other byte identical, including key order, spacing, escapes and a nested `"model"` key; duplicate top-level `model` keys are rejected. SSE reader handles `\r\n`, multi-line data, comments, a UTF-8 character split across reads, and returns `ErrLineTooLong` past the limit. `CheckDepth` rejects 200 levels at a limit of 128.
- [x] Implement, run `go test ./internal/dialect`, commit.

### Task 2: Messages codec

**Files:** Create `internal/dialect/messages.go`, `internal/dialect/codec.go`, `internal/dialect/testdata/messages/*`.

**Interfaces — produces:** every codec satisfies
```go
type Codec interface {
    Format() Format
    DecodeRequest(body []byte) (*Request, error)
    EncodeRequest(r *Request, o EncodeOptions) (body []byte, dropped []string, err error)
    NewDecoder() StreamDecoder                 // Decode(SSE) ([]Event, error)
    NewEncoder(m ReplyMeta) StreamEncoder      // Encode(Event) []byte
    DecodeResponse(body []byte) (*Response, error)
    EncodeResponse(r *Response, m ReplyMeta) []byte
    EncodeError(e *APIError) (status int, body []byte)
    EncodeStreamError(e *APIError) []byte
}
```
- `EncodeOptions{Model string; Accepts func(field string) bool; MaxOutput int; Opener *Sealer}`

- [x] Tests: decode covers string and block content, `cache_control`, images, documents, `tool_use`, `tool_result` with errors and images, `thinking`, `redacted_thinking`, and mid-conversation `system`. Streams with thinking, parallel tools and `stop_reason: "refusal"` after a full `tool_use` decode to `Stop{Reason: StopRefusal}`. Encoding the same request twice is byte-identical, and appending a turn leaves the earlier bytes unchanged.
- [x] Implement, test, commit.

### Task 3: Chat codec

**Files:** Create `internal/dialect/chat.go`, `internal/dialect/testdata/chat/*`.

- [x] Tests: as Task 2, plus `reasoning_content` and `reasoning` deltas become thinking; tool calls missing an ID get `call_` plus a hash of turn position, name and arguments; empty arguments become `{}`; `finish_reason: "content_filter"` and `message.refusal` decode to `StopRefusal`; usage arriving in a final empty-choices chunk is kept; `[DONE]` ends the stream.
- [x] Implement, test, commit.

### Task 4: Responses codec

**Files:** Create `internal/dialect/responses.go`, `internal/dialect/testdata/responses/*`.

- [x] Tests: string and item input; `function_call`, `function_call_output`, `custom_tool_call` and its output, `reasoning` items with `encrypted_content`. A freeform tool becomes a function with one string field `input` for members without freeform support, and its call comes back as `custom_tool_call`. The encoder emits `response.created`, item and content-part events with increasing `sequence_number`, and ends with `response.completed`, `response.incomplete` or `response.failed`.
- [x] Implement, test, commit.

### Task 5: Gemini members, sealed reasoning, cross-format checks

**Files:** Create `internal/dialect/gemini.go` (request encode and stream decode only), `internal/dialect/seal.go`, `internal/dialect/cross_test.go`.

**Interfaces — produces:** `NewSealer(key [32]byte) *Sealer`; `Seal(Origin, blob string) string`; `Open(s string) (Origin, string, bool)`; `Origin{Format, Endpoint, Model string}`.

- [x] Read Google's current `generateContent` docs first (thought signatures, function call IDs, quota error details).
- [x] Tests: for every client format × member format, a conversation with system text, two parallel tool calls, results, an image and reasoning keeps its meaning after a round trip. Encoding is deterministic. A refusal after a tool call is still marked as a refusal in every client format. A tampered sealed value fails to open and its reasoning is dropped. Reasoning from another endpoint or model is dropped, not sent.
- [x] Implement, test, commit.

### Task 6: Failure classification

**Files:** Create `internal/dialect/errors.go`.

**Interfaces — produces:** `type Class string` with `RateLimit, Quota, Overloaded, Auth, NotFound, Unreachable, FirstToken, Stalled, TooLong, Policy, BadRequest, Server, Resting`; `APIError{Class, Status, Type, Code, Message, RetryAfter, ShouldRetry, ResetAt}`; `Classify(f Format, status int, h http.Header, body []byte) *APIError`; `(Class) FailOver() bool`.

- [x] Table test with one row per documented case: OpenAI `rate_limit_exceeded`, `slow_down`, `credit_balance_exhausted`, `billing_not_active`, `organization_spend_limit_exceeded`, `project_spend_limit_exceeded`, `api_key_spend_limit_exceeded`, `organization_usage_limit_exceeded`, type `insufficient_quota`, `server_is_overloaded`, `context_length_exceeded`, `invalid_prompt`; Anthropic 402, 429 with `enforced_spend_limit_reached`, 429 with `anthropic-ratelimit-unified-*` reset, 400 "credit balance is too low", 400 "prompt is too long", 529, 413; Google per-minute and per-day `RESOURCE_EXHAUSTED`; llama.cpp 503 "Loading model" and its context error; HTML 502 pages; `retry-after` as seconds, date, negative and one week; `retry-after-ms`.
- [x] Implement, test, commit.

### Task 7: Capabilities and the models list

**Files:** Create `internal/caps/fields.go`, `internal/caps/merge.go`, `internal/caps/listing.go`, `internal/caps/modelsdev.go`.

**Interfaces — produces:** `Field{Key, Label, Group, Kind, Rule}`, `var Fields []Field`; `Value{V any; Source Source}` with sources `override > tested > reported > catalog`; `type Set map[string]Value`; `Overlay(sets ...Set) Set`; `Merge(members []Named) Merged` where `Merged{Values map[string]any; LimitedBy map[string][]string; Unknown map[string][]string}`; `Listing(models []Entry) []byte`, `One(Entry) []byte`, `CodexCatalog([]Entry) []byte`.

- [x] Read `ModelInfo` in openai/codex for the catalog's exact fields.
- [x] Tests: one member without images removes `image` for all and is named in `LimitedBy`; smallest context wins; a fact unknown for one member is not advertised; an override beats a test result; prices give a range; the listing parses as both an OpenAI and an Anthropic model list, with every Anthropic capability key present.
- [x] Implement, test, commit.

### Task 8: Storage, secrets, keys, and the fake server

**Files:** Create `internal/store/{store,schema,secrets,config,keys}.go`, `cmd/fakellm/main.go`, `internal/fakellm/fakellm.go`.

**Interfaces — produces:**
- `Open(dir string, master []byte) (*Store, error)`; `Snapshot() *Config` (immutable, never blocks); `Update(func(*Config) error) error` (validates, writes, then swaps)
- `Config{Endpoints, Models, Keys, Settings}`, `Endpoint`, `LogicalModel{Placement, Stickiness, Hold, Members}`, `Member{ID, EndpointID, Model, Enabled, Weight, MaxConcurrent, Timers, Caps, Override}`, `APIKey{ID, Name, Hash, Hint, Models, RPM, SpendPerDay, MaxConversations, ExpiresAt, RevokedAt, LogPrompts, Loop}`
- `NewKey() (plain string, k APIKey)`: `d2_` plus 32 random bytes, stored as SHA-256
- `fakellm.New(fakellm.Options) http.Handler`: speaks all four formats; the model name selects behaviour (`ok`, `rate-limit`, `quota`, `overloaded`, `auth`, `slow-first`, `stall`, `cut`, `error-first`, `too-long`, `refuse-after-tool`, `echo-tools`) and `/_control` changes it live

- [x] Tests: secrets are unreadable in the raw database file; a wrong master key fails with a clear error; an invalid update leaves the old snapshot in place; closing the database underneath leaves `Snapshot` working.
- [x] Implement, test, commit.

### Task 9: Members and routing

**Files:** Create `internal/upstream/{client,auth,detect,probe,fetch}.go`, `internal/session/identity.go`, `internal/route/{state,affinity,choose,engine}.go`.

**Interfaces — produces:**
- `upstream.Client.Open(ctx, Endpoint, Member, format, body, hdr) (*Stream, *APIError)`; `Detect(ctx, baseURL, secret) (Detected, error)`; `Probe(ctx, Endpoint, Member) (caps.Set, error)`; `FetchPublic(ctx, url, max) (mime string, data []byte, err error)`
- `session.Identify(h http.Header, keyID string, r *dialect.Request) Identity{Session, Agent, Parent, Client string; Main bool}`; `session.Chain(r) []Hash` (one per turn boundary, ignoring cache markers)
- `route.Engine.Serve(ctx, Job) Result`: runs the attempt loop and writes to a `Sink`; `route.State` with `Rest(member, class, until)`, `Status(member)`, `Save`/`Load`

- [x] Tests against `fakellm`, one per failure-table row, asserting which member answered, what the agent saw, and the member's rest state. Also: a conversation stays on its member while the cache is warm and returns to the first choice once cold; two subagents with the same system prompt and tools start on the same member; spill-over at the concurrency limit; holding until a member returns within 30 s, with keep-alives sent; a retryable error with `retry-after` when it won't; no failover after bytes reached the agent; plus Review Focus 1, 2 and 5.
- [x] `FetchPublic` tests: loopback, private, link-local, CGNAT and IPv4-mapped IPv6 addresses are refused, also after a redirect and when DNS changes between check and connect.
- [x] Implement, test with `-race`, commit.

### Task 10: Loop guards and records

**Files:** Create `internal/guard/{loops,limits}.go`, `internal/obs/{record,metrics,live,otlp}.go`.

**Interfaces — produces:** `guard.Loops(r *dialect.Request) *Finding{Kind, Tool, Count}`; `guard.Note(r, f)` appends text to the last user turn only; `guard.Limiter.Admit(key, identity) (release func(), *APIError)`; `obs.Recorder.Record(Request)` never blocks; `Live() <-chan`; `WriteMetrics(io.Writer)`.

- [x] Tests: 3 identical call-and-result pairs pass and 4 flag; the same call with changing results does not flag; an A-B-A-B cycle flags; a note never changes earlier turns; a full or failing database drops records but never delays a request.
- [x] Implement, test, commit.

### Task 11: Agent-facing server

**Files:** Create `internal/api/{server,llm,models,stored,errors}.go`, `cmd/derby2/main.go`.

- [x] Tests over HTTP: all three APIs, streaming and not; `count_tokens`; `previous_response_id` works on a different member and returns `previous_response_not_found` for another key; key accepted as Bearer or `x-api-key`; revoking a key ends two open streams; unknown model lists the available ones; oversized and deeply nested bodies are refused; no provider secret or agent credential appears in any forwarded header, error or log; the reply carries `x-derby2-request-id`, `-member`, `-attempts` and `-dropped`.
- [x] Implement, test, commit.

### Task 12: Admin server

**Files:** Create `internal/admin/{server,auth,handlers,live}.go`.

- [x] Tests: the setup code works once; wrong passwords are slowed; every write needs a session, a matching Origin and an allowed Host; secrets come back only as a hint; adding an endpoint runs detection; capability preview without a member; export has no secrets and imports cleanly; every change is in the audit log.
- [x] Implement, test, commit.

### Task 13: Web UI

**Files:** Create `web/` (Vite app) and `web/embed.go`.

- [x] Load the design skills, then build: setup and sign-in, Overview, logical model page with the capability table and preview, Endpoints, Traffic, Guards, Keys, Settings.
- [x] Check with Playwright: first-run setup to a working key; screenshots at 1440 and 390 px in light and dark; keyboard-only pass; no console errors; strict CSP holds.
- [x] Commit.

### Task 14: Container, deployment and drills

**Files:** Create `deploy/{Dockerfile,compose.yml,compose.testrig.yml,deploy.sh}`, `README.md`, `scripts/drill/*`.

- [x] Fuzz the SSE reader and each request decoder for 60 s; run `govulncheck` and an image scan.
- [x] Deploy to hightide with three llama.cpp servers and run all seven checks in the spec's Verification section. Record real output in `docs/stage-1-report.md`, including anything that failed.
- [x] Commit.
