package route

import (
	"context"
	"encoding/json/v2"
	"math"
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
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// other makes a rig of n servers for one of the other types of model.
func other(t *testing.T, typ caps.Type, n int) *rig {
	g := newRig(t, slices.Repeat([]dialect.Format{dialect.Chat}, n)...)
	g.model().Type, g.model().Stickiness = typ, store.NotSticky
	for i := range g.cfg.Endpoints {
		g.cfg.Endpoints[i].Services = caps.Relayed
	}
	var mu sync.Mutex
	g.e.Settle = func(id string, ref *store.Reference) (*store.Reference, error) {
		mu.Lock()
		defer mu.Unlock()
		if m := g.cfg.Model(id); m.Reference == nil {
			c := *g.cfg // requests hold on to the old one
			c.Models = slices.Clone(c.Models)
			c.Models[0].Reference = ref
			*g.cfg = c
		}
		return g.model().Reference, nil
	}
	return g
}

func (g *rig) relay(s caps.Service, body string) (*Result, string) {
	return g.relayAs(g.t.Context(), s, "application/json", []byte(body))
}

func (g *rig) relayAs(ctx context.Context, s caps.Service, kind string, body []byte) (*Result, string) {
	g.t.Helper()
	r, fail := media.Read(s, kind, body)
	if fail != nil {
		g.t.Fatal(fail)
	}
	out := newSink()
	cfg := *g.cfg
	res := g.e.Relay(ctx, &Job{ID: "x", Config: &cfg, Model: cfg.Model("coder"), Media: r, Header: http.Header{}, Identity: session.Identity{Session: "s"}, Sink: out})
	return res, out.String()
}

const upload = "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ncoder\r\n--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\n\r\nsound\r\n--b"

func (g *rig) listen(extra ...string) (*Result, string) {
	body := upload
	for i := 0; i < len(extra); i += 2 {
		body += "\r\nContent-Disposition: form-data; name=\"" + extra[i] + "\"\r\n\r\n" + extra[i+1] + "\r\n--b"
	}
	return g.relayAs(g.t.Context(), caps.Transcriptions, "multipart/form-data; boundary=b", []byte(body+"--\r\n"))
}

func names(res *Result) (out []string) {
	for _, a := range res.Attempts {
		out = append(out, a.Name)
	}
	return out
}

func vectorsOf(t *testing.T, body []byte) (out [][]float64) {
	t.Helper()
	var v struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%v: %.200s", err, body)
	}
	for _, d := range v.Data {
		out = append(out, d.Embedding)
	}
	return out
}

func near(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(a[i]-b[i]) > 0.05 {
			return false
		}
	}
	return true
}

func TestOthersFailOver(t *testing.T) {
	for _, mode := range []string{fakellm.RateLimit, fakellm.Quota, fakellm.Overloaded, fakellm.Auth, fakellm.Forbidden, fakellm.Broken, fakellm.NoModel, fakellm.SlowFirst, fakellm.CutEarly, fakellm.Fewer} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			g := other(t, caps.Rerank, 2)
			g.fakes[0].Set("", mode)
			res, _ := g.relay(caps.Reranking, `{"model":"coder","query":"grey horse","documents":["a cow","the grey horse"]}`)
			if res.Err != nil || !slices.Equal(names(res), []string{"a", "b"}) || !strings.Contains(string(res.Body), `"index":1`) {
				t.Fatalf("%v by %v: %s", res.Err, names(res), res.Body)
			}
			if res.Info.Member != "b" || res.Info.Attempts != 2 || res.Used.Documents != 2 {
				t.Errorf("got %+v, used %+v", res.Info, res.Used)
			}
			if a := res.Attempts[0]; a.Class == "" || a.Message == "" || a.Format != "rerank" {
				t.Errorf("the log says %+v", a)
			}
		})
	}
}

func TestAllMembersFail(t *testing.T) {
	g := other(t, caps.Rerank, 2)
	g.fakes[0].Set("", fakellm.Overloaded)
	g.fakes[1].Set("", fakellm.RateLimit)
	res, _ := g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`)
	if res.Err == nil || res.Err.Class != dialect.Resting || res.Err.RetryAfter <= 0 || res.Opened {
		t.Fatalf("got %+v", res.Err)
	}
}

func TestComplaintsAboutTheRequest(t *testing.T) {
	g := other(t, caps.Rerank, 3)
	g.cfg.Endpoints[2].Kind = "jina"
	g.fakes[0].Set("", fakellm.BadRequest)
	res, _ := g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`)
	if res.Err != nil || !slices.Equal(names(res), []string{"a", "c"}) {
		t.Fatalf("another program may well take it: %v by %v", res.Err, names(res))
	}
	g.fakes[2].Set("", fakellm.BadRequest)
	res, _ = g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`)
	if res.Err == nil || res.Err.Class != dialect.BadRequest || !strings.Contains(res.Err.Message, "that is not right") {
		t.Errorf("got %v", res.Err)
	}
	if g.state(0).State != "ready" {
		t.Error("a bad request rested the member")
	}
}

func TestOnlyMatchingVectorsAreUsed(t *testing.T) {
	g := other(t, caps.Embedding, 3)
	g.fakes[1].Become("another model")
	const ask = `{"model":"coder","input":["one","two"]}`
	res, _ := g.relay(caps.Embeddings, ask)
	if res.Err != nil || !slices.Equal(names(res), []string{"a"}) || g.model().Reference == nil || g.model().Reference.Size != 8 {
		t.Fatalf("%v by %v", res.Err, names(res))
	}
	if v := vectorsOf(t, res.Body); !near(v[1], fakellm.Vector("", "two", 8)) {
		t.Errorf("got %v", v)
	}

	g.fakes[0].Set("", fakellm.Overloaded)
	res, _ = g.relay(caps.Embeddings, ask)
	if res.Err != nil || res.Info.Member != "c" {
		t.Fatalf("%v by %v", res.Err, names(res))
	}
	if st := g.state(1); st.State != "different" || st.Alike == nil || *st.Alike > 0.9 {
		t.Errorf("the other model is %+v", st)
	}
	if st := g.state(2); st.Alike == nil || *st.Alike < store.SameVectors {
		t.Errorf("the same model is %+v", st)
	}

	g.fakes[2].Set("", fakellm.Overloaded)
	res, _ = g.relay(caps.Embeddings, ask)
	if res.Err == nil || !strings.Contains(res.Err.Message, "b: its vectors are different") {
		t.Errorf("got %v", res.Err)
	}
}

func TestSwappedModelIsCaught(t *testing.T) {
	g := other(t, caps.Embedding, 2)
	g.cfg.Endpoints[0].Kind, g.cfg.Endpoints[1].Kind = "llamacpp", "llamacpp"
	res, _ := g.relay(caps.Embeddings, `{"input":"one"}`)
	if res.Err != nil || len(vectorsOf(t, res.Body)) != 1 {
		t.Fatalf("%v: %s", res.Err, res.Body)
	}
	if res.Used.Input != 3 || res.Used.Texts != 1 {
		t.Errorf("the router's own text was counted: %+v", res.Used)
	}
	g.fakes[0].Become("another model")
	res, _ = g.relay(caps.Embeddings, `{"input":"one"}`)
	if res.Err != nil || res.Info.Member != "b" || !near(vectorsOf(t, res.Body)[0], fakellm.Vector("", "one", 8)) {
		t.Fatalf("%v by %v: %s", res.Err, names(res), res.Body)
	}
	if g.state(0).State != "different" {
		t.Errorf("it is %+v", g.state(0))
	}
	// Someone puts the right model back and presses Test.
	g.fakes[0].Become("")
	if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail != nil {
		t.Fatal(fail)
	}
	if g.state(0).State != "ready" {
		t.Errorf("it is %+v", g.state(0))
	}
}

func TestLongListsAreSplit(t *testing.T) {
	g := other(t, caps.Embedding, 2)
	g.fakes[0].Others.Batch = 5
	g.override(0, "max_batch", 5)
	if res, _ := g.relay(caps.Embeddings, `{"input":"warm up"}`); res.Err != nil {
		t.Fatal(res.Err)
	}
	before := len(g.fakes[0].Requests())
	texts := strings.Split("a b c d e f g h i j k l", " ")
	body, _ := json.Marshal(map[string]any{"input": texts})
	res, _ := g.relay(caps.Embeddings, string(body))
	got := vectorsOf(t, res.Body)
	if res.Err != nil || len(got) != 12 || len(g.fakes[0].Requests())-before != 3 || res.Used.Texts != 12 || res.Used.Input != 36 {
		t.Fatalf("%v: %d vectors in %d requests, %+v", res.Err, len(got), len(g.fakes[0].Requests())-before, res.Used)
	}
	for i, x := range texts {
		if !near(got[i], fakellm.Vector("", x, 8)) {
			t.Errorf("text %d has the vector of another", i)
		}
	}
}

func TestDoneTextsStayDone(t *testing.T) {
	g := other(t, caps.Embedding, 2)
	g.override(0, "max_batch", 2)
	if res, _ := g.relay(caps.Embeddings, `{"input":"warm up"}`); res.Err != nil {
		t.Fatal(res.Err)
	}
	g.fakes[0].After(2, fakellm.Broken)
	res, _ := g.relay(caps.Embeddings, `{"input":["a","b","c","d","e","f"]}`)
	if res.Err != nil || res.Info.Member != "b" {
		t.Fatalf("%v by %v", res.Err, names(res))
	}
	last := g.fakes[1].Requests()
	if got := string(last[len(last)-1].Body); strings.Contains(got, `"a"`) || !strings.Contains(got, `"e"`) {
		t.Errorf("the second member was sent %s", got)
	}
	for i, x := range strings.Split("abcdef", "") {
		if !near(vectorsOf(t, res.Body)[i], fakellm.Vector("", x, 8)) {
			t.Errorf("text %d has the vector of another", i)
		}
	}
}

func TestIgnoredSettingsAreLearned(t *testing.T) {
	g := other(t, caps.Embedding, 2)
	g.fakes[0].Set("", fakellm.Ignore)
	for i, want := range [][]string{{"a", "b"}, {"b"}} {
		res, _ := g.relay(caps.Embeddings, `{"input":"one","dimensions":4}`)
		if res.Err != nil || !slices.Equal(names(res), want) || len(vectorsOf(t, res.Body)[0]) != 4 {
			t.Fatalf("%d: %v by %v: %s", i, res.Err, names(res), res.Body)
		}
	}
	if g.state(0).State != "ready" {
		t.Error("it can still do other requests")
	}
	if res, _ := g.relay(caps.Embeddings, `{"input":"one"}`); res.Err != nil || res.Info.Member != "a" {
		t.Errorf("%v by %v", res.Err, names(res))
	}
	g.fakes[1].Set("", fakellm.Ignore)
	if res, _ := g.relay(caps.Embeddings, `{"input":"one","dimensions":5}`); res.Err == nil || res.Err.Class != dialect.BadRequest || !strings.Contains(res.Err.Message, "shorter vectors") {
		t.Errorf("got %v", res.Err)
	}
}

func TestSpeechIsPassedOnAsItComes(t *testing.T) {
	g := other(t, caps.Speech, 2)
	res, got := g.relay(caps.Speaking, `{"input":"Hello"}`)
	if res.Err != nil || !strings.HasPrefix(got, "ID3") || !strings.HasSuffix(got, "end from a") || res.Info.Type != "audio/mpeg" || res.Used.Characters != 5 || res.First <= 0 {
		t.Fatalf("%v %+v: %.20s", res.Err, res.Info, got)
	}
	g.override(1, "audio_formats", []string{"wav"})
	if _, got := g.relay(caps.Speaking, `{"input":"Hello"}`); !strings.HasPrefix(got, "RIFF") {
		t.Errorf("not the format both have: %.20s", got)
	}

	g.fakes[0].Set("", fakellm.CutEarly)
	if res, got := g.relay(caps.Speaking, `{"input":"Hello"}`); res.Err != nil || !strings.HasSuffix(got, "end from b") {
		t.Errorf("%v by %v", res.Err, names(res))
	}
	for _, mode := range []string{fakellm.Cut, fakellm.Stall} {
		g := other(t, caps.Speech, 2)
		g.fakes[0].Set("", mode)
		res, got := g.relay(caps.Speaking, `{"input":"Hello"}`)
		if res.Err == nil || res.Err.Class != dialect.Stalled || !res.Opened || strings.Contains(got, "from b") || len(res.Attempts) != 1 {
			t.Errorf("%s: %v by %v", mode, res.Err, names(res))
		}
		if g.state(0).State != "resting" {
			t.Errorf("%s: it is %s", mode, g.state(0).State)
		}
	}
}

func TestTranscripts(t *testing.T) {
	g := other(t, caps.Transcription, 2)
	res, _ := g.listen("response_format", "srt")
	if res.Err != nil || !strings.HasPrefix(string(res.Body), "1\n00:00:00,000 --> 00:00:01,500\nHello from a.") || res.Info.Type != "application/x-subrip" || res.Used.Seconds != 90 {
		t.Fatalf("%v %+v %+v: %s", res.Err, res.Info, res.Used, res.Body)
	}
	g.override(0, "price_minute", 0.6)
	if res, _ := g.listen(); math.Abs(res.Cost-0.9) > 1e-9 {
		t.Errorf("a minute and a half cost %v", res.Cost)
	}

	res, got := g.listen("stream", "true")
	if res.Err != nil || strings.Count(got, "data: ") != 3 || res.Info.Type != "text/event-stream" || res.Used.Input != 30 {
		t.Errorf("%v %+v: %s", res.Err, res.Info, got)
	}
	g.fakes[0].Set("", fakellm.Ignore) // answers in one piece
	if res, got := g.listen("stream", "true"); res.Err != nil || !strings.Contains(got, `"type":"transcript.text.done"`) {
		t.Errorf("%v: %s", res.Err, got)
	}
	g.fakes[0].Set("", fakellm.Cut)
	res, got = g.listen("stream", "true")
	if res.Err == nil || !strings.Contains(got, `"type":"error"`) || strings.Contains(got, "from b") {
		t.Errorf("%v: %s", res.Err, got)
	}
}

func TestPicturesByLink(t *testing.T) {
	pics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fakellm.Picture) }))
	defer pics.Close()
	g := other(t, caps.Image, 2)
	g.fakes[0].Others.URLs = pics.URL // on a private address, so it is not fetched
	res, _ := g.relay(caps.Images, `{"prompt":"a horse"}`)
	if res.Err != nil || !slices.Equal(names(res), []string{"a", "b"}) || res.Used.Images != 1 {
		t.Fatalf("%v by %v", res.Err, names(res))
	}
	res, _ = g.relay(caps.ImageEdits, `{"prompt":"a hat","images":[{"image_url":"`+pics.URL+`/x.png"}]}`)
	if res.Err == nil || res.Err.Class != dialect.BadRequest || len(res.Attempts) != 0 {
		t.Errorf("a private link was opened: %v", res.Err)
	}
}

func TestPicturesAreNotDrawnForTests(t *testing.T) {
	g := other(t, caps.Image, 1)
	g.fakes[0].Set("", fakellm.NoModel)
	if res, _ := g.relay(caps.Images, `{"prompt":"a horse"}`); res.Err == nil {
		t.Fatal("it worked")
	}
	if st := g.state(0); st.State != "resting" {
		t.Errorf("a person would think it is being tested: %+v", st)
	}
	if due := g.e.State.due(g.cfg); len(due) != 0 {
		t.Errorf("%d tests would cost money", len(due))
	}
}

func TestOthersWaitTheirTurn(t *testing.T) {
	g := other(t, caps.Rerank, 1)
	g.fakes[0].Set("", fakellm.SlowFirst)
	g.member(0).MaxConcurrent, g.member(0).Timers.FirstToken = 1, 5
	g.model().HoldSeconds = 5
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if res, _ := g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`); res.Err != nil {
				t.Error(res.Err)
			}
		})
	}
	for n := 1; n <= 3; n++ {
		for start := time.Now(); len(g.fakes[0].Requests()) < n; time.Sleep(time.Millisecond) {
			if time.Since(start) > 4*time.Second {
				t.Fatalf("request %d never came", n)
			}
		}
		if got := len(g.fakes[0].Requests()); got != n {
			t.Errorf("%d requests at once", got-n+1)
		}
		g.fakes[0].Release()
	}
	wg.Wait()
}

func TestAgentLeavesDuringARelay(t *testing.T) {
	g := other(t, caps.Rerank, 2)
	g.fakes[0].Set("", fakellm.SlowFirst)
	g.member(0).Timers.FirstToken = 5
	ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	res, _ := g.relayAs(ctx, caps.Reranking, "application/json", []byte(`{"query":"q","documents":["a"]}`))
	if !res.Gone || len(res.Attempts) != 1 || g.state(0).State != "ready" {
		t.Errorf("%+v", res)
	}
	select {
	case <-g.fakes[0].Requests()[0].Gone:
	case <-time.After(time.Second):
		t.Error("the member is still busy")
	}
}

func TestRevokedKeyEndsAStream(t *testing.T) {
	why := &dialect.APIError{Class: dialect.Denied, Status: 401, Message: "This API key was revoked."}
	for _, typ := range []caps.Type{caps.Transcription, caps.Speech} {
		g := other(t, typ, 1)
		g.fakes[0].Set("", fakellm.Stall)
		g.member(0).Timers.Gap = 5
		ctx, stop := context.WithCancelCause(t.Context())
		time.AfterFunc(100*time.Millisecond, func() { stop(why) })
		kind, body, s := "multipart/form-data; boundary=b", upload+"\r\nContent-Disposition: form-data; name=\"stream\"\r\n\r\ntrue\r\n--b--\r\n", caps.Transcriptions
		if typ == caps.Speech {
			kind, body, s = "application/json", `{"input":"Hello"}`, caps.Speaking
		}
		res, got := g.relayAs(ctx, s, kind, []byte(body))
		if res.Err != why || !res.Opened || res.Gone || strings.Contains(got, "revoked") != (typ == caps.Transcription) {
			t.Errorf("%s: %+v: %.300s", typ, res.Err, got)
		}
	}
}

func TestAgentStopsReading(t *testing.T) {
	g := other(t, caps.Speech, 2)
	r, _ := media.Read(caps.Speaking, "application/json", []byte(`{"input":"Hello"}`))
	out := newSink()
	out.fail = true
	res := g.e.Relay(t.Context(), &Job{Config: g.cfg, Model: g.model(), Media: r, Header: http.Header{}, Sink: out})
	if !res.Gone || res.Err != nil || len(res.Attempts) != 1 || g.state(0).State != "ready" {
		t.Errorf("%+v, it is %s", res, g.state(0).State)
	}
}

func TestServersWithoutTheAPI(t *testing.T) {
	g := other(t, caps.Rerank, 2)
	g.fakes[0].Others.Offers = []string{"embeddings"}
	res, _ := g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`)
	if res.Err != nil || res.Info.Member != "b" {
		t.Fatalf("%v by %v", res.Err, names(res))
	}
	for i := range g.cfg.Endpoints {
		g.cfg.Endpoints[i].Services = []caps.Service{caps.Embeddings}
	}
	if res, _ := g.relay(caps.Reranking, `{"query":"q","documents":["a"]}`); res.Err == nil || !strings.Contains(res.Err.Message, "rerank") {
		t.Errorf("got %v", res.Err)
	}
}

func TestEveryTypeCanBeTested(t *testing.T) {
	for _, x := range caps.Types {
		g := other(t, x.ID, 1)
		g.member(0).Timers.FirstToken = 2
		if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail != nil {
			t.Errorf("%s: %v", x.ID, fail)
		}
		g.fakes[0].Set("", fakellm.Broken)
		if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail == nil {
			t.Errorf("%s: a broken server passed", x.ID)
		}
		g.fakes[0].Set("", fakellm.Auth)
		if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)); fail == nil || fail.Class != dialect.Auth {
			t.Errorf("%s: a wrong key: %v", x.ID, fail)
		}
		if n := len(g.fakes[0].Films()); n != 0 {
			t.Errorf("%s: %d videos were made", x.ID, n)
		}
	}
}

func TestComparedAgain(t *testing.T) {
	g := other(t, caps.Embedding, 2)
	now := time.Now()
	g.e.State.now = func() time.Time { return now }
	if res, _ := g.relay(caps.Embeddings, `{"input":"one"}`); res.Err != nil {
		t.Fatal(res.Err)
	}
	if due := g.e.State.due(g.cfg); len(due) != 1 || due[0].m.ID != "m-b" {
		t.Fatalf("the second was not compared yet, but due are %d", len(due))
	}
	g.e.State.tested(candidate{health: g.e.State.at(target(&g.cfg.Endpoints[1], g.member(1)))})
	if fail := g.e.Test(t.Context(), g.cfg, g.model(), g.member(1)); fail != nil {
		t.Fatal(fail)
	}
	if due := g.e.State.due(g.cfg); len(due) != 0 {
		t.Fatalf("%d are due again at once", len(due))
	}
	now = now.Add(25 * time.Hour)
	if due := g.e.State.due(g.cfg); len(due) != 2 {
		t.Errorf("%d are due after a day", len(due))
	}
}
