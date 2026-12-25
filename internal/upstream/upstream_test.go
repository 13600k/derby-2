package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

func client(secret string) *Client { return NewClient("test", func(string) string { return secret }) }

func TestCredentialsAndHeaders(t *testing.T) {
	fake := fakellm.New(fakellm.Options{Key: "sk-provider"})
	srv := httptest.NewServer(fake)
	defer srv.Close()
	agent := http.Header{"Authorization": {"Bearer d2_agent"}, "X-Api-Key": {"d2_agent"}, "Cookie": {"a=b"}, "Anthropic-Beta": {"one", "two"}, "X-Forwarded-For": {"1.2.3.4"}}
	for auth, name := range map[string]string{"bearer": "Authorization", "x-api-key": "X-Api-Key"} {
		e := &store.Endpoint{ID: "e", BaseURL: srv.URL + "/v1", Auth: auth, Headers: map[string]string{"X-Team": "blue"}}
		s, fail := client("sk-provider").Open(t.Context(), Call{Endpoint: e, Model: "ok", Format: dialect.Messages, Body: []byte(`{"model":"ok","stream":true}`), Header: agent})
		if fail != nil {
			t.Fatal(fail)
		}
		s.Body.Close()
		h := fake.Requests()[len(fake.Requests())-1].Header
		if !strings.Contains(h.Get(name), "sk-provider") || h.Get("Cookie") != "" || h.Get("X-Forwarded-For") != "" || h.Get("X-Team") != "blue" ||
			!slices.Equal(h.Values("Anthropic-Beta"), []string{"one", "two"}) || h.Get("Anthropic-Version") == "" {
			t.Fatalf("%s: %v", auth, h)
		}
		for k, v := range h {
			if strings.Contains(strings.Join(v, " "), "d2_agent") {
				t.Fatalf("the agent's key was forwarded in %s", k)
			}
		}
	}
}

func TestFailuresNeverShowTheKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"message":"Bad key `+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+`"}}`)
	}))
	defer srv.Close()
	e := &store.Endpoint{ID: "e", BaseURL: srv.URL, Auth: "bearer"}
	_, fail := client("sk-provider-key").Open(t.Context(), Call{Endpoint: e, Format: dialect.Chat})
	if fail == nil || fail.Class != dialect.Auth || strings.Contains(fail.Message+string(fail.Raw), "sk-provider-key") {
		t.Fatalf("%+v", fail)
	}
}

func TestUnusableEndpoints(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("followed a redirect with %v", r.Header)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/chat/completions":
			http.Redirect(w, r, other.URL, 307)
		case "/json/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x","choices":[]}`)
		case "/error/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"error":{"code":"server_is_overloaded","message":"busy"}}`)
		}
	}))
	defer srv.Close()
	gone := httptest.NewServer(nil)
	gone.Close()
	for base, want := range map[string]dialect.Class{srv.URL + "/redirect": dialect.Unreachable, srv.URL + "/json": dialect.Server, srv.URL + "/error": dialect.Overloaded, gone.URL: dialect.Unreachable} {
		_, fail := client("k").Open(t.Context(), Call{Endpoint: &store.Endpoint{BaseURL: base, Auth: "bearer"}, Format: dialect.Chat, Connect: time.Second})
		if fail == nil || fail.Class != want || strings.Contains(fail.Message, "127.0.0.1") {
			t.Errorf("%s: %+v", base, fail)
		}
	}
}

func TestOnlyPublicAddresses(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.74.163.111", "0.0.0.0", "255.255.255.255", "224.0.0.1",
		"::1", "::", "fe80::1", "fc00::1", "fd7a:115c:a1e0::53", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::", "ff02::1", "fd00:ec2::254"} {
		if publicOnly(netip.AddrPortFrom(netip.MustParseAddr(a), 443)) == nil {
			t.Errorf("%s was allowed", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "142.251.32.27", "2606:4700:4700::1111"} {
		if err := publicOnly(netip.AddrPortFrom(netip.MustParseAddr(a), 443)); err != nil {
			t.Errorf("%s was refused", a)
		}
	}
	if publicOnly(netip.MustParseAddrPort("1.1.1.1:22")) == nil {
		t.Error("port 22 was allowed")
	}
}

func TestFetch(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n0000"
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached the private server") }))
	defer inside.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, png)
		case "/big":
			_, _ = io.WriteString(w, png+strings.Repeat("x", 2000))
		case "/page":
			_, _ = io.WriteString(w, "<html><script>")
		case "/inside":
			http.Redirect(w, r, inside.URL, 302)
		case "/file":
			http.Redirect(w, r, "file:///etc/passwd", 302)
		case "/loop":
			http.Redirect(w, r, "/loop", 302)
		case "/missing":
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if _, _, err := NewFetcher().Fetch(t.Context(), srv.URL+"/ok", 1000); err != errPrivate {
		t.Fatalf("a private address gave %v", err)
	}
	f := NewFetcher()
	open := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	f.allow = func(a netip.AddrPort) error { // only the test server counts as public
		if a == open {
			return nil
		}
		return publicOnly(a)
	}
	if kind, data, err := f.Fetch(t.Context(), srv.URL+"/ok", 1000); err != nil || kind != "image/png" || string(data) != png {
		t.Fatalf("%s %v", kind, err)
	}
	for _, p := range []string{"/big", "/page", "/inside", "/file", "/loop", "/missing", "/empty"} {
		if _, _, err := f.Fetch(t.Context(), srv.URL+p, 1000); err == nil {
			t.Errorf("%s was accepted", p)
		} else if strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: the message gives away an address: %v", p, err)
		}
	}
	for _, u := range []string{"file:///etc/passwd", "gopher://x", "http://a:b@example.com", "::"} {
		if _, _, err := f.Fetch(t.Context(), u, 1000); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
}

func TestLearn(t *testing.T) {
	bad := func(param, code, msg string) *dialect.APIError {
		return &dialect.APIError{Class: dialect.BadRequest, Param: param, Code: code, Message: msg}
	}
	for _, x := range []struct {
		err  *dialect.APIError
		want []string
	}{
		{bad("temperature", "unsupported_parameter", "Unsupported parameter: 'temperature' is not supported with this model."), []string{"temperature"}},
		{bad("", "", "`top_k` is deprecated for this model."), []string{"top_k"}},
		{bad("reasoning.effort", "unsupported_value", "Unsupported value: 'xhigh'"), []string{"reasoning.effort.xhigh"}},
		{bad("", "", "`temperature` and `top_p` cannot both be specified for this model."), []string{"temperature+top_p"}},
		{bad("", "", `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive"`), []string{"thinking.enabled"}},
		{bad("", "", "adaptive thinking is not supported on this model"), []string{"thinking.adaptive"}},
		{bad("messages", "", "messages.3: tool_use ids must be unique"), nil},
		{bad("", "", "messages.2.assistant.reasoning_content: Extra inputs are not permitted"), []string{"messages.reasoning"}},
		{bad("", "", "Additional properties are not allowed ('reasoning_content' was unexpected) - 'messages.1'"), []string{"messages.reasoning"}},
		{bad("", "", "Tool call id was call_1 but must be a-z, A-Z, 0-9, with a length of 9."), []string{"tool_ids"}},
		{bad("", "", "messages.1.content.0.tool_use.id: String should match pattern '^[a-zA-Z0-9_-]+$'"), []string{"tool_ids.plain"}},
		{bad("messages[2].tool_calls[0].id", "string_above_max_length", "Invalid 'messages[2].tool_calls[0].id': string too long. Expected a string with maximum length 40, but got a string with length 52 instead."), []string{"tool_ids.plain"}},
		{bad("", "", "Unexpected role 'system' after role 'tool'"), []string{"messages.system"}},
		{bad("", "", "Unexpected role 'user' after role 'tool'"), []string{"messages.order"}},
		{bad("", "", "The `reasoning_content` in the thinking mode must be passed back to the API."), []string{NoReasoning}},
		{bad("", "", "thinking is enabled but reasoning_content is missing in assistant tool call message at index 2"), []string{NoReasoning}},
		{bad("", "", "reasoning_effort: Extra inputs are not permitted"), []string{"reasoning_effort.xhigh"}},
		{bad("model", "unsupported_value", "The model is not supported"), nil},
		{bad("temperature", "", "temperature must be between 0 and 2"), nil},
	} {
		if got := Learn(dialect.Responses, x.err, "xhigh"); !reflect.DeepEqual(got, x.want) {
			t.Errorf("%s: got %v, want %v", x.err.Message, got, x.want)
		}
	}
}

func TestSameModel(t *testing.T) {
	for _, same := range [][]string{
		{"Qwen/Qwen3-8B", "qwen3:8b", "qwen3:8b-q4_K_M", "Qwen3-8B-Q4_K_M.gguf", "Qwen/Qwen3-8B-AWQ", "hf.co/unsloth/Qwen3-8B-GGUF:Q8_0", "Qwen3-8B-UD-Q4_K_XL.gguf", "mlx-community/Qwen3-8B-MLX-4bit", "nvidia/Qwen3-8B-FP8"},
		{"openai/gpt-oss-20b", "gpt-oss:20b"},
		{"deepseek-ai/DeepSeek-V3.2", "deepseek-v3.2"},
		{"llama:latest", "llama"},
	} {
		for _, name := range same {
			if !SameModel(same[0], name) {
				t.Errorf("%s and %s are the same (%s, %s)", same[0], name, plainName(same[0]), plainName(name))
			}
		}
	}
	for _, x := range [][2]string{
		{"qwen3:8b", "qwen3:32b"}, {"gpt-oss:20b", "gpt-oss:120b"}, {"deepseek-v3.2", "deepseek-v3.1"}, {"Qwen3-8B", "Qwen3-8B-Base"}, {"Qwen3-4B-Thinking-2507", "Qwen3-4B"}, {"claude-opus-5-6", "claude-opus-5-5"},
	} {
		if SameModel(x[0], x[1]) {
			t.Errorf("%s and %s are different", x[0], x[1])
		}
	}
}

func TestDetect(t *testing.T) {
	fake := fakellm.New(fakellm.Options{Key: "k", Others: fakellm.Others{Offers: []string{}}})
	mux := http.NewServeMux()
	mux.Handle("/v1/", fake)
	mux.HandleFunc("/props", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"default_generation_settings":{"n_ctx":8192},"modalities":{"vision":true},"model_ftype":"Q8_0"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, base := range []string{srv.URL, srv.URL + "/v1/", srv.URL + "/v1/chat/completions", strings.TrimPrefix(srv.URL, "http://")} {
		d, err := client("").Detect(t.Context(), base, "k")
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		if d.Kind != "llamacpp" || d.BaseURL != srv.URL+"/v1" || d.Auth != "bearer" || len(d.Formats) != 3 || len(d.Models) != 2 {
			t.Fatalf("%s: %+v", base, d)
		}
	}
	if _, err := client("").Detect(t.Context(), srv.URL, "wrong"); err != errKey {
		t.Fatalf("a wrong key gave %v", err)
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("detection used %d model calls", n)
	}
}

func TestClaudeCapabilities(t *testing.T) {
	yes, no := map[string]any{"supported": true}, map[string]any{"supported": false}
	f := listed{ID: "claude-x", MaxInputTokens: 1000000, MaxTokens: 128000, Capabilities: map[string]any{
		"image_input": yes, "pdf_input": yes, "structured_outputs": yes,
		"effort":   map[string]any{"supported": true, "low": yes, "medium": yes, "high": yes, "max": yes, "xhigh": no},
		"thinking": map[string]any{"supported": true, "types": map[string]any{"adaptive": yes, "enabled": no, "disabled": no}},
	}}.found("anthropic")
	if n, _ := f.Reported.Int("max_output_tokens"); n != 128000 {
		t.Fatalf("%+v", f.Reported)
	}
	if on, _ := f.Reported.Bool("reasoning_always_on"); !on || !slices.Equal(f.Rejects, []string{"output_config.effort.xhigh", "thinking.enabled", "thinking.disabled"}) {
		t.Fatalf("%+v", f)
	}
}

func TestProbe(t *testing.T) {
	fake := fakellm.New(fakellm.Options{})
	srv := httptest.NewServer(fake)
	defer srv.Close()
	e := &store.Endpoint{BaseURL: srv.URL + "/v1", Auth: "none", Formats: []dialect.Format{dialect.Chat}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, tests, fail := client("").Probe(ctx, e, &store.Member{Model: "tool"})
	if fail != nil || len(tests) != 6 {
		t.Fatalf("%v %v", fail, tests)
	}
	if v, ok := s.Bool("tools"); !ok || !v {
		t.Fatalf("%+v", tests)
	}
	if _, known := s["parallel_tool_calls"]; known {
		t.Fatal("one call proved nothing about several")
	}
	if _, _, fail := client("").Probe(ctx, e, &store.Member{Model: "auth"}); fail == nil || fail.Class != dialect.Auth {
		t.Fatalf("%v", fail)
	}
}

func TestFacts(t *testing.T) {
	d := &caps.Directory{Providers: map[string]map[string]caps.Set{"openai": {"gpt": {}}}}
	d.Providers["openai"]["gpt"].Put("sampling", false, caps.Catalog)
	d.Providers["openai"]["gpt"].Put("tools", true, caps.Catalog)
	s := Facts(d, "openai", "gpt", caps.Language)
	if l, _ := s.List("settings"); slices.Contains(l, "temperature") || !slices.Contains(l, "seed") {
		t.Fatalf("%v", l)
	}
	if v, _ := s.Bool("parallel_tool_calls"); !v {
		t.Fatal("missing a known fact")
	}
}

// TestRealModelLists holds what servers really send, cut down.
func TestRealModelLists(t *testing.T) {
	for name, c := range map[string]struct {
		kind, body string
		ids        string
		context    int
	}{
		"llama.cpp": {"llamacpp", `{"models":[{"name":"q","model":"q","size":"","tags":[""],"capabilities":["completion"],"details":{"families":[""]}}],"object":"list","data":[{"id":"q","aliases":["q"],"object":"model","architecture":{"input_modalities":["text"],"output_modalities":["text"]},"meta":{"n_ctx":32768,"n_ctx_train":40960,"ftype":"Q8_0"}}]}`, "q", 32768},
		"mistral":   {"mistral", `{"object":"list","data":[{"id":"m","max_context_length":131072,"capabilities":{"function_calling":true}}]}`, "m", 131072},
		"together":  {"together", `[{"id":"t","context_length":4096,"pricing":{"input":0.1}}]`, "t", 4096},
		"odd types": {"custom", `{"data":[{"id":"a","context_length":"8k","pricing":[],"thinking":{"x":1},"meta":7},{"id":3},null,"x",{"id":"b","context_window":9}]}`, "a b", 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/models") {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, c.body)
		}))
		got, err := NewClient("t", func(string) string { return "" }).Models(t.Context(), &store.Endpoint{ID: "e", Kind: c.kind, BaseURL: srv.URL + "/v1", Auth: "none"}, "")
		srv.Close()
		var ids []string
		for _, f := range got {
			ids = append(ids, f.ID)
		}
		if err != nil || strings.Join(ids, " ") != c.ids {
			t.Errorf("%s: %v %v", name, ids, err)
			continue
		}
		if n, _ := got[0].Reported.Int("context_window"); n != c.context {
			t.Errorf("%s: context %d", name, n)
		}
	}
}

// What llama.cpp b13642 really answers, with the long texts cut out. Its
// template capabilities hold lists next to the yes/no values.
func TestRealLlamaProps(t *testing.T) {
	const props = `{"default_generation_settings":{"params":{"seed":4294967295},"n_ctx":32768},"total_slots":3,"model_alias":"q","model_ftype":"Q8_0","model_path":"/models/q.gguf","modalities":{"vision":true,"video":false,"audio":false},"chat_template_caps":{"supports_object_arguments":true,"supports_parallel_tool_calls":false,"supports_tools":true,"reasoning_effort_levels":[],"reasoning_effort_rejected":[]},"build_info":"b13642-b580dc116","is_sleeping":false}`
	for name, body := range map[string]string{
		"real":      props,
		"odd types": strings.NewReplacer(`"modalities":{"vision":true`, `"modalities":{"new":{"x":1},"vision":true`, `"model_ftype":"Q8_0"`, `"model_ftype":"Q8_0","added":[{}]`).Replace(props),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/props" {
				_, _ = io.WriteString(w, body)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"q","object":"model"}]}`)
		}))
		got, err := client("").Models(t.Context(), &store.Endpoint{ID: "e", Kind: "llamacpp", BaseURL: srv.URL + "/v1", Auth: "none"}, "")
		srv.Close()
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v %v", name, got, err)
		}
		f := got[0]
		n, _ := f.Reported.Int("context_window")
		if f.Slots != 3 || n != 32768 || f.Reported["tools"].V != true || f.Reported["parallel_tool_calls"].V != false || !reflect.DeepEqual(f.Reported["input_modalities"].V, []string{"text", "image"}) {
			t.Errorf("%s: %d slots, %v", name, f.Slots, f.Reported)
		}
	}
}

// The login of Claude Code goes to Anthropic, whatever an endpoint's settings
// say, and the router can't do anything of its own with it.
func TestLoginGoesNowhereElse(t *testing.T) {
	wrong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("%s got %v", r.URL, r.Header) }))
	defer wrong.Close()
	fake := fakellm.New(fakellm.Options{})
	right := httptest.NewServer(fake)
	defer right.Close()
	c := client("")
	if c.Anthropic != "https://api.anthropic.com/v1" {
		t.Fatal(c.Anthropic)
	}
	c.Anthropic = right.URL + "/v1"
	e := &store.Endpoint{ID: "e", Kind: store.ClaudeCode, BaseURL: wrong.URL + "/v1", Auth: store.AgentLogin, Formats: []dialect.Format{dialect.Messages}}
	mem := &store.Member{Model: "ok"}
	if _, fail := c.Open(t.Context(), Call{Endpoint: e, Format: dialect.Messages, Body: []byte(`{"model":"ok","stream":true}`)}); fail == nil || fail.Class != dialect.Auth {
		t.Errorf("a call without a login: %+v", fail)
	}
	if fail := c.Check(t.Context(), e, mem); fail == nil {
		t.Error("the router tested a plan by itself")
	}
	if _, _, fail := c.Probe(t.Context(), e, mem); fail == nil {
		t.Error("the router probed a plan by itself")
	}
	if _, err := c.Models(t.Context(), e, ""); err == nil {
		t.Error("the router asked a plan for its models")
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requests went out", n)
	}
	s, fail := c.Open(t.Context(), Call{Endpoint: e, Format: dialect.Messages, Body: []byte(`{"model":"ok","stream":true}`), Login: "sk-ant-oat01-x"})
	if fail != nil {
		t.Fatal(fail)
	}
	s.Body.Close()
	if k := kindForHost("https://api.anthropic.com"); k == nil || k.ID != "anthropic" {
		t.Errorf("a pasted address is taken for a plan: %+v", k)
	}
}

func TestFactsOfAPlan(t *testing.T) {
	d := &caps.Directory{Providers: map[string]map[string]caps.Set{"anthropic": {"claude-x": {}}}}
	d.Providers["anthropic"]["claude-x"].Put("price_input", 3, caps.Catalog)
	d.Providers["anthropic"]["claude-x"].Put("context_window", 200000, caps.Catalog)
	s := Facts(d, store.ClaudeCode, "claude-x", caps.Language)
	price, ok := s.Num("price_input")
	window, _ := s.Int("context_window")
	if cached, _ := s.Bool("prompt_cache"); !ok || price != 0 || window != 200000 || !cached {
		t.Errorf("%v", s)
	}
	if price, _ := d.Providers["anthropic"]["claude-x"].Num("price_input"); price != 3 {
		t.Error("the shared list was changed")
	}
}
