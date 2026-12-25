package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/store"
)

// What llama.cpp b13642 really said about itself, without the long parts.
const (
	llamaIs    = `{"default_generation_settings":{"n_ctx":32768},"total_slots":2,"model_alias":"qwen3-0.6b","model_path":"/models/Qwen3-0.6B-Q8_0.gguf","endpoint_slots":true,"endpoint_props":false,"endpoint_metrics":false,"build_info":"b13642-b580dc116","is_sleeping":false}`
	llamaSlots = `[{"id":0,"n_ctx":32768,"speculative":false,"is_processing":true,"id_task":268,"n_prompt_tokens":39,"n_prompt_tokens_processed":12,"n_prompt_tokens_cache":3},{"id":1,"n_ctx":32768,"speculative":false,"is_processing":false,"id_task":239,"n_prompt_tokens":14337}]`
	// Its router mode, after its README.
	llamaRouter = `{"role":"router","max_instances":4,"models_autoload":true,"model_alias":"llama-server","model_path":"none","default_generation_settings":{"n_ctx":0}}`
)

func llamaModels(status string) string {
	return `{"data":[{"id":"other:Q4_K_M","status":{"value":"loaded"}},{"id":"m","in_cache":true,"status":{"value":"` + status + `"}}]}`
}

// What the others say, after their documentation. Ollama's is a real answer.
const (
	vllmSays = `# HELP vllm:num_requests_running Number of requests in model execution batches.
# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="org/m"} 3.0
vllm:num_requests_running{engine="1",model_name="org/m"} 2.0
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="org/m"} 0.0
vllm:num_requests_waiting_by_reason{engine="0",model_name="org/m",reason="capacity"} 7.0
vllm:kv_cache_usage_perc{engine="0",model_name="org/m"} 0.41
vllm:kv_cache_usage_perc{engine="1",model_name="org/m"} 0.12
`
	sglangSays = `sglang:num_running_reqs{engine_type="unified",model_name="m",tp_rank="0"} 5.0
sglang:num_queue_reqs{engine_type="unified",model_name="m",tp_rank="0"} 0.0
sglang:token_usage{engine_type="unified",model_name="m",tp_rank="0"} 0.28
`
	ollamaRuns = `{"models":[{"name":"m:latest","model":"m:latest","size":807162347,"digest":"7df6","details":{"format":"gguf"},"expires_at":"2026-12-24T23:53:54.301059-05:00","size_vram":807162347,"context_length":4096,"runner":"llamacpp"}]}`
	studioNew  = `{"models":[{"type":"llm","key":"m","loaded_instances":[{"id":"m","config":{"context_length":8192,"parallel":4}}]},{"type":"llm","key":"cold","loaded_instances":[]}]}`
	studioOld  = `{"data":[{"id":"m","type":"llm","state":"loaded","loaded_context_length":8192},{"id":"cold","type":"llm","state":"not-loaded"}]}`
)

func TestLoad(t *testing.T) {
	yes, no := true, false
	metrics := "llamacpp:requests_processing 2\nllamacpp:requests_deferred 3\n"
	for _, x := range []struct {
		name, kind, model string
		says              map[string]string
		want              Load
		asked             string // in order
	}{
		{"llama.cpp", "llamacpp", "m", map[string]string{"/props": llamaIs, "/slots": llamaSlots}, Load{Running: 1, Slots: 2, Counted: true, Loaded: &yes, Taken: []int{0}}, "/props /slots"},
		{"llama.cpp, all slots taken", "llamacpp", "m", map[string]string{"/props": llamaIs, "/slots": strings.ReplaceAll(llamaSlots, "false,\"id_task", "true,\"id_task")}, Load{Running: 2, Slots: 2, Counted: true, Loaded: &yes, Taken: []int{0, 1}}, "/props /slots"},
		{"llama.cpp asleep", "llamacpp", "m", map[string]string{"/props": strings.Replace(llamaIs, `"is_sleeping":false`, `"is_sleeping":true`, 1)}, Load{Slots: 2, Loaded: &no, Counted: true}, "/props"},
		{"llama.cpp without slots", "llamacpp", "m", map[string]string{"/props": strings.Replace(strings.Replace(llamaIs, `"endpoint_slots":true`, `"endpoint_slots":false`, 1), `"endpoint_metrics":false`, `"endpoint_metrics":true`, 1), "/metrics": metrics}, Load{Running: 2, Waiting: 3, Slots: 2, Counted: true, Full: true, Loaded: &yes}, "/props /metrics"},
		{"llama.cpp that hides both", "llamacpp", "m", map[string]string{"/props": strings.Replace(llamaIs, `"endpoint_slots":true`, `"endpoint_slots":false`, 1)}, Load{Slots: 2, Loaded: &yes}, "/props"},
		{"llama.cpp as a router", "llamacpp", "m", map[string]string{"/props": llamaRouter, "/models": llamaModels("loaded"), "/slots?autoload=false&model=m": llamaSlots}, Load{Running: 1, Slots: 2, Counted: true, Loaded: &yes, Taken: []int{0}}, "/props /models /slots?autoload=false&model=m"},
		{"its model isn't loaded", "llamacpp", "m", map[string]string{"/props": llamaRouter, "/models": llamaModels("unloaded")}, Load{Loaded: &no}, "/props /models"},
		{"its model is loading", "llamacpp", "m", map[string]string{"/props": llamaRouter, "/models": llamaModels("loading")}, Load{Loaded: &no}, "/props /models"},
		{"its model sleeps", "llamacpp", "m", map[string]string{"/props": llamaRouter, "/models": llamaModels("sleeping")}, Load{Loaded: &no}, "/props /models"},
		{"vLLM", "vllm", "org/m", map[string]string{"/metrics": vllmSays}, Load{Running: 5, Counted: true, Lag: 2 * time.Second}, "/metrics"},
		{"vLLM under another name", "vllm", "adapter", map[string]string{"/metrics": vllmSays}, Load{Running: 5, Counted: true, Lag: 2 * time.Second}, "/metrics"},
		{"vLLM with a queue", "vllm", "org/m", map[string]string{"/metrics": strings.Replace(vllmSays, "model_name=\"org/m\"} 0.0", "model_name=\"org/m\"} 4.0", 1)}, Load{Running: 5, Waiting: 4, Counted: true, Full: true, Lag: 2 * time.Second}, "/metrics"},
		{"vLLM without memory", "vllm", "org/m", map[string]string{"/metrics": strings.Replace(strings.ReplaceAll(vllmSays, "kv_cache_usage_perc", "gpu_cache_usage_perc"), "0.41", "0.99", 1)}, Load{Running: 5, Counted: true, Full: true, Lag: 2 * time.Second}, "/metrics"},
		{"several models behind one address", "vllm", "b", map[string]string{"/metrics": "vllm:num_requests_running{model_name=\"a\"} 9\nvllm:num_requests_running{model_name=\"b\"} 1\nvllm:num_requests_waiting{model_name=\"a\"} 9\n"}, Load{Running: 1, Counted: true, Lag: 2 * time.Second}, "/metrics"},
		{"SGLang", "sglang", "m", map[string]string{"/metrics": sglangSays}, Load{Running: 5, Counted: true, Lag: 30 * time.Second}, "/metrics"},
		{"SGLang with a queue", "sglang", "m", map[string]string{"/metrics": strings.Replace(sglangSays, "} 0.0", "} 2.0", 1)}, Load{Running: 5, Waiting: 2, Counted: true, Full: true, Lag: 30 * time.Second}, "/metrics"},
		{"Ollama", "ollama", "m", map[string]string{"/api/ps": ollamaRuns}, Load{Loaded: &yes}, "/api/ps"},
		{"Ollama without the model", "ollama", "cold", map[string]string{"/api/ps": ollamaRuns}, Load{Loaded: &no}, "/api/ps"},
		{"Ollama's cloud", "ollama", "gpt-oss:120b-cloud", map[string]string{"/api/ps": ollamaRuns}, Load{}, ""},
		{"LM Studio", "lmstudio", "m", map[string]string{"/api/v1/models": studioNew}, Load{Slots: 4, Loaded: &yes}, "/api/v1/models"},
		{"LM Studio without the model", "lmstudio", "cold", map[string]string{"/api/v1/models": studioNew}, Load{Loaded: &no}, "/api/v1/models"},
		{"an old LM Studio", "lmstudio", "m", map[string]string{"/api/v0/models": studioOld}, Load{Loaded: &yes}, "/api/v1/models /api/v0/models"},
		{"an old LM Studio without the model", "lmstudio", "cold", map[string]string{"/api/v0/models": studioOld}, Load{Loaded: &no}, "/api/v1/models /api/v0/models"},
	} {
		t.Run(x.name, func(t *testing.T) {
			e, asked := listener(t, x.kind, x.says)
			got, err := client("").Load(t.Context(), e, x.model)
			if err != nil || !reflect.DeepEqual(got, x.want) {
				t.Errorf("%v\n got %+v\nwant %+v", err, got, x.want)
			}
			if s := strings.Join(*asked, " "); s != x.asked {
				t.Errorf("asked %s, not %s", s, x.asked)
			}
		})
	}
}

// listener answers questions about load, and notes them.
func listener(t *testing.T, kind string, says map[string]string) (*store.Endpoint, *[]string) {
	asked := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Path
		if r.URL.RawQuery != "" {
			addr += "?" + r.URL.RawQuery
		}
		if *asked = append(*asked, addr); r.Method != "GET" || says[addr] == "" {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, says[addr])
	}))
	t.Cleanup(srv.Close)
	return &store.Endpoint{ID: "e", Kind: kind, BaseURL: srv.URL + "/v1", Auth: "none"}, asked
}

func TestLoadThatIsNotTold(t *testing.T) {
	for _, x := range []struct {
		kind string
		says map[string]string
	}{
		{"llamacpp", nil}, {"llamacpp", map[string]string{"/props": "<html>"}}, {"llamacpp", map[string]string{"/props": llamaIs}},
		{"vllm", nil}, {"vllm", map[string]string{"/metrics": "python_gc_objects_collected_total 3\n"}},
		{"sglang", nil}, {"ollama", nil}, {"lmstudio", nil},
	} {
		e, _ := listener(t, x.kind, x.says)
		if got, err := client("").Load(t.Context(), e, "m"); err == nil {
			t.Errorf("%s, %v: %+v", x.kind, x.says, got)
		}
	}
	for _, k := range Kinds {
		if tells := k.Tells(); tells != (k.Own && k.ID != "whispercpp" && k.ID != "sdcpp") {
			t.Errorf("%s tells: %v", k.ID, tells)
		}
	}
	e, asked := listener(t, "openai", nil)
	if _, err := client("").Load(t.Context(), e, "m"); err == nil || len(*asked) != 0 {
		t.Errorf("a provider was asked: %v", *asked)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e, _ = listener(t, "ollama", map[string]string{"/api/ps": ollamaRuns})
	if _, err := client("").Load(ctx, e, "m"); err == nil {
		t.Error("the time was up")
	}
}
