package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		f := dialect.Chat
		if r.Header.Get("anthropic-version") != "" {
			f = dialect.Messages
		}
		s.refuse(w, f, fail)
		return
	}
	entries := s.Entries(s.Store.Snapshot(), k.Allows)
	if r.URL.Query().Has("client_version") { // only Codex sends this
		writeJSON(w, 200, caps.CodexCatalog(entries))
		return
	}
	writeJSON(w, 200, caps.Listing(entries))
}

func (s *Server) oneModel(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	cfg := s.Store.Snapshot()
	for _, e := range s.Entries(cfg, k.Allows) {
		if e.ID == r.PathValue("id") {
			writeJSON(w, 200, caps.One(e))
			return
		}
	}
	_, fail = s.find(cfg, k, r.PathValue("id"))
	if fail == nil {
		fail = &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Code: "model_not_found", Message: "There is no such model."}
	}
	s.refuse(w, dialect.Chat, fail)
}

const guide = `# derby2

> An inference router. Each model here is a group of the same model on several
> endpoints. When one endpoint fails, the router uses another, so you can keep
> calling the same address.

Send your API key as "Authorization: Bearer <key>" or "x-api-key: <key>".

## APIs

- POST /v1/responses: OpenAI Responses
- POST /v1/messages: Anthropic Messages, and /v1/messages/count_tokens
- POST /v1/chat/completions: OpenAI Chat Completions
- POST /v1/embeddings: vectors of texts, as in OpenAI's API
- POST /v1/rerank: sorts documents by how well they answer a query, as in
  Cohere's API. Scores can only be compared within one reply
- POST /v1/audio/transcriptions and /v1/audio/translations: speech to text
- POST /v1/audio/speech: text to speech
- POST /v1/images/generations and /v1/images/edits: pictures, always as base64
- GET /v1/realtime?model=<model>, as a WebSocket: a conversation by voice, with
  the events of OpenAI's Realtime API. If an endpoint fails, another one goes on
  with the conversation. Ask for turn detection yourself if you want it
- POST /v1/videos, /v1/videos/edits and /v1/videos/extensions: begin a video, as
  in OpenAI's API. GET /v1/videos/{id} says how far it is, its /content gives the
  video, and DELETE stops it. Fetch videos soon, because endpoints delete them
- GET /v1/models: every model with its type, limits, features, prices and speed

A model works with the APIs of its type, which "derby2.apis" lists. The first
three work with every language model. Tool calls, images, reasoning and structured
output are translated when an endpoint speaks another format. "derby2" in each
model entry says what all endpoints of the model can do. A value of null means
it is not known for all of them.

## Headers in replies

- x-derby2-request-id: quote this when something looks wrong
- x-derby2-member: the endpoint that answered
- x-derby2-attempts: how many were tried
- x-derby2-dropped: optional settings that endpoint does not support
- x-derby2-shortened: how many of the earliest turns were replaced by a summary,
  because only a smaller endpoint was available. Nothing is lost: send the whole
  conversation next time as usual
- x-derby2-session: the session this request was counted under

## Headers you may send

- x-derby2-session: a name for the piece of work you are doing. Keeping it the
  same between requests keeps you on the endpoint that has your prompt cached.
- x-derby2-agent and x-derby2-parent: for subagents, a name for each
- Idempotency-Key, for POST /v1/videos: a name for this one video. Sending the
  request again with it gives you the same video, and doesn't cost anything

## Errors

- 429: a limit of your API key. Wait for retry-after. If x-should-retry is
  false, waiting a moment will not help.
- 503: every endpoint of the model is resting. Try again after retry-after.
- 400 "prompt is too long" or context_length_exceeded: shorten or summarise the
  conversation.
- 400 loop_detected: you repeated the same tool call with the same result. Try
  something else.
- 400 wrong_api: the model is of another type. The message says where to call it.
- 502 outcome_unknown: an endpoint broke off while a video was requested, so it
  may or may not be in the making. Ask again only if it may cost twice.
- Audio that ends with a broken connection is incomplete. Send the request again.
- An error event in a stream: the endpoint broke off. Discard that reply, do not
  run its tool calls, and send the request again.
`

func (s *Server) llms(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	var b strings.Builder
	b.WriteString(guide)
	if k, fail := s.key(r); fail == nil { // the list is only for those with a key
		b.WriteString("\n## Models\n\n")
		for _, e := range s.Entries(s.Store.Snapshot(), k.Allows) {
			fmt.Fprintf(&b, "- %s", e.ID)
			if e.AliasOf != "" {
				fmt.Fprintf(&b, ": another name for %s\n", e.AliasOf)
				continue
			}
			var facts []string
			if e.Type != caps.Language {
				facts = append(facts, "for "+strings.Join(caps.InfoOf(e.Type).APIs, ", "))
			}
			if n := e.Merged.Int("dimensions"); n > 0 {
				facts = append(facts, fmt.Sprintf("vectors of %d numbers", n))
			}
			if v := e.Merged.List("voices"); len(v) > 0 {
				facts = append(facts, "voices "+strings.Join(v[:min(len(v), 20)], ", "))
			}
			if n := e.Merged.Int("context_window"); n > 0 {
				facts = append(facts, fmt.Sprintf("%d tokens of context", n))
			}
			if in := e.Merged.List("input_modalities"); len(in) > 0 {
				facts = append(facts, "accepts "+strings.Join(in, ", "))
			}
			if e.Description != "" {
				facts = append(facts, strings.ReplaceAll(e.Description, "\n", " "))
			}
			if len(facts) > 0 {
				b.WriteString(": " + strings.Join(facts, "; "))
			}
			b.WriteString("\n")
		}
	}
	_, _ = w.Write([]byte(b.String()))
}
