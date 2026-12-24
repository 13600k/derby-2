# Stage 2 report: handoff

Finished 2026-12-24. It runs on hightide with the same three llama.cpp servers as
stage 1 (Qwen3 0.6B on the CPU). Two of them now share a folder for KV caches.

## What was measured on the real servers

| Case | Result |
|---|---|
| A 2,690-token conversation changes servers without a cache group | 13.4 s, read again from the start |
| The same with a cache group | 0.9 s. 2,666 of 2,691 tokens came from the cache, which moved in 0.17 s |
| The first server is killed, and every turn had been saved | 0.8 s. 2,667 of 2,692 tokens came from the saved copy |
| The server is killed midway through a reply | The other one finished it. The text was the same as without a break |
| Five requests of one conversation for a server with one slot | The main agent went right after the running request, before its three waiting helpers |
| A conversation of 59,000 characters has to go to the 8,192-token server | Answered after 115 s, 104 s of it for the summary. The next turn took 1.7 s and used the same summary |

All 87 checks in the drills pass, including those of stage 1. All Go tests pass
with the race detector, and 8 of 8 browser tests pass. Four fuzz targets ran
without a failure, one of them new: it shortens whatever an agent may send, and ran
3.4 million times. `govulncheck` and `npm audit` found no known vulnerabilities.

## What real servers turned up

1. **The router didn't know how many requests a llama.cpp server takes.** Newer
   versions list reasoning levels among their yes/no features, and the router then
   dropped the whole description without a word. Its queue was never used, and
   tool support was unknown. Fixed, with a test from the real reply, and a warning
   in the log if it happens again.
2. **A summary lost what the user had asked to remember.** The smaller member
   writes the summary and is often a weak model. Short messages from the user are
   now kept word for word beside it, without any model.
3. **llama.cpp was killed for using too much memory.** It keeps up to 8 GB of old
   prompts by default, and the test containers had 4 GB. This was a mistake in the
   test setup. The README explains the setting.

## Not tested, or only in part

- **vLLM and SGLang** were not tried with real servers. Preferring members with a
  shared store, and continuing a reply on another server, are built from their
  source code and tested against the fake server. It is open whether vLLM repeats
  the first half of a reply while streaming.
- **The quality of summaries with a capable model.** The 0.6B model lost a name from
  the middle of a long message, and made one up when asked for it. In a separate
  test with three planted facts it kept one at most.
- **Long conversations with large models.** One saved copy of 2,690 tokens takes
  160 MB here. The size grows with the conversation and the model.

## Known limits

- KV caches only move between llama.cpp servers with the same model file,
  quantization and version. The router compares them, because llama.cpp loads a
  cache from another quantization without an error.
- Saved copies hold what was said and are not encrypted. Whoever can read the
  folder can read them.
- A reply is only continued if it breaks off in plain text. In a tool call, in
  unfinished reasoning or in structured output, the agent gets an error and has to
  send the turn again.
- Summaries stay in memory, so a restart of the router means writing them again.
- After a restart, older copies in the folder can take the same space once more.
