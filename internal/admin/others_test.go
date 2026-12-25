package admin

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

// addOther sets up one model of a type, and returns its members' IDs.
func (g *rig) addOther(typ caps.Type, models ...string) (ids []string) {
	g.t.Helper()
	cfg := g.s.Store.Snapshot()
	if len(cfg.Endpoints) == 0 {
		found := g.must("POST", "/api/detect", obj{"address": g.llm, "secret": "sk-provider-key"})["found"].(map[string]any)
		g.must("POST", "/api/endpoints", obj{"name": "Fake", "kind": found["kind"], "base_url": found["base_url"], "formats": found["formats"], "services": found["services"], "auth": found["auth"], "enabled": true, "secret": "sk-provider-key"})
		cfg = g.s.Store.Snapshot()
	}
	members := []obj{}
	for _, m := range models {
		members = append(members, obj{"endpoint_id": cfg.Endpoints[0].ID, "model": m, "enabled": true})
	}
	g.must("POST", "/api/models", obj{"id": "my-" + string(typ), "type": typ, "placement": "order", "stickiness": "none", "members": members})
	for _, x := range g.s.Store.Snapshot().Model("my-" + string(typ)).Members {
		ids = append(ids, x.ID)
	}
	return ids
}

func TestOtherModels(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.s.Agents.Engine.Settle = g.s.Store.Settle
	g.signIn()
	for _, x := range caps.Types[1:] {
		id := g.addOther(x.ID, "m-"+string(x.ID))[0]
		out := g.must("POST", "/api/members/"+id+"/test", obj{})
		if out["works"] != true || len(out["tests"].([]any)) == 0 {
			t.Errorf("%s: %v", x.ID, out)
		}
	}
	cfg := g.s.Store.Snapshot()
	for name, want := range map[string]string{"embedding": "dimensions", "transcription": "transcript_formats", "speech": "audio_formats", "realtime": "turn_detection"} {
		if s := cfg.Model("my-" + name).Members[0].Tested; s[want].V == nil {
			t.Errorf("the test of %s found out nothing about %s: %v", name, want, s)
		}
	}
	if yes, _ := cfg.Model("my-embedding").Members[0].Tested.Bool("shorter_vectors"); !yes {
		t.Error("it can shorten vectors")
	}
	if !cfg.Endpoints[0].Tested {
		t.Error("the endpoint still counts as not tested")
	}

	st := g.must("GET", "/api/state", nil)
	if len(st["types"].([]any)) != len(caps.Types) || st["timers"].(map[string]any)["image"].(map[string]any)["first_token"] != 600.0 {
		t.Errorf("types %v, timers %v", st["types"], st["timers"])
	}
	for _, m := range st["models"].([]any) {
		if ref, ok := m.(map[string]any)["reference"].(map[string]any); ok && ref["vectors"] != "" {
			t.Error("every look at the state carries the vectors")
		}
	}
	if raw := g.must("GET", "/api/export", nil)["raw"].(string); !strings.Contains(raw, `"vectors":"`) || strings.Contains(raw, `"vectors":""`) {
		t.Error("the export lost the reference")
	}
}

func TestImageTestDrawsOnce(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.signIn()
	id := g.addOther(caps.Image, "painter")[0]
	g.must("POST", "/api/members/"+id+"/test", obj{})
	if n := len(g.fake.Requests()); n != 1 {
		t.Errorf("%d pictures were paid for", n)
	}
}

func TestModelWithOtherVectors(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.s.Agents.Engine.Settle = g.s.Store.Settle
	g.signIn()
	ids := g.addOther(caps.Embedding, "right", "other-space")
	g.fake.Others.Spaces = map[string]string{"other-space": "x"}
	if out := g.must("POST", "/api/members/"+ids[0]+"/test", obj{}); out["works"] != true {
		t.Fatal(out)
	}
	out := g.must("POST", "/api/members/"+ids[1]+"/test", obj{})
	if out["works"] != false || out["class"] != string(dialect.Different) {
		t.Fatalf("%v", out)
	}
	state := func(id string) any {
		return g.must("GET", "/api/state", nil)["status"].(map[string]any)[id].(map[string]any)["state"]
	}
	if state(ids[0]) != "ready" || state(ids[1]) != "different" {
		t.Errorf("%v and %v", state(ids[0]), state(ids[1]))
	}

	// The browser can't bring its own reference, and saving keeps the old one.
	was := g.s.Store.Snapshot().Model("my-embedding").Reference
	m := g.must("GET", "/api/state", nil)["models"].([]any)[0].(map[string]any)
	m["reference"] = nil
	g.must("PUT", "/api/models/my-embedding", m)
	if now := g.s.Store.Snapshot().Model("my-embedding").Reference; now == nil || now.ID != was.ID || len(now.Vectors) != len(was.Vectors) {
		t.Fatalf("got %+v", now)
	}
	m["type"] = "rerank"
	if status, _, _ := g.call("PUT", "/api/models/my-embedding", m); status != 422 {
		t.Errorf("the type was changed: %d", status)
	}

	// After starting over, the first one tested counts.
	g.must("POST", "/api/start-over", obj{"model": "my-embedding"})
	if g.s.Store.Snapshot().Model("my-embedding").Reference != nil {
		t.Fatal("the reference is still there")
	}
	g.must("POST", "/api/members/"+ids[1]+"/test", obj{})
	if state(ids[1]) != "ready" {
		t.Errorf("it is %v", state(ids[1]))
	}
	if status, _, _ := g.call("POST", "/api/start-over", obj{"model": "nothing"}); status != 404 {
		t.Errorf("got %d", status)
	}
}

func TestOldEndpointsAreLookedAt(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.setUp()
	if err := g.s.Store.Update("test", "x", "", func(e *store.Edit) error { e.Endpoints[0].Services = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := g.s.Catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.s.Store.Snapshot().Endpoints[0].Services; len(got) != len(caps.Services) {
		t.Errorf("got %v", got)
	}
}

func TestBrokenOtherModel(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.signIn()
	id := g.addOther(caps.Speech, fakellm.Broken)[0]
	if out := g.must("POST", "/api/members/"+id+"/test", obj{}); out["works"] != false || out["problem"] == "" {
		t.Errorf("%v", out)
	}
	if status, _, _ := g.call("POST", "/api/members/nothing/test", obj{}); status != http.StatusNotFound {
		t.Errorf("got %d", status)
	}
}

func TestVideosInTheMaking(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	g.signIn()
	id := g.addOther(caps.Video, "studio")[0]
	k := g.must("POST", "/api/keys", obj{"name": "x", "loop": "flag"})
	g.fake.Set("", fakellm.SlowFirst)
	req, _ := http.NewRequestWithContext(t.Context(), "POST", g.agents+"/v1/videos", strings.NewReader(`{"model":"my-video","prompt":"a private wish","seconds":"4"}`))
	req.Header.Set("Authorization", "Bearer "+k["key"].(string))
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatal(res, err)
	}
	res.Body.Close()
	l := g.must("GET", "/api/videos", nil)["videos"].([]any)
	if len(l) != 1 {
		t.Fatalf("got %v", l)
	}
	v := l[0].(map[string]any)
	if v["model"] != "my-video" || v["member"] != id || v["seconds"] != 4.0 || v["key_id"] != k["id"] || v["state"] != "queued" || strings.Contains(fmt.Sprint(v), "wish") {
		t.Errorf("got %v", v)
	}
}
