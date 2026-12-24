# Stage 4: Embeddings, Rerank, Audio and Images Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task by task.

**Goal:** the same stable endpoint for the other model types: a logical model can be an embedding, rerank, transcription, speech or image model, with failover between its members.

**Architecture:** a new package `internal/media` reads a request of one of these APIs, writes it for a member and checks the reply. `route.Relay` carries it, using the same member choice, health, queue and log as language models. A logical model has a `type`, which decides its APIs, its capability fields and how it is tested.

**Spec:** `docs/superpowers/specs/2026-12-23-derby-2-design.md`, stage 4.

## Measured on hightide, 2026-12-24

llama.cpp build 13642 and whisper.cpp b5907, with small models.

| Question | Finding | So the router |
|---|---|---|
| Do two quantizations give the same vectors? | bge-small F16 against Q4: cosine 0.995 to 0.998. Another model with vectors of the same length: 0.22 to 0.31 | lets a member answer only from 0.98 up, whatever its length |
| `dimensions` | llama.cpp ignores it and answers 200 with full vectors | checks the length of every reply |
| `return_documents` | llama.cpp ignores it | adds the documents itself, for every member |
| Text that is too long | "input (3002 tokens) is too large to process" | treats it as too long, and tries a member with more room |
| Speech without `response_format` | OpenAI sends mp3, llama.cpp and Groq wav, OpenRouter pcm | names one format that all members have |
| An unknown transcript format | whisper.cpp answers 200 with plain JSON | checks that the reply is what was asked for |
| Translation | whisper.cpp has no `/audio/translations`, but a `translate` field | writes the request the way each server wants it |
| Model list | whisper.cpp has none | detects it by its APIs and lets a person type the name |

## What the providers' pages say (read 2026-12-24)

- OpenAI shuts down `tts-1`, `tts-1-hd` and `gpt-4o-mini-tts` on 2027-01-06, and `/v1/audio/translations` on 2027-02-26. `/v1/images/variations` is gone. The router keeps offering speech and translation, because other providers and own servers have them.
- Rerank has no common shape. Cohere, Jina, Together, vLLM and llama.cpp return `results`; Voyage returns `data` and calls `top_n` `top_k`. Agents get Cohere's shape, at `/v1/rerank` and `/v2/rerank`.
- Gemini has embeddings and image generation at `/v1beta/openai`, in OpenAI's shape.
- Cohere's embeddings have a shape of their own and need an `input_type`. Voyage calls `dimensions` `output_dimension`.

## Global constraints

- **Vectors that don't match never mix.** The first member that answers sets the reference: vectors of five test texts, kept with the logical model. A member answers only once its own vectors have been compared, at 0.98 or more for each text. There is no switch to override this. "Start over" makes a new reference and says that existing indexes have to be rebuilt.
- Every request to an own server carries one test text of the router's, and its vector has to match too. So a server that came back with another model is caught by the first request, before the agent gets a vector. Providers are compared again once a day.
- Texts that one member has done stay done when the next member takes over, because their vectors match.
- Links in a request (`http`, `https`, `file`) are not handed to own servers. Same rule as for prompts.
- Nothing reaches the agent before the member's reply has proved good: whole for JSON, the first bytes for audio and event streams.
- Image members are never tested by themselves, because a picture costs money. The next request is the test.
- A 400 from one server program says nothing about another. Members of the same kind are skipped, others are tried, and the first complaint is returned if nobody can do it.
- Uploaded audio, pictures and texts are not logged, unless prompt logging is on. Then the text fields are, never the files.
- Old configs have no `type` and stay language models.

## Review focus

1. A reranker returns fewer results than asked, or an index out of range: the member failed, the next one answers.
2. An embedding batch larger than a member takes: split and put together in order.
3. Two parallel uploads of 64 MB: memory stays bounded by the body limit, and a retry needs no second upload.
4. A language request to an embedding model, and the other way round: a 400 that names the right path.
5. A member breaks off midway through audio: the connection ends visibly broken, never as a short but complete file.

## Tasks

### Task 1: Types and capabilities (`internal/caps`, `internal/store`)

`caps.Type` with `Language = ""`; `caps.Types` lists each with its name, APIs and fields. New fields: `dimensions`, `shorter_vectors`, `max_batch`, `max_documents`, `transcript_formats`, `translates`, `max_file_mb`, `voices`, `audio_formats`, `max_characters`, `image_edits`, `image_formats`, `max_images`, `price_search`, `price_minute`, `price_characters`, `price_image`. `store.LogicalModel` gets `Type` and `Reference`, `store.Endpoint` gets `Services`. How alike a member's vectors are is part of its health record, because it is found out while running.

- [x] Tests: merge per type, a list without fixed options, old configs, a Claude plan can't join a model of another type.
- [x] Implement, commit.

### Task 2: Reading, writing and checking requests (`internal/media`)

- [x] Tests per API: read, write for each kind of member, check the reply, each finding of the table above.
- [x] Implement, fuzz the readers, commit.

### Task 3: Carrying them (`internal/route/relay.go`, `internal/api/media.go`)

- [x] `fakellm` serves these APIs and fails on demand.
- [x] Tests: failover for each class of failure, queue, splitting, every line of the review focus, the log.
- [x] Implement, commit.

### Task 4: Finding out (`internal/upstream`, `internal/admin`)

- [x] Tests: detection of whisper.cpp and of what a server offers, facts per kind, live tests per type, the reference and its comparison, "start over", re-check after an outage.
- [x] Implement, commit.

### Task 5: Listing and documentation

- [x] `/v1/models` and `/llms.txt` per type; Codex sees language models only. README.

### Task 6: Web UI

- [x] Type when making a model, fields and settings per type, what an endpoint offers, vectors that don't match, "start over", what a request did. Browser tests, all pages at both widths and themes.

### Task 7: hightide

- [x] Drills with real servers: each API through the OpenAI SDK, failover while a server is killed, the trap model stays out, a swapped model is caught. One picture with a temporary stable-diffusion.cpp, removed afterwards. All earlier drills again.
