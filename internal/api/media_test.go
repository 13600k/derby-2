package api

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/store"
)

// newOther adds a model of every other type to the rig, with the same members.
func newOther(t *testing.T) *rig {
	g := newRig(t, dialect.Chat, dialect.Chat)
	g.s.Engine.Settle = g.s.Store.Settle
	g.edit(func(e *store.Edit) {
		for _, x := range caps.Types[1:] {
			m := store.LogicalModel{ID: "my-" + string(x.ID), Type: x.ID, Placement: store.InOrder, Stickiness: store.NotSticky}
			for _, o := range e.Models[0].Members {
				o.ID, o.Override = string(x.ID)+o.ID, nil
				m.Members = append(m.Members, o)
			}
			e.Models = append(e.Models, m)
		}
	})
	return g
}

const audioForm = "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nmy-transcription\r\n--b\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nNames: Ada\r\n--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\n\r\nsecret sound\r\n--b--\r\n"

// records returns the log, once it has at least n entries. An agent has its
// reply a moment before that is logged.
func (g *rig) records(n int) []*obs.Record {
	g.t.Helper()
	eventually(g.t, fmt.Sprintf("%d requests are logged", n), func() bool { l, _ := g.s.Recorder.List(obs.Filter{}); return len(l) >= n })
	g.finish()
	l, err := g.s.Recorder.List(obs.Filter{})
	if err != nil {
		g.t.Fatal(err)
	}
	slices.Reverse(l)
	return l
}

func TestOtherAPIs(t *testing.T) {
	g := newOther(t)
	type want struct {
		path, body, holds, kind string
		used                    func(*obs.Record) bool
	}
	all := []want{
		{"/v1/embeddings", `{"model":"my-embedding","input":["a","b"]}`, `"object":"embedding"`, "application/json", func(r *obs.Record) bool { return r.Detail.Used.Texts == 2 && r.Input == 6 }},
		{"/v1/rerank", `{"model":"my-rerank","query":"q","documents":["a"]}`, `"relevance_score"`, "application/json", func(r *obs.Record) bool { return r.Detail.Used.Documents == 1 }},
		{"/v2/rerank", `{"model":"my-rerank","query":"q","documents":["a"]}`, `"relevance_score"`, "application/json", nil},
		{"/v1/audio/transcriptions", audioForm, `{"text":"Hello from a."`, "application/json", func(r *obs.Record) bool { return r.Detail.Used.Seconds == 90 }},
		{"/v1/audio/translations", audioForm, `Hello in English`, "application/json", nil},
		{"/v1/audio/speech", `{"model":"my-speech","input":"Hello"}`, "end from a", "audio/mpeg", func(r *obs.Record) bool { return r.Detail.Used.Characters == 5 }},
		{"/v1/images/generations", `{"model":"my-image","prompt":"a horse"}`, `"b64_json"`, "application/json", func(r *obs.Record) bool { return r.Detail.Used.Images == 1 && r.Output == 1000 }},
		{"/v1/images/edits", `{"model":"my-image","prompt":"a hat","images":[{"image_url":"data:image/png;base64,iVBORw0KGgo="}]}`, `"b64_json"`, "application/json", nil},
	}
	for _, w := range all {
		kind := "application/json"
		if w.body == audioForm {
			kind = "multipart/form-data; boundary=b"
		}
		res, got := g.call("POST", w.path, w.body, "Content-Type", kind)
		if res.StatusCode != 200 || !strings.Contains(got, w.holds) || res.Header.Get("Content-Type") != w.kind || res.Header.Get("X-Derby2-Member") != "a" || res.Header.Get("X-Derby2-Request-Id") == "" {
			t.Errorf("%s: %d %v %.300s", w.path, res.StatusCode, res.Header, got)
		}
	}
	for i, r := range g.records(len(all)) {
		if w := all[i]; r.Status != 200 || r.Class != "" || r.Session != "" || r.Tries != 1 || w.used != nil && !w.used(r) {
			t.Errorf("%s is logged as %+v", w.path, r)
		}
	}
}

func TestWrongKindOfModel(t *testing.T) {
	g := newOther(t)
	for _, c := range []struct{ path, body, want string }{
		{"/v1/embeddings", `{"model":"coder","input":"a"}`, "/v1/chat/completions"},
		{"/v1/chat/completions", `{"model":"my-embedding","messages":[{"role":"user","content":"a"}]}`, "/v1/embeddings"},
		{"/v1/messages", `{"model":"my-speech","max_tokens":5,"messages":[{"role":"user","content":"a"}]}`, "/v1/audio/speech"},
		{"/v1/completions", `{"model":"my-rerank","prompt":"a"}`, "/v1/rerank"},
		{"/v1/messages/count_tokens", `{"model":"my-image","messages":[{"role":"user","content":"a"}]}`, "/v1/images/generations"},
		{"/v1/rerank", `{"model":"my-embedding","query":"q","documents":["a"]}`, "/v1/embeddings"},
		{"/v1/embeddings", `{"model":"nothing","input":"a"}`, "There is no model named"},
		{"/v1/embeddings", `{"model":"my-embedding"}`, "input"},
		{"/v1/audio/transcriptions", `{"model":"my-transcription"}`, "multipart"},
	} {
		res, got := g.call("POST", c.path, c.body)
		if res.StatusCode != 400 && res.StatusCode != 404 || !strings.Contains(got, c.want) {
			t.Errorf("%s %s: %d %s", c.path, c.body, res.StatusCode, got)
		}
	}
	if res, _ := g.call("POST", "/v1/embeddings", `{"model":"my-embedding","input":"a"}`, "Authorization", "Bearer wrong"); res.StatusCode != 401 {
		t.Errorf("a wrong key got %d", res.StatusCode)
	}
}

func TestBrokenSpeechIsNotTakenForWhole(t *testing.T) {
	g := newOther(t)
	g.fakes[0].Set("", fakellm.Cut)
	req, _ := http.NewRequest("POST", g.url+"/v1/audio/speech", strings.NewReader(`{"model":"my-speech","input":"Hello"}`))
	req.Header.Set("Authorization", "Bearer "+g.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if b, err := io.ReadAll(res.Body); err == nil {
		t.Errorf("%d bytes looked like all of it", len(b))
	}
	if r := g.records(1)[0]; r.Class != string(dialect.Stalled) || r.Status != 200 {
		t.Errorf("logged as %+v", r)
	}
}

func TestUploadsAreNotLogged(t *testing.T) {
	g := newOther(t)
	g.call("POST", "/v1/audio/transcriptions", audioForm, "Content-Type", "multipart/form-data; boundary=b")
	g.edit(func(e *store.Edit) { e.Keys[0].LogPrompt = true })
	g.call("POST", "/v1/audio/transcriptions", audioForm, "Content-Type", "multipart/form-data; boundary=b")
	l := g.records(2)
	if p, _ := g.s.Recorder.Prompt(l[0].ID); p != nil {
		t.Errorf("kept without being asked: %s", p)
	}
	if p, _ := g.s.Recorder.Prompt(l[1].ID); !strings.Contains(string(p), "Ada") || strings.Contains(string(p), "secret sound") {
		t.Errorf("kept %s", p)
	}
}

func TestSoundIsNotReadAsJSON(t *testing.T) {
	g := newOther(t)
	form := strings.Replace(audioForm, "secret sound", strings.Repeat("[", 5000), 1)
	if res, got := g.call("POST", "/v1/audio/transcriptions", form, "Content-Type", "multipart/form-data; boundary=b"); res.StatusCode != 200 {
		t.Errorf("%d %s", res.StatusCode, got)
	}
	if res, _ := g.call("POST", "/v1/images/edits", `{"model":"my-image","prompt":`+strings.Repeat("[", 5000)); res.StatusCode != 400 {
		t.Errorf("deep JSON got %d", res.StatusCode)
	}
}

func TestLongJobsWithoutASession(t *testing.T) {
	g := newOther(t)
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.RequestsPerTalk, e.Keys[0].Limits.Conversations = 2, 1 })
	const ask = `{"model":"my-embedding","input":"a"}`
	for i := range 5 {
		if res, got := g.call("POST", "/v1/embeddings", ask); res.StatusCode != 200 {
			t.Fatalf("request %d: %s", i, got)
		}
	}
	for i, want := range []int{200, 200, 429} { // one that has a name counts
		if res, _ := g.call("POST", "/v1/embeddings", ask, "X-Derby2-Session", "index"); res.StatusCode != want {
			t.Errorf("request %d of the session: %d", i, res.StatusCode)
		}
	}
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.TokensPerDay = 1 })
	if res, _ := g.call("POST", "/v1/embeddings", ask); res.StatusCode != 429 {
		t.Errorf("the key's own limits still count, but got %d", res.StatusCode)
	}
}

func TestReferenceIsStoredOnce(t *testing.T) {
	g := newOther(t)
	for range 2 {
		g.call("POST", "/v1/embeddings", `{"model":"my-embedding","input":"a"}`)
	}
	first := g.s.Store.Snapshot().Model("my-embedding").Reference
	if first == nil || first.Size != 8 || !strings.Contains(first.From, "ok on a") {
		t.Fatalf("got %+v", first)
	}
	got, err := g.s.Store.Settle("my-embedding", &store.Reference{ID: "late", Size: 4, Vectors: make([]byte, 80)})
	if err != nil || got.ID != first.ID {
		t.Errorf("the second one won: %+v %v", got, err)
	}
	if _, err := g.s.Store.Settle("gone", &store.Reference{ID: "x"}); err == nil {
		t.Error("a model that is gone got a reference")
	}
}

func TestOthersAreListed(t *testing.T) {
	g := newOther(t)
	g.call("POST", "/v1/embeddings", `{"model":"my-embedding","input":"a"}`)
	_, got := g.call("GET", "/v1/models/my-embedding", "")
	var v struct {
		Derby struct {
			Type       string   `json:"type"`
			APIs       []string `json:"apis"`
			Dimensions int      `json:"dimensions"`
		} `json:"derby2"`
	}
	if err := json.Unmarshal([]byte(got), &v); err != nil || v.Derby.Type != "embedding" || !slices.Equal(v.Derby.APIs, []string{"embeddings"}) || v.Derby.Dimensions != 8 {
		t.Errorf("%v: %s", err, got)
	}
	_, got = g.call("GET", "/llms.txt", "")
	for _, w := range []string{"/v1/embeddings", "/v1/rerank", "/v1/audio/transcriptions", "/v1/audio/speech", "/v1/images/generations", "/v1/realtime", "/v1/videos", "outcome_unknown", "Idempotency-Key", "my-speech"} {
		if !strings.Contains(got, w) {
			t.Errorf("/llms.txt doesn't mention %s", w)
		}
	}
	if _, got = g.call("GET", "/v1/nothing", ""); !strings.Contains(got, "/v1/embeddings") {
		t.Errorf("got %s", got)
	}
}

// An agent that asks for a format nobody has should learn which ones there are.
func TestErrorsNameWhatThereIs(t *testing.T) {
	g := newOther(t)
	g.edit(func(e *store.Edit) {
		for i := range e.Models {
			for j := range e.Models[i].Members {
				o := caps.Set{}
				o.Put("audio_formats", [][]string{{"wav", "pcm"}, {"wav", "flac"}}[j], caps.Override)
				o.Put("voices", []string{"M2", "F2"}, caps.Override)
				o.Put("image_formats", []string{"png"}, caps.Override)
				if e.Models[i].Type != caps.Language {
					e.Models[i].Members[j].Override = o
				}
			}
		}
	})
	for _, c := range [][3]string{
		{"/v1/audio/speech", `{"model":"my-speech","input":"Hi","response_format":"mp3"}`, "Audio formats: flac, pcm, wav."},
		{"/v1/audio/speech", `{"model":"my-speech","input":"Hi","voice":"alloy"}`, "Voices: F2, M2."},
		{"/v1/images/generations", `{"model":"my-image","prompt":"a horse","output_format":"webp"}`, "Picture formats: png."},
	} {
		if res, body := g.call("POST", c[0], c[1]); res.StatusCode != 400 || !strings.Contains(body, c[2]) {
			t.Errorf("%s: %d %s", c[1], res.StatusCode, body)
		}
	}
}
