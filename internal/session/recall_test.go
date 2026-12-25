package session

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
)

var (
	seal   = dialect.NewSealer([32]byte{1})
	claude = dialect.Origin{Format: dialect.Messages, Endpoint: "claude", Model: "c"}
	home   = dialect.Origin{Format: dialect.Chat, Endpoint: "home", Model: "h"}
)

func signed(text string) dialect.Block {
	return dialect.Block{Kind: dialect.KindThinking, Thinking: &dialect.Thinking{Text: text, Opaque: seal.Seal(dialect.SealedReasoning{Origin: claude, Text: text, Token: "sig"})}}
}

func plain(text string) dialect.Block {
	return dialect.Block{Kind: dialect.KindThinking, Thinking: &dialect.Thinking{Text: text, Opaque: seal.Seal(dialect.SealedReasoning{Origin: home, Text: text, Token: "reasoning_content"})}}
}

func says(text string) dialect.Block { return dialect.Block{Kind: dialect.KindText, Text: text} }

func calls(id, args string) dialect.Block {
	return dialect.Block{Kind: dialect.KindToolCall, Call: &dialect.ToolCall{ID: id, Name: "read", Args: args}}
}

// agent is a program on the Chat API that sends its conversation back without
// the reasoning.
type agent struct {
	t      *testing.T
	r      *Recall
	key    string
	turns  []string
	result *dialect.Request // the last request, with what was put back
}

func (a *agent) add(role string, content any, more ...any) *agent {
	m := map[string]any{"role": role, "content": content}
	for i := 0; i < len(more); i += 2 {
		m[more[i].(string)] = more[i+1]
	}
	b, _ := json.Marshal(m)
	a.turns = append(a.turns, string(b))
	return a
}

// ask sends the conversation, and remembers the reply if there is one.
func (a *agent) ask(reply ...dialect.Block) *agent {
	a.t.Helper()
	req, err := dialect.For(dialect.Chat).DecodeRequest([]byte(`{"model":"coder","messages":[` + strings.Join(a.turns, ",") + `]}`))
	if err != nil {
		a.t.Fatal(err)
	}
	keep := a.r.Restore(a.key, Before(req), req)
	if a.result = req; len(reply) > 0 {
		keep(&dialect.Response{Blocks: reply})
	}
	return a
}

func call(id, args string) []any {
	return []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read", "arguments": args}}}
}

// recalled lists the blocks of each reply in the last request, the reasoning by
// its text.
func (a *agent) recalled() string {
	var out []string
	for _, t := range a.result.Turns {
		if t.Role != dialect.Assistant {
			continue
		}
		var s []string
		for _, b := range t.Blocks {
			switch b.Kind {
			case dialect.KindThinking:
				if v, err := seal.Open(b.Thinking.Opaque); err == nil {
					s = append(s, "<"+v.Text+">")
				} else {
					s = append(s, "("+b.Thinking.Text+")")
				}
			case dialect.KindToolCall:
				s = append(s, "call")
			default:
				s = append(s, b.Text)
			}
		}
		out = append(out, strings.Join(s, " "))
	}
	return strings.Join(out, " | ")
}

func (a *agent) want(s string) *agent {
	a.t.Helper()
	if got := a.recalled(); got != s {
		a.t.Fatalf("got  %s\nwant %s", got, s)
	}
	return a
}

func start(t *testing.T, r *Recall, system, question string) *agent {
	a := &agent{t: t, r: r, key: "k1"}
	return a.add("system", system).add("user", question)
}

func TestReasoningIsPutBack(t *testing.T) {
	a := start(t, NewRecall(seal), "Be good", "Fix it").ask(signed("I need the file"), says("Reading."), calls("toolu_01A09q90qw90", `{"path": "a.txt", "n": 1}`))
	// Agents parse the arguments and write them anew, and trim the text.
	a.add("assistant", "Reading. ", "tool_calls", call("toolu_01A09q90qw90", `{"n":1,"path":"a.txt"}`)).add("tool", "content", "tool_call_id", "toolu_01A09q90qw90")
	a.ask(signed("Now I know"), says("Done")).want("<I need the file> Reading.  call")
	a.add("assistant", "Done").add("user", "Thanks").ask().want("<I need the file> Reading.  call | <Now I know> Done")
	// Only the open tool loop counts for the length of the conversation: here it
	// is over.
	for _, turn := range a.result.Turns {
		for _, b := range turn.Blocks {
			if b.Thinking != nil && b.Thinking.Chars != 0 {
				t.Fatalf("%+v", b.Thinking)
			}
		}
	}
}

func TestOpenToolLoopCounts(t *testing.T) {
	a := start(t, NewRecall(seal), "Be good", "Fix it").ask(signed("I need the file"), calls("toolu_01A09q90qw90", `{}`))
	a.add("assistant", nil, "tool_calls", call("toolu_01A09q90qw90", `{}`)).add("tool", "content", "tool_call_id", "toolu_01A09q90qw90")
	if a.ask().want("<I need the file> call"); a.result.Turns[1].Blocks[0].Thinking.Chars != len("I need the file") {
		t.Fatalf("%+v", a.result.Turns[1].Blocks[0].Thinking)
	}
}

// Short answers and IDs like call_0 come back in many conversations.
func TestConversationsAreKeptApart(t *testing.T) {
	r := NewRecall(seal)
	talk := func(system, question string, id string) *agent {
		return start(t, r, system, question).ask(plain("about "+system+question), says("Yes"), calls(id, `{"path":"a.txt"}`))
	}
	next := func(a *agent, id string) *agent {
		return a.add("assistant", "Yes", "tool_calls", call(id, `{"path":"a.txt"}`)).add("tool", "content", "tool_call_id", id).ask()
	}
	for _, id := range []string{"call_0", "functions.read:0", "call_read_file"} {
		a, b, c := talk("A", "one", id), talk("A", "two", id), talk("B", "one", id)
		next(a, id).want("<about Aone> Yes call")
		next(b, id).want("<about Atwo> Yes call")
		next(c, id).want("<about Bone> Yes call")
		// One that is not known gets nothing, however similar it looks.
		next(start(t, r, "A", "three"), id).want("Yes call")
		other := start(t, r, "A", "one")
		other.key = "k2"
		next(other, id).want("Yes call")
	}
	const strong = "toolu_01A09q90qw90lq91"
	talk("A", "one", strong)
	other := start(t, r, "A", "one")
	other.key = "k2"
	next(other, strong).want("Yes call")
	// Even a strong ID needs the same call.
	x := start(t, r, "A", "else").add("assistant", nil, "tool_calls", call(strong, `{"path":"b.txt"}`)).add("tool", "content", "tool_call_id", strong)
	x.ask().want("call")
}

// Some agents change earlier messages: a clock in the system message, or old
// tool results cut away. What they leave as it was can still be recognised.
func TestFoundAfterEarlierMessagesChanged(t *testing.T) {
	r, long := NewRecall(seal), strings.Repeat("A long and telling answer. ", 10)
	a := start(t, r, "It is 10:00", "Fix it").ask(plain("one"), calls("toolu_01A09q90qw90", `{}`))
	a.add("assistant", nil, "tool_calls", call("toolu_01A09q90qw90", `{}`)).add("tool", "content", "tool_call_id", "toolu_01A09q90qw90").ask(plain("two"), says(long))
	a.add("assistant", long).add("user", "Go on").ask(plain("three"), says("Short"))
	a.add("assistant", "Short").add("user", "Go on")
	a.turns[0] = strings.Replace(a.turns[0], "10:00", "10:05", 1)
	a.ask().want("<one> call | <two> " + long + " | Short")

	// The same long answer in two conversations says nothing.
	b := start(t, r, "It is 11:00", "Else").ask(plain("four"), says(long))
	b.turns[0] = strings.Replace(b.turns[0], "11:00", "11:05", 1)
	b.add("assistant", long).add("user", "Go on").ask().want(long)
}

// Claude refuses a conversation with reasoning before and after a reply whose
// reasoning is missing. Whatever comes before an unknown reply stays out.
func TestUnknownReplies(t *testing.T) {
	r := NewRecall(seal)
	a := start(t, r, "S", "Q").ask(signed("one"), says("1")).add("assistant", "1").add("user", "b")
	a.ask(plain("two"), says("2")).add("assistant", "2").add("user", "c")
	a.add("assistant", "written by the agent").add("user", "d")
	a.ask(signed("four"), says("4")).add("assistant", "4").add("user", "e")
	a.ask().want("1 | <two> 2 | written by the agent | <four> 4")

	// A reply that had no reasoning is no gap.
	b := start(t, r, "S", "Q2").ask(signed("one"), says("1")).add("assistant", "1").add("user", "b")
	b.ask(says("2")).add("assistant", "2").add("user", "c")
	b.ask(signed("three"), says("3")).add("assistant", "3").add("user", "d")
	b.ask().want("<one> 1 | 2 | <three> 3")
}

func TestSplitReplies(t *testing.T) {
	const x, y = "toolu_01xxxxxxxxxx", "toolu_01yyyyyyyyyy"
	a := start(t, NewRecall(seal), "S", "Q").ask(signed("both"), says("Reading."), calls(x, `{"n":1}`), calls(y, `{"n":2}`))
	a.add("assistant", "Reading.", "tool_calls", call(x, `{"n":1}`)).add("tool", "r", "tool_call_id", x)
	a.add("assistant", nil, "tool_calls", call(y, `{"n":2}`)).add("tool", "r", "tool_call_id", y)
	a.ask(signed("next"), says("Done")).want("<both> Reading. call | call")
	a.add("assistant", "Done").add("user", "ok").ask().want("<both> Reading. call | call | <next> Done")
}

func TestReasoningBetweenTheParts(t *testing.T) {
	const x, y = "toolu_01xxxxxxxxxx", "toolu_01yyyyyyyyyy"
	both := append(call(x, `{}`), call(y, `{}`)...)
	reply := []dialect.Block{signed("a"), says("One. "), signed("b"), says("Two."), signed("c"), calls(x, `{}`), signed("d"), calls(y, `{}`)}
	a := start(t, NewRecall(seal), "S", "Q").ask(reply...)
	a.add("assistant", "One. Two.", "tool_calls", both).add("tool", "r", "tool_call_id", x).add("tool", "r", "tool_call_id", y)
	a.ask().want("<a> One.  <b> Two. <c> call <d> call")

	// Without the exact text, the place inside it is lost.
	b := start(t, NewRecall(seal), "S", "Q").ask(reply...)
	b.add("assistant", "One. Two", "tool_calls", both).add("tool", "r", "tool_call_id", x).add("tool", "r", "tool_call_id", y)
	b.ask().want("One. Two call call")

	// Text after a call has no place in the Chat API.
	c := start(t, NewRecall(seal), "S", "Q").ask(signed("a"), calls(x, `{}`), says("After."))
	c.add("assistant", "After.", "tool_calls", call(x, `{}`)).add("tool", "r", "tool_call_id", x).ask().want("After. call")
}

// Some agents do send the reasoning they were shown. It lacks the signature.
func TestReasoningThatTheAgentSends(t *testing.T) {
	a := start(t, NewRecall(seal), "S", "Q").ask(signed("Let me see.\n"), says("1"))
	a.add("assistant", "1", "reasoning_content", "Let me see.").add("user", "b").ask().want("<Let me see.\n> 1")
	b := start(t, NewRecall(seal), "S", "Q").ask(signed("Let me see.\n"), says("1"))
	b.add("assistant", "1", "reasoning_content", "Something else").add("user", "b").ask().want("(Something else) 1")
}

func TestRecallStaysSmall(t *testing.T) {
	now := time.Now()
	r := NewRecall(seal)
	r.now = func() time.Time { return now }
	talk := func(name, thought string, n int) *agent {
		a := start(t, r, name, "Q")
		for i := range n {
			answer := fmt.Sprint(name, i)
			a.ask(plain(thought), says(answer)).add("assistant", answer).add("user", "go on")
		}
		return a
	}
	count := func(a *agent) int { return strings.Count(a.ask().recalled(), "<") }

	old, busy := talk("old", "x", 3), talk("busy", "x", 3)
	old.ask()                         // used last
	for i := range maxReplies/4 - 1 { // with the six above, two too many
		talk(fmt.Sprint("many", i, " "), "x", 4)
	}
	if replies, _ := r.Size(); replies != maxReplies {
		t.Fatalf("%d replies", replies)
	}
	// The conversation used longest ago went first, beginning with its oldest reply.
	if n := count(busy); n != 1 || !strings.HasSuffix(busy.recalled(), "<x> busy2") {
		t.Fatalf("%d: %s", n, busy.recalled())
	}
	if n := count(old); n != 3 {
		t.Fatalf("%d", n)
	}

	big := strings.Repeat("thought ", 1<<17) // 1 MB
	talk("big", big, 40)
	if _, bytes := r.Size(); bytes > maxRecall {
		t.Fatalf("%d bytes", bytes)
	}

	a := talk("aged", "x", 2)
	now = now.Add(recallFor - time.Minute)
	if n := count(a); n != 2 {
		t.Fatalf("%d", n)
	}
	now = now.Add(2 * time.Minute) // used a moment ago
	if n := count(a); n != 2 {
		t.Fatalf("%d", n)
	}
	now = now.Add(recallFor + time.Minute)
	if r.Prune(func(string) bool { return true }); count(a) != 0 {
		t.Fatal("still there after six hours")
	}
	if replies, bytes := r.Size(); replies != 0 || bytes != 0 || len(r.by) != 0 {
		t.Fatalf("%d replies, %d bytes, %d names", replies, bytes, len(r.by))
	}
}

func TestForgettingAKey(t *testing.T) {
	r := NewRecall(seal)
	talk := func(key string) *agent {
		a := start(t, r, "S", "Q")
		a.key = key
		return a.ask(plain("x"), says("1")).add("assistant", "1").add("user", "b")
	}
	a, b := talk("k1"), talk("k2")
	r.Prune(func(key string) bool { return key != "k1" })
	a.ask().want("1")
	b.ask().want("<x> 1")
}

// Most models never reason, and their replies need no place.
func TestOnlyConversationsWithReasoning(t *testing.T) {
	r := NewRecall(seal)
	a := start(t, r, "S", "Q").ask(says("1")).add("assistant", "1").add("user", "b").ask(says("2"))
	if n, _ := r.Size(); n != 0 {
		t.Fatalf("%d replies", n)
	}
	a.add("assistant", "2").add("user", "c").ask(plain("x"), says("3")).add("assistant", "3").add("user", "d").ask(says("4"))
	if n, _ := r.Size(); n != 2 {
		t.Fatalf("%d replies", n)
	}
}

func TestRecallInParallel(t *testing.T) {
	r := NewRecall(seal)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			a := start(t, r, fmt.Sprint("S", i), "Q")
			for n := range 40 {
				answer := fmt.Sprint(n)
				a.ask(plain(fmt.Sprint(i)), says(answer)).add("assistant", answer).add("user", "go on")
				r.Prune(func(key string) bool { return true })
			}
			if got := strings.Count(a.ask().recalled(), fmt.Sprintf("<%d>", i)); got != 40 {
				t.Errorf("%d of 40", got)
			}
		})
	}
	wg.Wait()
}
