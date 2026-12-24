# Stage 1 report: the LLM core

Finished 2026-12-23. It runs on hightide with three small llama.cpp servers
(Qwen3 0.6B on the CPU: two identical, one with a smaller quantization and
context).

## The seven checks from the design

| Check | Result |
|---|---|
| 1. Deploy and set up through the web UI | Works. The image is 27 MB and runs as a non-root user with a read-only filesystem and no capabilities |
| 2. `/v1/models` shows the smaller limits | Works: 8,192 tokens, and it names the member that sets the limit |
| 3. Real clients | Works for the OpenAI SDK, the Anthropic SDK, Claude Code 2.1.358 and Codex 0.180.0, with the limits below |
| 4. Kill the serving member | Between turns: the other member answered in about 0.5 s and still knew the conversation. Midway: the agent got a clear error, and its retry went to the other member. The log shows both |
| 5. Revoke a key two agents share | Both stopped within 0.3 s. Other keys kept working |
| 6. Break-in attempts | All refused: 13 image links to private or disguised addresses, another key's stored reply, a forged Host header, cross-site requests, path tricks, oversized and deeply nested bodies. No keys or prompts in logs, exports or the database file |
| 7. UI | Fits at 1440 and 390 px, light and dark. Every control can be reached with Tab, has a name and shows its focus |

Other checks: all Go tests pass with the race detector, and 7 of 7 browser tests
pass. Three fuzz targets ran for 60 s each, 2.4 million runs in all, without a
crash. `govulncheck`, `npm audit` and an image scan with Grype found no known
vulnerabilities.

## What real servers and clients turned up

These all passed the tests I had before. Each has a fix, and all but the last a
test or a drill.

1. llama.cpp's real model list could not be read, because one field had another
   type than expected. Lists are now read field by field.
2. llama.cpp accepts Codex's grouped and custom tools with a 200 and then leaves
   them out, so the agent lost tools without an error. They are now sent as plain
   functions, and the agent gets its own names back.
3. The model catalog for Codex replaced Codex's own instructions with nothing.
4. A 65 MB request was read to the end before it was refused, which took 90 s.
   Now it takes 0.1 s.
5. Replies that broke off counted as 0 tokens, so an agent that kept hanging up
   never met its limits. They are now estimated and marked "about".
6. Fuzzing found two crashes on malformed input.
7. llama.cpp reports an unsupported image as a server fault (500). It is now
   treated as a request the server can't handle.
8. The log said "API key refused" beside the server's name when it was the
   agent's key that had been revoked.

## Not tested, or only in part

- **No paid provider was called.** OpenAI, Anthropic, Gemini, OpenRouter and the
  others are built from their documentation and tested against a fake server.
  Expect small fixes the first time each is used.
- **vLLM, SGLang, Ollama and LM Studio** have not been tried with a real server.
- **The test model is too small for real agent work.** With all of Codex's tools
  it answered without using them, and Claude Code's full prompt took 225 s for one
  turn. So the full tool round trip was tested with a scripted model instead:
  both clients called a tool, got its result and answered.
- **The drills use temperature 0 and full paths,** because the test model
  sometimes names the wrong capital of France, with or without the router.

## Known limits

- A restart signs the admin out. The password stays.
- An agent that hangs up before the first token counts as 0 tokens, even if the
  provider charges for the prompt.
- Token counts of broken-off replies are estimates, and leave out reasoning that
  the provider hides.
