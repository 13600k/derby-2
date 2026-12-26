package admin

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/13600k/derby-2/internal/api"
	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

const pass = "correct horse battery"

type rig struct {
	t      *testing.T
	s      *Server
	url    string
	agents string
	http   *http.Client
	code   string
	fake   *fakellm.Server
	llm    string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st, err := store.Open(t.TempDir(), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	g := &rig{t: t, fake: fakellm.New(fakellm.Options{Name: "one", Key: "sk-provider-key"})}
	llm := httptest.NewServer(g.fake)
	g.llm = llm.URL
	client := upstream.NewClient("test", st.Secret)
	client.Anthropic = "http://127.0.0.1:1/v1" // no test may reach the real one
	agents := &api.Server{Store: st, Index: session.NewIndex(), Recall: session.NewRecall(nil), Limiter: guard.NewLimiter(), Recorder: obs.NewRecorder(st, "test"), Engine: route.NewEngine(client, upstream.NewFetcher(), dialect.NewSealer(st.Box.Derive("reasoning")))}
	st.OnChange(agents.Enforce)
	g.s = &Server{Store: st, Agents: agents, Client: client, Catalog: &Catalog{Store: st, Client: client}, Version: "test",
		Files: fstest.MapFS{"index.html": {Data: []byte("<!doctype html>UI")}, "assets/a.js": {Data: []byte("1")}}}
	if g.code, err = SetupCode(st); err != nil || g.code == "" {
		t.Fatalf("%q %v", g.code, err)
	}
	ctx, stop := context.WithCancel(context.Background())
	go agents.Recorder.Run(ctx)
	ui, front := httptest.NewServer(g.s.Handler()), httptest.NewServer(agents.Handler())
	g.url, g.agents = ui.URL, front.URL
	jar, _ := cookiejar.New(nil)
	g.http = &http.Client{Jar: jar}
	t.Cleanup(func() {
		ui.CloseClientConnections()
		ui.Close()
		front.Close()
		llm.Close()
		stop()
		agents.Recorder.Wait()
		st.Close()
	})
	return g
}

func (g *rig) call(method, path string, in any, h ...string) (int, map[string]any, http.Header) {
	g.t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			g.t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.url+path, body)
	if err != nil {
		g.t.Fatal(err)
	}
	for i := 0; i < len(h); i += 2 {
		if h[i] == "Host" {
			req.Host = h[i+1]
		}
		req.Header.Set(h[i], h[i+1])
	}
	res, err := g.http.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	out := map[string]any{"raw": string(b)}
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out, res.Header
}

func (g *rig) must(method, path string, in any) map[string]any {
	g.t.Helper()
	status, out, _ := g.call(method, path, in)
	if status != 200 {
		g.t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func (g *rig) signIn() {
	g.t.Helper()
	g.must("POST", "/api/setup", obj{"code": g.code, "password": pass})
}

func TestSetupAndSignIn(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	if status, _, _ := g.call("GET", "/api/state", nil); status != 401 {
		t.Fatalf("settings are open: %d", status)
	}
	if status, _, _ := g.call("POST", "/api/setup", obj{"code": "AAAA-AAAA-AAAA-AAAA", "password": pass}); status != 403 {
		t.Fatalf("a wrong code gave %d", status)
	}
	if status, _, _ := g.call("POST", "/api/setup", obj{"code": g.code, "password": "short"}); status != 422 {
		t.Fatalf("a short password gave %d", status)
	}
	status, _, h := g.call("POST", "/api/setup", obj{"code": g.code, "password": pass})
	if c := h.Get("Set-Cookie"); status != 200 || !strings.Contains(c, "HttpOnly") || !strings.Contains(c, "SameSite=Strict") {
		t.Fatalf("%d %q", status, c)
	}
	g.must("GET", "/api/state", nil)
	if status, _, _ := g.call("POST", "/api/setup", obj{"code": g.code, "password": "another password"}); status != 409 {
		t.Fatalf("setup ran twice: %d", status)
	}
	g.must("POST", "/api/logout", obj{})
	if status, _, _ := g.call("GET", "/api/state", nil); status != 401 {
		t.Fatal("still signed in")
	}
	g.must("POST", "/api/login", obj{"password": pass})
	g.must("POST", "/api/password", obj{"old": pass, "new": "a second password"})
	g.must("GET", "/api/state", nil)
	if err := ResetAdmin(g.s.Store); err != nil {
		t.Fatal(err)
	}
	if code, err := SetupCode(g.s.Store); err != nil || code == "" || code == g.code {
		t.Fatalf("no new code: %q %v", code, err)
	}
}

func TestGuessingIsSlowedDown(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.signIn()
	for i := range freeTries {
		if status, _, _ := g.call("POST", "/api/login", obj{"password": fmt.Sprint("guess", i)}); status != 403 {
			t.Fatalf("try %d gave %d", i, status)
		}
	}
	if status, out, _ := g.call("POST", "/api/login", obj{"password": pass}); status != 429 {
		t.Fatalf("%d %v", status, out)
	}
}

func TestOtherSitesAreKeptOut(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.signIn()
	for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}} {
		if status, _, _ := g.call("POST", "/api/keys", obj{"name": "x"}, h...); status != 403 {
			t.Errorf("%v gave %d", h, status)
		}
	}
	for host, want := range map[string]int{"evil.example": 421, "evil.example:8421": 421, "100.74.1.2:8421": 200, "[::1]:8421": 200, "hightide": 200, "hightide.tail1234.ts.net": 200, "notts.net": 421, "": 200} {
		if status, _, h := g.call("GET", "/api/session", nil, "Host", host); status != want {
			t.Errorf("host %q gave %d", host, status)
		} else if h.Get("Content-Security-Policy") == "" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("host %q: %v", host, h)
		}
	}
	g.must("PUT", "/api/settings", obj{"allowed_hosts": []string{"router.example"}, "log_days": 30})
	if status, _, _ := g.call("GET", "/api/session", nil, "Host", "router.example"); status != 200 {
		t.Error("an added name is refused")
	}
}

// setUp walks through what a person does in the UI.
func (g *rig) setUp() (endpoint, member, key string) {
	g.t.Helper()
	g.signIn()
	found := g.must("POST", "/api/detect", obj{"address": g.llm, "secret": "sk-provider-key"})["found"].(map[string]any)
	endpoint = g.must("POST", "/api/endpoints", obj{"name": "Fake", "kind": found["kind"], "base_url": found["base_url"], "formats": found["formats"], "auth": found["auth"], "enabled": true, "secret": "sk-provider-key"})["id"].(string)
	g.must("POST", "/api/models", obj{"id": "coder", "placement": "order", "stickiness": "cache", "hold_seconds": 30,
		"members": []obj{{"endpoint_id": endpoint, "model": "tool", "enabled": true, "override": obj{"context_window": obj{"v": 5000, "source": "override"}}}}})
	st := g.must("GET", "/api/state", nil)
	member = st["models"].([]any)[0].(map[string]any)["members"].([]any)[0].(map[string]any)["id"].(string)
	key = g.must("POST", "/api/keys", obj{"name": "laptop", "loop": "flag"})["key"].(string)
	return endpoint, member, key
}

func (g *rig) ask(key string) int {
	g.t.Helper()
	req, _ := http.NewRequestWithContext(g.t.Context(), "POST", g.agents+"/v1/messages", strings.NewReader(`{"model":"coder","max_tokens":9,"messages":[{"role":"user","content":"Hi"}]}`))
	req.Header.Set("x-api-key", key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestFromNothingToAnAnswer(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	endpoint, member, key := g.setUp()
	if status := g.ask(key); status != 200 {
		t.Fatalf("%d", status)
	}
	if out := g.must("POST", "/api/members/"+member+"/test", obj{}); out["works"] != true {
		t.Fatalf("%v", out)
	}
	st := g.must("GET", "/api/state", nil)
	merged := st["merged"].(map[string]any)["coder"].(map[string]any)["values"].(map[string]any)
	if merged["context_window"] != 5000.0 || merged["tools"] != true {
		t.Fatalf("%v", merged)
	}
	if out := g.must("POST", "/api/preview", obj{"model": "coder", "leave_out": []string{member}}); len(out["values"].(map[string]any)) != 0 {
		t.Fatalf("%v", out)
	}
	for _, secret := range []string{"sk-provider-key", key, store.HashKey(key)} {
		for _, path := range []string{"/api/state", "/api/export", "/api/audit"} {
			if raw := g.must("GET", path, nil)["raw"].(string); strings.Contains(raw, secret) {
				t.Errorf("%s shows %s", path, secret)
			}
		}
	}

	// Editing without a new key keeps the old one, unless the address changes.
	e := obj{"name": "Renamed", "kind": "custom", "base_url": g.llm + "/v1", "formats": []string{"messages", "chat"}, "auth": "bearer", "enabled": true}
	g.must("PUT", "/api/endpoints/"+endpoint, e)
	if status := g.ask(key); status != 200 {
		t.Fatal("the credential was lost by an edit")
	}
	e["base_url"] = "https://attacker.example/v1"
	if status, out, _ := g.call("PUT", "/api/endpoints/"+endpoint, e); status != 422 {
		t.Fatalf("the stored key could be sent elsewhere: %d %v", status, out)
	}

	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		l := g.must("GET", "/api/requests?model=coder", nil)["requests"].([]any)
		if len(l) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests in the log", len(l))
		}
	}
	g.must("GET", "/api/sessions", nil)
	g.must("GET", "/api/summary?hours=24", nil)

	id := g.must("GET", "/api/state", nil)["keys"].([]any)[0].(map[string]any)["id"].(string)
	if status, _, _ := g.call("DELETE", "/api/keys/"+id, nil); status != 422 {
		t.Fatal("a working key was deleted")
	}
	g.must("POST", "/api/keys/"+id+"/revoke", obj{})
	if status := g.ask(key); status != 401 {
		t.Fatalf("a revoked key gave %d", status)
	}
	g.must("DELETE", "/api/keys/"+id, nil)
	g.must("DELETE", "/api/endpoints/"+endpoint, nil)
	if n := len(g.must("GET", "/api/state", nil)["models"].([]any)[0].(map[string]any)["members"].([]any)); n != 0 {
		t.Fatalf("%d members point to nothing", n)
	}
}

func TestExportAndImport(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	_, _, key := g.setUp()
	saved := g.must("GET", "/api/export", nil)
	delete(saved, "raw")
	g.must("DELETE", "/api/models/coder", nil)
	g.must("POST", "/api/import", saved)
	if status := g.ask(key); status != 200 {
		t.Fatalf("after importing the same settings: %d", status)
	}
	saved["endpoints"].([]any)[0].(map[string]any)["base_url"] = "https://attacker.example/v1"
	g.must("POST", "/api/import", saved)
	if g.s.Store.Secret(saved["endpoints"].([]any)[0].(map[string]any)["id"].(string)) != "" {
		t.Fatal("an import sent the stored key to a new address")
	}
	if status, _, _ := g.call("POST", "/api/import", obj{"hello": 1}); status != 400 {
		t.Fatalf("nonsense gave %d", status)
	}
}

func TestMetricsAndFiles(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	if status, _, _ := g.call("GET", "/metrics", nil); status != 401 {
		t.Fatal("metrics are open")
	}
	_, _, key := g.setUp()
	g.ask(key)
	if out := g.must("GET", "/metrics", nil)["raw"].(string); !strings.Contains(out, `derby2_member_ready{model="coder",member="Fake"} 1`) || !strings.Contains(out, "derby2_requests_total") {
		t.Fatal(out)
	}
	for path, want := range map[string]string{"/": "UI", "/models/coder": "UI", "/assets/a.js": "1", "/../../etc/passwd": "UI"} {
		if status, out, h := g.call("GET", path, nil); status != 200 || !strings.Contains(out["raw"].(string), want) || (path == "/assets/a.js") != strings.Contains(h.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d %v", path, status, out)
		}
	}
	if status, _, _ := g.call("GET", "/api/nothing", nil); status != 404 {
		t.Error("unknown API paths show the UI")
	}
}

func TestCatalogRefresh(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.setUp()
	list := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"openai":{"models":{"tool":{"id":"tool","tool_call":true,"reasoning":false,"limit":{"context":777,"output":5},"modalities":{"input":["text"],"output":["text"]}}}},"unused":{"models":{"x":{}}}}`)
	}))
	defer list.Close()
	g.s.Catalog.URL = list.URL
	if err := g.s.Catalog.Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.s.Store.Update("t", "x", "", func(e *store.Edit) error { e.Endpoints[0].Kind = "openai"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := g.s.Catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m := g.s.Store.Snapshot().Models[0].Members[0]
	if n, _ := m.Catalog.Int("context_window"); n != 777 {
		t.Fatalf("%+v", m.Catalog)
	}
	if n, _ := m.Caps().Int("context_window"); n != 5000 {
		t.Fatal("a refresh overrode the person's own value")
	}
	before := g.s.Store.Snapshot()
	if err := g.s.Catalog.Refresh(t.Context()); err != nil || g.s.Store.Snapshot() != before {
		t.Fatal("a refresh without news saved a new version")
	}
	again := &Catalog{Store: g.s.Store}
	again.load()
	if n, _ := again.Facts("openai", "tool", caps.Language).Int("context_window"); n != 777 {
		t.Fatal("the list was forgotten over a restart")
	}
}

// LM Studio only has a window for a model that is loaded. What it was last time
// is a better guess than nothing, but never beats what the server says now.
func TestWindowOfAnUnloadedModel(t *testing.T) {
	c, m := &Catalog{}, &store.Member{Model: "q"}
	e := &store.Endpoint{ID: "e", Kind: "lmstudio"}
	for i, step := range []struct{ told, want int }{{0, 0}, {8192, 8192}, {0, 8192}, {4096, 4096}, {0, 4096}} {
		f := upstream.Found{ID: "q", Reported: caps.Set{}, Cold: step.told == 0}
		f.Reported.Put("tools", true, caps.Reported)
		f.Reported.Put("context_window", step.told, caps.Reported)
		list := offered{"q": f}
		c.fill(e, m, caps.Language, list, true)
		if n, _ := m.Caps().Int("context_window"); n != step.want {
			t.Fatalf("step %d: %d tokens, not %d", i, n, step.want)
		}
		if c.fill(e, m, caps.Language, list, true) {
			t.Fatalf("step %d: a refresh without news changed something", i)
		}
	}
	e.Kind = "openrouter" // it always tells, so silence is news
	f := upstream.Found{ID: "q", Reported: caps.Set{}}
	f.Reported.Put("tools", true, caps.Reported)
	c.fill(e, m, caps.Language, offered{"q": f}, true)
	if n, known := m.Caps().Int("context_window"); known {
		t.Fatalf("an old window of %d tokens stayed", n)
	}
}

// An endpoint's page shows what is known about its models, whether or not one is
// in use yet.
func TestFactsOfWhatAnEndpointOffers(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	endpoint, member, _ := g.setUp()
	if out := g.must("POST", "/api/members/"+member+"/test", obj{}); out["works"] != true {
		t.Fatalf("%v", out)
	}
	// A second member with the same model has not been tested itself.
	g.must("POST", "/api/models", obj{"id": "before", "placement": "order", "stickiness": "cache", "members": []obj{{"endpoint_id": endpoint, "model": "tool", "enabled": true}}})
	if err := g.s.Store.Update("t", "x", "", func(e *store.Edit) error {
		e.Endpoints[0].Kind = "openai"
		slices.Reverse(e.Models)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := &caps.Directory{Providers: map[string]map[string]caps.Set{"openai": {"ok": {}, "tool": {}}}}
	dir.Providers["openai"]["ok"].Put("context_window", 555, caps.Catalog)
	dir.Providers["openai"]["tool"].Put("context_window", 777, caps.Catalog)
	g.s.Catalog.dir.Store(dir)

	before := g.s.Store.Snapshot()
	facts := map[string]map[string]any{}
	for _, m := range g.must("GET", "/api/endpoints/"+endpoint+"/models", nil)["models"].([]any) {
		m := m.(map[string]any)
		facts[m["id"].(string)], _ = m["facts"].(map[string]any)
	}
	for _, c := range []struct {
		model, field string
		want         any
		source       string
	}{
		{"ok", "context_window", 555.0, "catalog"},   // nobody uses it
		{"tool", "context_window", 777.0, "catalog"}, // not the 5,000 that someone entered for one logical model
		{"tool", "tools", true, "tested"},
	} {
		if f, _ := facts[c.model][c.field].(map[string]any); f["v"] != c.want || f["source"] != c.source {
			t.Errorf("%s of %s: %v, not %v from %s", c.field, c.model, f, c.want, c.source)
		}
	}
	if g.s.Store.Snapshot() != before {
		t.Error("looking changed the settings")
	}
}

// OpenRouter has a list of its own for video models, so a name can come twice.
func TestOffersWithOneNameAndTwoUses(t *testing.T) {
	t.Parallel()
	c, e := &Catalog{}, &store.Endpoint{ID: "e", Kind: "openrouter"}
	member := store.Member{EndpointID: "e", Model: "both", Tested: caps.Set{}}
	member.Tested.Put("tools", true, caps.Tested)
	picture := store.Member{EndpointID: "e", Model: "odd-name"}
	cfg := &store.Config{Models: []store.LogicalModel{{ID: "a", Members: []store.Member{member}}, {ID: "b", Type: caps.Image, Members: []store.Member{picture}}}}
	got := c.Offers(cfg, e, []upstream.Found{{ID: "both", Type: caps.Video}, {ID: "both"}, {ID: "odd-name"}})
	for i, want := range []struct {
		typ   caps.Type
		tools bool
	}{{caps.Video, false}, {caps.Language, true}, {caps.Image, false}} { // someone knew better than the guess for the last
		if _, tools := got[i].Facts["tools"]; got[i].Type != want.typ || tools != want.tools {
			t.Errorf("%s: %q, %v", got[i].ID, got[i].Type, got[i].Facts)
		}
	}
}

func TestClaudePlan(t *testing.T) {
	g := newRig(t)
	g.signIn()
	dir := &caps.Directory{Providers: map[string]map[string]caps.Set{"anthropic": {"claude-b": {}, "claude-a": {}}}}
	dir.Providers["anthropic"]["claude-a"].Put("context_window", 200000, caps.Catalog)
	g.s.Catalog.dir.Store(dir)
	in := map[string]any{"name": "My plan", "kind": "claude-code", "base_url": "https://api.anthropic.com/v1", "formats": []string{"messages"}, "auth": "agent", "enabled": true}
	in["secret"] = "sk-ant-oat01-x"
	if status, out, _ := g.call("POST", "/api/endpoints", in); status != 422 {
		t.Fatalf("a login was stored: %d %v", status, out)
	}
	delete(in, "secret")
	id := g.must("POST", "/api/endpoints", in)["id"].(string)
	list := g.must("GET", "/api/endpoints/"+id+"/models", nil)["models"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["id"] != "claude-a" {
		t.Fatalf("%v", list)
	}
	if f, _ := list[0].(map[string]any)["facts"].(map[string]any); f == nil || f["context_window"].(map[string]any)["v"] != 200000.0 {
		t.Errorf("%v", list[0])
	}
	g.must("POST", "/api/models", map[string]any{"id": "claude-a", "placement": "order", "stickiness": "cache", "members": []any{map[string]any{"endpoint_id": id, "model": "claude-a", "enabled": true}}})
	m := g.s.Store.Snapshot().Models[0].Members[0]
	if n, _ := m.Caps().Int("context_window"); n != 200000 {
		t.Errorf("%v", m.Caps())
	}
	if out := g.must("POST", "/api/members/"+m.ID+"/test", obj{}); out["works"] != false || !strings.Contains(out["problem"].(string), "Claude Code") {
		t.Errorf("%v", out)
	}
}
