package route

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// newBusy is a rig whose own servers say how busy they are. ahead moves the
// clock, so that they are asked again.
func newBusy(t *testing.T, kinds ...string) (g *rig, ahead func(time.Duration)) {
	g = newRig(t, slices.Repeat([]dialect.Format{dialect.Chat}, len(kinds))...)
	for i, k := range kinds {
		if g.cfg.Endpoints[i].Kind = k; upstream.KindOf(k).Own {
			g.fakes[i].Load = &fakellm.Load{As: k, Slots: 1}
		}
	}
	return g, g.clock()
}

func (g *rig) clock() (ahead func(time.Duration)) {
	var by atomic.Int64
	g.e.State.now = func() time.Time { return time.Now().Add(time.Duration(by.Load())) }
	return func(d time.Duration) { by.Add(int64(d)) }
}

// goes checks who answers the next turn of a conversation.
func (g *rig) goes(who string, n int, want string) reply {
	g.t.Helper()
	r := g.send(dialect.Chat, turn(dialect.Chat, who, n))
	if r.by() != want || r.text() != "Hello from "+want {
		g.t.Fatalf("%s's turn %d went to %q, not %q: %v %+v", who, n, r.by(), want, r.Result.Err, r.Attempts)
	}
	return r
}

const longAfter = 2 * time.Minute // when nothing of a request can still be counted

// releases lets a server's waiting replies go on from some time on.
func (g *rig) releases(i int, after time.Duration) {
	done := make(chan struct{})
	var over sync.WaitGroup
	over.Go(func() {
		for wait := after; ; wait = 20 * time.Millisecond {
			select {
			case <-time.After(wait):
				g.fakes[i].Release()
			case <-done:
				return
			}
		}
	})
	g.t.Cleanup(func() { close(done); over.Wait() })
}

func TestServerFilledByOthers(t *testing.T) {
	for _, x := range []struct {
		kind             string
		running, waiting int
	}{{"llamacpp", 1, 0}, {"vllm", 3, 2}, {"sglang", 3, 2}} {
		t.Run(x.kind, func(t *testing.T) {
			g, ahead := newBusy(t, x.kind, "openai")
			g.goes("ann", 1, "a")
			if st := g.state(0); st.Others != 0 {
				t.Fatalf("%d from elsewhere, but nobody else is there", st.Others)
			}
			g.fakes[0].Load.Fill(x.running, x.waiting)
			ahead(longAfter)
			g.goes("bob", 1, "b")
			if st := g.state(0); st.State != "ready" || st.Others != x.running {
				t.Fatalf("%+v", st)
			}
			g.goes("ann", 2, "b") // a conversation doesn't wait there either
			g.fakes[0].Load.Fill(0, 0)
			ahead(longAfter)
			g.goes("cid", 1, "a")
			g.goes("ann", 3, "b") // it lives here now
		})
	}
	t.Run("up to a limit", func(t *testing.T) { // vLLM doesn't say how many fit, but the user did
		g, ahead := newBusy(t, "vllm", "openai")
		g.member(0).MaxConcurrent = 4
		g.fakes[0].Load.Fill(3, 0)
		g.goes("ann", 1, "a")
		g.fakes[0].Load.Fill(4, 0)
		ahead(longAfter)
		g.goes("bob", 1, "b")
	})
}

func TestFilledServerIsBetterThanNone(t *testing.T) {
	g, _ := newBusy(t, "llamacpp", "openai")
	g.fakes[0].Load.Fill(1, 0)
	g.fakes[1].Set("", fakellm.RateLimit)
	g.fakes[0].Set("", fakellm.SlowFirst) // until the others are done
	g.releases(0, 500*time.Millisecond)
	r := g.send(dialect.Chat, hello)
	if r.by() != "a" || r.text() != "Hello from a" || len(r.Attempts) != 2 {
		t.Fatalf("%v %+v", r.Result.Err, r.Attempts)
	}
}

func TestFreeServerHasTheUsualTime(t *testing.T) {
	for _, kind := range []string{"llamacpp", "vllm", "ollama"} {
		g, _ := newBusy(t, kind)
		g.fakes[0].Set("", fakellm.SlowFirst)
		if r := g.send(dialect.Chat, hello); r.Result.Err == nil || r.Attempts[0].Class != dialect.FirstToken || r.Attempts[0].MS > 1000 {
			t.Errorf("%s: %+v", kind, r.Attempts)
		}
	}
}

func TestModelThatHasToBeLoaded(t *testing.T) {
	for _, kind := range []string{"llamacpp", "ollama", "lmstudio"} {
		g, _ := newBusy(t, kind)
		g.fakes[0].Load.Unload()
		g.fakes[0].Set("", fakellm.SlowFirst)
		g.releases(0, 400*time.Millisecond)
		if r := g.send(dialect.Chat, hello); r.text() != "Hello from a" {
			t.Errorf("%s: %v", kind, r.Result.Err)
		}
	}
}

// Ollama doesn't say how many requests it runs. When one of the router's own is
// already there, the next one may have to wait for it.
func TestSecondRequestAtAnOllama(t *testing.T) {
	g, _ := newBusy(t, "ollama")
	g.member(0).Timers.FirstToken = 2
	g.fakes[0].Set("", fakellm.SlowFirst)
	first := make(chan reply)
	go func() { first <- g.send(dialect.Chat, turn(dialect.Chat, "ann", 1)) }()
	for len(g.fakes[0].Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	g.member(0).Timers.FirstToken = 0.1
	g.releases(0, 400*time.Millisecond)
	if r := g.send(dialect.Chat, turn(dialect.Chat, "bob", 1)); r.text() != "Hello from a" {
		t.Errorf("%v", r.Result.Err)
	}
	<-first
}

func TestOwnRequestsAreNotFromElsewhere(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		g, ahead := newBusy(t, "llamacpp", "openai")
		g.fakes[0].Load.Slots, g.member(0).Slots = 3, 3
		g.fakes[0].Set("", fakellm.SlowFirst)
		g.member(0).Timers.FirstToken = 10
		var all sync.WaitGroup
		for i := range 2 {
			all.Go(func() { g.goes(fmt.Sprint("agent ", i), 1, "a") })
		}
		for len(g.fakes[0].Requests()) < 2 {
			time.Sleep(time.Millisecond)
		}
		ahead(longAfter)
		g.releases(0, 50*time.Millisecond)
		g.goes("ann", 1, "a")
		if n := g.state(0).Others; n != 0 {
			t.Errorf("%d from elsewhere", n)
		}
		all.Wait()
	})
	t.Run("just ended", func(t *testing.T) {
		g, ahead := newBusy(t, "llamacpp", "openai")
		for i := range 60 {
			g.goes("ann", i+1, "a")
			ahead(valid)
		}
	})
	t.Run("counted late", func(t *testing.T) { // SGLang seldom counts again while it is idle
		g, ahead := newBusy(t, "sglang", "openai")
		g.member(0).MaxConcurrent = 1
		g.goes("ann", 1, "a")
		g.fakes[0].Load.Fill(1, 0) // it is ann's
		ahead(10 * time.Second)
		g.goes("ann", 2, "a")
		ahead(longAfter)
		g.goes("ann", 3, "b")
	})
	t.Run("broken off", func(t *testing.T) {
		g, ahead := newBusy(t, "llamacpp", "openai")
		hangUp := func() {
			g.fakes[0].Set("", fakellm.Stall)
			ctx, stop := context.WithCancel(t.Context())
			time.AfterFunc(50*time.Millisecond, stop)
			if r := g.do(ctx, g.job(dialect.Chat, turn(dialect.Chat, "ann", 1), nil)); !r.Gone {
				t.Fatalf("%+v", r.Result)
			}
			g.fakes[0].Set("", fakellm.OK)
		}
		g.fakes[0].Load.Linger = time.Minute // llama.cpp finishes its batch first
		hangUp()
		ahead(5 * time.Second)
		g.goes("ann", 1, "a")
		ahead(5 * time.Second)
		g.goes("ann", 2, "a")
		ahead(longAfter) // by now, it must be someone else's
		g.goes("ann", 3, "b")
	})
	t.Run("broken off, and soon someone else comes", func(t *testing.T) {
		g, ahead := newBusy(t, "llamacpp", "openai")
		g.fakes[0].Set("", fakellm.Stall)
		ctx, stop := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, stop)
		g.do(ctx, g.job(dialect.Chat, turn(dialect.Chat, "ann", 1), nil))
		g.fakes[0].Set("", fakellm.OK)
		time.Sleep(20 * time.Millisecond)
		ahead(valid)
		g.goes("ann", 1, "a") // the server says that nothing runs there any more
		g.fakes[0].Load.Fill(1, 0)
		ahead(5 * time.Second)
		g.goes("ann", 2, "b")
	})
}

func TestLoadQuestionThatHangs(t *testing.T) {
	g, ahead := newBusy(t, "vllm", "openai")
	g.fakes[0].Load.Hang(true)
	took := func(turn int) time.Duration {
		start := time.Now()
		g.goes("ann", turn, "a")
		return time.Since(start)
	}
	if d := took(1); d < 450*time.Millisecond || d > 900*time.Millisecond {
		t.Errorf("the first request took %s", d)
	}
	for i := range 5 {
		ahead(valid)
		if d := took(i + 2); d > 300*time.Millisecond {
			t.Errorf("the next took %s", d)
		}
	}
	if n, st := g.fakes[0].Load.Questions(), g.state(0); n != 1 || st.State != "ready" || st.Class != "" || st.Loaded != nil {
		t.Errorf("asked %d times, %+v", n, st)
	}
	g.fakes[0].Load.Hang(false)
	g.fakes[0].Load.Fill(3, 1)
	ahead(silence)
	g.goes("bob", 1, "b")
}

// Requests that arrive together ask once, and nobody waits longer than the first.
func TestLoadIsAskedOnce(t *testing.T) {
	g, _ := newBusy(t, "vllm", "openai")
	g.busy = true
	g.fakes[0].Load.Hang(true)
	start := time.Now()
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() { g.goes(fmt.Sprint("agent ", i), 1, "a") })
	}
	all.Wait()
	if d, n := time.Since(start), g.fakes[0].Load.Questions(); d > time.Second || n != 1 {
		t.Errorf("%d questions, %s", n, d)
	}
}

// What a server said a second ago says nothing about now.
func TestLoadThatChangesQuickly(t *testing.T) {
	g, ahead := newBusy(t, "llamacpp", "openai")
	g.goes("ann", 1, "a")
	g.fakes[0].Load.Fill(1, 0)
	ahead(time.Second)
	g.goes("bob", 1, "b")
	g.fakes[0].Load.Fill(0, 0)
	ahead(time.Second)
	g.goes("cem", 1, "a")
}

// What the first server said still counts when the second one doesn't answer in
// time.
func TestFullServerBesideOneThatHangs(t *testing.T) {
	g, ahead := newBusy(t, "llamacpp", "llamacpp")
	g.fakes[0].Load.Fill(1, 0)
	g.fakes[1].Load.Hang(true)
	for _, who := range []string{"ann", "bob", "cem"} {
		g.goes(who, 1, "b")
		ahead(silence)
	}
}

func TestOnlyTheNextServerIsAsked(t *testing.T) {
	asked := func(g *rig) (out []int) {
		for _, f := range g.fakes {
			if f.Load != nil {
				out = append(out, f.Load.Questions())
			}
		}
		return out
	}
	g, _ := newBusy(t, "openai", "llamacpp")
	g.busy = true
	if g.goes("ann", 1, "a"); !slices.Equal(asked(g), []int{0}) {
		t.Error("it was asked for nothing")
	}
	g, _ = newBusy(t, "llamacpp", "vllm", "sglang")
	g.busy = true
	now := time.Now() // it stands still, so that the requests come together
	g.e.State.now = func() time.Time { return now }
	for i := range 3 {
		g.goes(fmt.Sprint("agent ", i), 1, "a")
	}
	if n := asked(g); !slices.Equal(n, []int{1, 0, 0}) {
		t.Errorf("%v", n)
	}
	g.fakes[0].Load.Fill(1, 0)
	g.fakes[1].Load.Fill(1, 1)
	now = now.Add(longAfter)
	if g.goes("ann", 1, "c"); !slices.Equal(asked(g), []int{2, 1, 1}) {
		t.Errorf("%v", asked(g))
	}
}

func TestLoadedGoesFirst(t *testing.T) {
	for _, x := range []struct {
		name  string
		kinds string
		cold  []int
		set   func(*rig)
		want  string
	}{
		{"loaded before not loaded", "ollama ollama", []int{0}, nil, "b"},
		{"of several programs", "llamacpp lmstudio", []int{0}, nil, "b"},
		{"a server that doesn't say is taken for loaded", "ollama vllm", []int{0}, nil, "b"},
		{"none is loaded", "ollama ollama", []int{0, 1}, nil, "a"},
		{"a provider never jumps ahead", "ollama openai", []int{0}, nil, "a"},
		{"nor a server behind a provider", "ollama openai ollama", []int{0}, nil, "a"},
		{"a provider in front stays there", "openai ollama", nil, nil, "a"},
		{"not if its window is too small", "ollama ollama", []int{0}, func(g *rig) { g.override(1, "context_window", 100) }, "a"},
		{"the cheapest first, then the loaded", "ollama openai ollama", []int{0}, func(g *rig) {
			g.model().Placement = store.Cheapest
			g.override(0, "price_input", 0.0)
			g.override(1, "price_input", 1.0)
			g.override(2, "price_input", 0.0)
		}, "c"},
		{"spread by load, among those with the same", "ollama ollama", []int{0}, func(g *rig) { g.model().Placement = store.ByLoad }, "b"},
	} {
		t.Run(x.name, func(t *testing.T) {
			g, _ := newBusy(t, strings.Fields(x.kinds)...)
			for _, i := range x.cold {
				g.fakes[i].Load.Unload()
			}
			if x.set != nil {
				x.set(g)
			}
			if x.want == "a" && slices.Contains(x.cold, 0) {
				defer func() {
					if st := g.state(0); st.Loaded == nil || *st.Loaded {
						t.Errorf("%+v", st)
					}
				}()
			}
			g.goes("ann", 1, x.want)
		})
	}
	t.Run("spread by load, the idle one first", func(t *testing.T) {
		g, _ := newBusy(t, "ollama", "ollama")
		g.model().Placement = store.ByLoad
		g.member(0).Timers.FirstToken = 10
		g.fakes[1].Load.Unload()
		g.fakes[0].Set("", fakellm.SlowFirst)
		first := make(chan reply)
		go func() { first <- g.send(dialect.Chat, turn(dialect.Chat, "ann", 1)) }()
		for len(g.fakes[0].Requests()) == 0 {
			time.Sleep(time.Millisecond)
		}
		g.goes("bob", 1, "b")
		g.fakes[0].Release()
		<-first
	})
}

// When a server has unloaded the model, the conversation's cache is gone too.
func TestConversationLeavesAnUnloadedModel(t *testing.T) {
	g, ahead := newBusy(t, "ollama", "ollama")
	g.goes("ann", 1, "a")
	g.fakes[0].Load.Unload()
	ahead(valid)
	g.goes("ann", 2, "b")

	g, ahead = newBusy(t, "ollama", "ollama")
	g.model().Stickiness = store.WholeTalk // the user wants it to stay, cache or not
	g.goes("ann", 1, "a")
	g.fakes[0].Load.Unload()
	ahead(valid)
	g.goes("ann", 2, "a")
}

// In a cache group, the router says which slot a request gets. It must not wait
// for one that someone else uses while another is free.
func TestSlotUsedByOthers(t *testing.T) {
	g := newLlamas(t, dialect.Chat)
	ahead := g.clock()
	slot := func(want int) {
		t.Helper()
		all := g.fakes[0].Requests()
		if body := string(all[len(all)-1].Body); !strings.Contains(body, fmt.Sprintf(`"id_slot":%d`, want)) {
			t.Fatalf("not slot %d: %s", want, body[max(len(body)-100, 0):])
		}
	}
	g.fakes[0].Llama.Work(0, true)
	g.goes("ann", 1, "a")
	slot(1)
	time.Sleep(150 * time.Millisecond) // so that it can't be the router's own request
	g.fakes[0].Llama.Work(0, false)
	g.fakes[0].Llama.Work(1, true) // it takes ann's
	ahead(longAfter)
	g.goes("ann", 2, "a")
	slot(0)
}

// A slot can't be saved while a request runs in it, and that isn't ann's
// conversation any more. She must not wait for it.
func TestLeavingAFilledServer(t *testing.T) {
	g := newLlamas(t, dialect.Chat)
	ahead := g.clock()
	g.goes("ann", 1, "a")
	time.Sleep(150 * time.Millisecond)
	g.fakes[0].Llama.Work(0, true)
	g.fakes[0].Llama.Work(1, true)
	ahead(longAfter)
	start := time.Now()
	r := g.goes("ann", 2, "b")
	if d, did := time.Since(start), g.did(); d > 2*time.Second || did != "|" || r.Attempts[0].Cache != nil {
		t.Errorf("after %s, %s, %+v", d, did, r.Attempts[0].Cache)
	}
}

// The router also sends requests that no agent chose the member for.
func TestOtherRequestsOfTheRouter(t *testing.T) {
	g, ahead := newBusy(t, "llamacpp", "openai")
	g.member(0).Timers.FirstToken = 5
	g.fakes[0].Set("", fakellm.SlowFirst)
	done := make(chan *dialect.APIError)
	go func() { done <- g.e.Test(t.Context(), g.cfg, g.model(), g.member(0)) }()
	for len(g.fakes[0].Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	ahead(longAfter)
	if st := g.asks(0); st.Others != 0 || st.Active != 0 {
		t.Errorf("%+v", st)
	}
	g.fakes[0].Release()
	if fail := <-done; fail != nil {
		t.Error(fail)
	}
	// With that over, it is someone else's.
	g.fakes[0].Load.Fill(1, 0)
	ahead(5 * time.Second)
	if st := g.asks(0); st.Others != 1 {
		t.Errorf("%+v", st)
	}
}

// asks has a server say how busy it is.
func (g *rig) asks(i int) Status {
	c := &candidate{e: &g.cfg.Endpoints[i], m: g.member(i), kind: upstream.KindOf(g.cfg.Endpoints[i].Kind), model: g.model()}
	g.e.State.mu.Lock()
	answer := g.e.ask(c)
	g.e.State.mu.Unlock()
	if answer != nil {
		<-answer
	}
	return g.state(i)
}

// Agents of the old completions API use the servers too.
func TestOldCompletionsCount(t *testing.T) {
	g, ahead := newBusy(t, "llamacpp")
	g.fakes[0].Load.Linger = time.Minute
	begin := func() *upstream.Stream {
		s, _, fail := g.e.Legacy(t.Context(), &Job{Config: g.cfg, Model: g.model(), Body: []byte(`{"model":"coder","prompt":"Hi","stream":true}`)})
		if fail != nil {
			t.Fatal(fail)
		}
		return s
	}
	s := begin()
	ahead(longAfter)
	if st := g.asks(0); st.Active != 1 || st.Others != 0 {
		t.Errorf("while it runs: %+v", st)
	}
	g.fakes[0].Release()
	if b, err := io.ReadAll(s.Body); err != nil || !strings.Contains(string(b), "from a") {
		t.Errorf("%v %s", err, b)
	}
	_ = s.Body.Close()
	g.fakes[0].Load.Fill(1, 0) // someone else's
	ahead(5 * time.Second)
	if st := g.asks(0); st.Active != 0 || st.Others != 1 {
		t.Errorf("when it is over: %+v", st)
	}
	g.fakes[0].Load.Fill(0, 0)
	_ = begin().Body.Close() // the agent hangs up, and the server goes on for a while
	ahead(5 * time.Second)
	if st := g.asks(0); st.Active != 0 || st.Others != 0 {
		t.Errorf("broken off: %+v", st)
	}
}
