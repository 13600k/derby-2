package upstream

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/store"
)

// What Ollama 0.40.26 really answered for qwen3:0.6b, with the long texts cut
// out. The model itself could take 40,960 tokens, and the server gives it 4,096.
const ollamaQwen = `{"thinking":{"values":[false,true],"default":true},"modelfile":"…","parameters":"repeat_penalty                 1\nstop                           \"<|im_start|>\"\ntop_p                          0.95","template":"…","details":{"parent_model":"","format":"gguf","family":"qwen3","families":["qwen3"],"parameter_size":"751.63M","quantization_level":"Q4_K_M"},"model_info":{"general.architecture":"qwen3","qwen3.context_length":40960,"qwen3.embedding_length":1024},"capabilities":["completion","tools","thinking"],"serving_context_length":4096}`

// ollamaServer answers like Ollama. show holds the answer about each model.
func ollamaServer(t *testing.T, show map[string]string, ps string) *store.Endpoint {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		var ids []string
		for id := range show {
			ids = append(ids, fmt.Sprintf(`{"id":%q,"object":"model","created":1798170182,"owned_by":"library"}`, id))
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[`+strings.Join(ids, ",")+`]}`)
	})
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Model string `json:"model"`
		}
		if json.UnmarshalRead(r.Body, &q) != nil || show[q.Model] == "" {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":"model '`+q.Model+`' not found"}`)
			return
		}
		_, _ = io.WriteString(w, show[q.Model])
	})
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, ps) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &store.Endpoint{ID: "e", Kind: "ollama", BaseURL: srv.URL + "/v1", Auth: "none"}
}

func models(t *testing.T, e *store.Endpoint) map[string]Found {
	t.Helper()
	got, err := client("").Models(t.Context(), e, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Found{}
	for _, f := range got {
		if _, told := f.Reported["context_window"]; e.Kind != "llamacpp" && f.Cold == told {
			t.Errorf("without a window now, the one it told before must stand: %+v", f)
		}
		out[f.ID] = f
	}
	return out
}

func TestOllamaFacts(t *testing.T) {
	drop := func(s, cut string) string { return strings.Replace(s, cut, "", 1) }
	old := drop(ollamaQwen, `,"serving_context_length":4096`)
	got := models(t, ollamaServer(t, map[string]string{
		"qwen3:0.6b": ollamaQwen,
		"old":        strings.Replace(old, `top_p `, `num_ctx                        16384\ntop_p `, 1),
		"loaded":     old,
		"unknown":    old,
		"ancient":    `{"modelfile":"…","details":{"family":"llama"}}`,
		"gone":       "",
		"gpt-oss":    strings.Replace(ollamaQwen, `[false,true]`, `["low","medium","high"]`, 1),
		"eyes":       strings.Replace(ollamaQwen, `"tools","thinking"`, `"vision"`, 1),
		"embed":      `{"details":{"quantization_level":"F16"},"model_info":{"general.architecture":"bert","bert.context_length":512,"bert.embedding_length":384},"capabilities":["embedding"],"serving_context_length":512}`,
	}, `{"models":[{"name":"loaded","model":"loaded","context_length":8192}]}`))

	if len(got) != 9 {
		t.Fatalf("%d models: one without facts must not hide itself or others", len(got))
	}
	for id, want := range map[string]int{"qwen3:0.6b": 4096, "old": 16384, "loaded": 8192, "unknown": 0, "ancient": 0, "gone": 0, "embed": 512} {
		if n, _ := got[id].Reported.Int("context_window"); n != want {
			t.Errorf("%s: a window of %d, not %d", id, n, want)
		}
	}
	q := got["qwen3:0.6b"].Reported
	if q["tools"].V != true || q["reasoning"].V != true || q["quantization"].V != "Q4_K_M" || !reflect.DeepEqual(q["input_modalities"].V, []string{"text"}) {
		t.Errorf("%v", q)
	}
	if _, told := q["reasoning_always_on"]; told || len(got["qwen3:0.6b"].Rejects) > 0 {
		t.Error("this model can stop thinking, and takes every level")
	}
	if eyes := got["eyes"].Reported; eyes["tools"].V != false || eyes["reasoning"].V != false || !reflect.DeepEqual(eyes["input_modalities"].V, []string{"text", "image"}) {
		t.Errorf("%v", eyes)
	}
	if _, told := got["ancient"].Reported["tools"]; told {
		t.Error("an old version says nothing about tools, which is not a no")
	}
	if oss := got["gpt-oss"]; !reflect.DeepEqual(oss.Reported["reasoning_efforts"].V, []string{"low", "medium", "high"}) || oss.Reported["reasoning_always_on"].V != true ||
		!slices.Contains(oss.Rejects, "reasoning_effort.max") || !slices.Contains(oss.Rejects, "reasoning_effort.none") || slices.Contains(oss.Rejects, "reasoning_effort.low") {
		t.Errorf("%v %v", oss.Reported, oss.Rejects)
	}
	if em := got["embed"]; em.Type != caps.Embedding || em.Reported["dimensions"].V != 384 {
		t.Errorf("%+v", em)
	}
	if got["qwen3:0.6b"].Type != caps.Language {
		t.Errorf("%+v", got["qwen3:0.6b"])
	}
}

// A server with many models is not asked about all of them at the same moment,
// and one that hangs costs its facts, not the list.
func TestOllamaIsAskedGently(t *testing.T) {
	var now, most atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		ids := make([]string, 40)
		for i := range ids {
			ids[i] = fmt.Sprintf(`{"id":"m%d"}`, i)
		}
		_, _ = io.WriteString(w, `{"data":[`+strings.Join(ids, ",")+`]}`)
	})
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"m7"`) {
			<-r.Context().Done()
			return
		}
		time.Sleep(5 * time.Millisecond)
		_, _ = io.WriteString(w, ollamaQwen)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := askLimit
	askLimit = 200 * time.Millisecond
	defer func() { askLimit = old }()
	got := models(t, &store.Endpoint{ID: "e", Kind: "ollama", BaseURL: srv.URL + "/v1", Auth: "none"})
	known := 0
	for _, f := range got {
		if n, _ := f.Reported.Int("context_window"); n == 4096 {
			known++
		}
	}
	if len(got) != 40 || known != 39 || most.Load() > 8 {
		t.Fatalf("%d models, %d with a window, %d questions at once", len(got), known, most.Load())
	}
}

// The answers in LM Studio's documentation, cut down.
func TestLMStudioFacts(t *testing.T) {
	const v1 = `{"models":[
		{"type":"llm","publisher":"google","key":"google/gemma-3-12b","display_name":"Gemma 3 12B","quantization":{"name":"Q4_0","bits_per_weight":4},"loaded_instances":[{"id":"google/gemma-3-12b","config":{"context_length":8192,"parallel":4,"flash_attention":true}}],"max_context_length":131072,"capabilities":{"vision":true,"trained_for_tool_use":true}},
		{"type":"llm","key":"openai/gpt-oss-20b","quantization":{"name":"MXFP4"},"loaded_instances":[],"max_context_length":131072,"capabilities":{"vision":false,"trained_for_tool_use":true,"reasoning":{"allowed_options":["low","medium","high"],"default":"low"}}},
		{"type":"llm","key":"twice","loaded_instances":[{"id":"twice","config":{"context_length":32768,"parallel":1}},{"id":"twice:2","config":{"context_length":4096,"parallel":2}}],"max_context_length":32768,"capabilities":{"vision":false,"trained_for_tool_use":false,"reasoning":{"allowed_options":["off","on"],"default":"on"}}},
		{"type":"embedding","key":"text-embedding-nomic","loaded_instances":[],"max_context_length":2048}]}`
	const v0 = `{"object":"list","data":[
		{"id":"google/gemma-3-12b","object":"model","type":"vlm","quantization":"4bit","state":"loaded","max_context_length":131072,"loaded_context_length":8192,"capabilities":["tool_use"]},
		{"id":"openai/gpt-oss-20b","object":"model","type":"llm","quantization":"MXFP4","state":"not-loaded","max_context_length":131072},
		{"id":"text-embedding-nomic","object":"model","type":"embeddings","state":"not-loaded","max_context_length":2048}]}`
	serve := func(paths map[string]string) *store.Endpoint {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, ok := paths[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				body = `{"error":"Unexpected endpoint or method."}`
			}
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return &store.Endpoint{ID: "e", Kind: "lmstudio", BaseURL: srv.URL + "/v1", Auth: "none"}
	}
	list := `{"data":[{"id":"google/gemma-3-12b","object":"model"},{"id":"openai/gpt-oss-20b","object":"model"},{"id":"twice","object":"model"},{"id":"twice:2","object":"model"},{"id":"text-embedding-nomic","object":"model"}]}`

	got := models(t, serve(map[string]string{"/v1/models": list, "/api/v1/models": v1, "/api/v0/models": v0}))
	g := got["google/gemma-3-12b"]
	if n, _ := g.Reported.Int("context_window"); n != 8192 || g.Slots != 4 || g.Reported["tools"].V != true || g.Reported["quantization"].V != "Q4_0" || !reflect.DeepEqual(g.Reported["input_modalities"].V, []string{"text", "image"}) {
		t.Errorf("%+v", g)
	}
	oss := got["openai/gpt-oss-20b"]
	if _, known := oss.Reported.Int("context_window"); known || oss.Slots != 0 {
		t.Errorf("a model that isn't loaded has no window yet: %+v", oss)
	}
	if oss.Reported["reasoning"].V != true || !slices.Contains(oss.Rejects, "reasoning_effort.xhigh") {
		t.Errorf("%+v", oss)
	}
	for id, want := range map[string][2]int{"twice": {32768, 1}, "twice:2": {4096, 2}} {
		if n, _ := got[id].Reported.Int("context_window"); n != want[0] || got[id].Slots != want[1] {
			t.Errorf("%s: window %d, %d slots", id, n, got[id].Slots)
		}
	}
	if len(got["twice"].Rejects) > 0 || got["text-embedding-nomic"].Type != caps.Embedding {
		t.Errorf("%+v", got)
	}

	got = models(t, serve(map[string]string{"/v1/models": list, "/api/v0/models": v0})) // an older version
	g = got["google/gemma-3-12b"]
	if n, _ := g.Reported.Int("context_window"); n != 8192 || g.Reported["tools"].V != true || !reflect.DeepEqual(g.Reported["input_modalities"].V, []string{"text", "image"}) {
		t.Errorf("%+v", g)
	}
	if _, known := got["openai/gpt-oss-20b"].Reported.Int("context_window"); known {
		t.Error("the model's maximum was taken for its window")
	}

	if got = models(t, serve(map[string]string{"/v1/models": list})); len(got) != 5 { // without either
		t.Errorf("%v", got)
	}
}

// What llama.cpp b13642 answers when it starts a server for each model. It says
// most about a model that is loaded, and a question without autoload=false would
// load one.
func TestLlamaWithSeveralModels(t *testing.T) {
	const (
		router   = `{"role":"router","max_instances":4,"models_autoload":true,"model_alias":"llama-server","model_path":"none","default_generation_settings":{"params":null,"n_ctx":0},"build_info":"b13642-b580dc116"}`
		nameless = `{"error":{"code":400,"message":"model name is missing from the request","type":"invalid_request_error"}}`
		cold     = `{"error":{"code":400,"message":"model is not loaded","type":"invalid_request_error"}}`
		props    = `{"default_generation_settings":{"n_ctx":2048},"total_slots":2,"model_ftype":"Q4_K - Medium","modalities":{"vision":true,"video":false,"audio":false},"chat_template_caps":{"supports_parallel_tool_calls":true,"supports_tools":true,"reasoning_effort_levels":["low","high"],"reasoning_effort_rejected":["max"]},"is_sleeping":false}`
	)
	model := func(id, status, more string) string {
		return `{"id":"` + id + `","object":"model","owned_by":"llamacpp","status":{"value":"` + status + `"},"architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"context_length":2048` + more + `}`
	}
	hot, off := model("Qwen3-0.6B-Q4_K_M", "loaded", `,"meta":{"n_ctx":2048,"n_embd":1024,"ftype":"Q4_K - Medium"}`), model("Qwen3-0.6B-Q8_0", "unloaded", "")
	for name, list := range map[string]string{"several": hot + "," + off + "," + model("bge-small-f16", "unloaded", "") + "," + model("jina-rerank-q8", "loading", ""), "just one": off} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			status, body := 404, `{"error":{"code":404,"message":"File Not Found","type":"not_found_error"}}`
			switch q := r.URL.Query(); {
			case r.Method == "POST" && slices.Contains([]string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/embeddings", "/v1/rerank", "/v1/audio/transcriptions", "/v1/audio/speech"}, r.URL.Path):
				status, body = 400, nameless
			case r.Method == "POST":
			case r.URL.Path == "/v1/models":
				status, body = 200, `{"object":"list","data":[`+list+`]}`
			case r.URL.Path == "/props" && !q.Has("model"):
				status, body = 200, router
			case r.URL.Path == "/props" && q.Get("autoload") != "false":
				t.Errorf("%s: %s would load the model", name, r.URL)
			case r.URL.Path == "/props" && q.Get("model") == "Qwen3-0.6B-Q4_K_M":
				status, body = 200, props
			case r.URL.Path == "/props":
				status, body = 400, cold
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		d, err := client("").Detect(t.Context(), srv.URL, "")
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if d.Kind != "llamacpp" || len(d.Formats) != 3 || !slices.Equal(d.Services, []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Speaking}) {
			t.Errorf("%s: %s offers %v and %v", name, d.Kind, d.Formats, d.Services)
		}
		got := map[string]Found{}
		for _, f := range d.Models {
			got[f.ID] = f
		}
		for id, typ := range map[string]caps.Type{"Qwen3-0.6B-Q8_0": caps.Language, "bge-small-f16": caps.Embedding, "jina-rerank-q8": caps.Rerank} {
			f, listed := got[id]
			if name == "just one" && typ != caps.Language {
				continue
			}
			if n, _ := f.Reported.Int("context_window"); !listed || f.Type != typ || n != 2048 || !f.Cold || !reflect.DeepEqual(f.Reported["input_modalities"].V, []string{"text", "image"}) {
				t.Errorf("%s: %+v", name, f)
			}
			if _, known := f.Reported["tools"]; known {
				t.Errorf("%s: nobody said anything about tools in %+v", name, f)
			}
		}
		if f := got["Qwen3-0.6B-Q4_K_M"]; name == "several" && (f.Cold || f.Type != caps.Language || f.Slots != 2 || f.Reported["tools"].V != true || !reflect.DeepEqual(f.Reported["reasoning_efforts"].V, []string{"low", "high"}) || !slices.Contains(f.Rejects, "reasoning_effort.max")) {
			t.Errorf("%+v", f)
		}
	}
}

func TestLlamaReasoningLevels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			_, _ = io.WriteString(w, `{"total_slots":1,"chat_template_caps":{"supports_tools":true,"supports_reasoning_effort":true,"reasoning_effort_levels":["low","medium","high"],"reasoning_effort_rejected":["minimal","xhigh","max"]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"q","object":"model"}]}`)
	}))
	defer srv.Close()
	q := models(t, &store.Endpoint{ID: "e", Kind: "llamacpp", BaseURL: srv.URL + "/v1", Auth: "none"})["q"]
	if !reflect.DeepEqual(q.Reported["reasoning_efforts"].V, []string{"low", "medium", "high"}) || q.Reported["reasoning"].V != true {
		t.Errorf("%v", q.Reported)
	}
	for _, s := range []string{"reasoning_effort.max", "output_config.effort.max", "reasoning.effort.max"} { // one name for each API it speaks
		if !slices.Contains(q.Rejects, s) {
			t.Errorf("%s would be sent", s)
		}
	}
	if slices.Contains(q.Rejects, "reasoning_effort.high") {
		t.Error("a level it takes would be left out")
	}
}
