package route

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/session"
)

// line fills a server with room for one, lets others queue up in the given
// order, and returns the order in which they were served.
type line struct {
	*rig
	done chan string
	stop map[string]context.CancelFunc
}

func newLine(t *testing.T) *line {
	g := newRig(t, dialect.Chat)
	g.member(0).MaxConcurrent = 1
	g.member(0).Timers.FirstToken = 30
	g.model().HoldSeconds = 1
	l := &line{rig: g, done: make(chan string, 100), stop: map[string]context.CancelFunc{}}
	g.fakes[0].Set("", fakellm.SlowFirst)
	l.join("first", session.Identity{Session: "first"})
	for len(g.fakes[0].Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	g.fakes[0].Set("", fakellm.OK)
	return l
}

func (l *line) join(name string, who session.Identity) {
	l.t.Helper()
	before := l.e.State.Waiting()
	j := l.job(dialect.Chat, strings.Replace(hello, "Hi", name, 1), http.Header{})
	j.Identity = who
	ctx, stop := context.WithCancel(l.t.Context())
	l.stop[name] = stop
	go func() {
		if r := l.e.Serve(ctx, j); r.Err != nil {
			l.t.Errorf("%s: %v", name, r.Err)
		}
		l.done <- name
	}()
	for name != "first" && l.e.State.Waiting() == before {
		time.Sleep(time.Millisecond)
	}
}

func (l *line) served(n int) (order []string) {
	l.t.Helper()
	l.fakes[0].Release()
	for range n + 1 {
		select {
		case <-l.done:
		case <-time.After(5 * time.Second):
			l.t.Fatal("someone was never served")
		}
	}
	for _, r := range l.fakes[0].Requests()[1:] {
		_, s, _ := strings.Cut(string(r.Body), `"content":"`)
		name, _, _ := strings.Cut(s, `"`)
		order = append(order, name)
	}
	if n := l.e.State.Waiting(); n != 0 {
		l.t.Errorf("%d still in the queue", n)
	}
	return order
}

func TestMainAgentsGoFirst(t *testing.T) {
	l := newLine(t)
	l.join("sub", session.Identity{Session: "s", Agent: "helper", Parent: "main"})
	l.join("main", session.Identity{Session: "m"})
	if got := l.served(2); !slices.Equal(got, []string{"main", "sub"}) {
		t.Error(got)
	}
}

func TestConversationsTakeTurns(t *testing.T) {
	l := newLine(t)
	for i := range 4 {
		l.join(fmt.Sprint("busy", i), session.Identity{Session: "busy"})
	}
	l.join("other0", session.Identity{Session: "other"})
	l.join("other1", session.Identity{Session: "other"})
	if got := l.served(6); !slices.Equal(got, []string{"busy0", "other0", "busy1", "other1", "busy2", "busy3"}) {
		t.Error(got)
	}
}

func TestLongWaitGoesFirst(t *testing.T) {
	l := newLine(t)
	l.join("sub", session.Identity{Session: "s", Agent: "helper", Parent: "main"})
	l.e.State.mu.Lock()
	for _, w := range l.e.State.queue {
		w.since = w.since.Add(-time.Minute)
	}
	l.e.State.mu.Unlock()
	l.join("main", session.Identity{Session: "m"})
	if got := l.served(2); !slices.Equal(got, []string{"sub", "main"}) {
		t.Error(got)
	}
}

func TestHangingUpLeavesTheQueue(t *testing.T) {
	l := newLine(t)
	l.join("gone", session.Identity{Session: "g"})
	l.join("next", session.Identity{Session: "n"})
	l.stop["gone"]()
	if got := <-l.done; got != "gone" || l.e.State.Waiting() != 1 {
		t.Fatalf("%s left, %d wait", got, l.e.State.Waiting())
	}
	if got := l.served(1); !slices.Equal(got, []string{"next"}) {
		t.Error(got)
	}
}

// TestQueueOutlastsTheHold: a full server is not a resting one, so waiting for
// it isn't bound by the time the model may be held.
func TestQueueOutlastsTheHold(t *testing.T) {
	l := newLine(t)
	l.join("patient", session.Identity{Session: "p"})
	time.Sleep(1200 * time.Millisecond)
	if got := l.served(1); !slices.Equal(got, []string{"patient"}) {
		t.Error(got)
	}
}

func TestOwnServersKnowTheirRoom(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Chat)
	g.member(0).Slots = 1
	g.fakes[0].Set("", fakellm.SlowFirst)
	go g.e.Serve(t.Context(), g.job(dialect.Chat, hello, nil))
	for len(g.fakes[0].Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	j := g.job(dialect.Chat, strings.Replace(hello, "Hi", "Other", 1), nil)
	j.Identity = session.Identity{Session: "other"}
	if r := g.do(t.Context(), j); r.by() != "b" {
		t.Errorf("a server with one slot was given two requests: %+v", r.Attempts)
	}
}
