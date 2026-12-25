package api

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/store"
)

// newFilms sets up a video model with a member of each kind.
func newFilms(t *testing.T, kinds ...string) *rig {
	g := newRig(t, slices.Repeat([]dialect.Format{dialect.Chat}, len(kinds))...)
	g.edit(func(e *store.Edit) {
		m := store.LogicalModel{ID: "film", Type: caps.Video, Placement: store.InOrder, Stickiness: store.NotSticky}
		for i, o := range e.Models[0].Members {
			o.ID, o.Timers, o.Override = "f-"+o.EndpointID, store.Timers{Connect: 0.3, FirstToken: 0.3}, caps.Set{}
			o.Override.Put("price_second", 0.1, caps.Override)
			m.Members = append(m.Members, o)
			if e.Endpoints[i].Kind = kinds[i]; kinds[i] == "gemini" {
				e.Endpoints[i].BaseURL = strings.TrimSuffix(e.Endpoints[i].BaseURL, "/v1") + "/v1beta"
			}
		}
		e.Models = append(e.Models, m)
	})
	g.s.Pace = Pace{Every: 20 * time.Millisecond, Least: time.Millisecond, Lost: 300 * time.Millisecond, Patience: 50 * time.Millisecond}
	g.stop = g.follow(g.s)
	return g
}

// newKey adds an API key and returns it.
func (g *rig) newKey(name string) (plain string) {
	g.edit(func(e *store.Edit) {
		var k store.APIKey
		plain, k = store.NewKey(name)
		e.Keys = append(e.Keys, k)
	})
	return plain
}

func (g *rig) follow(s *Server) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Follow(ctx); close(done) }()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	g.t.Cleanup(stop)
	return stop
}

const wanted = `{"model":"film","prompt":"a secret wish","seconds":"4","size":"1280x720"}`

// video sends a request and returns the video in the answer.
func (g *rig) video(method, path, body string, h ...string) obj {
	g.t.Helper()
	res, got := g.call(method, path, body, append([]string{"Content-Type", "application/json"}, h...)...)
	var v obj
	if err := json.Unmarshal([]byte(got), &v); err != nil || res.StatusCode != 200 {
		g.t.Fatalf("%s %s: %d %.400s", method, path, res.StatusCode, got)
	}
	return v
}

func (g *rig) until(id, state string) (v obj) {
	g.t.Helper()
	eventually(g.t, "the video is "+state, func() bool { v = g.video("GET", "/v1/videos/"+id, ""); return v["status"] == state })
	return v
}

func (g *rig) films(i int) int { return len(g.fakes[i].Films()) }

func (g *rig) active(member string) int {
	return g.s.Engine.State.Statuses(g.s.Store.Snapshot())[member].Active
}

func TestVideos(t *testing.T) {
	for kind, x := range map[string]struct{ cost, seconds float64 }{"custom": {0.4, 4}, "vllm": {0.4, 4}, "openrouter": {0.5, 4}, "xai": {0.8, 8}, "gemini": {0.4, 4}, "sdcpp": {0.2, 2}} {
		t.Run(kind, func(t *testing.T) {
			g := newFilms(t, kind)
			g.fakes[0].Set("", fakellm.SlowFirst)
			res, got := g.call("POST", "/v1/videos", wanted, "X-Derby2-Session", "s1")
			var v obj
			if err := json.Unmarshal([]byte(got), &v); err != nil || res.StatusCode != 200 || res.Header.Get("X-Derby2-Member") != "a" {
				t.Fatalf("%d %v %s", res.StatusCode, res.Header, got)
			}
			id := v["id"].(string)
			if !strings.HasPrefix(id, "video_") || v["object"] != "video" || v["model"] != "film" || v["seconds"] != "4" || v["size"] != "1280x720" || v["error"] != nil || strings.Contains(got, "a-film") || strings.Contains(got, "secret wish") {
				t.Errorf("made %s", got)
			}
			g.until(id, "in_progress")
			if n := g.active("f-a"); n != 1 {
				t.Errorf("%d places are taken while it runs", n)
			}
			if res, got := g.call("GET", "/v1/videos/"+id+"/content", ""); res.StatusCode != 404 || !strings.Contains(got, "not finished") {
				t.Errorf("content too early: %d %s", res.StatusCode, got)
			}
			g.fakes[0].Set("", fakellm.OK)
			v = g.until(id, "completed")
			if v["progress"] != 100.0 || v["completed_at"] == nil || v["seconds"] != fmt.Sprint(x.seconds) || v["derby2"].(obj)["cost"] != x.cost || v["derby2"].(obj)["member"] != "a" {
				t.Errorf("done: %v", v)
			}
			if n := g.active("f-a"); n != 0 {
				t.Errorf("%d places are taken when it is done", n)
			}
			res, got = g.call("GET", "/v1/videos/"+id+"/content", "")
			if kind := res.Header.Get("Content-Type"); res.StatusCode != 200 || got != string(fakellm.Reel) || !strings.HasPrefix(kind, "video/") {
				t.Errorf("content: %d %v %q", res.StatusCode, res.Header, got)
			}
			if l := g.video("GET", "/v1/videos", ""); len(l["data"].([]any)) != 1 || l["object"] != "list" || l["has_more"] != false || l["first_id"] != id {
				t.Errorf("listed: %v", l)
			}
			if d := g.video("DELETE", "/v1/videos/"+id, ""); d["deleted"] != true || d["id"] != id || d["object"] != "video.deleted" {
				t.Errorf("deleted: %v", d)
			}
			if res, _ := g.call("GET", "/v1/videos/"+id, ""); res.StatusCode != 404 {
				t.Errorf("a deleted video: %d", res.StatusCode)
			}
			if spend, _ := g.s.Limiter.Today(g.keyID); spend < x.cost-1e-9 || spend > x.cost+1e-9 {
				t.Errorf("spent %v", spend)
			}
			l := g.records(1)
			if len(l) != 1 || l[0].Cost != x.cost || l[0].Detail.Used.Seconds != x.seconds || !strings.HasSuffix(l[0].Session, "~s1") || l[0].API != "videos" || l[0].Member != "f-a" || l[0].Status != 200 || l[0].Class != "" || l[0].Tries != 1 {
				t.Errorf("logged %d: %+v", len(l), l[0])
			}
		})
	}
}

func TestAVideoIsStartedOnlyOnce(t *testing.T) {
	for mode, moves := range map[string]bool{
		fakellm.RateLimit: true, fakellm.Overloaded: true, fakellm.Auth: true, fakellm.Quota: true, fakellm.NoModel: true, "off": true,
		fakellm.Broken: false, fakellm.CutEarly: false, fakellm.Pings: false,
	} {
		t.Run(mode, func(t *testing.T) {
			g := newFilms(t, "custom", "custom")
			if mode == "off" {
				g.edit(func(e *store.Edit) { e.Endpoints[0].BaseURL = "http://127.0.0.1:1/v1" })
			} else {
				g.fakes[0].Set("", mode)
			}
			res, got := g.call("POST", "/v1/videos", wanted)
			if moves {
				if res.StatusCode != 200 || res.Header.Get("X-Derby2-Member") != "b" || g.films(1) != 1 || g.films(0) != 0 {
					t.Errorf("%d %v %s", res.StatusCode, res.Header, got)
				}
				return
			}
			if res.StatusCode < 500 || res.Header.Get("X-Should-Retry") != "false" || !strings.Contains(got, "outcome_unknown") || !strings.Contains(got, "twice") {
				t.Errorf("%d %v %s", res.StatusCode, res.Header, got)
			}
			if g.films(1) != 0 || len(g.fakes[1].Requests()) != 0 || len(g.fakes[0].Requests()) != 1 {
				t.Errorf("a got %d and b %d requests", len(g.fakes[0].Requests()), len(g.fakes[1].Requests()))
			}
			if n := g.active("f-a"); n != 0 {
				t.Errorf("%d places are taken", n)
			}
			// The agent can see it in its list.
			l := g.video("GET", "/v1/videos", "")["data"].([]any)
			if len(l) != 1 || l[0].(obj)["status"] != "failed" || l[0].(obj)["error"].(obj)["code"] != "outcome_unknown" {
				t.Errorf("listed %v", l)
			}
			if r := g.records(1); len(r) != 1 || r[0].Class == "" || r[0].Status < 500 {
				t.Errorf("logged %+v", r[0])
			}
		})
	}
}

func TestOpenRouterIsAskedAgainWithTheSameKey(t *testing.T) {
	g := newFilms(t, "openrouter", "custom")
	g.fakes[0].Set("", fakellm.CutEarly)
	g.fakes[0].After(1, fakellm.OK)
	v := g.video("POST", "/v1/videos", wanted)
	if g.films(0) != 1 || len(g.fakes[0].Requests()) != 2 || g.films(1) != 0 || v["derby2"].(obj)["member"] != "a" {
		t.Errorf("%d jobs from %d requests: %v", g.films(0), len(g.fakes[0].Requests()), v)
	}
	// If the second answer doesn't settle it either, nobody else is asked.
	g = newFilms(t, "openrouter", "custom")
	g.fakes[0].Set("", fakellm.CutEarly)
	g.fakes[0].After(1, fakellm.RateLimit)
	if res, got := g.call("POST", "/v1/videos", wanted); res.StatusCode < 500 || !strings.Contains(got, "outcome_unknown") || g.films(1) != 0 {
		t.Errorf("%d %s", res.StatusCode, got)
	}
}

func TestIdempotencyKey(t *testing.T) {
	g := newFilms(t, "custom")
	var wg sync.WaitGroup
	ids := make([]string, 6)
	for i := range ids {
		wg.Go(func() { ids[i], _ = g.video("POST", "/v1/videos", wanted, "Idempotency-Key", "one")["id"].(string) })
	}
	wg.Wait()
	if slices.Sort(ids); ids[0] == "" || ids[0] != ids[5] || g.films(0) != 1 {
		t.Fatalf("%d jobs for %v", g.films(0), ids)
	}
	if res, got := g.call("POST", "/v1/videos", strings.Replace(wanted, "wish", "hope", 1), "Idempotency-Key", "one"); res.StatusCode != 422 || !strings.Contains(got, "Idempotency-Key") {
		t.Errorf("the same key for something else: %d %s", res.StatusCode, got)
	}
	if v := g.video("POST", "/v1/videos", wanted, "Idempotency-Key", "two"); v["id"] == ids[0] || g.films(0) != 2 {
		t.Errorf("another key: %v", v)
	}
	// A job that certainly was not started leaves the key free.
	g.fakes[0].Set("", fakellm.BadRequest)
	if res, _ := g.call("POST", "/v1/videos", wanted, "Idempotency-Key", "three"); res.StatusCode != 400 {
		t.Errorf("got %d", res.StatusCode)
	}
	g.fakes[0].Set("", fakellm.OK)
	g.video("POST", "/v1/videos", wanted, "Idempotency-Key", "three")
	// One with an unknown outcome does not.
	g.fakes[0].Set("", fakellm.CutEarly)
	g.call("POST", "/v1/videos", wanted, "Idempotency-Key", "four")
	g.fakes[0].Set("", fakellm.OK)
	n := g.films(0)
	if res, got := g.call("POST", "/v1/videos", wanted, "Idempotency-Key", "four"); res.StatusCode < 500 || !strings.Contains(got, "outcome_unknown") || res.Header.Get("X-Should-Retry") != "false" || g.films(0) != n {
		t.Errorf("%d %s", res.StatusCode, got)
	}
}

func TestAnSDKThatRepeatsItself(t *testing.T) {
	g := newFilms(t, "custom")
	first := g.video("POST", "/v1/videos", wanted, "X-Stainless-Retry-Count", "0")["id"]
	if v := g.video("POST", "/v1/videos", wanted, "X-Stainless-Retry-Count", "1"); v["id"] != first || g.films(0) != 1 {
		t.Errorf("a repeat made another: %v", v)
	}
	if v := g.video("POST", "/v1/videos", wanted, "X-Stainless-Retry-Count", "0"); v["id"] == first {
		t.Error("the agent can't have the same video twice")
	}
	if v := g.video("POST", "/v1/videos", strings.Replace(wanted, "wish", "hope", 1), "X-Stainless-Retry-Count", "1"); v["id"] == first {
		t.Error("something else was taken for a repeat")
	}
}

func TestARestartWhileAVideoIsMade(t *testing.T) {
	g := newFilms(t, "custom")
	g.fakes[0].Set("", fakellm.SlowFirst)
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	lost := &store.Video{ID: "video_lost", KeyID: g.keyID, At: time.Now(), Model: "film"} // the router stopped before a member had answered
	if _, err := g.s.Store.AddVideo(lost); err != nil {
		t.Fatal(err)
	}
	g.stop()
	eventually(t, "it is logged", func() bool { r, _ := g.s.Recorder.List(obs.Filter{}); return len(r) == 1 && r[0].Stop == obs.Running })

	old := g.s
	g.s = &Server{Store: old.Store, Index: old.Index, Limiter: guard.NewLimiter(), Recorder: old.Recorder, Version: "test", Pace: old.Pace,
		Engine: route.NewEngine(old.Engine.Client, old.Engine.Fetcher, old.Engine.Sealer)}
	g.s.Resume()
	srv := httptest.NewServer(g.s.Handler())
	defer srv.Close()
	g.url = srv.URL
	g.follow(g.s)
	if v := g.until("video_lost", "failed"); v["error"].(obj)["code"] != "outcome_unknown" {
		t.Errorf("got %v", v)
	}
	g.until(id, "in_progress")
	if n := g.active("f-a"); n != 1 {
		t.Errorf("%d places are taken", n)
	}
	g.fakes[0].Set("", fakellm.OK)
	g.until(id, "completed")
	time.Sleep(60 * time.Millisecond) // and it is not charged again
	if spend, _ := g.s.Limiter.Today(g.keyID); spend < 0.399 || spend > 0.401 {
		t.Errorf("spent %v", spend)
	}
	if r := g.records(1); len(r) != 1 || r[0].Cost != 0.4 || g.films(0) != 1 {
		t.Errorf("logged %+v", r[0])
	}
}

func TestAMemberThatLosesAVideo(t *testing.T) {
	g := newFilms(t, "custom")
	g.fakes[0].Set("", fakellm.SlowFirst)
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.until(id, "in_progress")
	g.fakes[0].Set("", fakellm.Broken) // for a moment it can't be asked
	time.Sleep(80 * time.Millisecond)
	if v := g.video("GET", "/v1/videos/"+id, ""); v["status"] != "in_progress" || v["progress"] != 40.0 {
		t.Errorf("got %v", v)
	}
	if v := g.until(id, "failed"); v["error"].(obj)["code"] != "member_lost" || !strings.Contains(v["error"].(obj)["message"].(string), "a") {
		t.Errorf("got %v", v)
	}
	g.fakes[0].Set("", fakellm.SlowFirst)
	id = g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.fakes[0].Set("", fakellm.Forget)
	if v := g.until(id, "failed"); v["error"].(obj)["code"] != "member_lost" {
		t.Errorf("got %v", v)
	}
	if n := g.active("f-a"); n != 0 {
		t.Errorf("%d places are taken", n)
	}
	if spend, _ := g.s.Limiter.Today(g.keyID); spend != 0 {
		t.Errorf("spent %v", spend)
	}
}

func TestAVideoThatFails(t *testing.T) {
	g := newFilms(t, "custom", "custom")
	g.fakes[0].Set("", fakellm.SlowFirst)
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.fakes[0].Set("", fakellm.Refuse)
	if v := g.until(id, "failed"); v["error"].(obj)["code"] != "moderation_blocked" || v["error"].(obj)["message"] != "That is not allowed." {
		t.Errorf("got %v", v)
	}
	if st := g.s.Engine.State.Statuses(g.s.Store.Snapshot())["f-a"]; st.Success < 0.99 {
		t.Errorf("a refusal counts against the member: %+v", st)
	}
	g.fakes[0].Set("", fakellm.SlowFirst)
	id = g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.fakes[0].Set("", fakellm.Spoil)
	g.until(id, "failed")
	if st := g.s.Engine.State.Statuses(g.s.Store.Snapshot())["f-a"]; st.Success > 0.9 {
		t.Errorf("a broken member: %+v", st)
	}
	if r := g.records(2); len(r) != 2 || r[0].Class != "policy" || r[1].Class != "server_error" || r[1].Detail.Message != "The GPU gave up." || r[1].Cost != 0 {
		t.Errorf("logged %+v %+v", r[0], r[1])
	}
}

func TestVideosBelongToOneKey(t *testing.T) {
	g := newFilms(t, "custom")
	id := g.video("POST", "/v1/videos", wanted, "Idempotency-Key", "one")["id"].(string)
	g.until(id, "completed")
	other := g.newKey("other")
	for _, x := range [][3]string{{"GET", "/v1/videos/" + id, ""}, {"GET", "/v1/videos/" + id + "/content", ""}, {"DELETE", "/v1/videos/" + id, ""}, {"POST", "/v1/videos/edits", `{"prompt":"x","video":{"id":"` + id + `"}}`}} {
		if res, got := g.call(x[0], x[1], x[2], "Authorization", "Bearer "+other); res.StatusCode != 404 || strings.Contains(got, "film") {
			t.Errorf("%s %s: %d %s", x[0], x[1], res.StatusCode, got)
		}
	}
	if l := g.video("GET", "/v1/videos", "", "Authorization", "Bearer "+other); len(l["data"].([]any)) != 0 {
		t.Errorf("listed %v", l)
	}
	if v := g.video("POST", "/v1/videos", wanted, "Idempotency-Key", "one", "Authorization", "Bearer "+other); v["id"] == id {
		t.Error("another key's job was returned")
	}
}

func TestStoppingAVideo(t *testing.T) {
	for kind, stops := range map[string]bool{"custom": true, "sdcpp": true, "gemini": true, "xai": false} {
		g := newFilms(t, kind)
		g.fakes[0].Set("", fakellm.SlowFirst)
		id, kept := g.video("POST", "/v1/videos", wanted)["id"].(string), g.video("POST", "/v1/videos", wanted)["id"].(string)
		g.video("DELETE", "/v1/videos/"+id, "")
		if got := g.fakes[0].Films()[0].Stopped; got != stops {
			t.Errorf("%s: stopped is %v", kind, got)
		}
		if g.fakes[0].Films()[1].Stopped {
			t.Errorf("%s: the other was stopped too", kind)
		}
		g.edit(func(e *store.Edit) { now := time.Now(); e.Keys[0].Revoked = &now })
		eventually(t, kind+": the revoked key's video is stopped", func() bool { return g.fakes[0].Films()[1].Stopped == stops })
		if g.fakes[0].Set("", fakellm.OK); !stops { // what can't be stopped is still charged
			eventually(t, "both are charged", func() bool { spend, _ := g.s.Limiter.Today(g.keyID); return spend > 1.59 && spend < 1.61 })
		}
		eventually(t, kind+": no place is taken", func() bool { return g.active("f-a") == 0 })
		_ = kept
	}
}

func TestVideoContent(t *testing.T) {
	g := newFilms(t, "custom")
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.until(id, "completed")
	if res, got := g.call("GET", "/v1/videos/"+id+"/content?variant=thumbnail", ""); res.StatusCode != 200 || got != "a thumbnail" || res.Header.Get("Content-Type") != "image/webp" {
		t.Errorf("%d %v %s", res.StatusCode, res.Header, got)
	}
	g.fakes[0].Set("", fakellm.Cut)
	req, _ := http.NewRequestWithContext(t.Context(), "GET", g.url+"/v1/videos/"+id+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+g.key)
	if res, err := http.DefaultClient.Do(req); err == nil {
		b := make([]byte, 100)
		for err == nil {
			_, err = res.Body.Read(b)
		}
		res.Body.Close()
		if err.Error() == "EOF" {
			t.Error("half a video looks like a whole one")
		}
	}
	g.fakes[0].Set("", fakellm.Forget)
	if res, got := g.call("GET", "/v1/videos/"+id+"/content", ""); res.StatusCode != 410 || !strings.Contains(got, "no longer") {
		t.Errorf("%d %s", res.StatusCode, got)
	}
}

func TestEditingAVideo(t *testing.T) {
	g := newFilms(t, "custom", "xai")
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	edit := `{"prompt":"Make it blue","video":{"id":"` + id + `"}}`
	g.fakes[0].Set("", fakellm.SlowFirst)
	if res, got := g.call("POST", "/v1/videos/edits", edit); g.films(0) != 1 || res.StatusCode == 200 {
		t.Logf("edited before it was done: %d %s", res.StatusCode, got)
	}
	g.fakes[0].Set("", fakellm.OK)
	g.until(id, "completed")
	v := g.video("POST", "/v1/videos/edits", edit)
	f := g.fakes[0].Films()
	if last := f[len(f)-1]; v["remixed_from_video_id"] != id || v["model"] != "film" || last.Fields["video"].(obj)["id"] != f[0].ID {
		t.Errorf("%v became %v", v, last.Fields)
	}
	// OpenAI's SDK has a second way to ask for that.
	v = g.video("POST", "/v1/videos/"+id+"/remix", `{"prompt":"Make it red"}`)
	f = g.fakes[0].Films()
	if last := f[len(f)-1]; v["remixed_from_video_id"] != id || last.Fields["video"].(obj)["id"] != f[0].ID || last.Fields["prompt"] != "Make it red" {
		t.Errorf("%v became %v", v, last.Fields)
	}
	if res, _ := g.call("POST", "/v1/videos/"+id+"/remix", "{\"prompt\":\"\xff\",\"x\":[]}"); res.StatusCode != 200 {
		t.Errorf("odd text: %d", res.StatusCode)
	}
	if res, _ := g.call("POST", "/v1/videos/"+id+"/remix", `[]`); res.StatusCode != 400 {
		t.Errorf("not an object: %d", res.StatusCode)
	}
	// Another member has never heard of that ID, so it gets the video.
	g.edit(func(e *store.Edit) { e.Models[1].Members[0].Enabled = false })
	v = g.video("POST", "/v1/videos/extensions", `{"model":"film","prompt":"Go on","seconds":"6","video":{"id":"`+id+`"}}`)
	f = g.fakes[1].Films()
	if len(f) != 1 || !strings.HasPrefix(f[0].Fields["video"].(obj)["url"].(string), "data:video/mp4;base64,") || f[0].Fields["duration"] != 6.0 || v["derby2"].(obj)["member"] != "b" {
		t.Errorf("%v became %v", v, f)
	}
	if res, got := g.call("POST", "/v1/videos/edits", `{"model":"film","prompt":"x","video":{"id":"video_none"}}`); res.StatusCode != 404 || !strings.Contains(got, "video_none") {
		t.Errorf("%d %s", res.StatusCode, got)
	}
}

func TestAnAgentThatLeavesWhileAVideoStarts(t *testing.T) {
	g := newFilms(t, "custom")
	g.edit(func(e *store.Edit) { e.Models[1].Members[0].Timers.FirstToken = 5 })
	ctx, leave := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "POST", g.url+"/v1/videos", strings.NewReader(wanted))
	req.Header.Set("Authorization", "Bearer "+g.key)
	g.fakes[0].Set("", fakellm.Late)
	go func() {
		eventually(t, "the job is there", func() bool { return g.films(0) == 1 })
		leave()
		time.Sleep(30 * time.Millisecond)
		g.fakes[0].Release()
		g.fakes[0].Set("", fakellm.OK)
	}()
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
		t.Fatal("it was answered")
	}
	eventually(t, "the video is in the list, done", func() bool {
		l := g.video("GET", "/v1/videos", "")["data"].([]any)
		return len(l) == 1 && l[0].(obj)["status"] == "completed"
	})
}

func TestAPlaceIsTakenUntilTheVideoIsDone(t *testing.T) {
	g := newFilms(t, "custom", "custom")
	g.edit(func(e *store.Edit) { e.Models[1].Members[0].MaxConcurrent = 1 })
	for _, f := range g.fakes {
		f.Set("", fakellm.SlowFirst)
	}
	first := g.video("POST", "/v1/videos", wanted)
	second := g.video("POST", "/v1/videos", wanted)
	if first["derby2"].(obj)["member"] != "a" || second["derby2"].(obj)["member"] != "b" {
		t.Errorf("%v %v", first, second)
	}
	g.fakes[0].Set("", fakellm.OK)
	g.until(first["id"].(string), "completed")
	if third := g.video("POST", "/v1/videos", wanted); third["derby2"].(obj)["member"] != "a" {
		t.Errorf("%v", third)
	}
	if n := len(g.s.Filming()["film"]); n < 1 {
		t.Errorf("%d videos are being made", n)
	}
}

func TestListingVideos(t *testing.T) {
	g := newFilms(t, "custom")
	var ids []string
	for range 5 {
		ids = append(ids, g.video("POST", "/v1/videos", wanted)["id"].(string))
		time.Sleep(2 * time.Millisecond)
	}
	list := func(query string) (out []string, more bool) {
		l := g.video("GET", "/v1/videos"+query, "")
		for _, v := range l["data"].([]any) {
			out = append(out, v.(obj)["id"].(string))
		}
		return out, l["has_more"].(bool)
	}
	if got, more := list("?limit=2"); !slices.Equal(got, []string{ids[4], ids[3]}) || !more {
		t.Errorf("%v %v", got, more)
	}
	if got, more := list("?limit=3&after=" + ids[3]); !slices.Equal(got, []string{ids[2], ids[1], ids[0]}) || more {
		t.Errorf("%v %v", got, more)
	}
	if got, _ := list("?order=asc&limit=1"); !slices.Equal(got, ids[:1]) {
		t.Errorf("%v", got)
	}
	for _, q := range []string{"?limit=x", "?limit=1000", "?order=up"} {
		if res, _ := g.call("GET", "/v1/videos"+q, ""); res.StatusCode != 400 {
			t.Errorf("%s: %d", q, res.StatusCode)
		}
	}
}

// TestAMemberThatHangs checks that nobody has to wait for it.
func TestAMemberThatHangs(t *testing.T) {
	g := newFilms(t, "custom")
	g.fakes[0].Set("", fakellm.SlowFirst)
	id := g.video("POST", "/v1/videos", wanted)["id"].(string)
	g.until(id, "in_progress")
	g.fakes[0].Set("", fakellm.Pings)
	time.Sleep(60 * time.Millisecond) // it is being asked now
	start := time.Now()
	if v := g.video("GET", "/v1/videos/"+id, ""); v["status"] != "in_progress" {
		t.Errorf("got %v", v)
	}
	if n := len(g.s.Filming()["film"]); n != 1 {
		t.Errorf("%d videos are being made", n)
	}
	g.video("GET", "/v1/videos", "")
	if d := time.Since(start); d > time.Second {
		t.Errorf("it took %v", d)
	}
}

func TestVideoLimits(t *testing.T) {
	g := newFilms(t, "custom")
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.SpendPerDay = 0.3 })
	g.until(g.video("POST", "/v1/videos", wanted)["id"].(string), "completed")
	if res, got := g.call("POST", "/v1/videos", wanted); res.StatusCode != 429 || !strings.Contains(got, "$0.30") {
		t.Errorf("%d %s", res.StatusCode, got)
	}
	if res, got := g.call("POST", "/v1/videos", `{"model":"coder","prompt":"x"}`); res.StatusCode != 400 || !strings.Contains(got, "/v1/responses") {
		t.Errorf("%d %s", res.StatusCode, got)
	}
}
