# Stage 6 report: lessons from derby

Finished 2026-12-25. It runs on hightide. For the tests there were also an Ollama on
the Mac and one more llama.cpp server on hightide. Both are removed again.

**vLLM, SGLang, LM Studio, Mistral, DeepSeek and OpenRouter were not tried live.** What
the router does for them comes from their documentation and from bug reports. It was
tested against fake servers that behave the same way.

## What was measured on the real servers

| Case | Result |
|---|---|
| Someone fills a llama.cpp server without going through the router | The next conversation goes to another server and is answered in 0.6 s. One that was there already moves too, in 1.0 s. Once the server is free, it is first again |
| An agent leaves out the reasoning in a tool loop | The server's own record of its last prompt has the reasoning back. Another API key that sends the same conversation gets none of it |
| A model that wants the system message first gets a late one | It refuses once. The router rewrites the message, and the model does what it says. After that the conversation goes through at once |
| A llama.cpp server with several models | The router knows which are loaded, and asking loads none. Other people's requests are counted |
| A conversation too long for Ollama, in each of the three APIs | The agent gets an error. Ollama's log shows that nothing was cut |
| Lost reasoning in a tool loop with Ollama | The model reads it again, in a short conversation and in a long one |
| The first Ollama model in the order isn't loaded, the second is | The loaded one answers |

The drills of all stages ran again, 146 checks in all, and all passed. All Go tests
pass with the race detector, and 20 of 20 browser tests pass. `govulncheck` and
`npm audit` found no known vulnerabilities.

## What the tests turned up

1. **A server that someone had just filled still got a request,** which then waited 17
   seconds. The router trusted a server's answer about its load for three seconds. Now
   it asks again after 0.75 s.
2. **A llama.cpp server with several models was taken for a reranker,** so none of its
   language models could be used. This was wrong since stage 4. It came to light
   because this was the first real server of that kind.
3. **Parts of a prompt could end up in the log.** Servers such as vLLM quote the
   request in some of their errors, and the router logged that text even with prompt
   logging off. Now it keeps only what was wrong and where.
4. **Claude would have refused conversations after some other models' tool calls,**
   because their IDs contain characters that its documentation doesn't allow. Agents
   now only get IDs that every member accepts.
5. **An agent could get an error in the format of another API,** which it couldn't
   read. Errors are now always in its own.
6. **Settings that only one kind of server knows were lost** when the router had to
   rewrite messages for a member. Now only the messages change.
7. **Agents on Chat Completions got Mistral's replies with reasoning as a list**
   instead of text. And a mark that Gemini needs back after a tool call was lost when
   it came late through OpenRouter.
8. **The web UI lost the keyboard's place** whenever a button was busy.
9. **A test of mine reached Anthropic's real server.** About 40 requests with a made-up
   login went there, because requests for a Claude plan always do. They were refused or
   timed out, and held nothing but a test sentence. All tests now use an address on
   the same computer where nobody listens, and one test checks that.
10. **The long conversation for the small server took 494 s in one run,** instead of
    188 s in stage 5 and 205 s in the last run. The router sends byte for byte the same
    requests for a summary as in stage 5. That time, the small model wrote up to 1,910
    tokens for one part of it, and hightide's CPU makes 12 to 15 per second.

## Not tested, or only in part

- **DeepSeek with steps that another model wrote.** Its documentation demands the
  reasoning of every step and doesn't say what to do without it. The router sends a
  short note, then turns thinking off, then asks the next member.
- **The size limit for remembered reasoning,** 24 MB, was only tested with made-up
  replies.

## Known limits

- **Ollama and LM Studio don't say how many requests they run,** so other people's
  requests there stay invisible.
- A llama.cpp server goes on for a while after its caller hung up, up to 30 s on
  hightide. For a minute, the router doesn't count such a request as someone else's.
- Remembered reasoning is gone after a restart of the router. The conversation goes on
  without it.
- With several models behind one llama.cpp server, the type of a speech or voice model
  has to be chosen by hand. Voice conversations and cache groups don't work there.
- A conversation leaves a server that others have filled. The next member has to read
  it again, which costs time, or money if that member is a paid one.
