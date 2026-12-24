# Stage 3a: Claude Code's Own Login Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task by task.

**Goal:** Claude Code keeps its claude.ai login while its requests go through the router. When the plan's limit is used up, another member goes on with the conversation.

**Architecture:** A new kind of endpoint, `claude-code`, has no credential of its own (`Auth: "agent"`). The agent's login travels in `route.Job.Login`, reaches `upstream.Client` and is forgotten with the request. The router's own key moves to the header `x-derby2-key`, because the login takes `Authorization`.

**Spec:** `docs/superpowers/specs/2026-12-23-derby-2-design.md`, "Subscriptions".

## Order of stage 3

The user has a Claude Pro plan and no other account (2026-12-24). So:

1. Claude Code's own login, now. It can be tested live.
2. Stage 4 (embeddings, rerank, audio, images) goes next, because small open models can test it for real.
3. ChatGPT, Copilot, Bedrock, Vertex and Azure wait until there is an account, or until the user wants them built untested.

## What Anthropic's pages say (read 2026-12-24)

- [Gateways](https://code.claude.com/docs/en/llm-gateway): with only `ANTHROPIC_BASE_URL` set, "a saved claude.ai login remains the active credential". The gateway "must forward `Authorization` and the OAuth capability in `anthropic-beta`".
- [Legal](https://code.claude.com/docs/en/legal-and-compliance): the login is for buyers of a plan, Pro included, and for "ordinary use of Claude Code". Nobody may "collect, store, or intermediate" logins, or route requests through a plan "on behalf of their users".
- [API credits](https://platform.claude.com/docs/en/about-claude/api-credits-for-subscribers): Pro gets none, so a Pro plan can't serve other agents.
- No page says whether a gateway may move on to another provider. The other member uses its own key, never the login.

## Measured with Claude Code 2.1.358 and a made-up login

- It sends `Authorization: Bearer sk-ant-oat01-…` and everything in `ANTHROPIC_CUSTOM_HEADERS`.
- After a 401 it sends the request once more, then gives up. So it has to see the 401 to renew its login.
- After a 429 with `anthropic-ratelimit-unified-*` headers it says "You've hit your 5-hour limit · resets 4:10pm".
- It asks for models by their Anthropic names, and doesn't read `/v1/models` with a login.

## Global constraints

- The login goes to `https://api.anthropic.com/v1` and nowhere else. The store refuses other addresses, and the client checks again.
- Only requests of Claude Code in the Messages format may use it. The router sends nothing of its own with it: no tests, no summaries, no notes about loops.
- It is never stored, logged, exported or shown.
- The body reaches Anthropic byte for byte. Exceptions: the member has another model name, the agent didn't ask for a stream, or an earlier turn holds reasoning of another member.
- Anthropic's errors and `anthropic-*` reply headers reach Claude Code unchanged.

## Review focus

1. Two people use one router with a login each: a spent plan of one must not rest the endpoint for the other.
2. An expired login: Claude Code gets the 401 once. If it comes back with the same login, another member answers.
3. The plan is the only member: the router stays out of the way and passes every answer on.
4. A proxy in front adds headers such as `Tailscale-User-Login`: they must not reach Anthropic.
5. `anthropic-beta` holds an OAuth value: other members must not get it.

## Tasks

### Task 1: Router

**Files:** modify `internal/store/config.go`, `internal/upstream/{kinds,client,detect}.go`, `internal/route/{choose,engine,prepare,shorten,side,state}.go`, `internal/api/{server,llm}.go`, `internal/admin/{server,catalog}.go`, `internal/dialect/errors.go`; test `internal/api/login_test.go`.

- [x] Tests for every constraint and every line of the review focus.
- [x] Implement, test with `-race`, commit.

### Task 2: Web UI

- [x] Add endpoint without a key and with an explanation. Model names prefilled, because Claude Code uses Anthropic's. Setup text for Claude Code with a plan. Browser test.

### Task 3: Deploy and try

- [x] Real Claude Code with a made-up login against a stand-in for Anthropic. This runs on the Mac, not on hightide: the deployed router has no way to send a login anywhere but to Anthropic. `DERBY2_CLAUDE_CODE=claude go test ./internal/api -run TestRealClaudeCode -v`
- [x] The deployed router takes its key from `x-derby2-key`, and the old ways still work.
- [x] The drills that need the admin password. They found one fault, in the model page: quick changes could undo each other. Fixed in 03187d0.
- [ ] The user tries it with the real plan.
- [x] README.
