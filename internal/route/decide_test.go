package route

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

// foresee looks ahead at a request that is sent right afterwards. The function
// it returns compares what was said with what happened. Nearly every test of
// this package goes through it.
func (g *rig) foresee(ctx context.Context, j *Job) (compare func(*Result)) {
	if g.busy {
		return func(*Result) {}
	}
	ahead := *j
	said := g.e.Decide(ctx, &ahead, 0)
	return func(res *Result) {
		g.t.Helper()
		if res.Gone {
			return
		}
		var tried []string
		for _, a := range res.Attempts {
			if len(tried) == 0 || tried[len(tried)-1] != a.Member {
				tried = append(tried, a.Member)
			}
		}
		var named []string
		for _, p := range said.Order {
			if p.State == "first" || p.State == "next" {
				named = append(named, p.Member)
			}
		}
		switch {
		case len(named) == 0 && said.Until == nil && len(tried) > 0:
			g.t.Errorf("nobody should have got it (%s), but %v did", said.Error, tried)
		case len(named) == 0 && said.Until == nil && (res.Err == nil || res.Err.Message != said.Error):
			g.t.Errorf("the agent should have heard %q, not %v", said.Error, res.Err)
		case len(named) > 0 && len(tried) > 0 && tried[0] != named[0]:
			g.t.Errorf("%v should have got it, but %v did: %s", named, tried, brief(said))
		case len(named) > 1 && len(tried) > 1 && res.Attempts[0].Class.FailOver() && tried[1] != named[1]:
			g.t.Errorf("%v should have got it, but %v did: %s", named, tried, brief(said))
		}
		if len(res.Attempts) == 1 && res.Err == nil && !said.Order[0].Short && !slices.Equal(said.Order[0].Changes, res.Info.Dropped) {
			g.t.Errorf("%v should have changed, not %v", said.Order[0].Changes, res.Info.Dropped)
		}
	}
}

// brief writes a choice in one line.
func brief(c *Choice) string {
	var out []string
	for _, p := range c.Order {
		s := p.State + " " + p.Name
		if p.Why != "" {
			s += " " + p.Why
		}
		if p.Short {
			s += " short"
		}
		out = append(out, s)
	}
	if c.Until != nil {
		out = append(out, "waits")
	}
	if c.Error != "" {
		out = append(out, "error")
	}
	return strings.Join(out, ", ")
}

func (g *rig) ask(q Question) *Choice {
	g.t.Helper()
	c, fail := g.e.Preview(g.t.Context(), g.cfg, g.model(), q)
	if fail != nil {
		g.t.Fatal(fail)
	}
	return c
}

func TestPreview(t *testing.T) {
	chat2 := func(t *testing.T) *rig { return newRig(t, dialect.Chat, dialect.Chat) }
	down := func(g *rig, i int, mode string) { // it fails once
		g.fakes[i].Set("", mode)
		g.send(dialect.Chat, hello)
		g.fakes[i].Set("", fakellm.OK)
	}
	for _, c := range []struct {
		name string
		rig  func(*testing.T) *rig
		set  func(*rig)
		q    Question
		want string
	}{
		{"in order", chat2, nil, Question{}, "first a order, next b order"},
		{"by load", chat2, func(g *rig) {
			g.model().Placement = store.ByLoad
			g.e.State.at("a ok").active = 1
		}, Question{}, "first b load, next a load"},
		{"fastest", chat2, func(g *rig) {
			g.model().Placement = store.Fastest
			g.e.State.at("a ok").FirstMS, g.e.State.at("b ok").FirstMS = 900, 300
		}, Question{}, "first b fastest, next a fastest"},
		{"cheapest", chat2, func(g *rig) {
			g.model().Placement = store.Cheapest
			g.override(0, "price_input", 3.0)
			g.override(1, "price_input", 1.0)
		}, Question{}, "first b cheapest, next a cheapest"},
		{"one rests", chat2, func(g *rig) { down(g, 0, fakellm.Overloaded) }, Question{}, "first b order, resting a"},
		{"one is off", chat2, func(g *rig) { g.member(0).Enabled = false }, Question{}, "first b order, off a"},
		{"its endpoint is off", chat2, func(g *rig) { g.cfg.Endpoints[1].Enabled = false }, Question{}, "first a order, off b"},
		{"no pictures", chat2, func(g *rig) { g.override(0, "input_modalities", []string{"text"}) }, Question{Images: true}, "first b order, lacking a image input"},
		{"no tools", chat2, func(g *rig) { g.override(0, "tools", false) }, Question{Tools: true}, "first b order, lacking a tool calls"},
		{"no fixed JSON", chat2, func(g *rig) { g.override(0, "structured_output", false) }, Question{JSON: true}, "first b order, lacking a structured output"},
		{"nothing of that is asked", chat2, func(g *rig) {
			g.override(0, "input_modalities", []string{"text"})
			g.override(0, "tools", false)
			g.override(0, "structured_output", false)
		}, Question{}, "first a order, next b order"},
		{"nobody can", chat2, func(g *rig) {
			g.override(0, "input_modalities", []string{"text"})
			g.override(1, "input_modalities", []string{"text"})
		}, Question{Images: true}, "lacking a image input, lacking b image input, error"},
		{"too small", chat2, func(g *rig) { g.override(0, "context_window", 4000) }, Question{Tokens: 10_000}, "first b order, next a small"},
		{"large enough", chat2, func(g *rig) { g.override(0, "context_window", 20_000) }, Question{Tokens: 10_000}, "first a order, next b order"},
		{"needs a summary", func(t *testing.T) *rig { return newSizes(t, dialect.Chat, dialect.Chat) }, nil, Question{Tokens: 10_000}, "first a order, next b small short"},
		{"waits for the larger one", func(t *testing.T) *rig { return newSizes(t, dialect.Chat, dialect.Chat) }, func(g *rig) {
			g.model().HoldSeconds = 30
			down(g, 0, fakellm.Overloaded)
		}, Question{Tokens: 10_000}, "resting a, small b, waits"},
		{"needs no summary", func(t *testing.T) *rig { return newSizes(t, dialect.Chat, dialect.Chat) }, nil, Question{Tokens: 1000}, "first a order, next b order"},
		{"at its limit", chat2, func(g *rig) {
			g.member(0).MaxConcurrent = 1
			g.e.State.at("a ok").active = 1
		}, Question{}, "first b order, full a"},
		{"all at their limit", chat2, func(g *rig) {
			g.model().HoldSeconds = 30
			for i, k := range []string{"a ok", "b ok"} {
				g.member(i).MaxConcurrent = 1
				g.e.State.at(k).active = 1
			}
		}, Question{}, "full a, full b, waits"},
		{"all rest for a moment", chat2, func(g *rig) {
			g.model().HoldSeconds = 30
			g.fakes[1].Set("", fakellm.Overloaded)
			g.busy = true
			ctx, stop := context.WithTimeout(g.t.Context(), 50*time.Millisecond)
			defer stop()
			g.fakes[0].Set("", fakellm.Overloaded)
			g.do(ctx, g.job(dialect.Chat, hello, nil))
		}, Question{}, "resting a, resting b, waits"},
		{"all rest for long", chat2, func(g *rig) {
			g.fakes[1].Set("", fakellm.Auth)
			down(g, 0, fakellm.Auth)
		}, Question{}, "resting a, resting b, error"},
		{"filled by others", func(t *testing.T) *rig {
			g, _ := newBusy(t, "llamacpp", "openai")
			g.fakes[0].Load.Fill(1, 0)
			return g
		}, nil, Question{}, "first b order, next a filled"},
		{"filled, and alone", func(t *testing.T) *rig { g, _ := newBusy(t, "llamacpp"); g.fakes[0].Load.Fill(1, 0); return g }, nil, Question{}, "first a filled"},
		{"not loaded", func(t *testing.T) *rig { g, _ := newBusy(t, "ollama", "ollama"); g.fakes[0].Load.Unload(); return g }, nil, Question{}, "first b loaded, next a order"},
		{"another API", func(t *testing.T) *rig { return newRig(t, dialect.Messages, dialect.Chat) }, nil, Question{API: dialect.Messages}, "first a order, next b order"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := c.rig(t)
			if c.set != nil {
				c.set(g)
			}
			if c.q.API == "" {
				c.q.API = dialect.Chat
			}
			got := g.ask(c.q)
			if s := brief(got); s != c.want {
				t.Errorf("\n got %s\nwant %s", s, c.want)
			}
			if got.Until != nil && time.Until(*got.Until) > 31*time.Second {
				t.Errorf("until %s", got.Until)
			}
		})
	}
}

// A conversation stays where its cache is, and moves to where that can be had.
func TestPreviewOfAConversation(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Chat)
	g.fakes[0].Set("", fakellm.Overloaded)
	j := g.job(dialect.Chat, hello, nil)
	g.do(t.Context(), j)
	g.e.State.Clear("a")
	if s := brief(g.ask(Question{API: dialect.Chat, Session: j.Identity.Session})); s != "first b home, next a order" {
		t.Error(s)
	}
	if s := brief(g.ask(Question{API: dialect.Chat})); s != "first a order, next b order" {
		t.Error(s)
	}

	g = newLlamas(t, dialect.Chat)
	j = g.job(dialect.Chat, turn(dialect.Chat, "ann", 1), nil)
	g.do(t.Context(), j)
	g.member(0).Enabled = false
	if s := brief(g.ask(Question{API: dialect.Chat, Session: j.Identity.Session})); s != "first b group, off a" {
		t.Error(s)
	}
}

func TestPreviewSaysWhatChanges(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Chat)
	g.e.State.Learn(&g.cfg.Endpoints[0], g.member(0), dialect.Messages, []string{"output_config.effort.high", "tools.strict"})
	c := g.ask(Question{API: dialect.Messages, Tools: true, Effort: "high"})
	if a := c.Order[0]; a.API != dialect.Messages || !slices.ContainsFunc(a.Changes, func(s string) bool { return strings.HasPrefix(s, "output_config") }) {
		t.Errorf("%+v", a)
	}
	if b := c.Order[1]; b.API != dialect.Chat {
		t.Errorf("%+v", b)
	}
	if c := g.ask(Question{API: dialect.Messages, Tools: true}); len(c.Order[0].Changes) != 0 {
		t.Errorf("nothing has to change: %+v", c.Order[0])
	}
}

// Its load is known afterwards, so that people see why.
func TestPreviewAsksForTheLoad(t *testing.T) {
	g, _ := newBusy(t, "llamacpp", "llamacpp", "openai")
	g.fakes[0].Load.Fill(1, 0)
	g.fakes[1].Load.Unload()
	c := g.ask(Question{API: dialect.Chat})
	if s := brief(c); s != "first b order, next c order, next a filled" {
		t.Error(s)
	}
	if b, a := c.Order[0].Status, c.Order[2].Status; a.Others != 1 || b.Loaded == nil || *b.Loaded {
		t.Errorf("%+v\n%+v", a, b)
	}
	g.fakes[0].Load.Hang(true)
	g.fakes[1].Load.Hang(true)
	g.e.State.Clear("a")
	g.e.State.Clear("b")
	start := time.Now()
	if s := brief(g.ask(Question{API: dialect.Chat})); s != "first a order, next b order, next c order" || time.Since(start) > 2*askLimit {
		t.Errorf("%s after %s", s, time.Since(start))
	}
}

// Requests to a Claude plan ignore the endpoint's address. No test may send one
// to Anthropic.
func TestNoTestReachesAnthropic(t *testing.T) {
	if a := newRig(t).e.Client.Anthropic; !strings.HasPrefix(a, "http://127.0.0.1:") {
		t.Fatal(a)
	}
}

func TestPreviewOfAPlan(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Messages)
	g.e.Client.Anthropic = g.cfg.Endpoints[0].BaseURL
	g.cfg.Endpoints[0].Kind, g.cfg.Endpoints[0].Auth = store.ClaudeCode, store.AgentLogin
	if s := brief(g.ask(Question{API: dialect.Messages})); s != "first b order, lacking a "+claudeOnly {
		t.Error(s)
	}
	if s := brief(g.ask(Question{API: dialect.Messages, Login: true})); s != "first a order, next b order" {
		t.Error(s)
	}
	// The login that was used last has reached its limit.
	g.fakes[0].Set("", fakellm.RateLimit)
	g.fakes[0].RetryAfter("600")
	j := g.job(dialect.Messages, hello, nil)
	j.Login = "Bearer someone"
	g.do(t.Context(), j)
	if s := brief(g.ask(Question{API: dialect.Messages, Login: true})); s != "first b order, resting a" {
		t.Error(s)
	}
	// Alone, it is asked all the same, so that Claude Code hears why.
	g.member(1).Enabled = false
	if s := brief(g.ask(Question{API: dialect.Messages, Login: true})); s != "first a plan, off b" {
		t.Error(s)
	}
}

// Looking ahead must not change what happens.
func TestPreviewChangesNothing(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Chat, dialect.Messages)
	g.fakes[0].Set("", fakellm.Overloaded)
	j := g.job(dialect.Chat, hello, nil)
	g.do(t.Context(), j)
	state := func() string {
		b, err := json.Marshal(g.e.State.Export(), json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before, asked := state(), len(g.fakes[0].Requests())+len(g.fakes[1].Requests())+len(g.fakes[2].Requests())
	for _, f := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
		for _, session := range []string{"", j.Identity.Session} {
			g.ask(Question{API: f, Session: session, Tokens: 50_000, Tools: true, Images: true, JSON: true, Effort: "high"})
		}
	}
	if after := state(); after != before {
		t.Errorf("\n before %s\n after  %s", before, after)
	}
	if n := len(g.fakes[0].Requests()) + len(g.fakes[1].Requests()) + len(g.fakes[2].Requests()); n != asked {
		t.Errorf("%d requests were sent", n-asked)
	}
	for i := range 3 {
		if st := g.state(i); st.Active != 0 || st.Waiting != 0 {
			t.Errorf("%d: %+v", i, st)
		}
	}
}

func TestPreviewOfOtherTypes(t *testing.T) {
	for _, typ := range []caps.Type{caps.Embedding, caps.Rerank, caps.Transcription, caps.Speech, caps.Image, caps.RealtimeVoice, caps.Video} {
		t.Run(typ.String(), func(t *testing.T) {
			g := newRig(t, dialect.Chat, dialect.Chat)
			g.model().Type, g.model().Stickiness = typ, store.NotSticky
			if s := brief(g.ask(Question{})); s != "first a order, next b order" {
				t.Error(s)
			}
			g.cfg.Endpoints[0].Services = []caps.Service{"nothing"}
			if c := g.ask(Question{}); len(c.Order) != 2 || c.Order[0].Name != "b" || c.Order[1].State != "lacking" || c.Order[1].Why == "" {
				t.Error(brief(c))
			}
		})
	}
	t.Run("other vectors", func(t *testing.T) {
		g := newRig(t, dialect.Chat, dialect.Chat)
		g.model().Type, g.model().Stickiness, g.model().Reference = caps.Embedding, store.NotSticky, &store.Reference{ID: "r"}
		g.e.State.at("a ok").Alike = map[string]likeness{"r": {Value: 0.2, At: time.Now()}}
		if s := brief(g.ask(Question{})); s != "first b order, different a" {
			t.Error(s)
		}
		g.member(1).Enabled = false
		if s := brief(g.ask(Question{})); s != "different a, off b, error" {
			t.Error(s)
		}
	})
}

func TestPreviewOfNonsense(t *testing.T) {
	g := newRig(t, dialect.Chat)
	for _, q := range []Question{{API: "gemini"}, {API: ""}, {API: dialect.Chat, Tokens: -1}, {API: dialect.Chat, Effort: "very"}} {
		if c, fail := g.e.Preview(t.Context(), g.cfg, g.model(), q); fail == nil {
			t.Errorf("%+v: %s", q, brief(c))
		}
	}
	g.model().Members = nil
	if s := brief(g.ask(Question{API: dialect.Chat})); s != "error" {
		t.Error(s)
	}
}
