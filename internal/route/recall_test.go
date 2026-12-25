package route

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

// talker is an agent on the Chat API that leaves the reasoning out of its next
// request, as most of them do.
type talker struct {
	g      *rig
	stream bool
	turns  []string
}

func (g *rig) talker(first string) *talker {
	return &talker{g: g, stream: true, turns: []string{user(first)}}
}

func (a *talker) say(text string) *talker {
	a.turns = append(a.turns, user(text))
	return a
}

// ask sends the conversation to the servers in a mode, and adds the reply to it
// with the results of tool calls.
func (a *talker) ask(mode string) reply {
	a.g.t.Helper()
	for _, f := range a.g.fakes {
		f.Set("", mode)
	}
	r := a.g.send(dialect.Chat, talk(dialect.Chat, a.stream, a.turns...))
	if r.Result.Err != nil {
		a.g.t.Fatalf("%+v", r.Result.Err)
	}
	a.turns = append(a.turns, r.said(dialect.Chat, false))
	return r
}

// history renders the assistant's part of the last request to a server: the
// reasoning with the place it is in, then text and calls.
func (g *rig) history(i int) string {
	g.t.Helper()
	body := g.last(i)
	if strings.Contains(body, "d2r1_") {
		g.t.Fatalf("the router's own marks went out: %s", body)
	}
	type part struct {
		Type      string         `json:"type"`
		Text      string         `json:"text"`
		Thinking  jsontext.Value `json:"thinking"`
		Signature string         `json:"signature"`
	}
	type item struct {
		Role      string           `json:"role"`
		Type      string           `json:"type"`
		Content   jsontext.Value   `json:"content"`
		Reasoning string           `json:"reasoning"`
		Older     string           `json:"reasoning_content"`
		Details   jsontext.Value   `json:"reasoning_details"`
		Calls     []jsontext.Value `json:"tool_calls"`
		Encrypted string           `json:"encrypted_content"`
		Summary   []part           `json:"summary"`
	}
	var in struct {
		Messages []item `json:"messages"`
		Input    []item `json:"input"`
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		g.t.Fatal(err)
	}
	var all, now []string
	end := func() {
		if len(now) > 0 {
			all, now = append(all, strings.Join(now, " ")), nil
		}
	}
	add := func(s ...string) { now = append(now, strings.Join(s, "")) }
	for _, m := range append(in.Messages, in.Input...) {
		switch {
		case m.Type == "reasoning":
			place := "<summary:"
			if m.Encrypted != "" {
				place = "<item:"
			}
			text := ""
			for _, p := range m.Summary {
				text += p.Text
			}
			add(place, text, ">")
			continue
		case m.Type == "function_call":
			add("call")
			continue
		case m.Role != "assistant":
			end()
			continue
		}
		if m.Older != "" {
			add("<reasoning_content:", m.Older, ">")
		}
		if m.Reasoning != "" {
			add("<reasoning:", m.Reasoning, ">")
		}
		if len(m.Details) > 0 {
			var d any
			_ = json.Unmarshal(m.Details, &d)
			b, _ := json.Marshal(d, json.Deterministic(true))
			add("<details:", string(b), ">")
		}
		var parts []part
		var text string
		if m.Content.Kind() == '"' {
			_ = json.Unmarshal(m.Content, &text)
			add(text)
		} else if m.Content.Kind() == '[' {
			_ = json.Unmarshal(m.Content, &parts)
		}
		for _, p := range parts {
			switch {
			case p.Type == "tool_use":
				add("call")
			case p.Type == "thinking" && p.Thinking.Kind() == '[':
				var l []part
				_ = json.Unmarshal(p.Thinking, &l)
				add("<content:", l[0].Text, ">")
			case p.Type == "thinking":
				_ = json.Unmarshal(p.Thinking, &text)
				place := "<signed:"
				if p.Signature == "" {
					place = "<plain:"
				}
				add(place, text, ">")
			default:
				add(p.Text)
			}
		}
		if len(m.Calls) > 0 {
			add("call")
		}
		if m.Type == "" { // in the other APIs, each message is a reply of its own
			end()
		}
	}
	end()
	return strings.Join(all, " | ")
}

func (g *rig) kind(i int, kind, model string, f ...dialect.Format) *fakellm.Server {
	e := &g.cfg.Endpoints[i]
	if e.Kind = kind; len(f) > 0 {
		e.Formats = f
	}
	g.member(i).Model = model
	return g.fakes[i]
}

func TestReasoningGoesBackToItsWriter(t *testing.T) {
	const (
		text    = `{"format":"anthropic-claude-v1","index":0,"signature":"or-sig","text":"Let me think.","type":"reasoning.text"}`
		forCall = `{"data":"gem","format":"google-gemini-v1","id":"call_fake","index":1,"type":"reasoning.encrypted"}`
	)
	for _, c := range []struct {
		kind       string
		speaks     dialect.Format
		set        fakellm.Options
		call, said string // the reasoning in a tool call, and in an answer
	}{
		{"anthropic", dialect.Messages, fakellm.Options{Signs: true}, "<signed:Let me think.>", ""},
		{"openai", dialect.Responses, fakellm.Options{}, "<item:Let me think.>", ""},
		{"openrouter", dialect.Chat, fakellm.Options{Reasons: "details"}, "<details:[" + text + "," + forCall + "]>", "<details:[" + text + "]>"},
		{"vllm", dialect.Chat, fakellm.Options{Reasons: "reasoning"}, "<reasoning:Let me think.>", ""},
		{"ollama", dialect.Chat, fakellm.Options{Reasons: "reasoning"}, "<reasoning:Let me think.>", ""},
		{"llamacpp", dialect.Chat, fakellm.Options{}, "<reasoning_content:Let me think.>", ""},
		{"deepseek", dialect.Chat, fakellm.Options{Rule: fakellm.DeepSeekRules(func(s string) bool { return s == "Let me think." })}, "<reasoning_content:Let me think.>", ""},
		{"mistral", dialect.Chat, fakellm.Options{Reasons: "content", Rule: fakellm.MistralRules, Bare: true}, "<content:Let me think.>", ""},
	} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", c.kind, stream), func(t *testing.T) {
				if c.said == "" {
					c.said = c.call
				}
				g := newRig(t, c.speaks)
				f := g.kind(0, c.kind, "ok")
				f.Signs, f.Reasons, f.Rule, f.Bare = c.set.Signs, c.set.Reasons, c.set.Rule, c.set.Bare
				a := g.talker("Hi")
				a.stream = stream
				a.ask(fakellm.ThinkTool)
				r := a.ask(fakellm.Think)
				if got, want := g.history(0), c.call+" call"; got != want || r.Info.Recalled != 1 {
					t.Fatalf("got  %s (%d)\nwant %s", got, r.Info.Recalled, want)
				}
				r = a.say("Go on").ask(fakellm.OK)
				if got, want := g.history(0), c.call+" call | "+c.said+" Hello from a"; got != want || r.Info.Recalled != 2 {
					t.Fatalf("got  %s (%d)\nwant %s", got, r.Info.Recalled, want)
				}
				if calls(g) != 3 || len(r.Info.Dropped) != 0 {
					t.Fatalf("%d calls, dropped %v", calls(g), r.Info.Dropped)
				}
			})
		}
	}
}

// Claude may think again after some text, and wants each piece in its place.
func TestReasoningInSeveralPlaces(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.kind(0, "anthropic", "ok").Signs = true
	a := g.talker("Hi")
	a.ask(fakellm.ThinkTwice)
	a.ask(fakellm.OK)
	if got := g.history(0); got != "<signed:Let me think.> Hello from a <signed:Which file?> call" || calls(g) != 2 {
		t.Fatalf("%s after %d calls", got, calls(g))
	}
}

// Plain reasoning also helps another server that runs the same model. What is
// signed or encrypted stays with its writer, and so does what another model
// thought.
func TestReasoningElsewhere(t *testing.T) {
	const same = "Qwen/Qwen3-8B-AWQ"
	for _, c := range []struct {
		name         string
		from, to     string
		model, other string
		speaks, then dialect.Format
		want         string
	}{
		{"own servers", "vllm", "llamacpp", same, "qwen3-8b", dialect.Chat, dialect.Chat, "<reasoning_content:Let me think.> call"},
		{"own servers, named as in Ollama", "llamacpp", "ollama", "Qwen3-8B-Q4_K_M.gguf", "qwen3:8b", dialect.Chat, dialect.Chat, "<reasoning:Let me think.> call"},
		{"own servers in another API", "vllm", "ollama", same, "qwen3:8b-q4_K_M", dialect.Chat, dialect.Responses, "<summary:Let me think.> call"},
		{"own servers in a third API", "vllm", "llamacpp", same, "qwen3-8b", dialect.Responses, dialect.Messages, "<plain:Let me think.> call"},
		{"DeepSeek", "vllm", "deepseek", "deepseek-ai/DeepSeek-V3.2", "deepseek-v3.2", dialect.Chat, dialect.Chat, "<reasoning_content:Let me think.> call"},
		{"another model", "vllm", "llamacpp", same, "qwen3-32b", dialect.Chat, dialect.Chat, "call"},
		{"a provider", "vllm", "openrouter", same, "qwen/qwen3-8b", dialect.Chat, dialect.Chat, "call"},
		{"from a provider", "openrouter", "vllm", "qwen/qwen3-8b", same, dialect.Chat, dialect.Chat, "call"},
		{"from Claude", "anthropic", "vllm", "claude", "claude", dialect.Messages, dialect.Chat, "call"},
		{"to Claude", "vllm", "anthropic", "claude", "claude", dialect.Chat, dialect.Messages, "call"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, c.speaks, c.then)
			g.kind(0, c.from, c.model)
			g.kind(1, c.to, c.other)
			a := g.talker("Hi")
			a.ask(fakellm.ThinkTool)
			g.member(0).Enabled = false
			r := a.ask(fakellm.OK)
			if got := g.history(1); got != c.want || r.by() != "b" {
				t.Fatalf("got  %s from %s\nwant %s", got, r.by(), c.want)
			}
			if strings.Contains(g.last(1), "think.") != strings.Contains(c.want, "think.") || len(r.Info.Dropped) != 0 {
				t.Fatalf("dropped %v: %s", r.Info.Dropped, g.last(1))
			}
			if want := strings.Count(c.want, "<"); r.Info.Recalled != want {
				t.Fatalf("%d recalled", r.Info.Recalled)
			}
		})
	}
}

// Ollama gets a conversation that grew long through another API.
func TestReasoningWhenTheAPIChanges(t *testing.T) {
	g := newRig(t, dialect.Chat)
	f := g.kind(0, "ollama", "qwen3:8b", dialect.Chat, dialect.Responses)
	f.Reasons, f.Cuts, f.Window = "reasoning", true, 4000
	g.override(0, "context_window", 4000)
	a := g.talker("Hi")
	a.ask(fakellm.ThinkTool)
	a.turns[len(a.turns)-1] = strings.Replace(a.turns[len(a.turns)-1], "the file", strings.Repeat("the file ", 600), 1)
	a.ask(fakellm.ThinkTool)
	if got := g.history(0); got != "<summary:Let me think.> call" {
		t.Fatalf("%s", got)
	}
	a.ask(fakellm.OK) // the second step was written in the other API
	if got := g.history(0); got != "<item:Let me think.> call" && got != "<summary:Let me think.> call | <item:Let me think.> call" {
		t.Fatalf("%s", got)
	}
}

// A reply that nobody here wrote breaks the chain that Claude insists on.
func TestReasoningAroundAnUnknownReply(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.kind(0, "anthropic", "ok").Signs = true
	a := g.talker("Hi")
	a.ask(fakellm.Think)
	a.say("And?").ask(fakellm.Think)
	a.turns = append(a.turns, user("Hm"), `{"role":"assistant","content":"I was not here."}`)
	a.say("Go on").ask(fakellm.Think)
	a.say("Thanks").ask(fakellm.OK)
	if got := g.history(0); got != "Hello from a | Hello from a | I was not here. | <signed:Let me think.> Hello from a" || calls(g) != 4 {
		t.Fatalf("%s after %d calls", got, calls(g))
	}

	// One that another member wrote, without any reasoning, is known.
	g = newRig(t, dialect.Messages, dialect.Chat)
	g.kind(0, "anthropic", "ok").Signs = true
	a = g.talker("Hi")
	a.ask(fakellm.Think)
	g.member(0).Enabled = false
	a.say("And?").ask(fakellm.OK)
	g.member(0).Enabled = true
	g.member(1).Enabled = false
	a.say("Go on").ask(fakellm.Think)
	a.say("Thanks").ask(fakellm.OK)
	if got := g.history(0); got != "<signed:Let me think.> Hello from a | Hello from b | <signed:Let me think.> Hello from a" || calls(g) != 4 {
		t.Fatalf("%s after %d calls", got, calls(g))
	}
}

// Remembering must never break what worked before, whatever a member dislikes
// about it.
func TestRefusedReasoningStaysAway(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
	}{
		{400, "bad input"}, {500, "Internal Server Error"}, {422, "body.messages.1.assistant.something"}, {400, "Invalid `signature` in `thinking` block"},
		{400, "prompt is too long: 9999 tokens > 1000 maximum"},
	} {
		t.Run(c.msg, func(t *testing.T) {
			g := newRig(t, dialect.Chat)
			g.kind(0, "custom", "ok").Rule = func(ms []map[string]any, _ map[string]any) (int, string) {
				if slices.ContainsFunc(ms, func(m map[string]any) bool { return m["reasoning_content"] != nil }) {
					return c.status, c.msg
				}
				return 0, ""
			}
			a := g.talker("Hi")
			a.ask(fakellm.ThinkTool)
			for i, want := range []int{2, 2, 1, 1} { // after two refusals it isn't tried again
				before := calls(g)
				r := a.ask(fakellm.ThinkTool)
				if n := calls(g) - before; n != want || r.Info.Recalled != 0 || g.state(0).State != "ready" {
					t.Fatalf("step %d: %d calls, %d recalled, %+v", i, n, r.Info.Recalled, g.state(0))
				}
				if got := g.history(0); strings.Contains(got, "<") {
					t.Fatalf("%s", got)
				}
			}
			// That counts for this conversation. A refusal may have been about
			// something in it.
			b := g.talker("Something else")
			b.ask(fakellm.ThinkTool)
			before := calls(g)
			if b.ask(fakellm.OK); calls(g)-before != 2 {
				t.Fatalf("%d calls", calls(g)-before)
			}
		})
	}

	// A server that is broken is broken without the reasoning too.
	g := newRig(t, dialect.Chat, dialect.Chat)
	a := g.talker("Hi")
	a.ask(fakellm.ThinkTool)
	g.fakes[0].Rule = func([]map[string]any, map[string]any) (int, string) { return 500, "Internal Server Error" }
	if r := a.ask(fakellm.OK); r.by() != "b" || len(r.Attempts) != 3 {
		t.Fatalf("%+v", r.Attempts)
	}
	g.fakes[0].Rule = nil
	g.member(1).Enabled = false
	if a.say("Go on").ask(fakellm.OK); !strings.Contains(g.history(0), "<") {
		t.Fatalf("the reasoning was blamed for it: %s", g.history(0))
	}
}

// DeepSeek wants the reasoning of every step, also of those that another model
// took.
func TestStepsOfAnotherModel(t *testing.T) {
	const mine = "Let me think."
	run := func(takes func(string) bool, stubborn bool) (*rig, reply, reply) {
		g := newRig(t, dialect.Messages, dialect.Chat, dialect.Chat)
		g.kind(0, "anthropic", "claude")
		rule := fakellm.DeepSeekRules(takes)
		g.kind(1, "deepseek", "deepseek-v3.2").Rule = func(ms []map[string]any, in map[string]any) (int, string) {
			if stubborn {
				in = map[string]any{"tools": in["tools"]}
			}
			return rule(ms, in)
		}
		a := g.talker("Hi")
		a.ask(fakellm.ThinkTool)
		g.member(0).Enabled = false
		first := a.ask(fakellm.ThinkTool)
		return g, first, a.ask(fakellm.OK)
	}

	g, first, second := run(func(string) bool { return true }, false) // any text will do
	if first.by() != "b" || len(first.Attempts) != 2 || second.by() != "b" || len(second.Attempts) != 1 {
		t.Fatalf("%+v then %+v", first.Attempts, second.Attempts)
	}
	if got := g.history(1); got != "<reasoning_content:(The reasoning behind this step is not available.)> call | <reasoning_content:Let me think.> call" {
		t.Fatalf("%s", got)
	}

	g, first, second = run(func(s string) bool { return s == mine }, false) // only its own will do
	if first.by() != "b" || len(first.Attempts) != 3 || second.by() != "b" || len(second.Attempts) != 1 || !slices.Contains(first.Info.Dropped, "reasoning (another model took earlier steps)") {
		t.Fatalf("%+v then %+v, dropped %v", first.Attempts, second.Attempts, first.Info.Dropped)
	}
	if sent := g.last(1); !strings.Contains(sent, `"thinking":{"type":"disabled"}`) {
		t.Fatalf("%s", sent)
	}

	_, first, second = run(func(s string) bool { return s == mine }, true) // nothing will do
	if first.by() != "c" || len(first.Attempts) != 4 || second.by() != "c" {
		t.Fatalf("%+v then %+v", first.Attempts, second.Attempts)
	}

	// An agent of another API that calls it for the first time gets the same.
	g = newRig(t, dialect.Chat)
	g.kind(0, "deepseek", "deepseek-v3.2").Rule = fakellm.DeepSeekRules(func(string) bool { return true })
	body := talk(dialect.Messages, true, user("Hi"), `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]}`, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]}`)
	if r := g.send(dialect.Messages, body); r.Result.Err != nil || !strings.HasPrefix(g.history(0), "<reasoning_content:(The") {
		t.Fatalf("%+v %s", r.Result.Err, g.history(0))
	}
}

// Whatever the router has nothing to add to goes out as the agent wrote it.
func TestRememberingTouchesNothingElse(t *testing.T) {
	g := newRig(t, dialect.Chat)
	a := g.talker("Hi")
	r := a.ask(fakellm.ThinkTool)
	// An agent that does send the reasoning back, in its own way of writing.
	own := `{ "role":"assistant",  "reasoning_content":"Let me think.", "content":null,"tool_calls":[{"id":"call_fake","type":"function","function":{"name":"read","arguments":"{ \"path\": \"a.txt\" }"}}],"extra":{"b":1,"a":2}}`
	body := `{"model":"ok", "stream":true,"stream_options":{"include_usage":true},"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"messages":[` + a.turns[0] + `, ` + own + `,{"role":"tool","tool_call_id":"call_fake","content":"the file"}]}`
	if r = g.send(dialect.Chat, body); r.Result.Err != nil || g.last(0) != body || r.Info.Recalled != 0 {
		t.Fatalf("%+v\n%s\n%s", r.Result.Err, body, g.last(0))
	}
	// What is added stands at the end of its message, and the rest stays.
	body = strings.Replace(body, `  "reasoning_content":"Let me think.",`, "", 1)
	if r = g.send(dialect.Chat, body); r.Info.Recalled != 1 || !strings.Contains(g.last(0), `"extra":{"b":1,"a":2},"reasoning_content":"Let me think."}`) {
		t.Fatalf("%+v\n%s", r.Info, g.last(0))
	}
}

// Some agents hang up as soon as they read why the reply ended, before its last
// line.
func TestRememberedWhenTheAgentHangsUpEarly(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.fakes[0].Delay = 50 * time.Millisecond
	a := g.talker("Hi")
	g.fakes[0].Set("", fakellm.ThinkTool)
	j := g.job(dialect.Chat, talk(dialect.Chat, true, a.turns...), nil)
	ctx, stop := context.WithCancel(t.Context())
	s := j.Sink.(*sink)
	done := make(chan reply)
	go func() { done <- g.do(ctx, j) }()
	for !strings.Contains(s.String(), `"finish_reason":"tool_calls"`) {
		<-s.wrote
	}
	stop()
	r := <-done
	if !r.Gone {
		t.Fatal("the agent did not hang up in time for this test")
	}
	a.turns = append(a.turns, r.said(dialect.Chat, false))
	if a.ask(fakellm.OK); g.history(0) != "<reasoning_content:Let me think.> call" {
		t.Fatalf("%s", g.history(0))
	}
}

// A reply that a second server finished holds the reasoning of the first.
func TestReasoningOfAReplyInTwoHalves(t *testing.T) {
	g := newLlamas(t, dialect.Chat)
	g.fakes[0].Set("", "cut+thought")
	a := g.talker("Hi")
	r := g.send(dialect.Chat, talk(dialect.Chat, true, a.turns...))
	if r.Result.Err != nil || len(r.Attempts) != 2 {
		t.Fatalf("%+v %+v", r.Result.Err, r.Attempts)
	}
	a.turns = append(a.turns, r.said(dialect.Chat, false))
	r = a.say("Go on").ask(fakellm.OK)
	if i := slices.IndexFunc(g.fakes, func(f *fakellm.Server) bool { return f.Name == r.by() }); !strings.HasPrefix(g.history(i), "<reasoning_content:Let me think.> Hello") {
		t.Fatalf("%s", g.history(i))
	}
}

// The reasoning in an open tool loop is part of the conversation's length.
func TestReasoningCountsForTheLength(t *testing.T) {
	g := newRig(t, dialect.Chat)
	a := g.talker("Hi")
	a.ask(fakellm.ThinkTool)
	j := g.job(dialect.Chat, talk(dialect.Chat, true, a.turns...), http.Header{})
	bare, err := dialect.For(dialect.Chat).DecodeRequest(j.Body)
	if err != nil {
		t.Fatal(err)
	}
	if r := g.do(t.Context(), j); r.Result.Err != nil || j.chars != dialect.Size(bare)+len("Let me think.") {
		t.Fatalf("%d, without it %d", j.chars, dialect.Size(bare))
	}
}
