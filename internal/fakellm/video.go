package fakellm

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// More modes, for videos.
const (
	Forget = "forget" // it no longer knows any job
	Spoil  = "spoil"  // jobs fail
	Late   = "late"   // it begins the job, but answers only when released
)

// Film is a video job that the server was given.
type Film struct {
	ID      string
	Shape   string // whose API it was started with
	Fields  obj
	Stopped bool
	Asked   int // how often its state was asked for
	once    string
}

// Reel is what every video consists of.
var Reel = []byte("\x00\x00\x00\x18ftypmp42 not much of a film")

// Films returns the jobs so far.
func (s *Server) Films() (out []Film) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.films {
		out = append(out, *f)
	}
	return out
}

func (s *Server) videos(w http.ResponseWriter, r *http.Request, path string, body []byte) bool {
	if s.Others.Offers != nil && !strings.Contains(strings.Join(s.Others.Offers, " "), "videos") || s.Llama != nil {
		return false
	}
	shape, rest := "", ""
	for _, x := range [][2]string{{"/sdcpp/v1/vid_gen", "sdcpp"}, {"/sdcpp/v1/jobs/", "sdcpp"}, {"/interactions", "gemini"}, {"/videos/generations", "xai"}, {"/videos", "openai"}} {
		if i := strings.Index(path, x[0]); i >= 0 {
			shape, rest = x[1], strings.Trim(path[i+len(x[0]):], "/")
			break
		}
	}
	if shape == "" || rest == "models" {
		return false
	}
	if r.Method == "POST" && (rest == "" || rest == "edits" || rest == "extensions") {
		s.begin(w, r, shape, body)
		return true
	}
	id, more, _ := strings.Cut(rest, "/")
	id, _ = url.PathUnescape(id)
	var f *Film
	s.mu.Lock()
	for _, x := range s.films {
		if x.ID == id {
			f = x
		}
	}
	s.mu.Unlock()
	mode := s.mode("")
	if s.fail(w, chat, mode, "", nil, "") {
		return true
	}
	if mode == Pings {
		<-r.Context().Done()
		return true
	}
	if r.Method == "GET" && rest == "" && shape == "openai" {
		reply(w, 200, obj{"object": "list", "data": []any{}})
		return true
	}
	if f == nil || mode == Forget {
		reply(w, 404, obj{"error": obj{"message": "no such video"}})
		return true
	}
	if r.Method == "DELETE" || more == "cancel" {
		s.mu.Lock()
		f.Stopped = true
		s.mu.Unlock()
		reply(w, 200, obj{"id": id, "deleted": true})
		return true
	}
	if more == "content" {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", fmt.Sprint(len(Reel)))
		if v := r.URL.Query().Get("variant"); v != "" {
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Del("Content-Length")
			_, _ = w.Write([]byte("a " + v))
			return true
		}
		if mode == Cut {
			_, _ = w.Write(Reel[:9])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(Reel)
		return true
	}
	s.mu.Lock()
	f.Asked++
	s.mu.Unlock()
	reply(w, 200, s.about(r, f, mode))
	return true
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request, shape string, body []byte) {
	in := obj{}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			reply(w, 400, obj{"error": obj{"message": err.Error()}})
			return
		}
		for k, v := range r.MultipartForm.Value {
			in[k] = v[0]
		}
		for k, v := range r.MultipartForm.File {
			in[k] = fmt.Sprintf("a file of %d bytes", v[0].Size)
		}
	} else if json.Unmarshal(body, &in) != nil {
		reply(w, 400, obj{"error": obj{"message": "not JSON"}})
		return
	} else if len(in) == 0 {
		reply(w, 422, obj{"error": obj{"message": "prompt is required"}})
		return
	} else if v, _ := in["video"].(obj); shape == "openai" && v["url"] != nil {
		shape = "xai"
	} else if shape == "openai" && in["video"] == nil {
		shape = "openrouter" // the only one that begins videos with JSON here
	}
	model := str(in["model"])
	s.mu.Lock()
	s.seen = append(s.seen, &Seen{Path: r.URL.Path, Model: model, Header: r.Header.Clone(), Body: body, Gone: make(chan struct{})})
	retry, release, once := s.retry, s.release, r.Header.Get("Idempotency-Key")
	var f *Film
	for _, x := range s.films {
		if once != "" && x.once == once {
			f = x
		}
	}
	s.mu.Unlock()
	mode := s.mode(model)
	if s.fail(w, chat, mode, retry, in, string(body)) {
		return
	}
	if f == nil {
		s.mu.Lock()
		f = &Film{ID: fmt.Sprintf("%s-film-%d", s.Name, len(s.films)+1), Shape: shape, Fields: in, once: once}
		s.films = append(s.films, f)
		s.mu.Unlock()
	}
	switch mode {
	case CutEarly: // it has the job, but the answer is lost
		panic(http.ErrAbortHandler)
	case Pings:
		<-r.Context().Done()
		return
	case Late:
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	out := obj{"id": f.ID, "status": map[string]string{"openrouter": "pending", "gemini": "in_progress"}[shape]}
	if shape == "xai" {
		out = obj{"request_id": f.ID}
	} else if out["status"] == "" {
		out["status"] = "queued"
	}
	reply(w, map[string]int{"openrouter": 202, "sdcpp": 202}[shape]+map[string]int{"openai": 200, "xai": 200, "gemini": 200}[shape], out)
}

// about says how a job is getting on, the way each API does.
func (s *Server) about(r *http.Request, f *Film, mode string) obj {
	state := "done"
	switch {
	case f.Stopped:
		state = "stopped"
	case mode == SlowFirst:
		state = "running"
	case mode == Spoil:
		state = "failed"
	case mode == Refuse:
		state = "blocked"
	}
	word := func(running, done, stopped string) string {
		return map[string]string{"running": running, "done": done, "stopped": stopped, "failed": "failed", "blocked": "failed"}[state]
	}
	why := map[string]any{"failed": obj{"code": "internal_error", "message": "The GPU gave up."}, "blocked": obj{"code": "moderation_blocked", "message": "That is not allowed."}}[state]
	switch f.Shape {
	case "xai":
		out := obj{"status": word("pending", "done", "expired"), "error": why}
		if state == "done" {
			out["video"] = obj{"url": "http://" + r.Host + "/v1/videos/" + f.ID + "/content", "duration": 8}
		}
		return out
	case "openrouter":
		return obj{"id": f.ID, "status": word("in_progress", "completed", "cancelled"), "progress": 40, "usage": obj{"cost": 0.5}, "error": map[bool]any{true: "The GPU gave up.", false: nil}[why != nil]}
	case "gemini":
		out := obj{"id": f.ID, "status": word("in_progress", "completed", "cancelled"), "errors": []any{why}}
		if state == "done" {
			out["steps"] = []obj{{"type": "model_output", "content": []obj{{"type": "video", "mime_type": "video/mp4", "data": base64.StdEncoding.EncodeToString(Reel)}}}}
		}
		return out
	case "sdcpp":
		out := obj{"id": f.ID, "status": word("generating", "completed", "cancelled"), "error": why, "result": nil}
		if state == "done" {
			out["result"] = obj{"mime_type": "video/webm", "fps": 16, "frame_count": 32, "b64_json": base64.StdEncoding.EncodeToString(Reel)}
		}
		return out
	}
	return obj{"id": f.ID, "object": "video", "status": word("in_progress", "completed", "failed"), "progress": map[bool]int{true: 40, false: 100}[state == "running"], "seconds": "4", "size": "1280x720", "error": why}
}
