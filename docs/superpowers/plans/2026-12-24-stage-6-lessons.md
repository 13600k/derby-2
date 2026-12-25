# Stage 6: Lessons from derby, Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Agents keep a working, complete conversation on Ollama, LM Studio, Mistral, DeepSeek and strict templates, and the router sees how busy a server really is.

**Architecture:** Facts about local servers come from their own APIs into the member's reported facts. Rules a member insists on are names in the existing "learned" list, which the codecs ask about. Reasoning is remembered in `internal/session` and put into a private field of the Chat body before decoding, so the existing sealed-reasoning code carries it on. `pick` is split into `rank`, without side effects, and a reservation; load reports feed `rank`, and the preview calls it.

**Tech Stack:** Go 1.27, `encoding/json/v2`, React 19, TypeScript 7, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-24-stage-6-lessons-design.md`

## Global Constraints

- A request that needs no change passes byte for byte.
- Remembered reasoning: memory only, separate per API key, 6 hours since last use, 4,096 replies, 24 MB, switch in Settings, on by default. Never in logs, on disk or in prompt logs.
- Load: at most 0.5 s per request for all questions together, a report counts for 3 s, a failed question changes nothing.
- Loaded before not loaded only within the leading run of own servers; never past a paid member.
- First token from a full or loading server: the thinking limit (10 minutes) instead of 2 minutes.
- Test first. Commit after each task when `all.sh` passes. Push only to the backup on hightide.

## Review Focus

1. A very long conversation with `stop` on Ollama: refused as too long, never cut (task 2).
2. A member refuses a request because of reasoning the router put back, in whatever words: the same member is asked again without it, so remembering never breaks an agent that worked before (task 6).
3. Agents change their own history: arguments with other spaces or key order, trimmed text, `null` instead of an empty text, split tool calls. The reply is still found, or not used, but never the wrong one (task 6).
4. A load question that hangs, on every request: costs 0.5 s once, not each time (task 7).
5. The router's own requests, just begun or just ended, never count as "from elsewhere" (task 7).

---

### Task 1: What Ollama and LM Studio say (`internal/upstream/local.go`)

**Produces:** `func (c *Client) ollama(ctx, e, secret string, out []Found)` and `lmstudio(...)`, called by `Models`; they fill `Reported`, `Slots`, `Type` in place. `Kind.Cuts []dialect.Format`. `caps` key `reasoning_efforts` for llama.cpp, Ollama and LM Studio.

- [x] Tests with the recorded answers of the real Ollama (window 4,096 while the maximum is 40,960; `num_ctx` of an old version; `/api/ps` as the last resort; unknown when nothing says so), documented answers of LM Studio (loaded and not loaded, old `/api/v0`), and llama.cpp's `reasoning_effort_levels`.
- [x] A server that answers slowly or wrongly leaves the facts out and never hides the list. At most 8 questions at once.
- [x] `fill` keeps the last known window while a server doesn't tell it.
- [x] The model page warns about a window below 16,384 on Ollama and LM Studio and names the setting.

### Task 2: No silent cut (`internal/route/choose.go`, `shorten.go`)

**Produces:** `candidate.format` is Responses for a request with more bytes than the window has tokens, if the endpoint has that API, the member's format isn't fixed, and the request has no `stop` and no `Needs`. `(e *Engine) overflows(j, c) bool` refuses the rest as `TooLong` with code `context_length_exceeded`.

- [x] `fakellm` behaves like Ollama: Chat and Messages cut, Responses refuses in Ollama's words.
- [x] Tests: agents on all three APIs, streamed or not; short requests stay raw; with `stop`; without the Responses API; larger member takes over; `Window: largest` shortens; the characters-per-token average doesn't learn from a cut reply.
- [x] The real Ollama gives the same results.

### Task 3: Rules of strict members (`internal/dialect`, `internal/upstream/kinds.go`)

**Produces:** settings `tool_ids` (raw patch), `messages.order` (structural), next to `messages.system`. `editMessages(body, fn) ([]byte, error)` leaves untouched messages as they are. `nineID(id string) string`.

- [x] Tests: IDs that fit stay; call and result agree in raw, translated and rewritten requests; order rules for each refusal text; a 500 with a template's words is the request's fault and rests nobody; the first refusal costs one repeat, later requests none.

### Task 4: Replies with reasoning inside the text (`internal/dialect/chat.go`)

- [x] Tests: Mistral's list-shaped content, streamed and whole, in the decoder, the aggregator and earlier messages, and back in Mistral's own form. `<think>` at the start of an own server's reply, split anywhere across pieces; in the middle of a text it stays text.

### Task 5: Finding a reply again (`internal/session/recall.go`)

**Produces:** `func Before(req *dialect.Request) Trail`, `func (r *Recall) Restore(key string, trail Trail, req *dialect.Request) (remember func(*dialect.Response))`, `func (r *Recall) Prune(stays func(key string) bool)`, `func (r *Recall) Size() (replies, bytes int)`, `Thinking.Chars`.

- [x] Tests: review focus 3; same short answers, `call_0`, two keys; limits by number, bytes and age, whole conversations first; revoked key; race detector.

### Task 6: Putting it back (`internal/api/llm.go`, `internal/dialect/chat.go`, `internal/route`)

**Consumes:** task 5. It puts sealed reasoning into the decoded conversation, so nothing private is ever part of a body. **Produces:** `Block.Message int`, `EncodeOptions.Reads func(Origin) bool` and `Field string`, `dialect.PutReasoning` for requests that pass unchanged otherwise, `upstream.SameModel(a, b string) bool`, `Job.Remember func(*dialect.Response)`, `Settings.ForgetReasoning`, `Detail.Recalled int`, setting `messages.no_reasoning`.

- [x] `fakellm`: strict DeepSeek, and a Claude that checks signatures and their order.
- [x] Tests end to end for a Chat agent that drops reasoning: Claude, Responses, OpenRouter details, own servers in their own field, another server with the same model; an unknown reply in the middle; review focus 2; two refusals stop it; off in Settings; nothing in the log database or prompt log; nothing private reaches a member.
- [x] DeepSeek: note, then thinking off, then the next member.
- [x] Traffic and Settings show it.

### Task 7: Real load (`internal/upstream/load.go`, `internal/route/load.go`)

**Produces:** `type Load struct{ Running, Waiting, Slots int; Counted, Full bool; Loaded *bool }`, `func (c *Client) Load(ctx, e, model string) (Load, error)`, `(s *State) rank(j, all, skip) []*candidate`, `(e *Engine) look(ctx, j, all, skip)`, `Status.Others`, `Status.Loaded`.

- [x] Tests with recorded or documented answers of each server; sleeping llama.cpp isn't woken; review focus 4 and 5; full servers passed over, used when alone; loaded first only within the leading own servers; longer first-token limit; other model types unaffected.
- [x] The model page shows it.

### Task 8: Preview (`internal/route/decide.go`, `internal/admin/server.go`, `web/src/pages/decide.tsx`)

**Produces:** `POST /api/decide` → `{order: [{member, name, model, state, why, changes[]}]}`.

- [x] Tests: agrees with the real request in every case of `choose_test.go`; changes nothing in `State`; sends nothing to a model.
- [x] Page, reached from the model page; browser tests, phone size, light and dark, keyboard.

### Task 9: On hightide, and the end

- [ ] Drills: load made directly on a server, reasoning back in a tool loop, strict template. All earlier drills again.
- [ ] Real Ollama on the Mac through the router. README, `docs/stage-6-report.md`, backup.
