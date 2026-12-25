package fakellm

import (
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Llama makes the fake server act like llama.cpp: it holds one conversation per
// slot, and can save them to a folder it shares with others. Like the real one,
// it loads any file without checking where it came from.
type Llama struct {
	Quant, Build string
	Folder       *Folder

	mu    sync.Mutex
	slots [2]held
	Calls []string // saves and restores, in order
	Break string   // the action that fails
}

type held struct {
	prefix string
	tokens int
	busy   int // requests that run there
}

// Folder is storage that several servers share.
type Folder struct {
	mu    sync.Mutex
	files map[string]held
}

// Restart empties every slot.
func (l *Llama) Restart() { l.mu.Lock(); l.slots = [2]held{}; l.mu.Unlock() }

// Intrude puts another conversation into a slot, as someone who calls the
// server directly would.
func (l *Llama) Intrude(slot, tokens int) {
	l.mu.Lock()
	l.slots[slot] = held{prefix: "someone else", tokens: tokens}
	l.mu.Unlock()
}

// Work has someone else's request run in a slot, until it is called again with
// false.
func (l *Llama) Work(slot int, on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.slots[slot] = held{prefix: "someone else", tokens: 50}
	if on {
		l.slots[slot].busy = 1
	}
}

// Did returns the saves and restores so far, and forgets them.
func (l *Llama) Did() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := strings.Join(l.Calls, " ")
	l.Calls = nil
	return out
}

func (l *Llama) sit(in obj, tokens int) (cached bool, leave func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, _ := in["id_slot"].(float64)
	at := &l.slots[int(n)%len(l.slots)]
	cached = at.prefix == prefixOf(in)
	*at = held{prefixOf(in), tokens, at.busy + 1}
	return cached, func() {
		l.mu.Lock()
		at.busy = max(at.busy-1, 0)
		l.mu.Unlock()
	}
}

func (l *Llama) serve(s *Server, w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case r.URL.Path == "/props":
		reply(w, 200, obj{"total_slots": len(l.slots), "model_ftype": l.Quant, "build_info": l.Build, "model_path": "/models/m.gguf",
			"modalities": obj{"vision": false, "video": false, "audio": false}, "chat_template_caps": obj{"supports_tools": true, "supports_parallel_tool_calls": true, "reasoning_effort_levels": []string{}}})
	case r.URL.Path == "/v1/models":
		reply(w, 200, obj{"object": "list", "data": []obj{{"id": "ok", "object": "model", "meta": obj{"size": 1000, "n_params": 100}}}})
	case r.URL.Path == "/slots":
		out := []obj{}
		for i, h := range l.slots {
			out = append(out, obj{"id": i, "n_prompt_tokens": h.tokens, "is_processing": h.busy > 0})
		}
		reply(w, 200, out)
	default:
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/slots/"))
		for l.slots[n].busy > 0 && r.Context().Err() == nil { // it waits for the slot
			l.mu.Unlock()
			time.Sleep(time.Millisecond)
			l.mu.Lock()
		}
		var in struct{ Filename string }
		_ = json.UnmarshalRead(r.Body, &in, json.MatchCaseInsensitiveNames(true))
		action := r.URL.Query().Get("action")
		l.Calls = append(l.Calls, action)
		l.Folder.mu.Lock()
		defer l.Folder.mu.Unlock()
		if l.Folder.files == nil {
			l.Folder.files = map[string]held{}
		}
		got, ok := l.Folder.files[in.Filename]
		switch {
		case l.Break == action || action == "restore" && !ok:
			reply(w, 400, obj{"error": obj{"message": "Unable to " + action + " slot"}})
		case action == "save":
			l.Folder.files[in.Filename] = l.slots[n]
			reply(w, 200, obj{"id_slot": n, "n_saved": l.slots[n].tokens - 1, "n_written": l.slots[n].tokens * 1000})
		default:
			l.slots[n] = got
			reply(w, 200, obj{"id_slot": n, "n_restored": got.tokens - 1})
		}
	}
}
