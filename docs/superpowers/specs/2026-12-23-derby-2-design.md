# derby-2 design: one stable endpoint for your agents

## Context

An agent's task dies when its model endpoint does: a rate limit, spent credits or a crashed server. You want one address on a Linux box that agents can always call. Behind it, the same model from several endpoints is grouped into a **logical model**, and each endpoint in the group is a **member**. The router absorbs failures and differences between members, and you configure it all in a web UI.

The repo is empty, so there is no code to reuse. I won't open anything belonging to `derby`, here or on hightide.

**You decided**
- Connect every endpoint type: provider keys, hosted open models, your own servers, Bedrock/Vertex/Azure, and subscriptions where the provider has an official route. You don't have all of these accounts, so some can't be tested live.
- Agents see the smallest context window by default, changeable per logical model.
- LLMs first, done properly. Other model types follow.
- Go for the router, React and TypeScript for the UI.
- Create as many API keys as you like. One key can serve any number of agents, and revoking it stops them all.
- Prompts are not logged unless you switch that on for a key.
- Refusals go back to the agent as they are. The router never shops them around to other members.

**I decided (tell me if you disagree)**
- SQLite for storage, everything in one container, one admin login.
- Handoff comes before the subscription and cloud adapters, because it can be fully tested on hightide without any accounts.

## Approaches considered

| Approach | For | Against |
|---|---|---|
| Extend LiteLLM | Already has pooled models, failover and sticky sessions | Untouched forwarding, combined capabilities and handoff all belong in its routing core, so I'd be rewriting that inside someone else's project |
| TypeScript | One language, official OpenAI and Anthropic types | Bigger image, and a large npm dependency tree running next to all your provider keys |
| **Go (chosen)** | One static binary, few dependencies, good at many long streams | The API formats are written by hand |

## How a request flows

1. **Check the key:** not revoked or expired, and within any limits you set on it (models, request rate, spend, simultaneous conversations). Limits are optional.
2. **Identify the conversation,** since many agents can share a key: from Claude Code's session and agent headers, an `x-derby2-session` header, or by matching its earlier turns.
3. **Rule out members** that are resting, too small, or missing a feature this request uses.
4. **Pick a member** using the routing settings below.
5. **Forward it.** If the agent and the member use the same format, the body passes through unchanged except for the model name and any setting that member is known to reject. Otherwise it is translated through one internal format that always produces the same bytes for the same turns. Provider caches depend on that, and so does Claude's [check on earlier reasoning](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking).
6. **Stream the reply** while timers run. If a member fails before anything reached the agent, try the next one.
7. **Record** every attempt, with tokens, cost and cache use.

Agents call `/v1/responses`, `/v1/messages` or `/v1/chat/completions`. Members can speak those three or Gemini's format. The older `/v1/completions` is forwarded to members that still offer it.

## Routing

Two settings per logical model:
- **Where new conversations go:** your order (default), spread by load, fastest, or cheapest.
- **How long they stay there:** while the provider's prompt cache is probably warm (default), the whole session, or no stickiness.

With the defaults, a conversation that failed over goes back to your first choice only after its cache on the current member has gone cold.

**Subagents** count as separate conversations. Those sharing a system prompt and tools start on the same member to reuse its cache, then spill over when it reaches its limit.

**Timers** are separate and adjustable per member: connecting (5 s), first token (2 min), silent thinking (10 min), gap between tokens (60 s). Provider pings don't count as tokens. The router sends its own keep-alives so the agent doesn't hang up.

| What happened | How the router knows | What it does |
|---|---|---|
| Rate limit | 429 without a quota code | Rests the member until `retry-after`, uses the next one now |
| Credit or quota spent | OpenAI codes such as `credit_balance_exhausted`; Anthropic 402, `enforced_spend_limit_reached` or its low-balance message | Rests it until the reset time, or re-checks hourly; alerts you |
| Overloaded | 503, 529 | Rests it briefly, longer each time |
| Key rejected | 401, 403 | Takes it out of rotation and alerts you |
| Unreachable, or no first token | Timers | Next member; repeated failures take it out until a test request succeeds |
| Stalls or drops midway | Gap timer | Ends with the API's normal error so the agent retries; the retry goes to a healthy member |
| Conversation too long | Context error or token estimate | Larger member (see below) |
| Refusal | A marked reply (Claude's `stop_reason: "refusal"`, OpenAI's `refusal` part or `content_filter`) or a policy error. A refusal in plain words looks like any other reply | Returned as is, logged, and not counted against the member |
| Bad request | Other 400s | Returned as is |

When a reply is translated between formats, a marked refusal stays marked. A refusal can arrive after a complete tool call, and the agent must not run that call.

If every member is resting, the router holds the request for up to 30 s when one will be back by then. Otherwise it returns a retryable error saying when to try again.

## Moving a conversation between members

| The two members share | What moves |
|---|---|
| Weights, quantization, engine and cache storage | **The KV cache.** vLLM and SGLang: you point both servers at one cache store, and the router groups them and confirms reuse from the cached-token count. llama.cpp: the router saves the cache on one server and loads it on the other through a shared folder. |
| Only the model | **The conversation,** which the new member reads again. Reasoning comes along where the provider accepts it. |
| Neither | **The conversation,** without reasoning tied to the old model or account. Unsupported optional settings are dropped and named in a response header. A missing feature the request depends on is an error, never silently removed. |

A crashed server takes its KV cache with it, so there is an option to save after every turn.

**When a conversation is too long for the members left:** in stage 1 the agent gets its API's own "too long" error, which prompts it to compact. From stage 2 the router can handle it:
- It summarises older turns in pieces that each fit, and never separates a tool call from its result.
- It keeps recent turns word for word and reuses the summary on later turns.
- It tells the agent in a response header. When a larger member returns, that member gets the full original.

The switch to advertise the largest window depends on this, so it also arrives in stage 2.

## GET /v1/models

- **Combining:** yes/no features need every member to have them. Limits take the smallest. Lists keep what all members share. Prices and speeds show the range.
- **Where facts come from,** strongest first: your override, a live test of the member, what the endpoint reports, the public models.dev list. Unknown means not advertised.
- **Fields:** context, output limit, input and output types, tool use (parallel, strict, forced), structured output, reasoning levels, cache support, lifetime and live hit rate, accepted settings, quantization, prices, first-token time, tokens per second, uptime, and which member sets each limit.
- **Shape:** one response that OpenAI and Anthropic SDKs both accept, plus a `derby2` block with the detail. Codex gets its own catalog format. Claude Code's model picker only lists IDs containing "claude" or "anthropic", so a logical model can have an alias for it.
- `/llms.txt` explains the endpoint, models and errors in plain text for agents.

## Subscriptions

| Plan | Official route | In the router |
|---|---|---|
| Claude Max, Ultra, Team | [Monthly API credits](https://platform.claude.com/docs/en/about-claude/api-credits-for-subscribers): $100 on Max, $200 on Ultra, used through a normal API key | Add it as an Anthropic key. Works for every agent. Stage 1 |
| Claude login inside Claude Code | Claude Code's docs [describe keeping it behind a gateway](https://code.claude.com/docs/en/llm-gateway-connect) | Only Claude Code's own requests, passed to Anthropic untouched. The login is never stored or used for other agents. Stage 3 |
| ChatGPT Go, Plus, Pro, Business | [Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source) for open-source and locally hosted apps | You sign in from the web UI. One account, no pooling. OpenAI doesn't say whether one sign-in may serve several agents. Stage 3 |
| GitHub Copilot | [Copilot SDK](https://github.blog/changelog/2026-06-02-copilot-sdk-is-now-generally-available/), open to all Copilot plans | It runs a whole agent, not a plain model. In stage 3 I'll read GitHub's terms and, if you have a Copilot account, try it. I'll leave it out if tools or history don't carry over |
| Google AI Pro, Ultra | None found, and users [report suspensions](https://discuss.ai.google.dev/t/account-disabled-403-tos-after-unknowingly-using-openclaw-new-subscriber-seeking-account-restoration/125862) | Not supported. Use a Gemini API key |

## Loop guards and logs

- **Loops:** flags the same tool call returning the same result 4 times, or a short cycle of calls repeating. Per key, you can choose flag only (default), add a note for the agent at the end of the conversation, or stop with a clear error.
- **Runaway use:** optional caps on requests, tokens and spend per session, key and day.
- **Logs:** every attempt, each session with its subagents, member health, cache rate, cost and failovers. Agents sharing a key are told apart by session, subagent and client name. Prometheus metrics and OpenTelemetry export.
- **Exception to "no prompts stored":** clients that ask the Responses API to store replies. The router keeps those itself, encrypted for 7 days, so any member can continue them. You can turn this off.

## Security

- **Two ports:** agents on 8420, admin UI on 8421. An API key can't reach settings.
- **Admin:** one-time setup code from the container log, Argon2id password, strict session cookie, cross-site and Host header checks, login throttling, audit log.
- **API keys:** stored as hashes and shown once. Revoking a key blocks new requests and ends its open streams immediately. A key can reach only the sessions and stored replies made with it, so agents that share a key share those too.
- **Provider credentials:** encrypted with a key kept outside the database, never shown again, removed from logs, errors and exports. An agent's own credentials are never forwarded, except Claude Code's login to Anthropic.
- **Image links in prompts:** fetched only from public addresses, with redirects re-checked and size limits, and never handed to your own servers to fetch.
- **Hostile input:** limits on body size, JSON depth, stream line length and decompression. Parsers are fuzz-tested. The UI never renders model output as HTML.
- **Container:** minimal image, non-root, read-only filesystem, no Linux capabilities, pinned versions, vulnerability scan.
- **Staying up:** a logging or database fault never blocks requests, a bad config is rejected before it applies, and restarts let open streams finish.

## Web UI

The logical model page is the centre of it (sample data):

```
coder                                                       4 members, 3 ready
 1  Anthropic key   ready     9 conversations   first token 1.1 s   94% cached
 2  OpenRouter      resting   rate limited, back in 0:42
 3  Bedrock         ready     2 conversations   first token 1.6 s   88% cached
 4  Own vLLM        ready     0 conversations

 What agents are told    Advertised   Anthropic   OpenRouter   Bedrock   Own vLLM
 Context window          128k         1M          200k         1M        128k  <
 Image input             no           yes         yes          yes       no    <
 Parallel tool calls     yes          yes         yes          yes       yes
 < sets the limit. Untick a member to preview the model without it.
```

- **Other screens:** Overview (what needs attention), Endpoints (paste a URL and key; it detects the server, lists models and tests them), Traffic (requests, attempts, sessions and subagents), Guards, Keys (create, limit and revoke, with copy-paste setup for Claude Code, Codex and the SDKs), Settings.
- **Look:** dense, calm tables in light and dark. Each endpoint gets a small two-colour pattern badge, like a jockey's silks, so you can see who served what on any screen without relying on colour alone. I'll use the design skills for this and show you screenshots.

## Code layout

```
cmd/derby2/            server, health check, admin reset, export/import
cmd/fakellm/           test server that speaks all four formats and fails on demand
internal/dialect/      chat, responses, messages, gemini, and the shared internal format
internal/upstream/     sign-in and transport per provider, detection, live tests
internal/caps/         capability facts and combining rules
internal/route/        member choice, cache stickiness, timers, failure handling
internal/handoff/      cache moves, reasoning rules, summarising
internal/session/      conversation and subagent identity, stored replies
internal/guard/        loops and limits
internal/media/, internal/realtime/     stages 4 and 5
internal/api/, internal/admin/, internal/store/, internal/obs/
web/                   UI, built into the binary
deploy/                Dockerfile, compose.yml, compose.testrig.yml
```

## Stages

I'll report after each stage and carry on unless you stop me. Each one ends deployed on hightide.

1. **LLM core.** Starts with a quick check that a cache saved by one llama.cpp server loads on another, since its docs don't say. Then the formats; OpenAI, Anthropic, Gemini and OpenAI-compatible members, including vLLM, SGLang, llama.cpp, Ollama and LM Studio; `/v1/models`; routing; keys; loop guards; logs; security; and the web UI.
2. **Handoff.** KV cache moves, fair queues for your own servers (main agents before subagents), summarising to fit, and continuing a cut-off reply on another server running the same model.
3. **Subscriptions and cloud accounts.** ChatGPT sign-in, Claude Code's own login, the Copilot trial, then Bedrock, Vertex and Azure. I'll ask which accounts you have and do those first, tested live. The rest are built from the providers' docs and tested against the fake server. The UI marks them "not tested live" until a real test passes.
4. **Embeddings, rerank, transcription, translation, speech, and image generation and editing.** Embedding members must return matching vectors for test sentences, because mixing different ones corrupts a search index.
5. **Realtime voice, and video generation and editing.** Realtime over WebSocket, reconnecting with the transcript if a member drops. Video as `/v1/videos` jobs, starting with [vLLM-Omni](https://docs.vllm.ai/projects/vllm-omni/en/latest/serving/videos_api/) because OpenAI [shut its own video API down](https://developers.openai.com/api/docs/guides/video-generation). A job stays with the member that started it and is never retried after an unclear timeout, so you don't pay twice.

**First steps after approval:** save this as `docs/superpowers/specs/2026-12-23-derby-2-design.md`, write stage 1's task list with the writing-plans skill, then build test-first.

## Verification

**Every stage:** `go test -race ./...`, including saved real payloads, a check that pass-through changes nothing it shouldn't, and a "same turns, same bytes" check for translation. Failure drills against `fakellm` for each row of the failure table. Fuzzing, `govulncheck`, and UI type checks and build.

**On hightide, end of stage 1**
1. Build for linux/amd64 on the Mac, copy it over SSH, run `docker compose up -d`, and set it up through the UI.
2. Add three small llama.cpp servers: two identical, one with a smaller quantization and context. `/v1/models` must show the smaller limits.
3. Run the OpenAI and Anthropic SDKs, `claude -p` and `codex exec` through it.
4. Kill the serving member between turns and midway through a reply. The conversation must continue, and the log must show the switch.
5. Revoke a key that two running agents share. Both must stop.
6. Try to break in: private-address image links, another key's stored reply, a forged Host header, secrets in logs and exports.
7. Check the UI at desktop and phone sizes, light and dark, and by keyboard alone.

## Changes outside the repo

- **Mac:** install Go with Homebrew.
- **hightide:** a `~/derby2` folder, containers named `derby2-*`, ports 8420 and 8421 on its Tailscale address only, and 1–2 GB of images and small test models. No sudo, and your other containers stay untouched.
- **Git:** commits on a branch. No push unless you ask.

## Known limits

- **Accounts you don't have can't be tested for real.** Those members may need fixes the first time someone uses them. For accounts you do have, you'd enter the credentials in the web UI, never in chat.
- **Tiny local models may be too weak** for a full Claude Code or Codex task. One real provider key would settle that test.
- **vLLM and SGLang cache sharing can't be tested on hightide.** It has a 4 GB GPU and no GPU support in Docker. I can test the router's side, but the real thing needs one of your GPU servers.
- **A reply cut off midway can't continue on another provider.** The agent has to retry that turn.
- **Claude Code conversations may not move between Anthropic organizations.** Anthropic can answer 403, so the router then tries the next member.
- **The router is itself a single point of failure.** The "staying up" measures reduce that, but a second copy is not in this plan.
