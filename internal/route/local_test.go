package route

import (
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

// newLocal is a router with one server of the user's own, which acts like
// Ollama with a window of 4,000 tokens.
func newLocal(t *testing.T, kind string, speaks ...dialect.Format) *rig {
	g := newRig(t, speaks[0])
	g.cfg.Endpoints[0].Kind, g.cfg.Endpoints[0].Formats = kind, speaks
	g.override(0, "context_window", 4000)
	g.fakes[0].Window, g.fakes[0].Cuts = 4000, true
	return g
}

var every = []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages}

func (g *rig) uncut() {
	g.t.Helper()
	for _, f := range g.fakes {
		for _, r := range f.Requests() {
			if r.Cut {
				g.t.Fatalf("a conversation was cut on %s", r.Path)
			}
		}
	}
}

func with(body, setting string) string {
	return strings.Replace(body, `{"model"`, `{`+setting+`,"model"`, 1)
}

func TestOllamaCutsNothing(t *testing.T) {
	for _, f := range every {
		g := newLocal(t, "ollama", every...)
		body := hello
		if f == dialect.Responses {
			body = helloResp
		}
		if r := g.do(t.Context(), g.job(f, body, nil)); r.Result.Err != nil || r.Attempts[0].Format != f {
			t.Fatalf("%s: a short request took another way: %+v", f, r.Result)
		}
		// Longer in bytes than the window in tokens, but it still fits.
		r := g.do(t.Context(), g.job(f, long(f, 8), nil))
		if r.Result.Err != nil || r.Attempts[0].Format != dialect.Responses || r.text() != "Hello from a" {
			t.Fatalf("%s: %+v", f, r.Result)
		}
		r = g.do(t.Context(), g.job(f, long(f, 40), nil))
		if r.Result.Err == nil || r.Result.Err.Class != dialect.TooLong || !strings.Contains(r.Result.Err.Message, "4000 tokens") {
			t.Fatalf("%s: %+v", f, r.Result)
		}
		whole := func(n int) *Result {
			return g.do(t.Context(), g.job(f, strings.Replace(long(f, n), `"stream":true`, `"stream":false`, 1), nil)).Result
		}
		if r := whole(8); r.Err != nil || r.Attempts[0].Format != dialect.Responses {
			t.Fatalf("%s, not streamed: %+v", f, r)
		}
		if r := whole(40); r.Err == nil || r.Err.Class != dialect.TooLong {
			t.Fatalf("%s, not streamed: %+v", f, r)
		}
		g.uncut()
	}
}

// Only the Chat API obeys stop, older versions have no other, and a person may
// insist on one. Then the router has to notice by itself.
func TestTooLongForAServerThatCuts(t *testing.T) {
	stop := `"stop":["END"]`
	for name, c := range map[string]struct {
		g       *rig
		setting string
		format  dialect.Format // of the agent
	}{
		"stop":               {newLocal(t, "ollama", every...), stop, dialect.Chat},
		"stop messages":      {newLocal(t, "ollama", every...), `"stop_sequences":["END"]`, dialect.Messages},
		"old version":        {newLocal(t, "ollama", dialect.Chat), `"seed":1`, dialect.Chat},
		"old, from messages": {newLocal(t, "ollama", dialect.Chat), `"top_k":1`, dialect.Messages},
		"chosen":             {func() *rig { g := newLocal(t, "ollama", every...); g.member(0).Format = dialect.Chat; return g }(), `"seed":1`, dialect.Chat},
		// Nobody says what it does with a conversation that is too long.
		"lm studio": {newLocal(t, "lmstudio", every...), `"seed":1`, dialect.Chat},
	} {
		g := c.g
		r := g.do(t.Context(), g.job(c.format, with(long(c.format, 8), c.setting), nil))
		if r.Result.Err != nil || len(g.fakes[0].Requests()) != 1 || r.Attempts[0].Format == dialect.Responses {
			t.Errorf("%s: what fits has to be sent: %+v", name, r.Result)
			continue
		}
		r = g.do(t.Context(), g.job(c.format, with(long(c.format, 40), c.setting), nil))
		if r.Result.Err == nil || r.Result.Err.Class != dialect.TooLong || r.Result.Err.HTTPStatus() != 400 || !strings.Contains(r.Result.Err.Message, "4000 tokens") {
			t.Errorf("%s: %+v", name, r.Result)
		}
		if n := len(g.fakes[0].Requests()); n != 1 {
			t.Errorf("%s: %d requests were sent, and the last would be cut", name, n)
		}
		g.uncut()
	}
}

func TestUnknownWindowOfAServerThatCuts(t *testing.T) {
	g := newLocal(t, "ollama", every...)
	delete(g.member(0).Override, "context_window")
	if r := g.do(t.Context(), g.job(dialect.Chat, long(dialect.Chat, 8), nil)); r.Result.Err != nil || r.Attempts[0].Format != dialect.Responses {
		t.Fatalf("%+v", r.Result) // it may be as small as 4,096
	}
	if r := g.do(t.Context(), g.job(dialect.Chat, long(dialect.Chat, 40), nil)); r.Result.Err == nil || r.Result.Err.Class != dialect.TooLong {
		t.Fatalf("%+v", r.Result)
	}
	g.uncut()

	g = newLocal(t, "ollama", dialect.Chat) // nothing to go by, so it can only be tried
	delete(g.member(0).Override, "context_window")
	if r := g.do(t.Context(), g.job(dialect.Chat, long(dialect.Chat, 8), nil)); r.Result.Err != nil {
		t.Fatalf("%+v", r.Result)
	}
}

func TestLargerMemberTakesOverFromAServerThatCuts(t *testing.T) {
	for _, stop := range []string{`"seed":1`, `"stop":["END"]`} {
		g := newRig(t, dialect.Chat, dialect.Messages)
		g.cfg.Endpoints[0].Kind, g.cfg.Endpoints[0].Formats = "ollama", every
		g.fakes[0].Window, g.fakes[0].Cuts = 4000, true
		g.override(0, "context_window", 4000)
		g.override(1, "context_window", 100_000)
		if r := g.do(t.Context(), g.job(dialect.Chat, with(long(dialect.Chat, 40), stop), nil)); r.Result.Err != nil || r.by() != "b" {
			t.Fatalf("%s: %+v", stop, r.Result)
		}
		if r := g.do(t.Context(), g.job(dialect.Chat, hello, nil)); r.Result.Err != nil || r.by() != "a" {
			t.Fatalf("it did nothing wrong, and is still first: %+v", r.Result)
		}
		g.uncut()
	}
}

func TestSummaryForAServerThatCuts(t *testing.T) {
	for _, stop := range []string{`"seed":1`, `"stop":["END"]`} {
		g := newSizes(t, dialect.Chat, dialect.Chat)
		g.cfg.Endpoints[1].Kind, g.cfg.Endpoints[1].Formats, g.fakes[1].Cuts = "ollama", every, true
		g.fakes[0].Set("", fakellm.Broken)
		r := g.do(t.Context(), g.job(dialect.Chat, with(long(dialect.Chat, 40), stop), nil))
		if r.Result.Err != nil || r.by() != "b" || r.Info.Shortened == 0 {
			t.Fatalf("%s: %+v", stop, r.Result)
		}
		g.uncut()
	}
}

// A reply to a cut conversation counts few tokens. Learned from, it would make
// the next one look shorter than it is.
func TestCutRepliesTeachNothing(t *testing.T) {
	g := newLocal(t, "ollama", dialect.Chat)
	g.fakes[0].Window = 1000 // smaller than it said
	for range 3 {
		if r := g.do(t.Context(), g.job(dialect.Chat, long(dialect.Chat, 8), nil)); r.Result.Err != nil {
			t.Fatalf("%+v", r.Result)
		}
	}
	if h := g.e.State.at(target(&g.cfg.Endpoints[0], g.member(0))); h.Chars != 0 {
		t.Fatalf("it learned %.1f characters per token", h.Chars)
	}
}
