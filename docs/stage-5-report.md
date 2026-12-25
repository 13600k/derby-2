# Stage 5 report: voice conversations and videos

Finished 2026-12-24. It runs on hightide. For the tests there were two more servers,
llama.cpp with LFM3-Audio 2B, which are removed again together with the model.

**No real video has been made yet.** The smallest usable video model needs about 4 GB
of files. Making, following, stopping and downloading videos was tested against the
fake server only.

## What was measured on the real servers

| Case | Result |
|---|---|
| A conversation through OpenAI's JavaScript SDK, written and spoken | Works. The model knows what was said before |
| Its server is killed between two turns | The other one goes on within 2 s and knows the conversation. The agent's connection stays open |
| Its server is killed midway through a reply | The reply ends as failed, and the other server answers the question again on the same connection |
| Two conversations at once, then a third | Each gets a server of its own. The third is refused, and a place is free again after hanging up |
| The key is revoked during a conversation | The connection is closed at once |
| Both servers are killed | The agent gets an error and is hung up on |
| A server that makes no videos | The test says so without starting a job, and the agent gets an error |

The drills of all stages ran again, 136 checks in all. 134 passed at once. The other
two are explained below, and passed when their drills were repeated after the last
change. All Go tests pass with the race detector, and 14 of 14 browser tests pass.
`govulncheck` and `npm audit` found no known vulnerabilities.

## What the tests turned up

1. **After a loss midway through a reply, the question was not answered.** llama.cpp
   takes no earlier replies, so the router tells it the conversation in its
   instructions. But it refuses to answer before it has a message of its own, and the
   agent got an error. Whatever nobody has replied to yet is now sent as messages. The
   fake server was more lenient than the real one, and now refuses as well.
2. **A server that hangs also held up the agent.** While the router asked it about a
   video, the agent's own question and the admin page waited too. They now get the
   last known state after 5 s at most.
3. **Summaries could lose a short message.** When a conversation is shortened for a
   smaller model, what the user said in short messages is meant to stay word for word.
   With larger windows, a few longer messages could push them out. Short ones now go
   first. This was a mistake of stage 2. It came to light because the small test model
   answered 83 instead of 7319 in one run. That answer itself was probably the model's
   own mistake: at its window size, the message is kept. The drill now checks what is
   sent to the model, not only what it answers.
4. **The voice drill gave up too early** in its last step, just before the router hung
   up. It now waits for that.
5. **OpenAI's JavaScript SDK turns `http://` into `wss://`.** Without HTTPS, its
   `baseURL` has to begin with `ws://`. The README says so.

## Not tested, or only in part

- **No provider was tried live:** OpenAI, xAI and OpenRouter for conversations and
  videos, and Gemini for videos, are built from their documentation. So is vLLM-Omni.
- **Whether spoken replies can be understood.** The router passes them on, but this
  small model's speech was gibberish here, also when asked without the router.
- **Turn detection on a real server.** llama.cpp has none.

## Known limits

- Gemini Live, WebRTC, short-lived client keys and sessions that only transcribe are
  not supported.
- llama.cpp gives no transcripts. After a move, the new server gets the recordings
  again, but of spoken replies it only knows that there were some.
- An agent that counts on OpenAI's automatic turn detection has to ask for it if one
  of the members may lack it. Then the router uses only members that have it.
- A video stays with the member that started it. If that member is gone for an hour,
  the job ends as failed. If it is unclear whether a job was started, the agent gets
  the error `outcome_unknown`, and the router doesn't try another member, so that you
  don't pay twice.
- The free test of a video member proves that the server and key work, not that a
  video would succeed.
- OpenAI has shut down its own video API and marks this part of its SDK as
  deprecated. It still works with the router.
