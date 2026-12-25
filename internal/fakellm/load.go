package fakellm

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Load makes the fake server say how busy it is, the way a real program does. Its
// own replies count too, for as long as it works on them.
type Load struct {
	As     string        // llamacpp, vllm, sglang, ollama or lmstudio
	Slots  int           // how many it runs at once, if the program says so
	Linger time.Duration // how long it goes on after a caller hung up

	mu        sync.Mutex
	running   int // from elsewhere
	waiting   int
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
	paths := map[string][]string{"llamacpp": {"/props", "/slots"}, "vllm": {"/metrics"}, "sglang": {"/metrics"}, "ollama": {"/api/ps"}, "lmstudio": {"/api/v1/models"}}[l.As]
	at := slices.Index(paths, r.URL.Path)
	if at < 0 {
		return false
	}
	l.mu.Lock()
	if at == 0 {
		l.questions++
	}
	running, waiting, cold, hanging := l.running+l.own, l.waiting, l.cold, l.hanging
	l.mu.Unlock()
	if hanging {
		<-r.Context().Done()
		return true
	}
	switch r.URL.Path {
	case "/props":
		reply(w, 200, obj{"total_slots": l.Slots, "endpoint_slots": true, "endpoint_metrics": false, "is_sleeping": cold})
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
			_, _ = fmt.Fprintf(w, "# TYPE %s gauge\n%s{model_name=\"ok\"} %d.0\n", names[i], names[i], n)
		}
	case "/api/ps":
		models := []obj{{"name": "ok:latest"}}
		if cold {
			models = []obj{}
		}
		reply(w, 200, obj{"models": models})
	default:
		loaded := `{"id":"ok","config":{"parallel":` + fmt.Sprint(l.Slots) + `}}`
		if cold {
			loaded = ""
		}
		_, _ = io.WriteString(w, strings.Replace(`{"models":[{"type":"llm","key":"ok","loaded_instances":[*]}]}`, "*", loaded, 1))
	}
	return true
}
