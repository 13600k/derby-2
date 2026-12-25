package fakellm

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Load makes the fake server say how busy it is, the way a real program does. Its
// own replies count too, for as long as it works on them.
type Load struct {
	As     string        // llamacpp, vllm, sglang, ollama or lmstudio
	Model  string        // what it runs, "ok" if empty
	Slots  int           // how many it runs at once, if the program says so
	Shy    bool          // it tells the window only of a loaded model, like an older Ollama
	Linger time.Duration // how long it goes on after a caller hung up
	// Several makes a llama.cpp server start another one for each model, and say
	// most only about a model that is loaded.
	Several bool

	mu        sync.Mutex
	running   int // from elsewhere
	waiting   int
	window    int
	own       int
	cold      bool
	hanging   bool
	questions int
}

// Fill has others send requests to the server.
func (l *Load) Fill(running, waiting int) {
	l.mu.Lock()
	l.running, l.waiting = running, waiting
	l.mu.Unlock()
}

// Resize sets how long a conversation can be, for a program that says so.
func (l *Load) Resize(tokens int) { l.mu.Lock(); l.window = tokens; l.mu.Unlock() }

// Unload takes the model out of memory, until the next request.
func (l *Load) Unload() { l.mu.Lock(); l.cold = true; l.mu.Unlock() }

// Hang keeps the server from answering questions about its load.
func (l *Load) Hang(on bool) { l.mu.Lock(); l.hanging = on; l.mu.Unlock() }

// Questions returns how often it was asked about its load.
func (l *Load) Questions() int { l.mu.Lock(); defer l.mu.Unlock(); return l.questions }

// begin counts a request until the function it returns is called.
func (l *Load) begin(r *http.Request) (end func()) {
	add := func(n int) { l.mu.Lock(); l.own += n; l.mu.Unlock() }
	add(1)
	l.mu.Lock()
	l.cold = false
	l.mu.Unlock()
	return func() {
		if r.Context().Err() != nil && l.Linger > 0 {
			time.AfterFunc(l.Linger, func() { add(-1) })
			return
		}
		add(-1)
	}
}

func (l *Load) serve(w http.ResponseWriter, r *http.Request) bool {
	paths := map[string][]string{"llamacpp": {"/props", "/slots"}, "vllm": {"/metrics"}, "sglang": {"/metrics"}, "ollama": {"/api/ps", "/api/show"}, "lmstudio": {"/api/v1/models"}}[l.As]
	if l.Several {
		paths = append(paths, "/models", "/v1/models")
	}
	at := slices.Index(paths, r.URL.Path)
	if at < 0 {
		return false
	}
	about := r.URL.Query()
	l.mu.Lock()
	if at == 0 && !about.Has("model") {
		l.questions++
	}
	if about.Has("model") && about.Get("autoload") != "false" {
		l.cold = false // a question loads the model too
	}
	running, waiting, window, cold, hanging := l.running+l.own, l.waiting, l.window, l.cold, l.hanging
	l.mu.Unlock()
	name := l.name()
	if hanging {
		<-r.Context().Done()
		return true
	}
	if l.Several {
		refuse := func(why string) {
			reply(w, 400, obj{"error": obj{"code": 400, "message": why, "type": "invalid_request_error"}})
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			state := "loaded"
			if cold {
				state = "unloaded"
			}
			reply(w, 200, obj{"object": "list", "data": []obj{{"id": name, "object": "model", "status": obj{"value": state}, "architecture": obj{"input_modalities": []string{"text"}, "output_modalities": []string{"text"}}, "context_length": window}}})
			return true
		case at == 0 && !about.Has("model"):
			reply(w, 200, obj{"role": "router", "default_generation_settings": obj{"n_ctx": 0}})
			return true
		case !about.Has("model"):
			refuse("model name is missing from the request")
			return true
		case about.Get("model") != name:
			refuse("model '" + about.Get("model") + "' not found")
			return true
		case cold:
			refuse("model is not loaded")
			return true
		}
	}
	switch r.URL.Path {
	case "/props":
		out := obj{"total_slots": l.Slots, "endpoint_slots": true, "endpoint_metrics": false, "is_sleeping": cold}
		if l.Several {
			out["default_generation_settings"], out["chat_template_caps"] = obj{"n_ctx": window}, obj{"supports_tools": true, "reasoning_effort_levels": []string{"low", "high"}, "reasoning_effort_rejected": []string{"max"}}
		}
		reply(w, 200, out)
	case "/slots":
		out := []obj{}
		for i := range l.Slots {
			out = append(out, obj{"id": i, "is_processing": i < running})
		}
		reply(w, 200, out)
	case "/metrics":
		names := []string{"vllm:num_requests_running", "vllm:num_requests_waiting"}
		if l.As == "sglang" {
			names = []string{"sglang:num_running_reqs", "sglang:num_queue_reqs"}
		}
		for i, n := range []int{running, waiting} {
			_, _ = fmt.Fprintf(w, "# TYPE %s gauge\n%s{model_name=%q} %d.0\n", names[i], names[i], name, n)
		}
	case "/api/ps":
		models := []obj{{"name": tagged(name), "context_length": window}}
		if cold {
			models = []obj{}
		}
		reply(w, 200, obj{"models": models})
	case "/api/show":
		var in struct {
			Model string `json:"model"`
		}
		if json.UnmarshalRead(r.Body, &in) != nil || tagged(in.Model) != tagged(name) {
			reply(w, 404, obj{"error": "model not found"})
			break
		}
		out := obj{"capabilities": []string{"completion", "tools", "thinking"}, "details": obj{"quantization_level": "Q4_K_M"}}
		if window > 0 && !l.Shy {
			out["serving_context_length"] = window
		}
		reply(w, 200, out)
	default:
		loaded := []obj{{"id": name, "config": obj{"parallel": l.Slots, "context_length": window}}}
		if cold {
			loaded = []obj{}
		}
		reply(w, 200, obj{"models": []obj{{"type": "llm", "key": name, "loaded_instances": loaded}}})
	}
	return true
}

func (l *Load) name() string { return cmp.Or(l.Model, "ok") }

func tagged(name string) string {
	if strings.Contains(name, ":") {
		return name
	}
	return name + ":latest"
}

// become changes what the server is, and how busy others keep it.
func (s *Server) become(q url.Values) {
	n := func(k string) int { v, _ := strconv.Atoi(q.Get(k)); return v }
	s.mu.Lock()
	defer s.mu.Unlock()
	if q.Has("rule") {
		s.Rule = map[string]Rule{"mistral": MistralRules, "system-first": SystemFirst(400), "alternate": Alternate}[q.Get("rule")]
	}
	if q.Has("as") {
		s.Load = &Load{As: q.Get("as"), Model: q.Get("model"), Slots: n("slots")}
	}
	if s.Load == nil {
		return
	}
	if q.Has("window") {
		s.Load.Resize(n("window"))
	}
	if q.Has("running") || q.Has("waiting") {
		s.Load.Fill(n("running"), n("waiting"))
	}
	if q.Has("unload") {
		s.Load.Unload()
	}
}

func (s *Server) load() *Load { s.mu.Lock(); defer s.mu.Unlock(); return s.Load }
