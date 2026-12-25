# derby-2 stage 6: lessons from derby

## Context

This stage brings over what the older `derby` project knows about models and servers, with three extras: remember reasoning, see real server load, and preview a decision. derby itself stays as it is.

Comparing the two showed five gaps. They were found by reading, so each fix starts with a test that shows the problem.

| Gap in derby-2 | What happens today |
|---|---|
| **Ollama cuts long conversations** | On the API derby-2 uses for Ollama, a prompt that is too long loses its oldest messages without any error. Ollama's [default window](https://docs.ollama.com/context-length.md) is only 4k tokens on GPUs below 24 GB, and derby-2 doesn't read it. derby probably has the same problem. |
| **Reasoning gets lost** | Many agents on the Chat Completions API don't send the model's reasoning back. In a tool loop, DeepSeek then [answers with an error](https://api-docs.deepseek.com/guides/thinking_mode). Claude goes on without it, and some Claude models [turn thinking off](https://platform.claude.com/docs/en/build-with-claude/extended-thinking/troubleshooting) for that step. |
| **Mistral has rules of its own** | It refuses [tool call IDs](https://github.com/vercel/ai/issues/11802) made by other models, and a user message [right after a tool result](https://github.com/zed-industries/zed/commit/b8c1b54f9eaf78d3bcf073f6495cfaeb8b3bf2b4). Its replies with reasoning lose their text when derby-2 translates them. |
| **Newer Qwen models want the system message first** | Some agents also send one in the middle, and the model's template [refuses that](https://github.com/anomalyco/opencode/issues/17638). derby-2 passes the error on, or rests a healthy server if the error comes as a 500. |
| **Other people's load is invisible** | The router counts only its own requests. It can pick a server that others have filled, or one that has to load the model first. |

## What a real Ollama showed

Version 0.40.26 with `qwen3:0.6b` and a window of 4,096 tokens, on 2026-12-24. The first message held a code word, and the conversation was 8,300 tokens long.

| API | Answer |
|---|---|
| Chat Completions | 200, and the code word was gone. The log says `truncating input messages which exceed context length`, 58 messages. |
| Messages | The same, although the documentation says it refuses. |
| Responses | 400, `request (8300 tokens) exceeds the available context size (4096 tokens), try increasing it` |

- So only the Responses API is safe, for agents on Messages too. It ignores `stop`, which Chat obeys. A forced tool call is ignored by both.
- `/api/show` has a field `serving_context_length`: the window a request through `/v1` gets, whether or not the model is loaded, and never more than the model's maximum. `/api/ps` can show another one, when someone loaded the model with their own `num_ctx`. The next request through `/v1` then loads it again.
- Reasoning is read back from `reasoning` in Chat (not from `reasoning_content` or `thinking`), from `summary` in Responses and from `thinking` in Messages, and only in a tool loop that is still open.
- All three APIs share one prompt cache, so changing between them costs nothing.
- A second request waits in a queue without a sign of life until the first is done.

## What changes

### 1. Ollama and LM Studio
- The router asks them what each model can do: tools, images, reasoning and its levels. The context window is the one the server has really set aside, never the model's maximum.
- A conversation that might not fit goes to Ollama through its Responses API, which refuses instead of cutting. If that isn't possible (an old version, or a request with `stop`), the router refuses in time itself. The agent then compacts, or a larger member takes over.
- The web UI warns when a server gives a model a very small window, and names the setting that raises it.
- llama.cpp's reasoning levels are read too, so a level the model refuses is never sent.

### 2. Members with stricter rules
- **Tool call IDs:** for Mistral, IDs that don't fit become nine characters derived from the original, so a call and its result still match.
- **Message order:** a late system message becomes marked user text, user messages in a row are joined, and a blank assistant message goes between a tool result and a user message. The router learns each rule from the first refusal, as it already does for settings. Other members see no change.
- **Template errors** count as the request's fault, so they never rest a server.
- Mistral's replies with reasoning are read completely and sent back whole. A `<think>` section at the start of a reply from your own servers counts as reasoning when translated.

### 3. Remember reasoning
- For agents on Chat Completions, the only one of the three APIs without a standard place for it. On the other two, agents already carry it.
- **Kept in memory only:** never on disk or in logs, separate for each API key, for 6 hours after the last use, at most 24 MB. A restart or revoking the key deletes it. You can turn it off in Settings.
- **Goes only where it can be read:** signed or encrypted reasoning returns to the endpoint that wrote it. Plain text may also go to another server of yours, or DeepSeek, running the same model.
- If a provider refuses it twice in a conversation, the router stops sending it there.
- **DeepSeek, when another model wrote the earlier steps:** the router puts in a short note. If that is refused too, it turns thinking off for the request. DeepSeek's docs don't say what works here.
- Traffic shows how many earlier answers got their reasoning back.

### 4. Real server load
- Just before a request would go to one of your servers, the router asks how busy it is, and waits at most half a second. It doesn't ask all the time, because that would keep an idle llama.cpp server from [going to sleep](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md#sleeping-on-idle).
- llama.cpp, vLLM and SGLang report running requests. Ollama and LM Studio only say what is loaded.
- **Filled by others means full:** the request goes to another member that is free, even if the conversation has to move. If nobody else can answer, it still goes there.
- **Loaded before not loaded,** but only among your own servers at the front of the order. A paid member never jumps ahead because of this, a mistake derby once made.
- A server that is busy or loading gets up to 10 minutes for its first token instead of 2. A failed question never counts against it.
- The model's page shows "3 from elsewhere" and "Not loaded".

### 5. Preview a decision
A page reached from each model. It uses the same code that places real requests, so the two can't disagree. No model gets a request; your own servers are only asked for their load. (Sample data)

```
Who would answer?                                                      coder
 API  [Messages]   Conversation  [new]   Size  [60,000] tokens
 Uses [x] tools  [ ] images  [ ] fixed JSON format     Reasoning [high]

 1  Mac mini, llama.cpp   would get it      the first in your order that is free
 2  DeepSeek key          next, if that fails
                          changes: translated to Chat Completions
 -  GPU box, vLLM         full              4 of 4 running, 3 from elsewhere
 -  OpenRouter            resting           rate limited, back in 0:42
```

**Choices**
- Reasoning is remembered unless you turn it off.
- A conversation leaves a server that others have filled. The next member has to read it again, which costs time, or money if that member is a paid one. Waiting could take much longer.

## Not included
- **How derby uses the Claude and ChatGPT plans,** and its requests that keep a plan's cache warm. A plan's login only serves its provider's own client here.
- **Routing by quality and ChatGPT sign-in.**
- **How much of a Claude plan's 5-hour and weekly limits is used.**

## Order of work
On a new branch, `stage-6-lessons`, in this session. I save this design under `docs/superpowers/specs/`, write the task list under `docs/superpowers/plans/`, then build test-first:
1. Check on a real Ollama which APIs cut silently. Done, see above.
2. Parts 1 to 5 in this order, with commits for each.
3. Deploy, run the drills, write `docs/stage-6-report.md`, update the README, back up to hightide.

## Verification
- **Fake servers that behave like the real ones:** an Ollama that cuts silently, LM Studio, vLLM and SGLang load reports, a strict Mistral, a strict DeepSeek, and a template that wants the system message first.
- **Tests that must hold:**
  - A request that needs no change still passes through byte for byte.
  - Two conversations with the same short answer, or with IDs like `call_0`, never get each other's reasoning. Neither do two API keys.
  - The router's own marks never reach a member.
  - The preview names the member that the real request then gets.
- **Everything:** `go test -race ./...`, all browser tests, `govulncheck`, `npm audit`, and the full set of drills.
- **On hightide:** load made directly on llama-a sends a new conversation to llama-b. llama-c's own record of its last prompt shows the reasoning back in a tool loop. A llama.cpp server with a strict template takes a late system message.
- **On the Mac with a real Ollama:** a too long conversation gives an error, the window is right after loading, and a tool loop with reasoning works.
- **Web UI:** the new page at desktop and phone size, light and dark, and by keyboard alone.

**Can't be tested live:** vLLM, SGLang, LM Studio, Mistral, DeepSeek and OpenRouter. Those parts come from documentation and bug reports, and the report will say so.

## Build notes
**Files:** new `internal/upstream/local.go` (Ollama, LM Studio), `internal/upstream/load.go`, `internal/route/load.go`, `internal/session/recall.go`, `web/src/pages/decide.tsx`. Changed `internal/upstream/{detect,kinds}.go`, `internal/dialect/{chat,codec,names,errors,size}.go`, `internal/route/{choose,prepare,engine,relay,talk,state}.go`, `internal/api/llm.go`, `internal/admin/{server,catalog}.go`, `internal/fakellm`, `web/src/pages/{models,settings,traffic}.tsx`.

**Reuse:** `Learn` and `Accepts` for learned rules, the `structural` list for rewriting a request, `Sealer` for reasoning, `StripReasoning` with `EditTop` for patching raw requests, `rootOf` and `get` for asking servers, `Told` and `Condition` in the UI.

- **Ollama:** `/api/show` for abilities and the window (`serving_context_length`, else `num_ctx`, else `/api/ps`). `fill` keeps the last known window while it is unknown. `candidates` switches the API when the request has more bytes than the window has tokens, since a token is at least a byte.
- **LM Studio:** `/api/v1/models`, or `/api/v0/models` on old versions. The window comes from the loaded instance, and `parallel` becomes `Slots`.
- **Learned names:** `tool_ids` (known in advance for Mistral, patches only the IDs), `messages.order` (structural), `reasoning.required`. `Classify` turns a 500 with template text into a bad request.
- **Recall:** `serve` puts sealed tokens into a private field of the Chat body before decoding. The decoder turns them into thinking blocks at their original places, and `ownReasoning` writes the member's own field or removes them on the raw path. `take` stores a reply before its last piece reaches the agent.
- **Finding a reply again:** by tool call ID with name and arguments, by a long answer, or by a hash of the whole conversation up to it. IDs that end in a small number, like `call_0`, were seen twice, or short answers count only with that hash.
- **Claude refuses a gap in the middle of its thinking blocks,** so old entries are dropped per conversation, oldest first, and a gap drops everything older.
- `Size` counts returned reasoning in the open tool loop, or the learned characters per token drift.
- **Load:** others = reported minus the router's own, taken as the larger count before and after asking. Use llama.cpp's `/metrics` if it is on, else `/slots`, but not while `/props` says `is_sleeping`. One question at a time per server. An answer counts for 0.75 s, so that requests that come together share it, and the first server's answer outlives the wait for a second one: with three seconds, a drill on hightide sent a new conversation to a server that someone had filled a second before. A llama.cpp server that starts another one for each model is asked about the one model, without loading it.
- **`pick`** becomes `rank`, without side effects, plus the reservation. The preview calls `rank` through a new `POST /api/decide`; `/api/preview` is taken.
