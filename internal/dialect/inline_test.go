package dialect

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// Mistral's reasoning models send a list in place of the text while they think.
var mistralStream = sse(
	chunk(`{"role":"assistant","content":""}`, "null"),
	chunk(`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me "}]}]}`, "null"),
	chunk(`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"see."}],"closed":true},{"type":"text","text":"It "}]}`, "null"),
	chunk(`{"content":[{"type":"text","text":"is "}]}`, "null"),
	chunk(`{"content":"four."}`, "null"),
	chunk(`{"tool_calls":[{"index":0,"id":"D681PevKs","function":{"name":"look","arguments":"{}"}}]}`, "tool_calls"))

func TestMistralsLists(t *testing.T) {
	_, c := read(t, Chat, mistralStream)
	if len(c.Blocks) != 3 || c.Blocks[0].Kind != KindThinking || c.Blocks[0].Thinking.Text != "Let me see." || c.Blocks[1].Text != "It is four." || c.Blocks[2].Call == nil {
		t.Fatalf("%+v", c.Blocks)
	}

	// An agent that isn't made for Mistral expects text in content.
	var plain strings.Builder
	for _, ev := range events(t, mistralStream) {
		plain.Write(PlainContent(ev).Raw)
	}
	if strings.Contains(plain.String(), `"content":[`) {
		t.Fatalf("%s", plain.String())
	}
	if _, c := read(t, Chat, plain.String()); c.Blocks[0].Thinking.Text != "Let me see." || c.Blocks[1].Text != "It is four." {
		t.Fatalf("%+v", c.Blocks)
	}
	whole := aggregate(t, Chat, plain.String())
	if field(t, whole, "choices", "0", "message", "content") != `"It is four."` || field(t, whole, "choices", "0", "message", "reasoning_content") != `"Let me see."` {
		t.Fatalf("%s", whole)
	}
	for _, same := range []string{`data: {"choices":[{"delta":{"content":"\"content\":["}}]}` + "\n\n", `data: {"choices":[{"delta":{"content":[{"type":"reference","reference_ids":[1]}]}}]}` + "\n\n", "data: [DONE]\n\n", ": ping\n\n"} {
		if ev := events(t, same)[0]; string(PlainContent(ev).Raw) != same {
			t.Fatalf("changed %s to %s", same, PlainContent(ev).Raw)
		}
	}
}

func TestReasoningGoesBackInItsOwnForm(t *testing.T) {
	const own = `[{"type":"thinking","thinking":[{"type":"text","text":"Let me see."}]},{"type":"text","text":"It is four."}]`
	r := decode(t, Chat, `{"messages":[{"role":"user","content":"2+2?"},{"role":"assistant","content":`+own+`},{"role":"user","content":"Sure?"}]}`)
	b, dropped := encode(t, Chat, r, EncodeOptions{})
	if sameJSON(t, []byte(field(t, b, "messages", "1", "content")), own); len(dropped) > 0 {
		t.Fatalf("%v", dropped)
	}
	if b, _ := encode(t, Messages, r, EncodeOptions{}); strings.Contains(string(b), "Let me see") || !strings.Contains(string(b), "It is four") {
		t.Fatalf("%s", b)
	}

	// The same through an agent on another API, which carries it sealed.
	seal := NewSealer([32]byte{1})
	at := Origin{Format: Chat, Endpoint: "m", Model: "x"}
	for form, want := range map[string]string{
		"content": own, "inline": `"<think>\nLet me see.\n</think>\n\nIt is four."`, "reasoning": `"It is four."`, "reasoning_content": `"It is four."`,
	} {
		r := &Request{Format: Messages, Turns: []Turn{{Role: User, Blocks: []Block{{Kind: KindText, Text: "2+2?"}}}, {Role: Assistant, Blocks: []Block{
			{Kind: KindThinking, Thinking: &Thinking{Opaque: seal.Seal(SealedReasoning{Origin: at, Text: "Let me see.", Token: form})}},
			{Kind: KindText, Text: "It is four."}}}}}
		b, _ := encode(t, Chat, r, EncodeOptions{Sealer: seal, Origin: at})
		sameJSON(t, []byte(field(t, b, "messages", "1", "content")), want)
		if strings.HasPrefix(form, "reasoning") != (field(t, b, "messages", "1", form) == `"Let me see."`) {
			t.Fatalf("%s: %s", form, b)
		}
		if b, _ := encode(t, Chat, r, EncodeOptions{Sealer: seal, Origin: Origin{Format: Chat, Endpoint: "other"}}); strings.Contains(string(b), "Let me see") {
			t.Fatalf("%s: another member got it: %s", form, b)
		}
	}
	for _, f := range []Format{Messages, Responses} {
		at := Origin{Format: f, Endpoint: "m", Model: "x"}
		r := &Request{Format: Chat, Turns: []Turn{{Role: User, Blocks: []Block{{Kind: KindText, Text: "2+2?"}}}, {Role: Assistant, Blocks: []Block{
			{Kind: KindThinking, Thinking: &Thinking{Opaque: seal.Seal(SealedReasoning{Origin: at, Text: "Let me see.", Token: "inline"})}},
			{Kind: KindText, Text: "It is four."}}}}}
		if b, _ := encode(t, f, r, EncodeOptions{Sealer: seal, Origin: at}); !strings.Contains(string(b), `<think>\nLet me see.\n</think>\n\n`) {
			t.Fatalf("%s: %s", f, b)
		}
	}
}

// Mistral refuses message fields that it doesn't know.
func TestNoReasoningFieldForMembersThatRefuseIt(t *testing.T) {
	r := decode(t, Chat, `{"messages":[{"role":"user","content":"2+2?"},{"role":"assistant","reasoning_content":"Let me see.","content":"It is four."},{"role":"user","content":"Sure?"}]}`)
	b, dropped := encode(t, Chat, r, EncodeOptions{Accepts: rejects("messages.reasoning")})
	if strings.Contains(string(b), "Let me see") || !strings.Contains(string(b), "It is four") || len(dropped) != 1 {
		t.Fatalf("%v %s", dropped, b)
	}
}

func TestErrorsNeverQuoteThePrompt(t *testing.T) {
	e := Classify(Chat, 422, http.Header{}, []byte(`{"detail":[{"type":"extra_forbidden","loc":["body","messages",2,"assistant","reasoning_content"],"msg":"Extra inputs are not permitted","input":"a secret"},{"loc":["body","top_k"],"msg":"Extra inputs are not permitted","input":4}]}`))
	if e.Class != BadRequest || e.Message != "messages.2.assistant.reasoning_content: Extra inputs are not permitted; top_k: Extra inputs are not permitted" {
		t.Fatalf("%s %q", e.Class, e.Message)
	}
}

// inlined runs a reply with the given text through the splitter, cut into
// pieces at two places, and with a tool call after it.
func inlined(t *testing.T, text string, a, b int) *Collector {
	t.Helper()
	evs := []Event{{Kind: EvStart}, {Kind: EvBlockStart, Index: 0, Block: &Block{Kind: KindText}}}
	for _, p := range []string{text[:a], text[a:b], text[b:]} {
		if p != "" {
			evs = append(evs, Event{Kind: EvDelta, Index: 0, Delta: p})
		}
	}
	evs = append(evs, Event{Kind: EvBlockStop, Index: 0},
		Event{Kind: EvBlockStart, Index: 1, Block: &Block{Kind: KindToolCall, Call: &ToolCall{ID: "c", Name: "look"}}}, Event{Kind: EvDelta, Index: 1, Delta: "{}"}, Event{Kind: EvBlockStop, Index: 1},
		Event{Kind: EvStop, Stop: &Stop{Reason: StopTool}})
	var in Inline
	c := &Collector{}
	fix := NewFixer(ReplyMeta{})
	for _, e := range evs {
		for _, e := range in.Split([]Event{e}) {
			if e.Kind == EvDelta && !utf8.ValidString(e.Delta) {
				t.Fatalf("cut a letter in two: %q", e.Delta)
			}
			for _, e := range fix.Fix([]Event{e}) {
				c.Add(e)
			}
		}
	}
	return c
}

func TestThinkSectionAtTheStart(t *testing.T) {
	for text, want := range map[string][2]string{
		"<think>\nplan é → 2</3\n</think>\n\nanswer <think>x</think>": {"plan é → 2</3", "answer <think>x</think>"},
		"\n<think>plan</think>answer":                                 {"plan", "answer"},
		"<think>\n\n</think>\n\nanswer":                               {"", "answer"},
		"<think>plan</think>":                                         {"plan", ""},
		"<think>\nplan that never ends </th":                          {"plan that never ends </th", ""},
		"an <think>example</think>":                                   {"", "an <think>example</think>"},
		"<thinking about it":                                          {"", "<thinking about it"},
		"<th":                                                         {"", "<th"},
		"\n\nanswer":                                                  {"", "\n\nanswer"},
	} {
		for a := range len(text) + 1 {
			for b := a; b <= len(text); b++ {
				if !utf8.ValidString(text[:a]) || !utf8.ValidString(text[a:b]) {
					continue
				}
				c := inlined(t, text, a, b)
				var got [2]string
				for i, k := range []BlockKind{KindThinking, KindText} {
					for _, bl := range c.Blocks {
						if bl.Kind == k && k == KindThinking {
							got[i] += bl.Thinking.Text
						} else if bl.Kind == k {
							got[i] += bl.Text
						}
					}
				}
				last := c.Blocks[len(c.Blocks)-1]
				if got != want || last.Call == nil || last.Call.Args != "{}" || !c.Done {
					t.Fatalf("%q cut at %d and %d: %q, want %q; last %+v", text, a, b, got, want, last)
				}
				for _, bl := range c.Blocks {
					if bl.Kind == KindThinking && bl.Thinking.Text == "" || bl.Kind == KindText && bl.Text == "" {
						t.Fatalf("%q cut at %d and %d: an empty block", text, a, b)
					}
				}
			}
		}
	}
}

// Servers that split the reasoning off themselves, and tool calls without text,
// are left alone.
func TestNothingToSplit(t *testing.T) {
	for _, first := range []BlockKind{KindThinking, KindToolCall} {
		var in Inline
		evs := []Event{{Kind: EvStart}, {Kind: EvBlockStart, Index: 0, Block: &Block{Kind: first, Thinking: &Thinking{}, Call: &ToolCall{}}}, {Kind: EvDelta, Index: 0, Delta: "a"}, {Kind: EvBlockStop, Index: 0},
			{Kind: EvBlockStart, Index: 1, Block: &Block{Kind: KindText}}, {Kind: EvDelta, Index: 1, Delta: "<think>b</think>"}, {Kind: EvBlockStop, Index: 1}, {Kind: EvStop, Stop: &Stop{}}}
		if got := in.Split(evs); len(got) != len(evs) || got[5].Delta != "<think>b</think>" {
			t.Fatalf("%+v", got)
		}
	}
}
