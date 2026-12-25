package api

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/store"
)

const thought = "Let me think."

// loop is an agent on the Chat API in a tool loop. It leaves the reasoning out of
// its next request.
type loop struct {
	g     *rig
	turns string
}

func (g *rig) loop() *loop {
	g.fakes[0].Set("", fakellm.ThinkTool)
	return &loop{g, `{"role":"user","content":"Read it"}`}
}

func (l *loop) body() string {
	return `{"model":"coder","tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"messages":[` + l.turns + `]}`
}

func (l *loop) step() *loop {
	l.g.t.Helper()
	res, body := l.g.call("POST", "/v1/chat/completions", l.body())
	var out struct {
		Choices []struct {
			Message struct {
				Reasoning string `json:"reasoning_content"`
				Calls     []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(body), &out); res.StatusCode != 200 || err != nil || out.Choices[0].Message.Reasoning != thought {
		l.g.t.Fatalf("%d %v %s", res.StatusCode, err, body)
	}
	c := out.Choices[0].Message.Calls[0]
	l.turns += fmt.Sprintf(`,{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},{"role":"tool","tool_call_id":%q,"content":"text"}`,
		c.ID, c.Function.Name, c.Function.Arguments, c.ID)
	return l
}

// told counts the pieces of reasoning in the last request to the server.
func (l *loop) told() int {
	all := l.g.fakes[0].Requests()
	return strings.Count(string(all[len(all)-1].Body), thought)
}

func TestReasoningComesBack(t *testing.T) {
	for _, member := range agents {
		g := newRig(t, member)
		a := g.loop().step().step().step()
		if a.told() != 2 {
			t.Fatalf("%s: %d of 2", member, a.told())
		}
		g.finish()
		l, err := g.s.Recorder.List(obs.Filter{})
		if err != nil || len(l) != 3 || l[0].Detail.Recalled != 2 || l[1].Detail.Recalled != 1 || l[2].Detail.Recalled != 0 {
			t.Fatalf("%s: %v %+v", member, err, l)
		}
	}
}

func TestReasoningStaysWithItsKey(t *testing.T) {
	g := newRig(t, dialect.Chat)
	a := g.loop().step()
	plain, k := store.NewKey("other")
	g.edit(func(e *store.Edit) { e.Keys = append(e.Keys, k) })
	mine := g.key
	g.key = plain
	b := *a
	if b.step(); b.told() != 0 {
		t.Fatal("another key got the reasoning")
	}
	g.key = mine
	if a.step(); a.told() != 1 {
		t.Fatal("the reasoning is gone")
	}
}

func TestReasoningIsForgotten(t *testing.T) {
	g := newRig(t, dialect.Chat)
	size := func() int { n, _ := g.s.Recall.Size(); return n }
	a := g.loop().step()
	if size() != 1 {
		t.Fatalf("%d replies", size())
	}
	g.edit(func(e *store.Edit) { e.Settings.ForgetReasoning = true })
	if size() != 0 {
		t.Fatal("it was only switched off, not deleted")
	}
	if a.step(); a.told() != 0 || size() != 0 {
		t.Fatal("it goes on although it is off")
	}
	g.edit(func(e *store.Edit) { e.Settings.ForgetReasoning = false })
	if a.step().step(); a.told() != 1 {
		t.Fatalf("%d", a.told())
	}
	g.edit(func(e *store.Edit) { now := e.Keys[0].Created; e.Keys[0].Revoked = &now })
	if size() != 0 {
		t.Fatal("the reasoning outlived its key")
	}
}

// What the router adds is not the agent's, so nothing of it may be kept on disk
// or be written to the log, even if prompts are.
func TestReasoningIsNotWrittenDown(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.edit(func(e *store.Edit) { e.Keys[0].LogPrompt = true })
	a := g.loop().step().step()
	if a.told() != 1 {
		t.Fatal("the reasoning did not come back")
	}
	g.fakes[0].Set("", fakellm.Broken)
	g.call("POST", "/v1/chat/completions", a.body())
	g.finish()
	written := map[string]string{"log": g.log.String()}
	l, err := g.s.Recorder.List(obs.Filter{})
	if err != nil || len(l) != 3 {
		t.Fatal(err, len(l))
	}
	for i, r := range l {
		b, err := g.s.Recorder.Prompt(r.ID)
		if err != nil || !strings.Contains(string(b), "Read it") {
			t.Fatalf("%v %s", err, b)
		}
		written[fmt.Sprint("prompt ", i)] = string(b)
	}
	for name, v := range map[string]any{"records": l, "sessions": g.s.Index.Export(), "routing": g.s.Engine.State.Export()} { // all that is saved
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		written[name] = string(b)
	}
	for name, text := range written {
		if strings.Contains(text, thought) || strings.Contains(text, "d2r1_") {
			t.Errorf("reasoning is in the %s: %s", name, text)
		}
	}
}

// The router's note to a model in a loop is not part of what the agent sends
// next time.
func TestReasoningInALoopWithNotes(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.edit(func(e *store.Edit) { e.Keys[0].Loop = store.LoopNote })
	a := g.loop()
	for range 7 {
		a.step()
	}
	all := g.fakes[0].Requests()
	if sent := string(all[len(all)-1].Body); a.told() != 6 || !strings.Contains(sent, "Note from the router") {
		t.Fatalf("%d of 6: %s", a.told(), sent)
	}
}
