# derby-2

One address that your agents can always call. Behind it, the same model from
several endpoints forms one **logical model**, and each endpoint in it is a
**member**. When a member hits a rate limit, runs out of credit or crashes, the
next one answers and the agent carries on.

It doesn't pick a model for a task. You decide which endpoints serve the same
model, and it keeps that model available.

![A logical model with its members, routing and capabilities](docs/images/model.png)

## Start

You need Docker with Compose.

    docker compose -f deploy/compose.yml up -d --build
    docker logs derby2-router 2>&1 | grep code

Open http://localhost:8421, enter the code from the log and choose a password.
Then add an endpoint, make a model from it, and create an API key. The key's
page has ready-made settings for Claude Code, Codex and the SDKs.

To build here and run on another machine over SSH:

    deploy/deploy.sh myserver 100.64.0.1    # its SSH name, and the address to listen on

The router doesn't encrypt its connections itself. Keep both ports on a private
network such as Tailscale, or put a proxy with HTTPS in front.

## What agents call

| Address | For |
|---|---|
| `:8420/v1/responses` | OpenAI Responses, Codex |
| `:8420/v1/messages` | Anthropic Messages, Claude Code |
| `:8420/v1/chat/completions` | Older OpenAI-style frameworks |
| `:8420/v1/embeddings`, `/v1/rerank` | Search |
| `:8420/v1/audio/transcriptions`, `/translations`, `/speech` | Audio |
| `:8420/v1/images/generations`, `/edits` | Pictures |
| `:8420/v1/realtime` | Voice conversations over a WebSocket, as in OpenAI's Realtime API |
| `:8420/v1/videos`, `/edits`, `/extensions` | Videos, as jobs |
| `:8420/v1/models` | What each model can do, and which member sets each limit |
| `:8420/llms.txt` | The same in plain text, for agents to read |

An agent can use any of the first three APIs with any language model. The router
translates when the member speaks another format, and passes the request on
unchanged when it doesn't have to.

Members can be OpenAI, Anthropic, Gemini, OpenRouter, xAI, DeepSeek, Mistral,
Groq, Together, Fireworks, Cerebras, Cohere, Voyage, Jina, your own vLLM, SGLang,
llama.cpp, whisper.cpp, stable-diffusion.cpp, Ollama or LM Studio server, or
anything else that is OpenAI-compatible.

## Good to know

- **Endpoints** is where you add providers and see what their models can do, side by
  side. **Models** shows the same for the members of each logical model, and is where
  you group them.
- **One key can serve any number of agents.** Revoking it stops them all at once.
- **Agents are told only what every member can do.** The smallest context window
  counts. Override any value on the model's page.
- **"Who would answer?"** on a model's page shows which member would get a request
  now, which comes next, and why the others wouldn't. No model gets a request for it.
- **Lost reasoning comes back.** Many agents on Chat Completions don't send a model's
  reasoning back, and some models then refuse to go on, or do worse. The router
  remembers it for them: in memory only, separately for each key, until 6 hours after
  its last use. You can turn that off in the settings.
- **Members may have rules of their own,** such as a system message only at the
  start. The router learns them from the first refusal, and rewrites the messages for
  that member only.
- **Prompts are not logged** unless you turn that on for a key. The exception is
  replies an agent asks the Responses API to store: the router keeps those
  encrypted for 7 days. You can turn that off in the settings.
- **A reply that breaks off midway ends in an error.** The agent has to send that
  turn again, and it then goes to a healthy member. Servers in one cache group can
  finish each other's replies instead.
- **A restart signs you out** of the web UI. Agents' running replies get up to 10
  minutes to finish first.

## Your Claude plan

Claude Code can keep using your Pro or Max plan through the router. When the
plan's limit is used up, the model's next member goes on with the conversation.

1. Add an endpoint of the type "Claude plan, for Claude Code only". It needs no key.
2. Make a model from it and keep Anthropic's name, such as `claude-sonnet-5-6`,
   because Claude Code asks for that. Make one for each name you use.
3. Add another member to each model, with a key of its own. It answers when the
   plan can't.
4. Sign in to Claude Code with `/login`, and start it like this:

       export ANTHROPIC_BASE_URL=http://your-router:8420
       export ANTHROPIC_CUSTOM_HEADERS="x-derby2-key: d2_..."
       unset ANTHROPIC_AUTH_TOKEN ANTHROPIC_API_KEY
       claude --model claude-sonnet-5-6

- Only Claude Code can use the plan. Other agents get the other members.
- The login goes to `api.anthropic.com` and nowhere else. It is never stored or
  logged. It does travel through the router, so use HTTPS or a private network
  such as Tailscale.
- The router sends nothing of its own on the plan: no tests and no summaries.
- Anthropic [describes this setup](https://code.claude.com/docs/en/llm-gateway) for
  gateways that an organization runs. It says nothing about personal ones, or about
  going on with another provider. It
  [doesn't allow](https://code.claude.com/docs/en/legal-and-compliance) serving
  other people from your plan.

## Your own servers

**Check the context window.** Ollama gives a model
[only about 4,000 tokens](https://docs.ollama.com/context-length) on graphics cards
with less than 24 GB, whatever the model could take. `OLLAMA_CONTEXT_LENGTH` raises
that. The router reads the window that a server really gives, and the model's page
warns when it is small.

When a conversation gets too long, Ollama drops the oldest messages without a word in
two of its three APIs (as of 0.40.26). The router sends long ones to the third, which
refuses them. The agent can then compact its conversation, or a larger member takes
over.

**Others may use them too.** Just before a request goes to one of your servers, the
router asks how busy it is. One that others have filled is passed over while another
member is free. If several of your servers are first in the order, one that has the
model loaded goes before one that doesn't.

- llama.cpp, vLLM and SGLang say how many requests they run, SGLang only when it is
  started with `--enable-metrics`.
- Ollama and LM Studio only say what is loaded. Other people's requests there stay
  invisible to the router.

**A llama.cpp server with several models** (`--models-dir`) works as one endpoint. The
router doesn't load a model just to ask about it, so it knows little about one that
was never loaded. "Test it now" loads it and fills in the rest.

**Move conversations without reading them again.** Start llama.cpp servers with
the same model file and version, let them share a folder, and give their endpoints
the same **cache group**:

    llama-server -m model.gguf --slot-save-path /cache --cache-ram 1024 ...

When a conversation changes servers, the router saves its KV cache on the first
and loads it on the second. If the first server crashes midway through a reply,
another one in the group can finish it. For conversations to survive a crash
between turns with their cache, turn on "Save every conversation after each turn".

- The files in the folder contain what was said. Whoever can read it can read them.
- They take at most 10 GB per group, which you can change in the settings.
- In a container, keep `--cache-ram` well below the memory limit. llama.cpp uses up
  to 8 GB for it by default, and Docker kills the server when it goes over.
- For vLLM and SGLang, point the servers at one cache store yourself, such as
  LMCache. The router then prefers servers of the same group.

**Full servers have a queue.** The router knows how many requests a llama.cpp
server runs at once; for others, set it on the member. When all are busy, main
agents go before their subagents, and conversations take turns.

**Members with different context windows.** Agents are told the smallest one. If
you choose "The largest" on the model's page, a smaller member summarises the
earlier turns when it has to step in. What the user wrote in short messages is kept
word for word. The rest is as good as the model that summarises it.

## Embeddings, reranking, audio and images

A model has a type, which you choose when you make it. All of its members have to
be of that type.

- **Embedding members must give the same vectors.** The first one that answers sets
  them, and the others are compared with it on five test texts. A member that runs
  another model is left out, because a search index with mixed vectors finds the
  wrong things. Quantizations of one model are close enough.
- **Your own embedding servers are checked with every request,** so a server that was
  restarted with another model is noticed at once. Providers are checked once a day.
- If you change to another embedding model on purpose, choose "Start over" on the
  model's page and make your search indexes again.
- **Voices and formats** are advertised only if every member has them. Without a
  format in the request, speech comes in one that all members can make.
- Pictures always come as data, never as links that expire.
- The router never makes pictures to check a member. "Test it now" makes one.
- whisper.cpp needs `--inference-path /v1/audio/transcriptions`. stable-diffusion.cpp
  only answers to its IP address, unless you start it with `--cors-origins` and the
  address the router uses, such as `http://gpu-box:8368`.

## Voice conversations

Agents connect to `ws://your-router:8420/v1/realtime?model=...` and use the events
of OpenAI's Realtime API. Members can be OpenAI, xAI, vLLM-Omni, LocalAI or a
llama.cpp server with an audio model.

- **When a member fails, another one goes on.** It gets the instructions, the tools
  and the conversation so far. What was said comes from the transcript, so
  members without transcripts, such as llama.cpp, pass on less.
- A reply that breaks off is ended as failed, and the next member answers again.
- OpenAI ends a session after 60 minutes. The router then opens another one, and
  the agent's connection stays.
- Members differ in whether they notice when someone stops talking. An agent that
  needs it should ask for `turn_detection`, and then gets a member that has it.
- Without HTTPS, OpenAI's JavaScript SDK needs a `baseURL` that begins with `ws://`
  for conversations, because it turns `http://` into `wss://`.
- WebRTC, Gemini Live and sessions that only transcribe are not supported.

## Videos

`POST /v1/videos` begins a video and answers with an ID. `GET /v1/videos/{id}` says
how far it is, and `/content` gives the video. Members can be OpenRouter, xAI,
Gemini, vLLM-Omni, stable-diffusion.cpp or anything with OpenAI's API for videos.

- **A video is begun once.** Another member is asked only if the first one certainly
  has not begun. If that isn't known, the agent gets the error `outcome_unknown`,
  because asking again could cost twice. With OpenRouter the router can ask again
  safely.
- A video stays with the member that makes it. The router follows it, also after a
  restart, and counts the cost when it is done.
- An agent that sends an `Idempotency-Key` can repeat its request without getting a
  second video.
- **The router keeps no videos.** Members delete them after hours or days, so agents
  should fetch them soon.
- "Test it now" makes no video. It only checks the server and the key.

## Look after it

| To | Run |
|---|---|
| Forget the admin password | `docker exec derby2-router /derby2 reset-admin`. It prints a new setup code. Restart the container to sign out everyone too |
| Save the settings, without credentials | `docker exec derby2-router /derby2 export > derby2.json` |
| Back up everything | Copy the volumes `derby2_data` and `derby2_keys`. The second holds the master key, so keep it apart from the first |

## Work on it

Go 1.27 and Node 24.

    make build    # bin/derby2, with the web UI in it
    make test     # needs `make ui` once

- [Design](docs/superpowers/specs/2026-12-23-derby-2-design.md)
- Reports on [stage 1](docs/stage-1-report.md), [stage 2](docs/stage-2-report.md),
  [stage 4](docs/stage-4-report.md), [stage 5](docs/stage-5-report.md) and
  [stage 6](docs/stage-6-report.md): what was tested, and what was not
- [Drills](scripts/drill/README.md) against a deployed router
