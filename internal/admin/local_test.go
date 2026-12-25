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

// box is an Ollama whose settings someone can change.
type box struct {
	*fakellm.Load
	g      *rig
	id     string // of the endpoint
	listed atomic.Int64
	down   atomic.Bool
}

func (g *rig) addBox(shy bool) *box {
	g.t.Helper()
	b := &box{Load: &fakellm.Load{As: "ollama", Shy: shy}, g: g}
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
	b.id = g.must("POST", "/api/endpoints", obj{"name": "Mac mini", "kind": "ollama", "base_url": srv.URL + "/v1", "formats": []dialect.Format{dialect.Chat}, "auth": "none", "enabled": true})["id"].(string)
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
	b := g.addBox(false)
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
	b := g.addBox(true)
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
