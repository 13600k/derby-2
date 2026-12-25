# Stage 5: Realtime Voice and Video Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task by task.

**Goal:** a voice conversation that survives the loss of the server it runs on, and video jobs that are never paid for twice.

**Architecture:** `internal/realtime` keeps what is needed to go on with a conversation elsewhere, as a pure state machine without any I/O. `route.Talk` connects an agent's WebSocket to a member's and moves it when the member fails. `internal/video` writes and reads the video APIs of five kinds of server. `route.Videos` starts jobs, remembers them in SQLite and follows them until they are done. Both use the same member choice, health and log as everything else.

**New dependency:** `github.com/coder/websocket`, which has none of its own.

**Spec:** `docs/superpowers/specs/2026-12-23-derby-2-design.md`, stage 5.

## Measured on hightide, 2026-12-24

llama.cpp build 13642 with LFM3-Audio 2B (Q4_0), in a temporary container.

| Question | Finding | So the router |
|---|---|---|
| Can a fresh session go on with a conversation? | Earlier turns in the instructions and recordings sent again: it knew a fact from each | restores this way where items can't be restored |
| Which items can be restored? | Only user messages with text, and results of calls in the last reply. Assistant messages are refused | puts the rest into the instructions |
| Does it write down what was said? | No, neither for the user nor for its own speech | keeps the user's recordings, and says that a reply was spoken when its words are unknown |
| Refused changes | An `error` without the event's ID, then `session.updated` as if nothing happened | recognises the event by the message, and compares what comes back |
| Turn detection | Ignored without an error; `turn_detection` stays null | checks the echo and treats it as missing |
| Input rate | 16 kHz unless told otherwise, OpenAI's is 24 kHz | sets 24 kHz, so that agents always find the same |
| All slots taken | The socket opens and nothing comes, not even `session.created` | counts open sessions against the server's slots, and has a timer for the first event |
| The server is killed | The socket closes at once, without a close frame | moves the conversation |

## What the providers' pages say (read 2026-12-24)

- OpenAI ends a session after 60 minutes. Items take an ID from the client of at most 32 characters. Assistant messages can be restored as text, never as audio.
- xAI speaks the same protocol but takes the voice at the top level of the session and sends `conversation.item.created` without a `done`.
- vLLM-Omni takes assistant messages, and refuses MCP tools.
- Gemini Live and OpenAI's GPT-Live are other protocols. Left out.
- OpenAI ended its video API on 2026-09-24. vLLM-Omni serves the same shape, and agents get that one.
- OpenRouter takes an `Idempotency-Key`, so a request with an unclear outcome can be repeated there. Nobody else says so.
- stable-diffusion.cpp has jobs of its own at `/sdcpp/v1/vid_gen` and returns the file as base64 in the status.

## Global constraints

- **A member is chosen and has answered before the agent's connection is accepted.** Until then a failure is a normal HTTP error.
- An agent never sees that a member was lost before its reply had begun. If it had begun, that response ends as `failed` and starts again on the next member. If a complete tool call was already delivered, it is not repeated, because the agent may have run it.
- Instructions, tools, tool choice, modalities, turn detection and audio formats are never dropped silently. A member that can't do them is not used.
- Recordings are kept in memory only, at most 24 MB per conversation, and only until a transcript exists. They are never logged.
- **A video job is started once.** Another member is tried only if the first one certainly did not start it: no connection, or an answer of 4xx or 503. After anything else the agent gets an error that says so, with `x-should-retry: false`.
- A job stays with its member. Its ID works only with the key that made it.
- Videos are passed through, not stored. Links in a member's answer are opened only at public addresses, and get the key only if they lead to the endpoint itself.
- The router never makes a video for a test.

## Review focus

1. The member is lost while the agent keeps talking: nothing said in the meantime is lost.
2. The agent hangs up while the router looks for a new member: the search ends and no session stays open at a member.
3. Two requests with the same `Idempotency-Key` at the same time: one job.
4. The router restarts while a job runs: the job is found again, followed and charged once.
5. A member answers with an item or event that has no ID, or one that is no object: it is passed on or skipped, and never ends the conversation.

## Tasks

### Task 1: Types and capabilities (`internal/caps`, `internal/store`, `internal/upstream`)

`caps.Realtime` with service `realtime` (`GET /v1/realtime`), `caps.Video` with `videos`, `video_edits`, `video_extensions`. New fields: `turn_detection`, `live_audio_formats`, `price_audio_input`, `price_audio_output`, `video_from_image`, `video_edits`, `video_extensions`, `video_sizes`, `max_seconds`, `sound`, `price_second`. Timers for realtime: first output 30 s, gap 30 s.

- [x] Tests: paths and methods, merge, detection of a realtime service without opening a session, facts per kind.
- [x] Implement, commit.

### Task 2: What a conversation is made of (`internal/realtime`)

- [x] Tests: settings merged only once accepted, items in order, recordings by turn detection and by commit, transcripts replacing recordings, truncation, deletion, both ways of restoring, IDs that are too long, every finding of the table above.
- [x] Implement, fuzz the event readers, commit.

### Task 3: Moving it (`internal/route/talk.go`, `internal/api/realtime.go`)

- [x] `fakellm` holds realtime sessions and fails on demand.
- [x] Tests: failure before and after output, after a tool call, while idle, at the session limit, by silence; key revoked, limits, shutdown; one log record per response; review focus 1, 2 and 5.
- [x] Implement, commit.

### Task 4: Video APIs (`internal/media/video.go`)

In `internal/media`, not in a package of its own, because it needs the same form parser, picture reader and link rules.

- [x] Tests per kind: request, status, content, cancel, with what the providers' pages show. Requests that a kind can't take name what is missing.
- [x] Implement, fuzz the readers, commit.

### Task 5: Video jobs (`internal/route/videos.go`, `internal/api/videos.go`, `internal/store`)

- [ ] Tests: failover only when certain, idempotency, restart, a member that forgets a job, edits on another member, foreign keys, cost and log once; review focus 3 and 4.
- [ ] Implement, commit.

### Task 6: Finding out, listing, documentation

- [ ] Live test of a realtime member (one short written turn), a free check of a video member, `/v1/models`, `/llms.txt`, README.

### Task 7: Web UI

- [ ] The two types with their fields and services, video jobs that are running on the model page, realtime and video rows in Traffic, code samples. Browser tests.

### Task 8: On hightide

- [ ] Two voice servers. A conversation goes on after its server is killed, both between turns and midway through a reply. OpenAI's own SDK holds a conversation.
- [ ] All earlier drills again. Remove the voice model afterwards. Report, backup.

A real video needs about 4 GB of model files on hightide, more than was agreed. The user decides about that after the report.
