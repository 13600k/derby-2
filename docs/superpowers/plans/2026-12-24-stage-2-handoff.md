# Stage 2: Handoff Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task by task.

**Goal:** A conversation can change servers without starting over: its KV cache moves where that is possible, it is shortened when the next server is smaller, and it waits its turn fairly when servers are full.

**Architecture:** A new package `internal/handoff` holds cache moves and summaries. `route.Engine` calls it at two points: after a member is picked and before the request is sent, and after a reply is complete. Queueing lives in `route.State`, beside `pick`.

**Spec:** `docs/superpowers/specs/2026-12-23-derby-2-design.md`, "Moving a conversation between members".

## Global constraints

- A failed cache move, summary or queue fault never fails a request. The member reads the prompt again instead.
- The agent's own words are never changed in what the router stores or logs. A shortened conversation is announced in `x-derby2-shortened`.
- Prompts reach the disk only where the user switched it on. A saved KV cache contains the prompt, so the UI says so next to the switch.
- No new Go modules.

## Measured facts

- llama.cpp, slot save and restore between two servers: 1.1 s against 19.4 s for reading 4,455 tokens again. The file was 511 MB without a quantized cache.
- A Q4 server loads a Q8 server's file without an error. The router has to compare the servers itself.
- Measured on hightide after Task 1: a conversation of 2,690 tokens changes servers in 0.8 s instead of 13.4 s, also after the first server was killed. One copy takes about 160 MB.
- llama.cpp `--cache-disk` does not move a conversation: a second server on the same folder reused 0 of 3,023 tokens. Not used.

## Review focus

1. Two servers that look the same but differ in model file, quantization or build: never restore between them.
2. The shared folder fills up: stop at the limit, delete the oldest first, and keep serving.
3. A slot is taken by another conversation between a reply and its save: the save must not store the wrong conversation under this name.
4. A tool call and its result on either side of a summary's edge: keep them together.
5. An agent that hangs up while it waits in the queue: free its place at once.

## Tasks

### Task 1: Cache groups and llama.cpp moves

**Files:** create `internal/handoff/cache.go`, `cache_test.go`; modify `internal/store/config.go`, `internal/upstream/detect.go`, `internal/route/engine.go`, `internal/fakellm/fakellm.go` (slots API).

**Interfaces:** `store.Endpoint` gains `CacheGroup string` and `SaveEveryTurn bool`. `upstream.Print` is what two servers must share: `{ModelBytes, Params int64; Quant, Build, KV string}`. `(*Cache).Before(ctx, from, to *store.Endpoint, conversation string) Move` restores; `(*Cache).After(...)` saves. `Move{How string; MS int64; Tokens int}` goes into the attempt's record.

- [x] Tests against the fake server: a conversation that moves within a group is saved on the old server and restored on the new one before the request is sent; servers with different prints never exchange files; a crashed old server uses the last save when `SaveEveryTurn` is on, and otherwise reads again; a restore that fails or takes over 20 s is skipped and the request still succeeds; two conversations on one slot never swap files.
- [x] Implement, test with `-race`, commit.

### Task 2: Limits for the shared folder

**Changed while building.** The router was to delete old files itself. That needs access to the folder, the right permissions and a mount on every machine. The server says how large each file is that it writes, so the router now uses a fixed series of names and overwrites the oldest. It needs no access at all.

**Files:** create `internal/handoff/pool.go`, `pool_test.go`; modify `store/config.go` (`Settings.CacheGB`, 10 by default, per group).

- [x] Tests: the copies never take more than the limit; the oldest goes first; a conversation keeps its own file; a file that a server is reading stays; a conversation larger than the limit is not saved.
- [x] Implement, test, commit.

### Task 3: Shared stores for vLLM and SGLang

- [x] Tests: on failover, members of the same cache group come before others in the same order; the record says `shared` only when the reply reports cached tokens.
- [x] Implement, test, commit. Not testable for real without a GPU server; the report says so.

### Task 4: Fair queues

**Files:** create `internal/route/queue.go`, `queue_test.go`; modify `choose.go`, `engine.go`.

**Interfaces:** `(*State).join`, `leave` and `behind`. `Member.Room()` is `MaxConcurrent`, or the slot count llama.cpp reports. A request waits up to 10 minutes for room, but only if the model may hold requests at all.

- [x] Tests: main agents go before subagents; among equals, conversations take turns, so one agent with 20 requests can't hold up another with one; a subagent that has waited 60 s goes first; hanging up frees the place; revoking a key empties its places.
- [x] Implement, test, commit.

### Task 5: Summarising to fit, and the largest window

**Files:** create `internal/handoff/summary.go`, `summary_test.go`; modify `store/config.go` (`LogicalModel.Window`: `smallest`, the default, or `largest`), `caps/merge.go`, `route/engine.go`.

- [x] Tests: older turns are summarised in pieces that each fit; a tool call stays with its result; the latest turns stay word for word; the next turn reuses the summary; a larger member that returns gets the full original; with `smallest` the agent still gets its API's own "too long" error; a summary that fails gives that error too.
- [x] Implement, test, commit.

**Settled while building**
- Only `largest` shortens anything. With `smallest`, agents were told the smaller size and compact in time themselves.
- A conversation that is too long even for the largest member goes back to the agent as "too long". Otherwise it would stay on small members forever.
- The router first waits for a larger member, up to the model's hold time. A short wait loses nothing, a summary does.
- The member that will answer writes the summary. Up to 16 calls per request; each finished part is kept, so a repeated request goes on from there.
- Summaries hold what was said, so they stay in memory: never in the log or the database, gone after a restart or 24 hours.

### Task 6: Continuing a cut-off reply

- [x] Tests: text cut off midway continues on a member with the same print, and the agent sees one unbroken reply; a reply cut inside a tool call or on a different model ends in an error, as today; a second break ends in an error.
- [x] Implement, test, commit.

**Measured on hightide:** llama.cpp continues an assistant message that comes last, in all three APIs. While streaming it sends only the new part, and starts with the same token as an uninterrupted run. A whole reply repeats the part it was given, but the router always streams.

**Settled while building**
- Only servers in one cache group, and for llama.cpp only with the same print. vLLM and SGLang get `continue_final_message: true` and `add_generation_prompt: false`. Checked in their source on 2026-12-24: vLLM refuses a request with both set to true, SGLang has only the first. Not tried with real servers. Open: whether vLLM repeats the first half while streaming. Its `echo` setting, off by default, suggests not.
- Replies that could be continued are written by the router from the start instead of passed through, so both halves have the same IDs.
- Not continued: tool calls, unfinished reasoning, structured output, forced tool calls, log probabilities.
- If the second server breaks too, a third may go on. If nobody can, the agent gets the first error.

### Task 7: Web UI

- [ ] Endpoint: cache group, save every turn with its privacy note, folder use. Model: which window to advertise. Request: how the conversation moved and what it saved. Browser tests as in stage 1.

### Task 8: Deploy and drill

- [ ] On hightide with a shared folder: time a planned move and a crash with and without saved caches; two agents competing for one slot; a 20,000-token conversation moving to the 8,192-token server; a reply cut off and continued.
- [ ] Write `docs/stage-2-report.md`, commit, report.
