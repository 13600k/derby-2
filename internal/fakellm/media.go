package fakellm

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
)

// More modes, for the other APIs.
const (
	Ignore = "ignore" // answers, but pays no heed to dimensions and formats
	Fewer  = "fewer"  // leaves out the last vector, score or picture
)

// Others says how the server behaves for embeddings, audio and so on.
type Others struct {
	Offers []string          // like "embeddings" or "audio/speech"; nil means all
	Space  string            // servers with the same one have the same embedding model
	Spaces map[string]string // of single models
	Size   int               // numbers per vector, 8 if not set
	Batch  int               // texts it takes at once, 0 for any number
	URLs   string            // when set, pictures come as links below this address
}

// Become makes the server run another embedding model.
func (s *Server) Become(space string) { s.mu.Lock(); s.Others.Space = space; s.mu.Unlock() }

// Vector is what a server of a space sends for a text, before its own rounding.
func Vector(space, text string, size int) []float64 {
	out, sum := make([]float64, size), 0.0
	for i := range out {
		h := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%d", space, text, i))
		out[i] = float64(int32(binary.LittleEndian.Uint32(h[:]))) / math.MaxInt32
		sum += out[i] * out[i]
	}
	for i := range out {
		out[i] /= math.Sqrt(sum)
	}
	return out
}

var others = []string{"embeddings", "embed", "rerank", "audio/transcriptions", "audio/translations", "audio/speech", "images/generations", "images/edits"}

// Picture is what the server draws.
var Picture = []byte("\x89PNG\r\n\x1a\n not much of a picture")

func (s *Server) other(w http.ResponseWriter, r *http.Request, path string, body []byte) bool {
	i := slices.IndexFunc(others, func(o string) bool { return strings.HasSuffix(path, "/"+o) })
	if i < 0 || s.Others.Offers != nil && !slices.Contains(s.Others.Offers, others[i]) || s.Others.Offers == nil && s.Llama != nil {
		return false
	}
	what, in, files := others[i], obj{}, 0
	r.Body = io.NopCloser(bytes.NewReader(body))
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			reply(w, 400, obj{"error": obj{"message": err.Error()}})
			return true
		}
		for k, v := range r.MultipartForm.Value {
			in[k] = v[0]
		}
		for _, f := range r.MultipartForm.File {
			files += len(f)
		}
	} else if json.Unmarshal(body, &in) != nil {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": "not JSON"}})
		return true
	}
	model := str(in["model"])
	if model == "" {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": "model is required"}})
		return true
	}
	rec := &Seen{Path: path, Model: model, Header: r.Header.Clone(), Body: body, Gone: make(chan struct{})}
	defer close(rec.Gone)
	s.mu.Lock()
	s.seen = append(s.seen, rec)
	retry, release, o := s.retry, s.release, s.Others
	s.mu.Unlock()
	mode := s.mode(model)
	if s.fail(w, chat, mode, retry, in, string(body)) {
		return true
	}
	switch mode {
	case SlowFirst:
		select {
		case <-release:
		case <-r.Context().Done():
			return true
		}
	case CutEarly:
		panic(http.ErrAbortHandler)
	}
	bad := func(msg string) bool {
		reply(w, 400, obj{"error": obj{"type": "invalid_request_error", "message": msg}})
		return true
	}
	// The last pieces of a reply never come in some modes.
	pieces := func(kind string, all ...[]byte) {
		w.Header().Set("Content-Type", kind)
		for i, p := range all {
			if i == (len(all)+1)/2 {
				switch mode {
				case Cut:
					panic(http.ErrAbortHandler)
				case Stall:
					<-r.Context().Done()
					return
				}
			}
			_, _ = w.Write(p)
			w.(http.Flusher).Flush()
			time.Sleep(s.Delay)
		}
	}
	less := 0
	if mode == Fewer {
		less = 1
	}
	stream := in["stream"] == true || in["stream"] == "true"
	switch what {
	case "embeddings", "embed":
		list, ok := in["input"].([]any)
		if t, one := in["input"].(string); one {
			list, ok = []any{t}, true
		}
		if what == "embed" {
			list, ok = in["texts"].([]any)
		}
		if !ok || len(list) == 0 {
			return bad("input is required")
		}
		if o.Batch > 0 && len(list) > o.Batch {
			return bad(fmt.Sprintf("too many inputs: %d, at most %d", len(list), o.Batch))
		}
		size := o.Size
		if size == 0 {
			size = 8
		}
		if d, ok := in["dimensions"].(float64); ok && mode != Ignore {
			size = int(d)
		}
		space := o.Space
		if v, ok := o.Spaces[model]; ok {
			space = v
		}
		data, floats := []obj{}, []any{}
		for i, t := range list[:len(list)-less] {
			v := Vector(space, fmt.Sprint(t), size)
			v[0] += 0.0001 * float64(s.Name[0]) // each server rounds in its own way
			one := obj{"object": "embedding", "index": i, "embedding": v}
			if floats = append(floats, v); in["encoding_format"] == "base64" {
				var b []byte
				for _, x := range v {
					b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(x)))
				}
				one["embedding"] = base64.StdEncoding.EncodeToString(b)
			}
			data = append(data, one)
		}
		if what == "embed" {
			reply(w, 200, obj{"id": "x", "embeddings": obj{"float": floats}, "meta": obj{"billed_units": obj{"input_tokens": 3 * len(list)}}})
			return true
		}
		reply(w, 200, obj{"object": "list", "model": model, "data": data, "usage": obj{"prompt_tokens": 3 * len(list), "total_tokens": 3 * len(list)}})
	case "rerank":
		docs, _ := in["documents"].([]any)
		if len(docs) == 0 || str(in["query"]) == "" {
			return bad("query and documents are required")
		}
		list := []obj{}
		for i, d := range docs[:len(docs)-less] {
			n := 0
			for _, word := range strings.Fields(strings.ToLower(str(in["query"]))) {
				if strings.Contains(strings.ToLower(fmt.Sprint(d)), word) {
					n++
				}
			}
			list = append(list, obj{"index": i, "relevance_score": float64(n) / 10})
		}
		reply(w, 200, obj{"id": "rr", "results": list, "usage": obj{"total_tokens": 5 * len(docs)}})
	case "audio/transcriptions", "audio/translations":
		if files == 0 {
			return bad("file is required")
		}
		text := " Hello from " + s.Name + "."
		if what == "audio/translations" || in["translate"] == "true" {
			text = " Hello in English from " + s.Name + "."
		}
		if stream && mode != Ignore {
			pieces("text/event-stream", []byte("data: {\"type\":\"transcript.text.delta\",\"delta\":\"Hello \"}\n\n"),
				fmt.Appendf(nil, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"from %s.\"}\n\n", s.Name),
				fmt.Appendf(nil, "data: {\"type\":\"transcript.text.done\",\"text\":\"Hello from %s.\",\"usage\":{\"type\":\"tokens\",\"input_tokens\":30,\"output_tokens\":6}}\n\n", s.Name))
			return true
		}
		out := obj{"text": text, "usage": obj{"type": "duration", "seconds": 90}}
		if in["response_format"] == "verbose_json" && mode != Ignore {
			out["duration"], out["language"] = 90, "english"
			out["segments"] = []obj{{"id": 0, "start": 0, "end": 1.5, "text": text}}
		}
		reply(w, 200, out)
	case "audio/speech":
		if str(in["input"]) == "" {
			return bad("input is required")
		}
		start, kind := "RIFF\x00\x00\x00\x00WAVE", "audio/wav"
		if in["response_format"] != "wav" && mode != Ignore {
			start, kind = "ID3\x04", "audio/mpeg"
		}
		pieces(kind, []byte(start), []byte(strings.Repeat("a", 5000)), []byte(strings.Repeat("b", 5000)), []byte("end from "+s.Name))
	case "images/generations", "images/edits":
		if str(in["prompt"]) == "" || what == "images/edits" && files == 0 && in["image"] == nil && in["images"] == nil {
			return bad("prompt and image are required")
		}
		one := obj{"b64_json": base64.StdEncoding.EncodeToString(Picture)}
		if o.URLs != "" {
			one = obj{"url": o.URLs + "/horse.png"}
		}
		if stream && mode != Ignore {
			name := map[string]string{"images/generations": "image_generation", "images/edits": "image_edit"}[what]
			event := func(typ string) []byte {
				return fmt.Appendf(nil, "event: %s.%s\ndata: %s\n\n", name, typ, js(obj{"type": name + "." + typ, "b64_json": one["b64_json"]}))
			}
			pieces("text/event-stream", event("partial_image"), event("completed"))
			return true
		}
		n := 1
		if v, ok := in["n"].(float64); ok {
			n = int(v)
		}
		list := []obj{}
		for range n - less {
			list = append(list, one)
		}
		reply(w, 200, obj{"created": 1, "data": list, "usage": obj{"input_tokens": 10, "output_tokens": 1000 * n}})
	}
	return true
}
