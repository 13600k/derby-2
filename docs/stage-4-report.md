# Stage 4 report: embeddings, reranking, audio and images

Finished 2026-12-24. It runs on hightide, with nine more small servers beside the
three of the earlier stages: embeddings (3), reranking (2), speech (2) and
transcription (2).

## What was measured on the real servers

| Case | Result |
|---|---|
| Two quantizations of one embedding model | 0.995 alike, so both are used |
| Another embedding model with vectors of the same length | 0.24 alike, so it is left out. It doesn't answer even when it is the last one running |
| A server is restarted with that other model, under the same name | Its first answer is caught, and the agent never sees the vectors |
| An embedding server is killed in the middle of a batch of 60 long texts | The other one answers, and every vector is right |
| A transcription server is killed while it listens | The other one answers |
| All APIs through the OpenAI SDK | They work, with streaming, subtitles and translation |
| Making and editing a picture | Both work, 4 to 6 s each. This used a temporary stable-diffusion.cpp, which is removed again |

All 112 checks in the drills pass, including those of the earlier stages, but not all
in one run. Two older drills had to be corrected and were repeated on their own. After
the last fix (point 1 below), only the 25 checks for these APIs ran again. All Go tests
pass with the race detector, and 13 of 13 browser tests pass. `govulncheck` and
`npm audit` found no known vulnerabilities.

## What the tests turned up

1. **The form reader differed from Go's own in odd headers.** Fuzzing found it. The
   router now uses Go's header reader, and 5 million more inputs showed no
   difference. Nothing could have been smuggled through, because the router writes
   its own headers when it passes a form on.
2. **"The key was not accepted" for a server without a key.** stable-diffusion.cpp
   refuses names it wasn't started with. The router now repeats what the server
   said, and the README names the option.
3. **Errors didn't say what would work.** An agent that asks for MP3 where there is
   only WAV is now told which formats there are.
4. **Two drills proved nothing at first.** The servers had finished before they were
   killed. The drill now watches their CPU time on hightide itself, kills them while
   they work, and checks the log.

## Not tested, or only in part

- **No provider was tried live:** OpenAI, Cohere, Voyage, Jina, Gemini, Groq, Mistral,
  xAI, OpenRouter, Together and Fireworks are built from their documentation. For
  Jina's replies and xAI's edits with several pictures, that was not conclusive.
- **vLLM and SGLang** were not tried with real servers for these APIs.
- **Speech that breaks off midway** was only tested against the fake server. The real
  one needs 0.05 s, which is too short to kill it.
- **The quality of these small models** says nothing about larger ones.

## Known limits

- Providers' embeddings are compared when a member is first used and then once a day.
  Your own servers are checked with every request.
- Speech that breaks off after it started can't go on at another server. The
  connection ends with an error, so that nobody takes half a file for a whole one.
- whisper.cpp doesn't stream, so an agent that asks for a stream gets the whole
  transcript as one event.
- Realtime voice and video are stage 5.
