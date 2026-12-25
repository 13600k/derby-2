package route

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/store"
)

// newSizes is a large member a and a small member b.
func newSizes(t *testing.T, a, b dialect.Format) *rig {
	g := newRig(t, a, b)
	g.model().Window = store.Largest
	g.override(0, "context_window", 100_000)
	g.override(1, "context_window", 4000)
	g.fakes[0].Window, g.fakes[1].Window = 100_000, 4000
	return g
}

// long is a conversation of n exchanges with a tool call in each, and a new
// question. long(n+1) continues long(n).
func long(f dialect.Format, n int) string {
	var turns []string
	add := func(s string, v ...any) { turns = append(turns, fmt.Sprintf(s, v...)) }
	for i := range n {
		say, id, out := fmt.Sprintf("question %d. %s", i, strings.Repeat("blah ", 100)), fmt.Sprintf("call_%d", i), fmt.Sprintf("output %d. %s", i, strings.Repeat("data ", 100))
		add(`{"role":"user","content":%q}`, say)
		switch f {
		case dialect.Messages:
			add(`{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"read","input":{"n":%d}}]}`, id, i)
			add(`{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}`, id, out)
		case dialect.Chat:
			add(`{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"read","arguments":"{\"n\":%d}"}}]}`, id, i)
			add(`{"role":"tool","tool_call_id":%q,"content":%q}`, id, out)
		default:
			add(`{"type":"function_call","call_id":%q,"name":"read","arguments":"{\"n\":%d}"}`, id, i)
			add(`{"type":"function_call_output","call_id":%q,"output":%q}`, id, out)
		}
		add(`{"role":"assistant","content":"answer %d"}`, i)
	}
	add(`{"role":"user","content":%q}`, fmt.Sprintf("question %d. %s", n, strings.Repeat("blah ", 100)))
	key := "messages"
	if f == dialect.Responses {
		key = "input"
	}
	return `{"model":"coder","stream":true,"` + key + `":[` + strings.Join(turns, ",") + `]}`
}

func (g *rig) bodies(i int) (out []string) {
	for _, r := range g.fakes[i].Requests() {
		out = append(out, string(r.Body))
	}
	return out
}

func TestSmallerMemberGetsASummary(t *testing.T) {
	for _, f := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
		for _, small := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages, dialect.Gemini} {
			t.Run(fmt.Sprintf("%s to %s", f, small), func(t *testing.T) {
				t.Parallel()
				g := newSizes(t, f, small)
				if r := g.send(f, long(f, 30)); r.by() != "a" || r.Info.Shortened != 0 {
					t.Fatalf("%+v", r.Attempts)
				}
				g.fakes[0].Set("", fakellm.Overloaded)
				r := g.send(f, long(f, 31))
				if r.Result.Err != nil || r.by() != "b" || r.text() != "Hello from b" {
					t.Fatalf("%v %+v", r.Result.Err, r.Attempts)
				}
				got := g.bodies(1)
				last := got[len(got)-1]
				if len(got) < 3 || !strings.Contains(last, "question 31.") || !strings.Contains(last, "output 30.") || !strings.Contains(last, "summary_of_earlier_turns") ||
					!strings.Contains(last, "question 0.") || strings.Contains(last, "output 0.") || strings.Contains(last, "answer 0") { // of the replaced turns, only what the user said is left
					t.Fatalf("%d calls, the last: %.600s", len(got), last)
				}
				if s := r.Attempts[len(r.Attempts)-1].Short; r.Info.Shortened == 0 || s == nil || s.Turns != r.Info.Shortened || s.Parts != len(got)-1 || r.Extra == 0 {
					t.Errorf("the log must show it: %+v, %+v", r.Info, s)
				}
				// The next turn uses the same summary, and so the same start.
				if r := g.send(f, long(f, 32)); r.by() != "b" || r.Extra != 0 || r.Info.Shortened == 0 || r.Reply.Usage.CacheRead == 0 {
					t.Errorf("shortened by %d turns, %d tokens for summaries, %+v", r.Info.Shortened, r.Extra, r.Reply.Usage)
				}
				// The large member is back, and gets everything.
				g.e.State.Clear("a")
				g.fakes[0].Set("", fakellm.OK)
				r = g.send(f, long(f, 33))
				got = g.bodies(0)
				if r.by() != "a" || r.Info.Shortened != 0 || !strings.Contains(got[len(got)-1], "question 0.") || strings.Contains(got[len(got)-1], "summary_of_earlier_turns") {
					t.Errorf("%+v", r.Attempts)
				}
			})
		}
	}
}

// tooLong checks that the agent got its API's own words for a full context.
func tooLong(t *testing.T, r reply) {
	t.Helper()
	if r.Result.Err == nil || r.Result.Err.Class != dialect.TooLong || r.Opened {
		t.Errorf("%+v, %+v", r.Result.Err, r.Attempts)
	}
}

func TestTooLongForEveryone(t *testing.T) {
	t.Run("smallest", func(t *testing.T) {
		g := newSizes(t, dialect.Chat, dialect.Chat)
		g.model().Window = store.Smallest
		g.fakes[0].Set("", fakellm.Overloaded)
		tooLong(t, g.send(dialect.Chat, long(dialect.Chat, 30)))
		if n := len(g.bodies(1)); n != 1 {
			t.Errorf("%d calls to the small member", n)
		}
	})
	t.Run("longer than the largest", func(t *testing.T) {
		g := newSizes(t, dialect.Chat, dialect.Chat)
		g.fakes[0].Window = 5000
		tooLong(t, g.send(dialect.Chat, long(dialect.Chat, 30)))
		if n := len(g.bodies(1)); n != 0 {
			t.Errorf("the agent must shorten its conversation itself, but the small member got %d calls", n)
		}
	})
	t.Run("no summary", func(t *testing.T) {
		g := newSizes(t, dialect.Chat, dialect.Chat)
		g.fakes[0].Set("", fakellm.Overloaded)
		g.fakes[1].Set("", fakellm.Refuse)
		tooLong(t, g.send(dialect.Chat, long(dialect.Chat, 30)))
	})
	t.Run("a latest turn that does not fit", func(t *testing.T) {
		g := newSizes(t, dialect.Chat, dialect.Chat)
		g.fakes[0].Set("", fakellm.Overloaded)
		tooLong(t, g.send(dialect.Chat, strings.Replace(long(dialect.Chat, 3), "question 3.", strings.Repeat("word ", 5000), 1)))
	})
}

// TestWrongSize: the member turns out to have less room than it says.
func TestWrongSize(t *testing.T) {
	g := newSizes(t, dialect.Chat, dialect.Chat)
	g.override(1, "context_window", 6000)
	g.fakes[0].Set("", fakellm.Overloaded)
	if r := g.send(dialect.Chat, long(dialect.Chat, 30)); r.Result.Err != nil || r.by() != "b" {
		t.Errorf("%v %+v", r.Result.Err, r.Attempts)
	}
}

func TestWaitsForALargerMember(t *testing.T) {
	g := newSizes(t, dialect.Chat, dialect.Chat)
	g.model().HoldSeconds = 3
	g.fakes[0].RetryAfter("1")
	g.fakes[0].Set("", fakellm.RateLimit)
	time.AfterFunc(500*time.Millisecond, func() { g.fakes[0].Set("", fakellm.OK) })
	if r := g.send(dialect.Chat, long(dialect.Chat, 30)); r.by() != "a" || r.Info.Shortened != 0 {
		t.Errorf("a short wait is better than a summary: %+v", r.Attempts)
	}
	// A short conversation needs no larger member.
	g.fakes[0].Set("", fakellm.RateLimit)
	if r := g.send(dialect.Chat, hello); r.by() != "b" || r.Waited > 100*time.Millisecond {
		t.Errorf("waited %v: %+v", r.Waited, r.Attempts)
	}
}

func TestMemberFailsWhileSummarising(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Chat, dialect.Chat)
	g.model().Window = store.Largest
	for i, n := range []int{100_000, 4000, 4000} {
		g.override(i, "context_window", n)
	}
	g.fakes[0].Set("", fakellm.Overloaded)
	g.fakes[1].Set("", fakellm.CutEarly)
	r := g.send(dialect.Chat, long(dialect.Chat, 30))
	if r.Result.Err != nil || r.by() != "c" || r.Info.Shortened == 0 {
		t.Fatalf("%v %+v", r.Result.Err, r.Attempts)
	}
	if a := r.Attempts[1]; a.Name != "b" || !strings.HasPrefix(a.Message, "While writing a summary") {
		t.Errorf("%+v", a)
	}
}

// Loading a model can take minutes, and then nothing is wrong.
func TestSummaryByAServerThatLoads(t *testing.T) {
	g := newSizes(t, dialect.Chat, dialect.Chat)
	g.cfg.Endpoints[1].Kind = "llamacpp"
	g.member(1).Timers = store.Timers{Connect: 5, FirstToken: 0.1, Thinking: 0.1, Gap: 5}
	g.fakes[1].Load = &fakellm.Load{As: "llamacpp", Slots: 1}
	g.fakes[1].Load.Unload()
	g.fakes[1].Set("", fakellm.SlowFirst)
	g.fakes[0].Set("", fakellm.Overloaded)
	g.releases(1, 500*time.Millisecond)
	if r := g.send(dialect.Chat, long(dialect.Chat, 30)); r.Result.Err != nil || r.by() != "b" || r.Info.Shortened == 0 {
		t.Errorf("%v %+v", r.Result.Err, r.Attempts)
	}
}

func TestAgentHearsSomethingMeanwhile(t *testing.T) {
	g := newSizes(t, dialect.Messages, dialect.Messages)
	g.e.KeepAlive = 30 * time.Millisecond
	g.fakes[0].Set("", fakellm.Overloaded)
	g.fakes[1].Delay = 40 * time.Millisecond
	j := g.job(dialect.Messages, long(dialect.Messages, 30), nil)
	r := g.do(t.Context(), j)
	if info := j.Sink.(*sink).info; r.Result.Err != nil || !strings.Contains(r.raw, "ping") || info.Member != "" || info.Shortened == 0 {
		t.Errorf("%v, %+v: %.200s", r.Result.Err, info, r.raw)
	}
}
