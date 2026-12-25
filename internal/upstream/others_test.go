package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// answers is a server that gives a status for each path it is asked for with an
// empty request, and a text for each it is read from.
func answers(t *testing.T, post map[string]int, get map[string]string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if text, ok := get[r.URL.Path]; ok && r.Method == "GET" {
			if r.Header.Get("Upgrade") == "" {
				_, _ = io.WriteString(w, text)
				return
			}
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			if text != "" { // a server without a free slot says nothing
				_ = c.Write(r.Context(), websocket.MessageText, []byte(text))
			}
			_, _, _ = c.Read(r.Context())
			return
		}
		status := post[r.URL.Path]
		if status == 0 || r.Method == "GET" {
			status = 404
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The statuses are those of llama.cpp b13642, whisper.cpp b5907 and vLLM.
func TestWhatServersOffer(t *testing.T) {
	const props = `{"default_generation_settings":{"n_ctx":512},"total_slots":4,"model_ftype":"F16","modalities":{"vision":false},"chat_template_caps":{"supports_tools":false}`
	one := func(output string) string {
		return `{"data":[{"id":"m","architecture":{"input_modalities":["text"],"output_modalities":["` + output + `"]},"meta":{"n_ctx":512,"n_embd":384,"ftype":"F16"}}]}`
	}
	llama := func(offers ...string) map[string]int {
		out := map[string]int{"/v1/chat/completions": 400, "/v1/responses": 400, "/v1/messages": 400}
		for _, p := range []string{"/v1/embeddings", "/v1/rerank", "/v1/audio/transcriptions", "/v1/audio/speech"} {
			out[p] = 501
		}
		for _, p := range offers {
			out[p] = 400
		}
		return out
	}
	for name, c := range map[string]struct {
		post     map[string]int
		get      map[string]string
		kind     string
		formats  int
		services []caps.Service
		typ      caps.Type
	}{
		"llama.cpp, language":   {llama(), map[string]string{"/props": props + "}", "/v1/models": one("text")}, "llamacpp", 3, []caps.Service{}, ""},
		"llama.cpp, embeddings": {llama("/v1/embeddings"), map[string]string{"/props": props + "}", "/v1/models": one("text")}, "llamacpp", 0, []caps.Service{caps.Embeddings}, caps.Embedding},
		"llama.cpp, reranking":  {llama("/v1/embeddings", "/v1/rerank"), map[string]string{"/props": props + "}", "/v1/models": one("text")}, "llamacpp", 0, []caps.Service{caps.Reranking}, caps.Rerank},
		"llama.cpp, speech":     {llama("/v1/audio/speech"), map[string]string{"/props": props + `,"voices":["M2","F2"]}`, "/v1/models": one("audio")}, "llamacpp", 0, []caps.Service{caps.Speaking}, caps.Speech},
		"whisper.cpp":           {map[string]int{"/v1/audio/transcriptions": 400}, map[string]string{"/": "\n<html><head><title>Whisper.cpp Server</title>"}, "whispercpp", 0, []caps.Service{caps.Transcriptions, caps.Translations}, caps.Transcription},
		"sd-server":             {map[string]int{"/v1/images/generations": 400, "/v1/images/edits": 400}, map[string]string{"/sdcpp/v1/capabilities": `{"generation_features":{}}`, "/v1/models": `{"data":[{"id":"sd-cpp-local"}]}`}, "sdcpp", 0, []caps.Service{caps.Images, caps.ImageEdits}, caps.Image},
		"llama.cpp, voice": {llama("/v1/audio/transcriptions", "/v1/audio/speech"), map[string]string{"/props": props + `,"voices":["male","female"]}`, "/v1/realtime": `{"type":"session.created","session":{}}`,
			"/v1/models": `{"data":[{"id":"m","architecture":{"input_modalities":["text","audio"],"output_modalities":["text","audio"]}}]}`}, "llamacpp", 3, []caps.Service{caps.Transcriptions, caps.Speaking, caps.Realtime}, caps.RealtimeVoice},
		"llama.cpp, language, with a socket": {llama(), map[string]string{"/props": props + "}", "/v1/models": one("text"), "/v1/realtime": `{"type":"error","error":{"message":"The current model does not support realtime transcription."}}`}, "llamacpp", 3, []caps.Service{}, ""},
		"sd-server, video":                   {map[string]int{"/v1/images/generations": 400, "/v1/images/edits": 400}, map[string]string{"/sdcpp/v1/capabilities": `{"generation_features":{},"supported_modes":["vid_gen"]}`, "/v1/models": `{"data":[{"id":"sd-cpp-local"}]}`}, "sdcpp", 0, []caps.Service{caps.Videos}, caps.Video},
		"vLLM, video":                        {map[string]int{"/v1/videos": 422}, map[string]string{"/version": `{"version":"1"}`, "/v1/models": `{"data":[{"id":"Wan-AI/Wan2.2-TI2V-5B"}]}`}, "vllm", 0, []caps.Service{caps.Videos}, caps.Video},
		"vLLM, embeddings":                   {map[string]int{"/v1/embeddings": 422}, map[string]string{"/version": `{"version":"1"}`, "/v1/models": `{"data":[{"id":"BAAI/bge-m3","max_model_len":8192}]}`}, "vllm", 0, []caps.Service{caps.Embeddings}, caps.Embedding},
		"without a list":                     {map[string]int{"/v1/audio/speech": 422}, nil, "custom", 0, []caps.Service{caps.Speaking}, ""},
	} {
		base := answers(t, c.post, c.get)
		for _, address := range []string{base, base + "/v1/audio/transcriptions"} {
			d, err := client("").Detect(t.Context(), address, "")
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if d.Kind != c.kind || d.BaseURL != base+"/v1" || len(d.Formats) != c.formats || !slices.Equal(d.Services, c.services) || d.Services == nil {
				t.Errorf("%s: %+v", name, d)
			}
			if name == "without a list" {
				continue
			}
			if len(d.Models) != 1 || d.Models[0].Type != c.typ {
				t.Errorf("%s: models %+v", name, d.Models)
				continue
			}
			r := d.Models[0].Reported
			if n, _ := r.Int("dimensions"); (n == 384) != (c.typ == caps.Embedding && c.kind == "llamacpp") {
				t.Errorf("%s: %d numbers", name, n)
			}
			if v, _ := r.List("voices"); (len(v) == 2) != (c.typ == caps.Speech || c.typ == caps.RealtimeVoice) {
				t.Errorf("%s: voices %v", name, v)
			}
		}
	}
	if _, err := client("").Detect(t.Context(), answers(t, nil, nil), ""); err == nil {
		t.Error("nothing was taken for a server")
	}
}

func TestTypesByName(t *testing.T) {
	for id, want := range map[string]caps.Type{
		"text-embedding-3-small": caps.Embedding, "BAAI/bge-m3": caps.Embedding, "nomic-embed-text": caps.Embedding, "voyage-4-large": "", "all-MiniLM-L6-v2": caps.Embedding, "intfloat/e5-large": caps.Embedding,
		"rerank-v4.0-pro": caps.Rerank, "BAAI/bge-reranker-v2-m3": caps.Rerank, "whisper-large-v3-turbo": caps.Transcription, "gpt-transcribe": caps.Transcription, "voxtral-mini-transcribe": caps.Transcription,
		"gpt-4o-mini-tts": caps.Speech, "hexgrad/Kokoro-82M": caps.Speech, "gpt-image-2.5-flare": caps.Image, "black-forest-labs/FLUX.2": caps.Image, "gemini-3-pro-image": caps.Image, "stable-diffusion-3.5": caps.Image,
		"gpt-realtime-2.1": caps.RealtimeVoice, "grok-voice-latest": caps.RealtimeVoice, "LiquidAI/LFM3-Audio-2B": "", "Wan-AI/Wan2.2-T2V-A14B": caps.Video, "google/veo-3.1": caps.Video, "grok-imagine-video-1.5": caps.Video, "gemini-omni-1.2-flash": caps.Video, "unsloth/LTX-2.5": caps.Video,
		"gpt-5.6": "", "claude-opus-5-6": "", "gemini-3-flash": "", "qwen3-0.6b": "", "attsim-7b": "",
	} {
		if got := TypeOf("custom", id); got != want {
			t.Errorf("%s is %q, want %q", id, got, want)
		}
	}
	if TypeOf("voyage", "voyage-4-large") != caps.Embedding || TypeOf("jina", "jina-reranker-v4") != caps.Rerank || TypeOf("whispercpp", "x") != caps.Transcription {
		t.Error("the provider was not considered")
	}
}

func TestGeminiEmbeddingModels(t *testing.T) {
	base := answers(t, nil, map[string]string{"/v1beta/models": `{"models":[{"name":"models/gemini-x","supportedGenerationMethods":["generateContent"]},{"name":"models/gemini-embedding-2","supportedGenerationMethods":["embedContent"],"inputTokenLimit":2048},{"name":"models/aqa","supportedGenerationMethods":["generateAnswer"]}]}`})
	got, err := client("").Models(t.Context(), &store.Endpoint{ID: "e", Kind: "gemini", BaseURL: base + "/v1beta", Auth: "none"}, "")
	if err != nil || len(got) != 2 || got[0].ID != "gemini-embedding-2" || got[0].Type != caps.Embedding || got[1].Type != "" {
		t.Errorf("%v %+v", err, got)
	}
}

func TestFactsOfOtherTypes(t *testing.T) {
	d := &caps.Directory{Providers: map[string]map[string]caps.Set{"openai": {"text-embedding-3-small": {}}}}
	d.Providers["openai"]["text-embedding-3-small"].Put("price_input", 0.02, caps.Catalog)
	d.Providers["openai"]["text-embedding-3-small"].Put("tools", false, caps.Catalog)
	for _, c := range []struct {
		kind, model string
		typ         caps.Type
		key         string
		want        any
	}{
		{"openai", "text-embedding-3-small", caps.Embedding, "price_input", 0.02},
		{"openai", "text-embedding-3-small", caps.Embedding, "shorter_vectors", true},
		{"openai", "text-embedding-3-small", caps.Embedding, "max_batch", 2048.0},
		{"openai", "text-embedding-3-small", caps.Embedding, "tools", nil},
		{"openai", "text-embedding-ada-002", caps.Embedding, "shorter_vectors", false},
		{"llamacpp", "bge", caps.Embedding, "shorter_vectors", false},
		{"llamacpp", "bge", caps.Embedding, "price_input", 0.0},
		{"cohere", "embed-v4.0", caps.Embedding, "max_batch", 96.0},
		{"cohere", "rerank-v4.0-pro", caps.Rerank, "max_documents", 1000.0},
		{"openai", "whisper-1", caps.Transcription, "translates", true},
		{"openai", "gpt-transcribe", caps.Transcription, "translates", false},
		{"openai", "gpt-transcribe", caps.Transcription, "transcript_formats", "json text"},
		{"openai", "whisper-1", caps.Transcription, "transcript_formats", "json text srt vtt verbose_json"},
		{"groq", "whisper-large-v3-turbo", caps.Transcription, "translates", false},
		{"whispercpp", "whisper", caps.Transcription, "transcript_formats", "json text srt vtt verbose_json"},
		{"llamacpp", "voca", caps.Speech, "audio_formats", "wav pcm"},
		{"openai", "gpt-4o-mini-tts", caps.Speech, "max_characters", 4096.0},
		{"sdcpp", "sd", caps.Image, "price_image", 0.0},
		{"custom", "x", caps.Image, "image_edits", nil},
		{"openai", "gpt-realtime-2.1", caps.RealtimeVoice, "turn_detection", true},
		{"openai", "gpt-realtime-2.1", caps.RealtimeVoice, "live_audio_formats", "pcm pcmu pcma"},
		{"xai", "grok-voice-3.0", caps.RealtimeVoice, "price_minute", 0.08},
		{"llamacpp", "lfm3-audio", caps.RealtimeVoice, "turn_detection", false},
		{"llamacpp", "lfm3-audio", caps.RealtimeVoice, "price_minute", 0.0},
		{"xai", "grok-imagine-video", caps.Video, "video_edits", true},
		{"xai", "grok-imagine-video-1.5", caps.Video, "video_edits", false},
		{"xai", "grok-imagine-video-1.5", caps.Video, "max_seconds", 15.0},
		{"gemini", "gemini-omni-1.2-flash", caps.Video, "video_extensions", true},
		{"sdcpp", "wan", caps.Video, "video_edits", false},
		{"vllm", "wan", caps.Video, "video_extensions", false},
	} {
		s := Facts(d, c.kind, c.model, c.typ)
		got := s[c.key].V
		if l, ok := s.List(c.key); ok {
			got = strings.Join(l, " ")
		}
		if n, ok := got.(int); ok {
			got = float64(n)
		}
		if got != c.want {
			t.Errorf("%s on %s: %s is %v, want %v", c.model, c.kind, c.key, got, c.want)
		}
	}
	if v, _ := Facts(d, "openai", "gpt-4o-mini-tts", caps.Speech).List("voices"); !slices.Contains(v, "alloy") {
		t.Errorf("OpenAI's voices are %v", v)
	}
}

func TestLongTextIsTooLong(t *testing.T) {
	// llama.cpp, for a text that is longer than its batch.
	e := dialect.Classify(dialect.Chat, 500, http.Header{}, []byte(`{"error":{"code":500,"message":"input (3002 tokens) is too large to process. increase the physical batch size (current batch size: 512)","type":"server_error"}}`))
	if e.Class != dialect.TooLong {
		t.Errorf("got %v", e)
	}
	// whisper.cpp
	if e := dialect.Classify(dialect.Chat, 400, http.Header{"Content-Type": {"text/plain"}}, []byte("Invalid request")); e.Message != "Invalid request" {
		t.Errorf("got %v", e)
	}
}

// stable-diffusion.cpp refuses names it was not started with, key or no key.
func TestRefusedIsNotAWrongKey(t *testing.T) {
	status, body := 403, `{"error":"Request origin is not allowed"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	if _, err := client("").Detect(t.Context(), srv.URL, ""); err == nil || !strings.Contains(err.Error(), "Request origin is not allowed") || strings.Contains(err.Error(), "key") {
		t.Errorf("got %v", err)
	}
	status, body = 401, `{}`
	if _, err := client("").Detect(t.Context(), srv.URL, ""); err != errNoKey {
		t.Errorf("got %v", err)
	}
	if _, err := client("").Detect(t.Context(), srv.URL, "wrong"); err != errKey {
		t.Errorf("got %v", err)
	}
}

func TestVideoModelsOfOpenRouter(t *testing.T) {
	base := answers(t, nil, map[string]string{"/api/v1/models": `{"data":[{"id":"a/chat"}]}`, "/api/v1/videos/models": `{"data":[{"id":"google/veo-3.1","name":"Veo 3.1","supported_durations":[4,6,8],"supported_sizes":["1280x720","720x1280"],"supported_frame_images":["first_frame"],"generate_audio":true,"supported_tasks":["generate","extend"],"pricing_skus":{"duration_seconds_with_audio":"0.40"}}]}`})
	got, err := client("").Models(t.Context(), &store.Endpoint{ID: "e", Kind: "openrouter", BaseURL: base + "/api/v1", Auth: "none"}, "")
	if err != nil || len(got) != 2 || got[1].ID != "google/veo-3.1" || got[1].Type != caps.Video {
		t.Fatalf("%v %+v", err, got)
	}
	r := got[1].Reported
	sizes, _ := r.List("video_sizes")
	most, _ := r.Int("max_seconds")
	image, _ := r.Bool("video_from_image")
	edits, known := r.Bool("video_edits")
	extends, _ := r.Bool("video_extensions")
	price, _ := r.Num("price_second")
	if len(sizes) != 2 || most != 8 || !image || edits || !known || !extends || price != 0.4 {
		t.Errorf("got %+v", r)
	}
}

func TestAddressOfASocket(t *testing.T) {
	for in, want := range map[string]string{"wss://api.example.com/v1/realtime?model=x": "https://api.example.com/v1", "ws://10.0.0.5:8080/v1/realtime": "http://10.0.0.5:8080/v1", "https://api.example.com/v1/videos/edits": "https://api.example.com/v1"} {
		if got, err := normalise(in); err != nil || got != want {
			t.Errorf("%s became %s, %v", in, got, err)
		}
	}
}
