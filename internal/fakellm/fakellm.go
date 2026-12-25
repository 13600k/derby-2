// Package fakellm is a model server for tests. It speaks every format the
// router can call and fails on demand. Its streams are written by hand, not
// with the router's own encoders, so it can catch their mistakes.
package fakellm

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Modes the server can be in. The model name picks one, or Set does.
const (
	OK          = "ok"
	RateLimit   = "rate-limit"
	Quota       = "quota"
	Overloaded  = "overloaded"
	Auth        = "auth"
	Forbidden   = "forbidden"
	Broken      = "broken"            // 500
	NoModel     = "no-model"          // 404
	SlowFirst   = "slow-first"        // no output until released
	Pings       = "pings"             // keep-alives, but never any output
	Stall       = "stall"             // stops midway and says nothing more
	Cut         = "cut"               // drops the connection midway
	CutEarly    = "cut-early"         // drops it before any output
	ErrorFirst  = "error-first"       // 200, then an error as the first event
	ErrorMid    = "error-mid"         // an error event midway
	TooLong     = "too-long"          //
	BadRequest  = "bad-request"       //
	NoSampling  = "no-sampling"       // rejects temperature
	NoOld       = "no-old-reasoning"  // rejects reasoning written elsewhere
	Refuse      = "refuse"            //
	RefuseTool  = "refuse-after-tool" // a whole tool call, then a refusal
	Tool        = "tool"              // calls the first tool offered
	Think       = "think"             // reasons, then answers
	ThinkTool   = "think-tool"        // reasons, then calls the first tool offered
	ThinkTwice  = "think-twice"       // reasons, answers, reasons again and calls the first tool offered
	SilentThink = "silent-think"      // starts reasoning, then waits to be released
	Long        = "long"              // many pieces of text, Delay apart
)

type Options struct {
	Name   string        // said in replies, so tests can tell servers apart
	Key    string        // when set, requests need it
	Delay  time.Duration // pause between pieces of a reply
	Window int           // tokens that fit, 0 for any number
	// Cuts makes it act like Ollama: a conversation that doesn't fit loses its
	// oldest messages in the Chat and Messages APIs, without a word. Only the
	// Responses API refuses it.
	Cuts bool
	Rule Rule // when set, it refuses what breaks the rule
	Bare bool // refusals have no "error" around them, like Mistral's
	// Reasons says where it puts its reasoning: "reasoning" or, by default,
	// "reasoning_content" in the Chat API, "content" for a list the way Mistral
	// does it, "details" for signed pieces the way OpenRouter does it, "inline"
	// for a <think> section at the start of the text.
	Reasons string
	Signs   bool   // it has Claude's rules for reasoning, in the Messages API
	Llama   *Llama // when set, it also acts like a llama.cpp server with slots
	Load    *Load  // when set, it says how busy it is
	Others  Others // for the APIs beside those for language models
	Voice   Voice  // for realtime sessions
}

// Seen is one request the server received.
type Seen struct {
	Path   string
	Model  string
	Header http.Header
	Body   []byte
	Cut    bool          // it dropped messages without a word
	Gone   chan struct{} // closed when the caller hangs up or the reply ends
}

type Server struct {
	Options
	mu       sync.Mutex
	modes    map[string]string
	retry    string
	seen     []*Seen
	prefixes map[string]bool
	signed   map[string]bool // where it has written reasoning
	release  chan struct{}
	count    int    // requests until later becomes the mode
	later    string // empty when nothing will change
	lives    []*live
	heard    []Heard
	sessions int
	talking  int
	films    []*Film
}

func New(o Options) *Server {
	if o.Name == "" {
		o.Name = "fake"
	}
	return &Server{Options: o, modes: map[string]string{}, prefixes: map[string]bool{}, release: make(chan struct{})}
}

// Set puts one model, or every model when model is empty, into a mode.
func (s *Server) Set(model, mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modes[model] = mode
}

// After puts every model into a mode once n more requests were answered.
func (s *Server) After(n int, mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count, s.later = n, mode
}

// RetryAfter sets the header sent with rate limits.
func (s *Server) RetryAfter(v string) { s.mu.Lock(); s.retry = v; s.mu.Unlock() }

// Release lets every waiting reply continue.
func (s *Server) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.release)
	s.release = make(chan struct{})
}

// Requests returns the model calls received so far.
func (s *Server) Requests() []*Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Seen(nil), s.seen...)
}

func (s *Server) mode(model string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count--; s.count < 0 && s.later != "" {
		s.modes[""], s.later = s.later, ""
	}
	if m := s.modes[model]; m != "" {
		return m
	}
	if m := s.modes[""]; m != "" {
		return m
	}
	name, _, _ := strings.Cut(model, ":")
	switch name {
	case RateLimit, Quota, Overloaded, Auth, Forbidden, Broken, NoModel, SlowFirst, Pings, Stall, Cut, CutEarly, ErrorFirst, ErrorMid, TooLong,
		BadRequest, NoSampling, NoOld, Refuse, RefuseTool, Tool, Think, ThinkTool, ThinkTwice, SilentThink, Long, Ignore, Fewer, Forget, Spoil, Late:
		return name
	}
	return OK
}

type obj = map[string]any

func js(v any) []byte { b, _ := json.Marshal(v, json.Deterministic(true)); return b }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(js(v))
}

const (
	chat      = "chat"
	responses = "responses"
	messages  = "messages"
	gemini    = "gemini"
)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, load := r.URL.Path, s.load()
	switch {
	case path == "/_control":
		q := r.URL.Query()
		if q.Has("mode") {
			s.Set(q.Get("model"), q.Get("mode"))
		}
		if q.Has("retry_after") {
			s.RetryAfter(q.Get("retry_after"))
		}
		if q.Has("space") {
			s.Become(q.Get("space"))
		}
		if q.Has("release") {
			s.Release()
		}
		s.become(q)
		reply(w, 200, obj{"ok": true})
		return
	case load != nil && load.serve(w, r):
		return
	case s.Llama != nil && (path == "/props" || strings.HasPrefix(path, "/slots") || r.Method == "GET" && path == "/v1/models"):
		s.Llama.serve(s, w, r)
		return
	case path == "/health":
		reply(w, 200, obj{"status": "ok"})
		return
	}
	if s.Key != "" {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if got == "" {
			got = r.Header.Get("x-api-key") + r.Header.Get("x-goog-api-key")
		}
		if got != s.Key {
			reply(w, 401, obj{"error": obj{"type": "authentication_error", "code": "invalid_api_key", "message": "Incorrect API key provided: " + got}})
			return
		}
	}
	if strings.HasSuffix(path, "/realtime") && r.Header.Get("Upgrade") != "" && (s.Others.Offers == nil && s.Llama == nil || slices.Contains(s.Others.Offers, "realtime")) {
		s.realtime(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return
	}
	format, model := "", ""
	switch {
	case r.Method == "GET" && strings.HasSuffix(path, "/models"):
		names := []string{"ok", "tool"}
		if load != nil && load.Model != "" {
			names = []string{load.Model}
		}
		list := []obj{}
		for _, n := range names {
			list = append(list, obj{"id": n, "object": "model", "owned_by": "fakellm"})
		}
		reply(w, 200, obj{"object": "list", "data": list})
		return
	case path == "/v1/completions" && load != nil:
		s.complete(w, r, load)
		return
	case strings.HasSuffix(path, "/messages/count_tokens"):
		reply(w, 200, obj{"input_tokens": len(body) / 4})
		return
	case strings.HasSuffix(path, "/chat/completions"):
		format = chat
	case strings.HasSuffix(path, "/responses"):
		format = responses
	case strings.HasSuffix(path, "/messages"):
		format = messages
	case strings.HasSuffix(path, ":streamGenerateContent"):
		format = gemini
		model = strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ":streamGenerateContent")
	default:
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !s.videos(w, r, path, body) && (r.Method != "POST" || !s.other(w, r, path, body)) {
			http.NotFound(w, r)
		}
		return
	}
	var in obj
	if err := json.Unmarshal(body, &in, jsontext.AllowInvalidUTF8(true)); err != nil {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": "not JSON"}})
		return
	}
	if format != gemini {
		model, _ = in["model"].(string)
	}
	if model == "" {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": "model is required"}})
		return
	}

	tokens := len(body) / 4
	long := s.Window > 0 && tokens > s.Window
	rec := &Seen{Path: path, Model: model, Header: r.Header.Clone(), Body: body, Cut: long && s.Cuts && format != responses, Gone: make(chan struct{})}
	defer close(rec.Gone)
	s.mu.Lock()
	s.seen = append(s.seen, rec)
	retry, release := s.retry, s.release
	cached := s.prefixes[prefixOf(in)]
	s.prefixes[prefixOf(in)] = true
	s.mu.Unlock()

	mode := s.mode(model)
	switch {
	case rec.Cut:
		tokens = s.Window
	case long && s.Cuts:
		reply(w, 400, obj{"error": obj{"message": fmt.Sprintf("request (%d tokens) exceeds the available context size (%d tokens), try increasing it", tokens, s.Window), "type": "invalid_request_error", "param": nil, "code": nil}})
		return
	case long:
		mode = TooLong
	}
	if s.fail(w, format, mode, retry, in, string(body)) || s.breaks(w, format, in) {
		return
	}
	if s.Signs && format == messages {
		if msg := s.signatures(in); msg != "" {
			reply(w, 400, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": msg}})
			return
		}
	}
	if s.Llama != nil { // a request that was turned away never reaches a slot
		was, leave := s.Llama.sit(in, tokens+7)
		cached = was
		defer leave()
	}
	if load != nil {
		defer load.begin(r)()
	}
	if stream, _ := in["stream"].(bool); !stream && format != gemini {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": "the fake server only streams"}})
		return
	}
	s.stream(w, r, format, mode, in, cached, tokens, release)
}

// complete answers a request of the old completions API, the second half once it
// is released.
func (s *Server) complete(w http.ResponseWriter, r *http.Request, load *Load) {
	s.mu.Lock()
	release := s.release
	s.mu.Unlock()
	defer load.begin(r)()
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, `data: {"choices":[{"text":"Hello "}]}`+"\n\n")
	_ = http.NewResponseController(w).Flush()
	select {
	case <-release:
		_, _ = io.WriteString(w, `data: {"choices":[{"text":"from `+s.Name+`"}]}`+"\n\ndata: [DONE]\n\n")
	case <-r.Context().Done():
	}
}

// prefixOf stands for a prompt cache entry: the instructions and first turn.
func prefixOf(in obj) string {
	first := any(nil)
	for _, k := range []string{"messages", "input", "contents"} {
		if l, ok := in[k].([]any); ok && len(l) > 0 {
			first = l[0]
		}
	}
	return string(js([]any{in["model"], in["system"], in["instructions"], first}))
}

func (s *Server) fail(w http.ResponseWriter, format, mode, retry string, in obj, body string) bool {
	e := func(status int, typ, code, msg string) bool {
		switch format {
		case messages:
			reply(w, status, obj{"type": "error", "error": obj{"type": typ, "message": msg}, "request_id": "req_fake"})
		case gemini:
			reply(w, status, obj{"error": obj{"code": status, "status": strings.ToUpper(typ), "message": msg}})
		default:
			reply(w, status, obj{"error": obj{"type": typ, "code": code, "message": msg, "param": nil}})
		}
		return true
	}
	switch mode {
	case RateLimit:
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		return e(429, "rate_limit_error", "rate_limit_exceeded", "Rate limit reached")
	case Quota:
		if format == messages || format == gemini {
			return e(402, "billing_error", "", "Your organization has run out of credits")
		}
		return e(429, "insufficient_quota", "credit_balance_exhausted", "You have run out of credits")
	case Overloaded:
		return e(503, "overloaded_error", "server_is_overloaded", "Overloaded")
	case Auth:
		return e(401, "authentication_error", "invalid_api_key", "Invalid key")
	case Forbidden:
		return e(403, "permission_error", "", "Not allowed")
	case Broken:
		return e(500, "api_error", "server_error", "Internal error")
	case NoModel:
		return e(404, "not_found_error", "model_not_found", "No such model")
	case TooLong:
		return e(400, "invalid_request_error", "context_length_exceeded", "prompt is too long: 9999 tokens > 1000 maximum")
	case BadRequest:
		return e(400, "invalid_request_error", "", "tools.0: that is not right")
	case NoSampling:
		if _, ok := in["temperature"]; ok {
			reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "code": "unsupported_parameter", "param": "temperature", "message": "Unsupported parameter: 'temperature' is not supported with this model."}})
			return true
		}
	case NoOld:
		if strings.Contains(body, `"encrypted_content":"`) || strings.Contains(body, `"signature":"`) {
			return e(400, "invalid_request_error", "invalid_encrypted_content", "messages.1.content.0: Invalid `signature` in `thinking` block")
		}
	}
	return false
}

type step struct {
	kind string // text, think, tool
	name string
	text []string
}

// started returns the beginning of a reply that the caller wants continued.
func started(in obj) string {
	l, _ := in["messages"].([]any)
	if len(l) == 0 {
		return ""
	}
	m, _ := l[len(l)-1].(map[string]any)
	if m["role"] != "assistant" {
		return ""
	}
	return str(m["content"])
}

// goOn leaves out what was already said.
func (s *step) goOn(said string) {
	for said != "" && len(s.text) > 0 {
		n := min(len(said), len(s.text[0]))
		if s.text[0][:n] != said[:n] {
			return // it was another server's name
		}
		if said = said[n:]; n < len(s.text[0]) {
			s.text = append([]string{s.text[0][n:]}, s.text[1:]...)
			return
		}
		s.text = s.text[1:]
	}
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, format, mode string, in obj, cached bool, tokens int, release chan struct{}) {
	steps, stop := []step{{kind: "text", text: []string{"Hello ", "from ", s.Name}}}, "end"
	call := step{kind: "tool", name: firstTool(in), text: []string{`{"path":`, `"a.txt"}`}}
	mode, with, _ := strings.Cut(mode, "+") // "cut+long" cuts a long reply
	if with == "" {
		with = mode
	}
	switch with {
	case Tool:
		steps, stop = []step{call}, "tool"
	case Refuse:
		steps, stop = []step{{kind: "text", text: []string{"I can't "}}}, "refusal"
	case RefuseTool:
		steps, stop = []step{call}, "refusal"
	case Think, SilentThink, "thought": // "cut+thought" cuts the text that follows
		steps = append([]step{{kind: "think", text: []string{"Let me ", "think."}}}, steps...)
	case ThinkTool:
		steps, stop = []step{{kind: "think", text: []string{"Let me ", "think."}}, call}, "tool"
	case ThinkTwice:
		again := step{kind: "think", text: []string{"Which ", "file?"}}
		steps, stop = []step{{kind: "think", text: []string{"Let me ", "think."}}, steps[0], again, call}, "tool"
	case Long:
		steps[0].text = nil
		for i := range 200 {
			steps[0].text = append(steps[0].text, fmt.Sprintf("%d ", i))
		}
	}
	if s.Llama != nil || in["continue_final_message"] == true {
		steps[len(steps)-1].goOn(started(in))
	}
	read := 0
	if cached {
		read = tokens * 3 / 4
	}
	if s.Reasons == "inline" && steps[0].kind == "think" {
		inline := step{kind: "text", text: []string{"<thi", "nk>\nLet me ", "think.\n</th", "ink>\n\n"}}
		if steps[1].kind == "text" {
			inline.text = append(inline.text, steps[1].text...)
			steps = steps[1:]
		}
		steps = append([]step{inline}, steps[1:]...)
	}
	p := &printer{format: format, model: str(in["model"]), in: tokens - read, cached: read, reasons: s.Reasons, sign: func([]any, string) string { return "sig-" + str(in["model"]) }}
	if s.Signs {
		p.sign = func(said []any, text string) string { return s.sign(in, said, text) }
	}
	events := p.all(steps, stop)
	if with == "thought" {
		p.half = slices.IndexFunc(events, func(e string) bool { return strings.Contains(e, "Hello ") }) + 1
	}

	fl := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(e string) bool {
		_, err := io.WriteString(w, e)
		fl.Flush()
		return err == nil
	}
	wait := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-r.Context().Done():
			return false
		}
	}
	switch mode {
	case SlowFirst:
		if !wait(release) {
			return
		}
	case CutEarly:
		if format != gemini { // its first event already holds text
			send(events[0])
		}
		panic(http.ErrAbortHandler)
	case ErrorFirst:
		send(p.fail())
		return
	case Pings:
		for {
			if !send(p.ping()) {
				return
			}
			select {
			case <-release:
				return
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	half := p.half
	for i, e := range events {
		if i == half {
			switch mode {
			case Stall, SilentThink:
				if !wait(release) || mode == Stall {
					return
				}
			case Cut:
				panic(http.ErrAbortHandler)
			case ErrorMid:
				send(p.fail())
				return
			}
		}
		if !send(e) {
			return
		}
		if s.Delay > 0 {
			select {
			case <-time.After(s.Delay):
			case <-r.Context().Done():
				return
			}
		}
	}
}

func str(v any) string { t, _ := v.(string); return t }

func firstTool(in obj) string {
	tools, _ := in["tools"].([]any)
	if len(tools) == 0 {
		return "read_file"
	}
	t, _ := tools[0].(map[string]any)
	if f, ok := t["function"].(map[string]any); ok {
		return str(f["name"])
	}
	if d, ok := t["functionDeclarations"].([]any); ok && len(d) > 0 {
		f, _ := d[0].(map[string]any)
		return str(f["name"])
	}
	return str(t["name"])
}

// printer writes one format's stream.
type printer struct {
	format, model string
	in, cached    int
	seq           int
	half          int // the event after the first piece of output
	reasons       string
	sign          func(said []any, text string) string
}

func (p *printer) data(v any) string { return "data: " + string(js(v)) + "\n\n" }

func (p *printer) named(name string, v obj) string {
	v["type"] = name
	if p.format == responses {
		v["sequence_number"] = p.seq
		p.seq++
	}
	return "event: " + name + "\ndata: " + string(js(v)) + "\n\n"
}

func (p *printer) ping() string {
	if p.format == messages {
		return p.named("ping", obj{})
	}
	return ": waiting\n\n"
}

func (p *printer) fail() string {
	switch p.format {
	case messages:
		return p.named("error", obj{"error": obj{"type": "overloaded_error", "message": "Overloaded"}})
	case responses:
		return p.named("response.failed", obj{"response": obj{"id": "resp_fake", "status": "failed", "error": obj{"code": "server_is_overloaded", "message": "Overloaded"}}})
	case gemini:
		return p.data(obj{"error": obj{"code": 503, "status": "UNAVAILABLE", "message": "Overloaded"}})
	}
	return p.data(obj{"error": obj{"code": "server_is_overloaded", "type": "service_unavailable_error", "message": "Overloaded"}})
}

func (p *printer) all(steps []step, stop string) []string {
	var out []string
	add := func(e string) { out = append(out, e) }
	mark := func() {
		if p.half == 0 {
			p.half = len(out)
		}
	}
	switch p.format {
	case chat:
		chunk := func(delta obj, finish any) string {
			return p.data(obj{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "created": 1, "model": p.model, "choices": []obj{{"index": 0, "delta": delta, "finish_reason": finish}}})
		}
		add(chunk(obj{"role": "assistant", "content": ""}, nil))
		for _, s := range steps {
			for i, t := range s.text {
				switch s.kind {
				case "text":
					add(chunk(obj{"content": t}, nil))
				case "think":
					switch p.reasons {
					case "content":
						add(chunk(obj{"content": []obj{{"type": "thinking", "thinking": []obj{{"type": "text", "text": t}}}}}, nil))
					case "reasoning":
						add(chunk(obj{"reasoning": t}, nil))
					case "details":
						add(chunk(obj{"reasoning": t, "reasoning_details": []obj{{"type": "reasoning.text", "text": t, "index": 0, "format": "anthropic-claude-v1"}}}, nil))
						if i == len(s.text)-1 {
							add(chunk(obj{"reasoning_details": []obj{{"type": "reasoning.text", "signature": "or-sig", "index": 0, "format": "anthropic-claude-v1"}}}, nil))
						}
					default:
						add(chunk(obj{"reasoning_content": t}, nil))
					}
				case "tool":
					c := obj{"index": 0, "function": obj{"arguments": t}}
					delta := obj{"tool_calls": []obj{c}}
					if i == 0 {
						c["id"], c["type"], c["function"] = "call_fake", "function", obj{"name": s.name, "arguments": t}
						if p.reasons == "details" { // what Gemini needs back with the call
							delta["reasoning_details"] = []obj{{"type": "reasoning.encrypted", "data": "gem", "id": "call_fake", "index": 1, "format": "google-gemini-v1"}}
						}
					}
					add(chunk(delta, nil))
				}
				mark()
			}
		}
		add(chunk(obj{}, map[string]string{"end": "stop", "tool": "tool_calls", "refusal": "content_filter"}[stop]))
		add(p.data(obj{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "created": 1, "model": p.model, "choices": []obj{},
			"usage": obj{"prompt_tokens": p.in + p.cached, "completion_tokens": 7, "total_tokens": p.in + p.cached + 7, "prompt_tokens_details": obj{"cached_tokens": p.cached}}}))
		add("data: [DONE]\n\n")

	case messages:
		add(p.named("message_start", obj{"message": obj{"id": "msg_fake", "type": "message", "role": "assistant", "model": p.model, "content": []obj{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": obj{"input_tokens": p.in, "cache_read_input_tokens": p.cached, "cache_creation_input_tokens": 0, "output_tokens": 1}}}))
		var said []any
		for i, s := range steps {
			block, kind, key := obj{"type": "text", "text": ""}, "text_delta", "text"
			switch s.kind {
			case "think":
				block, kind, key = obj{"type": "thinking", "thinking": "", "signature": ""}, "thinking_delta", "thinking"
			case "tool":
				block, kind, key = obj{"type": "tool_use", "id": "toolu_fake", "name": s.name, "input": obj{}}, "input_json_delta", "partial_json"
			}
			add(p.named("content_block_start", obj{"index": i, "content_block": block}))
			for _, t := range s.text {
				add(p.named("content_block_delta", obj{"index": i, "delta": obj{"type": kind, key: t}}))
				mark()
			}
			if s.kind == "think" {
				add(p.named("content_block_delta", obj{"index": i, "delta": obj{"type": "signature_delta", "signature": p.sign(said, strings.Join(s.text, ""))}}))
			} else if s.kind == "text" {
				said = append(said, obj{"type": "text", "text": strings.Join(s.text, "")})
			}
			add(p.named("content_block_stop", obj{"index": i}))
		}
		reason := map[string]string{"end": "end_turn", "tool": "tool_use", "refusal": "refusal"}[stop]
		add(p.named("message_delta", obj{"delta": obj{"stop_reason": reason, "stop_sequence": nil}, "usage": obj{"output_tokens": 7}}))
		add(p.named("message_stop", obj{}))

	case responses:
		resp := func(status string, output []obj) obj {
			return obj{"id": "resp_fake", "object": "response", "created_at": 1, "status": status, "model": p.model, "output": output, "error": nil, "incomplete_details": nil}
		}
		add(p.named("response.created", obj{"response": resp("in_progress", []obj{})}))
		var items []obj
		for i, s := range steps {
			whole := strings.Join(s.text, "")
			switch s.kind {
			case "text":
				id := "msg_" + strconv.Itoa(i)
				add(p.named("response.output_item.added", obj{"output_index": i, "item": obj{"id": id, "type": "message", "role": "assistant", "status": "in_progress", "content": []obj{}}}))
				add(p.named("response.content_part.added", obj{"output_index": i, "item_id": id, "content_index": 0, "part": obj{"type": "output_text", "text": "", "annotations": []obj{}}}))
				for _, t := range s.text {
					add(p.named("response.output_text.delta", obj{"output_index": i, "item_id": id, "content_index": 0, "delta": t}))
					mark()
				}
				part := obj{"type": "output_text", "text": whole, "annotations": []obj{}}
				add(p.named("response.output_text.done", obj{"output_index": i, "item_id": id, "content_index": 0, "text": whole}))
				add(p.named("response.content_part.done", obj{"output_index": i, "item_id": id, "content_index": 0, "part": part}))
				items = append(items, obj{"id": id, "type": "message", "role": "assistant", "status": "completed", "content": []obj{part}})
			case "think":
				id := "rs_" + strconv.Itoa(i)
				add(p.named("response.output_item.added", obj{"output_index": i, "item": obj{"id": id, "type": "reasoning", "summary": []obj{}}}))
				add(p.named("response.reasoning_summary_part.added", obj{"output_index": i, "item_id": id, "summary_index": 0, "part": obj{"type": "summary_text", "text": ""}}))
				for _, t := range s.text {
					add(p.named("response.reasoning_summary_text.delta", obj{"output_index": i, "item_id": id, "summary_index": 0, "delta": t}))
					mark()
				}
				items = append(items, obj{"id": id, "type": "reasoning", "summary": []obj{{"type": "summary_text", "text": whole}}, "encrypted_content": "enc-" + p.model})
			case "tool":
				id := "fc_" + strconv.Itoa(i)
				add(p.named("response.output_item.added", obj{"output_index": i, "item": obj{"id": id, "type": "function_call", "status": "in_progress", "call_id": "call_fake", "name": s.name, "arguments": ""}}))
				for _, t := range s.text {
					add(p.named("response.function_call_arguments.delta", obj{"output_index": i, "item_id": id, "delta": t}))
					mark()
				}
				add(p.named("response.function_call_arguments.done", obj{"output_index": i, "item_id": id, "arguments": whole}))
				items = append(items, obj{"id": id, "type": "function_call", "status": "completed", "call_id": "call_fake", "name": s.name, "arguments": whole})
			}
			add(p.named("response.output_item.done", obj{"output_index": i, "item": items[len(items)-1]}))
		}
		end := resp("completed", items)
		end["usage"] = obj{"input_tokens": p.in + p.cached, "output_tokens": 7, "total_tokens": p.in + p.cached + 7, "input_tokens_details": obj{"cached_tokens": p.cached}, "output_tokens_details": obj{"reasoning_tokens": 0}}
		name := "response.completed"
		if stop == "refusal" {
			name = "response.incomplete"
			end["status"], end["incomplete_details"] = "incomplete", obj{"reason": "content_filter"}
		}
		add(p.named(name, obj{"response": end}))

	case gemini:
		chunk := func(part obj, finish string) string {
			c := obj{"index": 0, "content": obj{"role": "model", "parts": []obj{part}}}
			if finish != "" {
				c["finishReason"] = finish
			}
			return p.data(obj{"responseId": "gem_fake", "modelVersion": p.model, "candidates": []obj{c},
				"usageMetadata": obj{"promptTokenCount": p.in + p.cached, "cachedContentTokenCount": p.cached, "candidatesTokenCount": 7, "totalTokenCount": p.in + p.cached + 7}})
		}
		for _, s := range steps {
			if s.kind == "tool" {
				var args any
				_ = json.Unmarshal([]byte(strings.Join(s.text, "")), &args)
				add(chunk(obj{"functionCall": obj{"name": s.name, "args": args}, "thoughtSignature": "gsig"}, ""))
				mark()
				continue
			}
			for _, t := range s.text {
				part := obj{"text": t}
				if s.kind == "think" {
					part["thought"] = true
				}
				add(chunk(part, ""))
				mark()
			}
		}
		add(chunk(obj{"text": ""}, map[string]string{"end": "STOP", "tool": "STOP", "refusal": "SAFETY"}[stop]))
	}
	return out
}
