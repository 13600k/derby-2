package route

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

func TestTestingAVoice(t *testing.T) {
	g := other(t, caps.RealtimeVoice, 1)
	g.member(0).Timers.FirstToken = 0.5
	found, tests, fail := g.e.Probe(t.Context(), g.cfg, g.model(), g.member(0))
	if fail != nil || len(tests) != 2 || tests[0].Result != "yes" {
		t.Fatalf("%v %+v", fail, tests)
	}
	if yes, known := found.Bool("turn_detection"); !yes || !known {
		t.Errorf("found %v", found)
	}
	asked := 0
	for _, h := range g.fakes[0].Heard() {
		if h.Type == "response.create" {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("%d replies were paid for", asked)
	}
	waitFor(t, func() bool { return g.fakes[0].Talking() == 0 })

	// One like llama.cpp ignores the request to notice pauses.
	g.fakes[0].Voice.Plain = true
	if found, _, fail = g.e.Probe(t.Context(), g.cfg, g.model(), g.member(0)); fail != nil {
		t.Fatal(fail)
	}
	if yes, known := found.Bool("turn_detection"); yes || !known {
		t.Errorf("found %v", found)
	}
	for mode, class := range map[string]dialect.Class{fakellm.ErrorFirst: dialect.Server, fakellm.CutEarly: dialect.Unreachable, fakellm.Pings: dialect.FirstToken, fakellm.Stall: dialect.FirstToken} {
		g.fakes[0].Set("", mode)
		if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail == nil || fail.Class != class {
			t.Errorf("%s: got %+v", mode, fail)
		}
	}
	// The only place is taken by a conversation, so nothing can be said.
	g.member(0).MaxConcurrent = 1
	g.e.State.at(target(&g.cfg.Endpoints[0], g.member(0))).active = 1
	if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail == nil || !strings.Contains(fail.Message, "conversation") {
		t.Errorf("got %+v", fail)
	}
}

func TestTestingAVideoModel(t *testing.T) {
	for kind, x := range map[string]struct {
		answers map[string]int
		body    string
		class   dialect.Class // empty if it works
	}{
		"custom":      {map[string]int{"GET /v1/videos": 200}, `{"data":[]}`, ""},
		"vllm":        {map[string]int{"POST /v1/videos": 422}, `{"detail":[]}`, ""}, // it has no list
		"openai":      {map[string]int{}, `{"error":{"message":"Not found"}}`, dialect.NotFound},
		"openrouter":  {map[string]int{"GET /v1/videos/derby2-test": 404}, `{"error":{"code":404,"message":"Resource not found"}}`, ""},
		"xai":         {map[string]int{"GET /v1/videos/derby2-test": 400}, `{"error":"no such request"}`, ""},
		"gemini":      {map[string]int{"GET /v1/interactions/derby2-test": 400}, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"API key not valid.","details":[{"reason":"API_KEY_INVALID"}]}}`, dialect.Auth},
		"sdcpp":       {map[string]int{"GET /sdcpp/v1/capabilities": 200}, `{"supported_modes":["vid_gen"]}`, ""},
		"sdcpp still": {map[string]int{"GET /sdcpp/v1/capabilities": 200}, `{"supported_modes":["img_gen"]}`, dialect.NotFound},
	} {
		g := other(t, caps.Video, 1)
		var asked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			if status := x.answers[r.Method+" "+r.URL.Path]; status > 0 {
				w.WriteHeader(status)
			} else {
				w.WriteHeader(404)
			}
			_, _ = w.Write([]byte(x.body))
		}))
		defer srv.Close()
		g.cfg.Endpoints[0].Kind, _, _ = strings.Cut(kind, " ")
		g.cfg.Endpoints[0].BaseURL = srv.URL + "/v1"
		_, tests, fail := g.e.Probe(t.Context(), g.cfg, g.model(), g.member(0))
		if x.class == "" && (fail != nil || len(tests) != 1 || !strings.Contains(tests[0].Detail, "No video was made")) || x.class != "" && (fail == nil || fail.Class != x.class) {
			t.Errorf("%s: %+v %+v after %v", kind, fail, tests, asked)
		}
		if slices.Contains(asked, "GET /v1/models") {
			t.Errorf("%s: asked %v", kind, asked)
		}
	}
}
