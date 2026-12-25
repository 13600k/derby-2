package route

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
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
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// rig is a router with two or more fake servers, called a, b, c...
type rig struct {
	t     *testing.T
	e     *Engine
	cfg   *store.Config
	fakes []*fakellm.Server
	index *session.Index

	recall *session.Recall
	busy   bool // several requests at once, or their number counts: a look ahead would be wrong, or in the way
}

var quick = store.Timers{Connect: 1, FirstToken: 0.15, Thinking: 0.4, Gap: 0.15}

func newRig(t *testing.T, formats ...dialect.Format) *rig {
	g := &rig{t: t, cfg: store.Default(), index: session.NewIndex()}
	model := store.LogicalModel{ID: "coder", Placement: store.InOrder, Stickiness: store.WhileCached}
	for i, f := range formats {
		name := string(rune('a' + i))
		fake := fakellm.New(fakellm.Options{Name: name})
		srv := httptest.NewServer(fake)
		t.Cleanup(func() { fake.Release(); srv.CloseClientConnections(); srv.Close() })
		base := "/v1"
		if f == dialect.Gemini {
			base = "/v1beta"
		}
		g.fakes = append(g.fakes, fake)
		g.cfg.Endpoints = append(g.cfg.Endpoints, store.Endpoint{ID: name, Name: name, Kind: "custom", BaseURL: srv.URL + base, Formats: []dialect.Format{f}, Auth: "none", Enabled: true})
		model.Members = append(model.Members, store.Member{ID: "m-" + name, EndpointID: name, Model: "ok", Enabled: true, Timers: quick, Override: caps.Set{}})
	}
	g.cfg.Models = []store.LogicalModel{model}
	g.e = NewEngine(upstream.NewClient("test", func(string) string { return "" }), upstream.NewFetcher(), dialect.NewSealer([32]byte{1}))
	g.e.Client.Anthropic = "http://127.0.0.1:1/v1" // nobody listens there
	g.recall = session.NewRecall(g.e.Sealer)
	return g
}

func (g *rig) model() *store.LogicalModel { return &g.cfg.Models[0] }
func (g *rig) member(i int) *store.Member { return &g.cfg.Models[0].Members[i] }
func (g *rig) override(i int, k string, v any) {
	g.t.Helper()
	if !g.member(i).Override.Put(k, v, caps.Override) {
		g.t.Fatalf("bad override %s", k)
	}
}
func (g *rig) state(i int) Status { return g.e.State.Statuses(g.cfg)[g.member(i).ID] }

type sink struct {
	mu    sync.Mutex
	info  *Info
	buf   bytes.Buffer
	wrote chan struct{}
	fail  bool
}

func newSink() *sink { return &sink{wrote: make(chan struct{}, 1000)} }

func (s *sink) Open(i Info) { s.mu.Lock(); s.info = &i; s.mu.Unlock() }
func (s *sink) Write(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return io.ErrClosedPipe
	}
	s.buf.Write(b)
	s.wrote <- struct{}{}
	return nil
}
func (s *sink) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.buf.String() }

type reply struct {
	*Result
	*dialect.Collector
	raw string
}

func (r reply) text() string { return dialect.PlainText(r.Blocks) }
func (r reply) by() string {
	if len(r.Attempts) == 0 {
		return ""
	}
	return r.Attempts[len(r.Attempts)-1].Name
}

const (
	hello     = `{"model":"coder","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`
	helloResp = `{"model":"coder","stream":true,"input":"Hi"}`
)

func (g *rig) job(f dialect.Format, body string, h http.Header) *Job {
	g.t.Helper()
	r, err := dialect.For(f).DecodeRequest([]byte(body))
	if err != nil {
		g.t.Fatal(err)
	}
	if h == nil {
		h = http.Header{}
	}
	j := &Job{ID: fmt.Sprint(time.Now().UnixNano()), Config: g.cfg, Model: g.model(), Format: f, Body: []byte(body), Request: r, Header: h, Identity: g.index.Identify(h, "key", r), Sink: newSink()}
	if f == dialect.Chat {
		j.Remember = g.recall.Restore("key", session.Before(r), r)
	}
	return j
}

func (g *rig) do(ctx context.Context, j *Job) reply {
	g.t.Helper()
	compare := g.foresee(ctx, j)
	res := g.e.Serve(ctx, j)
	compare(res)
	out := reply{Result: res, Collector: &dialect.Collector{}, raw: j.Sink.(*sink).String()}
	if !j.Request.Stream {
		if res.Reply != nil {
			out.Collector = &dialect.Collector{Response: *res.Reply, Done: true}
		}
		return out
	}
	rd, dec := dialect.NewSSEReader(strings.NewReader(out.raw), 1<<20), dialect.For(j.Format).NewDecoder()
	for {
		s, err := rd.Next()
		if err != nil {
			break
		}
		evs, err := dec.Decode(s)
		if err != nil {
			g.t.Fatalf("the agent got something unreadable: %v\n%s", err, out.raw)
		}
		for _, e := range evs {
			out.Collector.Add(e)
		}
	}
	return out
}

func (g *rig) send(f dialect.Format, body string) reply {
	return g.do(g.t.Context(), g.job(f, body, nil))
}

// TestEveryFailureMovesOn is the failure table: the first member fails in each
// possible way, and the agent must get a whole reply from the second.
func TestEveryFailureMovesOn(t *testing.T) {
	for _, c := range []struct {
		mode   string
		class  dialect.Class
		state  string
		atOnce bool
	}{
		{fakellm.RateLimit, dialect.RateLimit, "resting", true}, {fakellm.Quota, dialect.Quota, "resting", true}, {fakellm.Overloaded, dialect.Overloaded, "resting", true},
		{fakellm.Auth, dialect.Auth, "testing", true}, {fakellm.Forbidden, dialect.Auth, "ready", true}, {fakellm.Broken, dialect.Server, "ready", true},
		{fakellm.NoModel, dialect.NotFound, "testing", true}, {fakellm.ErrorFirst, dialect.Overloaded, "resting", true}, {fakellm.CutEarly, "", "resting", true},
		{fakellm.SlowFirst, dialect.FirstToken, "resting", false}, {fakellm.Pings, dialect.FirstToken, "resting", false},
	} {
		for _, f := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages, dialect.Gemini} {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/%v", c.mode, f, stream), func(t *testing.T) {
					t.Parallel()
					g := newRig(t, f, dialect.Chat)
					g.fakes[0].Set("", c.mode)
					r := g.send(dialect.Messages, strings.Replace(hello, `"stream":true`, fmt.Sprintf(`"stream":%v`, stream), 1))
					if r.Result.Err != nil || r.text() != "Hello from b" || !r.Done || len(r.Attempts) != 2 {
						t.Fatalf("err %v, attempts %+v\n%s", r.Result.Err, r.Attempts, r.raw)
					}
					if got := r.Attempts[0].Class; c.class != "" && got != c.class || got == "" {
						t.Errorf("class %s, want %s", got, c.class)
					}
					if s := g.state(0); s.State != c.state {
						t.Errorf("the failed member is %s, want %s (%s)", s.State, c.state, s.Message)
					}
					if !stream && !strings.Contains(string(r.Body), "Hello from b") {
						t.Errorf("body %s", r.Body)
					}
				})
			}
		}
	}
}

func TestMidwayFailures(t *testing.T) {
	for _, mode := range []string{fakellm.Stall, fakellm.Cut, fakellm.ErrorMid} {
		for _, member := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
			for _, agent := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
				t.Run(fmt.Sprintf("%s/%s/%s", mode, member, agent), func(t *testing.T) {
					t.Parallel()
					g := newRig(t, member, dialect.Chat)
					g.fakes[0].Set("", mode)
					body := hello
					if agent == dialect.Responses {
						body = helloResp
					}
					r := g.send(agent, body)
					if r.Result.Err == nil || r.Collector.Err == nil || r.Done || !strings.HasPrefix(r.text(), "Hello") || len(r.Attempts) != 1 {
						t.Fatalf("the agent must see a broken reply end in an error: %+v\n%s", r.Attempts, r.raw)
					}
					if g.state(0).State != "resting" {
						t.Fatalf("state %+v", g.state(0))
					}
					if u := r.Reply; u == nil || u.Usage.Prompt() == 0 || u.Usage.Output == 0 || !r.Estimated {
						t.Fatalf("what was sent before the break must be counted: %+v", u)
					}
					if again := g.send(agent, body); again.text() != "Hello from b" || len(again.Attempts) != 1 {
						t.Fatalf("the retry went to %s", again.by())
					}
					// An agent that does not stream never sees the break.
					g = newRig(t, member, dialect.Chat)
					g.fakes[0].Set("", mode)
					if r := g.send(agent, strings.Replace(body, `"stream":true`, `"stream":false`, 1)); r.Result.Err != nil || r.text() != "Hello from b" {
						t.Fatalf("%v %q", r.Result.Err, r.text())
					}
				})
			}
		}
	}
}

func TestPassThroughIsUntouched(t *testing.T) {
	g := newRig(t, dialect.Messages)
	body := `{ "model":"coder","max_tokens":100, "stream":true,"new_setting":{"b":1,"a":[ ]},"messages":[{"role":"user","content":"Hi \ud83d"}],"metadata":{"user_id":"x"}}`
	r := g.send(dialect.Messages, body)
	got := g.fakes[0].Requests()[0]
	if want := strings.Replace(body, `"coder"`, `"ok"`, 1); string(got.Body) != want {
		t.Fatalf("\n got %s\nwant %s", got.Body, want)
	}
	srv := httptest.NewServer(g.fakes[0])
	defer srv.Close()
	res, err := http.Post(srv.URL+"/v1/messages", "application/json", bytes.NewReader(got.Body))
	if err != nil {
		t.Fatal(err)
	}
	direct, _ := io.ReadAll(res.Body)
	res.Body.Close()
	fix := func(s string) string { // the second call finds the prompt cached
		i := strings.Index(s, `"usage"`)
		return s[:i] + s[i+strings.IndexByte(s[i:], '}'):]
	}
	if fix(string(direct)) != fix(r.raw) {
		t.Fatalf("the reply changed:\n%s\n%s", direct, r.raw)
	}
}

func TestChatUsageIsOnlyShownWhenAsked(t *testing.T) {
	g := newRig(t, dialect.Chat)
	r := g.send(dialect.Chat, hello)
	if strings.Contains(r.raw, `"usage"`) || !strings.Contains(r.raw, "[DONE]") || r.Reply.Usage.Output != 7 {
		t.Fatalf("%+v\n%s", r.Reply.Usage, r.raw)
	}
	if r := g.send(dialect.Chat, strings.Replace(hello, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1)); !strings.Contains(r.raw, `"usage"`) {
		t.Fatal("the usage report is missing")
	}
}

func TestAgentHangsUp(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.fakes[0].Delay = 5 * time.Millisecond
	g.member(0).Model = fakellm.Long
	ctx, cancel := context.WithCancel(t.Context())
	j := g.job(dialect.Messages, hello, nil)
	go func() { <-j.Sink.(*sink).wrote; cancel() }()
	r := g.do(ctx, j)
	if !r.Gone || r.Result.Err != nil || len(r.Attempts) != 1 {
		t.Fatalf("%+v", r.Result)
	}
	select {
	case <-g.fakes[0].Requests()[0].Gone:
	case <-time.After(time.Second):
		t.Fatal("the member is still generating")
	}
	if s := g.state(0); s.State != "ready" || s.Active != 0 || s.Measured {
		t.Fatalf("the member was blamed: %+v", s)
	}
	j = g.job(dialect.Messages, hello, nil) // the connection breaks while writing
	j.Sink.(*sink).fail = true
	if r := g.do(t.Context(), j); !r.Gone || g.state(0).State != "ready" {
		t.Fatalf("%+v", r.Result)
	}
}

func TestStaysWhileTheCacheIsWarm(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	clock := time.Now()
	g.e.State.now = func() time.Time { return clock }
	g.fakes[0].Set("", fakellm.RateLimit)
	g.fakes[0].RetryAfter("60")
	if r := g.send(dialect.Messages, hello); r.by() != "b" {
		t.Fatal(r.by())
	}
	g.fakes[0].Set("", fakellm.OK)
	clock = clock.Add(2 * time.Minute)
	if s := g.state(0).State; s != "ready" {
		t.Fatalf("a is %s after its rest", s)
	}
	if r := g.send(dialect.Messages, hello); r.by() != "b" {
		t.Fatal("left a warm cache behind")
	}
	if r := g.send(dialect.Messages, strings.Replace(hello, "Hi", "Something else", 1)); r.by() != "a" {
		t.Fatal("a new conversation must go to the first choice")
	}
	clock = clock.Add(6 * time.Minute)
	if r := g.send(dialect.Messages, hello); r.by() != "a" {
		t.Fatal("did not return to the first choice once the cache was cold")
	}

	g.model().Stickiness = store.WholeTalk
	g.fakes[0].Set("", fakellm.Overloaded)
	g.send(dialect.Messages, hello)
	g.fakes[0].Set("", fakellm.OK)
	clock = clock.Add(time.Hour)
	if r := g.send(dialect.Messages, hello); r.by() != "b" {
		t.Fatal("the session moved")
	}
	g.model().Stickiness = store.NotSticky
	if r := g.send(dialect.Messages, hello); r.by() != "a" {
		t.Fatal("stuck without being asked to")
	}
}

func TestPlacementSurvivesARestart(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.fakes[0].Set("", fakellm.RateLimit)
	g.fakes[0].RetryAfter("1800")
	g.send(dialect.Messages, hello)
	raw, err := json.Marshal(g.e.State.Export())
	if err != nil {
		t.Fatal(err)
	}
	var saved Saved
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	g.e.State = NewState()
	g.e.State.Import(saved)
	if s := g.state(0); s.State != "resting" || s.Until == nil || time.Until(*s.Until) < 25*time.Minute {
		t.Fatalf("the rest was forgotten: %+v", s)
	}
	if s := g.state(1); s.Warm != 1 {
		t.Fatalf("the conversation's place was forgotten: %+v", s)
	}
}

func TestSubagentsShareACache(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages, dialect.Messages)
	g.model().Placement = store.ByLoad
	for i := range g.fakes {
		g.member(i).MaxConcurrent = 2
		g.member(i).Timers = store.Timers{}
		g.fakes[i].Set("", fakellm.SlowFirst)
	}
	sub := func(n int) *Job {
		h := http.Header{"X-Derby2-Session": {"s1"}, "X-Derby2-Agent": {fmt.Sprint("sub", n)}}
		return g.job(dialect.Messages, strings.Replace(hello, "Hi", fmt.Sprint("Task ", n), 1), h)
	}
	var wg sync.WaitGroup
	by := make([]string, 3)
	for i := range 3 {
		j := sub(i)
		wg.Go(func() { by[i] = g.do(t.Context(), j).by() })
		want := i + 1
		waitFor(t, func() bool { return calls(g) == want })
	}
	for _, f := range g.fakes {
		f.Release()
	}
	wg.Wait()
	if by[0] != by[1] || by[2] == by[0] {
		t.Fatalf("want two together and one spilled over, got %v", by)
	}
}

func calls(g *rig) (n int) {
	for _, f := range g.fakes {
		n += len(f.Requests())
	}
	return n
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited too long")
		}
	}
}

func TestPlacements(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.model().Stickiness = store.NotSticky
	g.override(0, "price_input", 5.0)
	g.override(0, "price_output", 25.0)
	g.override(1, "price_input", 1.0)
	g.override(1, "price_output", 2.0)
	g.model().Placement = store.Cheapest
	if r := g.send(dialect.Messages, hello); r.by() != "b" || r.Cost <= 0 {
		t.Fatalf("cheapest: %s, cost %v", r.by(), r.Cost)
	}
	g.model().Placement = store.Fastest
	g.e.State.at("a ok").FirstMS, g.e.State.at("b ok").FirstMS = 900, 100
	if r := g.send(dialect.Messages, hello); r.by() != "b" {
		t.Fatal("fastest: " + r.by())
	}
}

func TestHoldsForAMember(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.model().HoldSeconds = 5
	g.e.KeepAlive = 100 * time.Millisecond
	g.fakes[0].Set("", fakellm.RateLimit)
	g.fakes[0].RetryAfter("1")
	time.AfterFunc(500*time.Millisecond, func() { g.fakes[0].Set("", fakellm.OK) })
	r := g.send(dialect.Messages, hello)
	if r.Result.Err != nil || r.text() != "Hello from a" || r.Waited < 700*time.Millisecond || !strings.HasPrefix(r.raw, "event: ping") {
		t.Fatalf("%v waited %v\n%s", r.Result.Err, r.Waited, r.raw)
	}
}

func TestSaysWhenToComeBack(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.model().HoldSeconds = 1
	g.fakes[0].Set("", fakellm.RateLimit)
	g.fakes[0].RetryAfter("90")
	g.fakes[1].Set("", fakellm.Quota)
	start := time.Now()
	r := g.send(dialect.Messages, hello)
	e := r.Result.Err
	if e == nil || e.Class != dialect.Resting || r.Opened || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("%+v after %v", r.Result, time.Since(start))
	}
	if e.RetryAfter < 85*time.Second || e.RetryAfter > 90*time.Second || !strings.Contains(e.Message, "a: rate limit, back in 1m") || e.HTTPStatus() != 503 {
		t.Fatalf("%v: %s", e.RetryAfter, e.Message)
	}
}

func TestWaitsForAFreePlace(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.model().HoldSeconds = 5
	g.member(0).MaxConcurrent, g.member(0).Timers = 1, store.Timers{}
	g.fakes[0].Set("", fakellm.SlowFirst)
	first, second := g.job(dialect.Messages, hello, nil), g.job(dialect.Messages, strings.Replace(hello, "Hi", "Two", 1), nil)
	var wg sync.WaitGroup
	wg.Go(func() { g.do(t.Context(), first) })
	waitFor(t, func() bool { return calls(g) == 1 })
	var r reply
	wg.Go(func() { r = g.do(t.Context(), second) })
	time.Sleep(50 * time.Millisecond)
	if calls(g) != 1 {
		t.Fatal("went over the limit")
	}
	g.fakes[0].Set("", fakellm.OK)
	g.fakes[0].Release()
	wg.Wait()
	if r.Result.Err != nil || r.text() != "Hello from a" {
		t.Fatalf("%v", r.Result.Err)
	}
}

func TestRequestFaultsAreReturned(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.fakes[0].Set("", fakellm.BadRequest)
	r := g.send(dialect.Messages, hello)
	if e := r.Result.Err; e == nil || e.Class != dialect.BadRequest || !r.Raw || !bytes.Contains(e.Raw, []byte("tools.0")) || len(r.Attempts) != 1 || g.state(0).State != "ready" {
		t.Fatalf("%+v", r.Result)
	}
	// When the router's own translation was refused, a member that gets the
	// original words decides.
	g = newRig(t, dialect.Chat, dialect.Responses, dialect.Messages)
	g.fakes[0].Set("", fakellm.BadRequest)
	if r := g.send(dialect.Messages, hello); r.by() != "c" || len(r.Attempts) != 2 {
		t.Fatalf("%+v", r.Attempts)
	}
}

func TestTooLongTriesOnlyLargerMembers(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages, dialect.Messages)
	for i, n := range []int{8000, 4000, 100000} {
		g.override(i, "context_window", n)
	}
	g.fakes[0].Set("", fakellm.TooLong)
	r := g.send(dialect.Messages, hello)
	if r.by() != "c" || len(r.Attempts) != 2 || g.state(0).State != "ready" {
		t.Fatalf("%+v", r.Attempts)
	}
	g.fakes[2].Set("", fakellm.TooLong)
	if r := g.send(dialect.Messages, strings.Replace(hello, "Hi", "new", 1)); r.Result.Err == nil || r.Result.Err.Class != dialect.TooLong {
		t.Fatalf("%+v", r.Result.Err)
	}
	long := strings.Replace(hello, "Hi", strings.Repeat("word ", 8000), 1) // about 10,000 tokens
	g.fakes[2].Set("", fakellm.OK)
	if r := g.send(dialect.Messages, long); r.by() != "c" || len(r.Attempts) != 1 {
		t.Fatalf("asked members that are too small: %+v", r.Attempts)
	}
}

func TestRefusalsAreNotShoppedAround(t *testing.T) {
	for _, mode := range []string{fakellm.Refuse, fakellm.RefuseTool} {
		g := newRig(t, dialect.Responses, dialect.Messages)
		g.fakes[0].Set("", mode)
		r := g.send(dialect.Messages, hello)
		if r.Result.Err != nil || r.Stop.Reason != dialect.StopRefusal || len(r.Attempts) != 1 || g.state(0).State != "ready" {
			t.Fatalf("%s: %+v %+v", mode, r.Stop, r.Attempts)
		}
	}
}

func TestLearnsRefusedSettings(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.fakes[0].Set("", fakellm.NoSampling)
	body := strings.Replace(hello, `"stream":true`, `"stream":true,"temperature":0.2`, 1)
	r := g.send(dialect.Chat, body)
	if r.text() != "Hello from a" || !slices.Equal(r.Info.Dropped, []string{"temperature"}) || calls(g) != 2 {
		t.Fatalf("%v %+v", r.Result.Err, r.Info)
	}
	if r := g.send(dialect.Chat, body); r.text() != "Hello from a" || calls(g) != 3 {
		t.Fatal("it did not remember")
	}
	if r := g.send(dialect.Messages, body); r.text() != "Hello from a" || calls(g) != 4 {
		t.Fatal("it did not remember for a translated request")
	}
}

func TestReasoningFromElsewhere(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.fakes[0].Set("", fakellm.NoOld)
	body := `{"model":"coder","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"foreign"},{"type":"text","text":"Yes"}]},{"role":"user","content":"Go on"}]}`
	if r := g.send(dialect.Messages, body); r.text() != "Hello from a" || calls(g) != 2 {
		t.Fatalf("%v after %d calls", r.Result.Err, calls(g))
	}
	if r := g.send(dialect.Messages, body); r.text() != "Hello from a" || calls(g) != 3 {
		t.Fatal("the same old reasoning was sent and refused again")
	}
	if last := g.fakes[0].Requests()[2].Body; bytes.Contains(last, []byte("foreign")) || !bytes.Contains(last, []byte("Yes")) {
		t.Fatalf("%s", last)
	}
}

func TestFeaturesDecideWhoCanServe(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.override(0, "input_modalities", []string{"text"})
	img := `{"model":"coder","max_tokens":9,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	if r := g.send(dialect.Messages, img); r.by() != "b" {
		t.Fatal("sent an image to a text model")
	}
	g.override(1, "input_modalities", []string{"text"})
	r := g.send(dialect.Messages, img)
	if e := r.Result.Err; e == nil || e.Class != dialect.BadRequest || !strings.Contains(e.Message, "image input") {
		t.Fatalf("%+v", e)
	}
	g.member(0).Enabled, g.member(1).Enabled = false, false
	if e := g.send(dialect.Messages, hello).Result.Err; e == nil || e.Code != "no_members" {
		t.Fatalf("%+v", e)
	}
}

func TestSilentThinkingIsNotAStall(t *testing.T) {
	g := newRig(t, dialect.Responses, dialect.Messages)
	g.fakes[0].Set("", fakellm.SilentThink)
	time.AfterFunc(250*time.Millisecond, g.fakes[0].Release) // longer than the gap timer
	if r := g.send(dialect.Messages, hello); r.by() != "a" || !strings.Contains(r.text(), "Hello from a") {
		t.Fatalf("%+v", r.Attempts)
	}
	g.fakes[0].Set("", fakellm.SilentThink) // and it does end at some point
	if r := g.send(dialect.Messages, strings.Replace(hello, "Hi", "x", 1)); r.Result.Err == nil || r.Result.Err.Class != dialect.Stalled {
		t.Fatalf("%+v", r.Result.Err)
	}
}

func TestLinkedFilesAreNotFetchedFromInside(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.cfg.Endpoints[0].Kind = "vllm"
	body := `{"model":"coder","stream":true,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://127.0.0.1:1/x.png"}}]}]}`
	r := g.send(dialect.Chat, body)
	if e := r.Result.Err; e == nil || !strings.Contains(e.Message, "not public") || calls(g) != 0 {
		t.Fatalf("%+v after %d calls", r.Result.Err, calls(g))
	}
}

func TestTestsBringAMemberBack(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	var mu sync.Mutex
	clock := time.Now()
	g.e.State.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	ahead := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	g.fakes[0].Set("", fakellm.Auth)
	g.send(dialect.Messages, hello)
	go g.e.Watch(t.Context(), func() *store.Config { return g.cfg }, 5*time.Millisecond)
	ahead(10 * time.Minute)
	waitFor(t, func() bool { return len(g.fakes[0].Requests()) >= 2 })
	if s := g.state(0).State; s != "testing" {
		t.Fatalf("a failed test left it %s", s)
	}
	if r := g.send(dialect.Messages, strings.Replace(hello, "Hi", "x", 1)); r.by() != "b" {
		t.Fatal("an agent was used as the test")
	}
	g.fakes[0].Set("", fakellm.OK)
	ahead(2 * time.Hour)
	waitFor(t, func() bool { return g.state(0).State == "ready" })
}

func TestManyAtOnce(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Chat, dialect.Responses)
	g.busy = true
	g.model().Placement, g.model().HoldSeconds = store.ByLoad, 5
	for i := range g.fakes {
		g.member(i).MaxConcurrent = 8
		g.member(i).Timers = store.Timers{}
	}
	g.fakes[1].Set("", fakellm.Overloaded)
	var wg sync.WaitGroup
	for i := range 200 {
		j := g.job(dialect.Messages, strings.Replace(hello, "Hi", fmt.Sprint("n", i), 1), nil)
		wg.Go(func() {
			if r := g.do(t.Context(), j); r.Result.Err != nil || !strings.HasPrefix(r.text(), "Hello from ") {
				t.Errorf("%v", r.Result.Err)
			}
		})
	}
	wg.Wait()
	for i := range g.fakes {
		if n := g.state(i).Active; n != 0 {
			t.Errorf("%d requests still counted as running", n)
		}
	}
}
