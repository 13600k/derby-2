package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

func (g *rig) decide(in obj) (order []map[string]any, out map[string]any) {
	g.t.Helper()
	out = g.must("POST", "/api/decide", in)
	for _, p := range out["order"].([]any) {
		order = append(order, p.(map[string]any))
	}
	return order, out
}

func TestDecide(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	_, member, key := g.setUp()
	n := len(g.fake.Requests())
	order, _ := g.decide(obj{"model": "coder", "api": "messages", "tokens": 100, "tools": true})
	if len(order) != 1 || order[0]["member"] != member || order[0]["name"] != "Fake" || order[0]["model"] != "tool" || order[0]["state"] != "first" || order[0]["why"] != "order" {
		t.Errorf("%v", order)
	}
	if order[0]["status"].(map[string]any)["state"] != "ready" || order[0]["changes"] == nil {
		t.Errorf("%v", order[0])
	}
	if order, _ = g.decide(obj{"model": "coder", "api": "messages", "tokens": 9000}); order[0]["why"] != "small" {
		t.Errorf("its window has 5,000 tokens: %v", order)
	}
	if len(g.fake.Requests()) != n {
		t.Error("the model got a request")
	}

	// A conversation is found by the ID that the list of conversations shows.
	if status := g.ask(key); status != 200 {
		t.Fatal(status)
	}
	session := ""
	for session == "" {
		for _, s := range g.must("GET", "/api/sessions", nil)["sessions"].([]any) {
			session = s.(map[string]any)["id"].(string)
		}
	}
	if order, _ = g.decide(obj{"model": "coder", "api": "messages", "session": session}); order[0]["why"] != "home" {
		t.Errorf("%v", order)
	}

	for want, in := range map[int]obj{404: {"model": "nothing", "api": "chat"}, 422: {"model": "coder", "api": "morse"}} {
		if status, out, _ := g.call("POST", "/api/decide", in); status != want || out["error"] == "" {
			t.Errorf("%v gave %d %v", in, status, out)
		}
	}
	id := g.addOther(caps.Speech, "m-speech")[0]
	if order, _ = g.decide(obj{"model": "my-speech"}); order[0]["member"] != id || order[0]["state"] != "first" {
		t.Errorf("%v", order)
	}
}

// box is a server of someone who changes its settings.
type box struct {
	*fakellm.Load
	g      *rig
	id     string // of the endpoint
	listed atomic.Int64
	down   atomic.Bool
}

func (g *rig) addBox(l *fakellm.Load) *box {
	g.t.Helper()
	b := &box{Load: l, g: g}
	b.Resize(4096)
	b.Unload()
	fake := fakellm.New(fakellm.Options{Name: "box", Load: b.Load})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.down.Load() {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/v1/models" {
			b.listed.Add(1)
		}
		fake.ServeHTTP(w, r)
	}))
	g.t.Cleanup(srv.Close)
	b.id = g.must("POST", "/api/endpoints", obj{"name": "Mac mini", "kind": l.As, "base_url": srv.URL + "/v1", "formats": []dialect.Format{dialect.Chat}, "auth": "none", "enabled": true})["id"].(string)
	g.must("POST", "/api/models", obj{"id": "local", "placement": "order", "stickiness": "cache", "members": []obj{{"endpoint_id": b.id, "model": "ok", "enabled": true}}})
	return b
}

func (b *box) member() *store.Member { return &b.g.s.Store.Snapshot().Model("local").Members[0] }

func (b *box) window() any {
	if n, known := b.member().Reported.Int("context_window"); known {
		return n
	}
	return "unknown"
}

func TestCheckAgain(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.setUp()
	b := g.addBox(&fakellm.Load{As: "ollama"})
	if b.window() != 4096 {
		t.Fatal(b.window())
	}
	b.Resize(32768) // someone raised it
	listed := b.listed.Load()
	before := len(g.fake.Requests())
	g.must("POST", "/api/endpoints/"+b.id+"/refresh", nil)
	if b.window() != 32768 || b.listed.Load() != listed+1 || len(g.fake.Requests()) != before {
		t.Errorf("%v, asked %d times", b.window(), b.listed.Load()-listed)
	}
	// What it was before says nothing after a change.
	b.Resize(0)
	if g.must("POST", "/api/endpoints/"+b.id+"/refresh", nil); b.window() != "unknown" {
		t.Error(b.window())
	}
	b.down.Store(true)
	if status, out, _ := g.call("POST", "/api/endpoints/"+b.id+"/refresh", nil); status != 422 || !strings.Contains(out["error"].(string), "503") {
		t.Errorf("%d %v", status, out)
	}
	if status, _, _ := g.call("POST", "/api/endpoints/nothing/refresh", nil); status != 404 {
		t.Error(status)
	}
}

// An older Ollama tells the window only of a model that is loaded, which it is
// after a test.
func TestWindowAfterATest(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.setUp()
	b := g.addBox(&fakellm.Load{As: "ollama", Shy: true})
	if b.window() != "unknown" {
		t.Fatal(b.window())
	}
	if out := g.must("POST", "/api/members/"+b.member().ID+"/test", obj{}); out["works"] != true || b.window() != 4096 {
		t.Errorf("%v, %v", out, b.window())
	}
	b.Unload()
	b.down.Store(true)
	if g.must("POST", "/api/members/"+b.member().ID+"/test", obj{}); b.window() != 4096 {
		t.Errorf("a failed test changed the window to %v", b.window())
	}
}

// A llama.cpp server with several models says most about one that is loaded. That
// still counts after the model made room for another one.
func TestFactsOfAModelThatIsUnloaded(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.setUp()
	b := g.addBox(&fakellm.Load{As: "llamacpp", Several: true, Slots: 2})
	known := func() bool {
		m := b.member()
		levels, _ := m.Reported.List("reasoning_efforts")
		return m.Reported["tools"].V == true && len(levels) == 2 && len(m.Rejects) > 0 && m.Slots == 2
	}
	if b.window() != 4096 || known() {
		t.Fatalf("%+v", b.member())
	}
	if out := g.must("POST", "/api/members/"+b.member().ID+"/test", obj{}); out["works"] != true || !known() {
		t.Fatalf("after a test: %+v", b.member())
	}
	b.Unload()
	b.Resize(8192)
	if err := g.s.Catalog.Refresh(t.Context()); err != nil || !known() || b.window() != 8192 {
		t.Errorf("%v, after it was unloaded: %+v", err, b.member())
	}
	offer := g.must("GET", "/api/endpoints/"+b.id+"/models", nil)["models"].([]any)[0].(map[string]any)
	if f, _ := offer["facts"].(map[string]any); f["tools"] == nil || f["context_window"] == nil || f["context_window"].(map[string]any)["v"] != 8192.0 {
		t.Errorf("the endpoint's page forgot what it said: %v", offer)
	}
	if g.must("POST", "/api/endpoints/"+b.id+"/refresh", nil); known() || b.window() != 8192 {
		t.Errorf("after someone changed it: %+v", b.member())
	}
}
