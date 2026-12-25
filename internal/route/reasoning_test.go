package route

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

// said is the reply the way an agent puts it into its next request, with the
// results of its tool calls. An agent on the Chat API may drop the reasoning.
func (r reply) said(f dialect.Format, reasoning bool) string {
	js := func(v any) string { b, _ := json.Marshal(v, json.Deterministic(true)); return string(b) }
	type o = map[string]any
	var items, parts, calls, results []any
	msg := o{"role": "assistant", "content": nil}
	for _, b := range r.Blocks {
		switch b.Kind {
		case dialect.KindThinking:
			switch {
			case !reasoning:
			case f == dialect.Chat:
				msg["reasoning_content"] = b.Thinking.Text
			case f == dialect.Messages:
				parts = append(parts, o{"type": "thinking", "thinking": b.Thinking.Text, "signature": b.Thinking.Opaque})
			case strings.HasPrefix(b.Thinking.Opaque, "{"): // the whole item
				items = append(items, jsontext.Value(b.Thinking.Opaque))
			default:
				items = append(items, o{"type": "reasoning", "summary": []any{o{"type": "summary_text", "text": b.Thinking.Text}}, "encrypted_content": b.Thinking.Opaque})
			}
		case dialect.KindText:
			msg["content"] = b.Text
			parts = append(parts, o{"type": "text", "text": b.Text})
			items = append(items, o{"role": "assistant", "content": b.Text})
		case dialect.KindToolCall:
			c := b.Call
			calls = append(calls, o{"id": c.ID, "type": "function", "function": o{"name": c.Name, "arguments": c.Args}})
			parts = append(parts, o{"type": "tool_use", "id": c.ID, "name": c.Name, "input": o{"path": "a.txt"}})
			items = append(items, o{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": c.Args})
			switch f {
			case dialect.Chat:
				results = append(results, o{"role": "tool", "tool_call_id": c.ID, "content": "the file"})
			case dialect.Messages:
				results = append(results, o{"role": "user", "content": []any{o{"type": "tool_result", "tool_use_id": c.ID, "content": "the file"}}})
			default:
				results = append(results, o{"type": "function_call_output", "call_id": c.ID, "output": "the file"})
			}
		}
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	switch f {
	case dialect.Chat:
		items = []any{msg}
	case dialect.Messages:
		items = []any{o{"role": "assistant", "content": parts}}
	}
	out := js(append(items, results...))
	return out[1 : len(out)-1]
}

// talk is a request with a tool and these messages.
func talk(f dialect.Format, stream bool, turns ...string) string {
	key, tool := "messages", `{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}`
	switch f {
	case dialect.Messages:
		tool = `{"name":"read","input_schema":{"type":"object"}}`
	case dialect.Responses:
		key, tool = "input", `{"type":"function","name":"read","parameters":{"type":"object"}}`
	}
	return fmt.Sprintf(`{"model":"coder","stream":%t,"tools":[%s],"%s":[%s]}`, stream, tool, key, strings.Join(turns, ","))
}

func user(text string) string { return fmt.Sprintf(`{"role":"user","content":%q}`, text) }

func (g *rig) last(i int) string {
	l := g.fakes[i].Requests()
	return string(l[len(l)-1].Body)
}

func TestMistralsReasoning(t *testing.T) {
	for _, agent := range every {
		for _, stream := range []bool{true, false} {
			for _, mode := range []string{fakellm.Think, fakellm.ThinkTool} {
				name := fmt.Sprintf("%s, streamed %t, %s", agent, stream, mode)
				g := newRig(t, dialect.Chat)
				g.cfg.Endpoints[0].Kind = "mistral"
				g.fakes[0].Rule, g.fakes[0].Bare, g.fakes[0].Reasons = fakellm.MistralRules, true, "content"
				g.fakes[0].Set("", mode)
				r := g.send(agent, talk(agent, stream, user("Hi")))
				if r.Result.Err != nil || r.Blocks[0].Kind != dialect.KindThinking || r.Blocks[0].Thinking.Text != "Let me think." || mode == fakellm.Think && r.text() != "Hello from a" {
					t.Fatalf("%s: %+v %+v", name, r.Result.Err, r.Blocks)
				}
				if body := r.raw + string(r.Body); strings.Contains(body, `"content":[{"thinking"`) || strings.Contains(body, `"content":[{"type":"thinking","thinking":[`) {
					t.Fatalf("%s: the agent can't read this: %s", name, body)
				}
				g.fakes[0].Set("", fakellm.OK)
				if r := g.send(agent, talk(agent, stream, user("Hi"), r.said(agent, true), user("Go on"))); r.text() != "Hello from a" {
					t.Fatalf("%s: %+v", name, r.Result.Err)
				}
				sent := g.last(0)
				if strings.Contains(sent, "d2r1_") {
					t.Fatalf("%s: %s", name, sent)
				}
				if own := `[{"thinking":[{"text":"Let me think.","type":"text"}],"type":"thinking"}`; agent != dialect.Chat && !strings.Contains(sent, own) {
					t.Fatalf("%s: the reasoning didn't go back: %s", name, sent)
				}
			}
		}
	}
}

func TestReasoningLeftInTheText(t *testing.T) {
	for _, agent := range every {
		for _, speaks := range every {
			for _, mode := range []string{fakellm.Think, fakellm.ThinkTool} {
				name := fmt.Sprintf("%s to %s, %s", agent, speaks, mode)
				g := newRig(t, speaks)
				g.cfg.Endpoints[0].Kind, g.fakes[0].Reasons = "vllm", "inline"
				g.fakes[0].Set("", mode)
				r := g.send(agent, talk(agent, true, user("Hi")))
				if r.Result.Err != nil {
					t.Fatalf("%s: %+v", name, r.Result.Err)
				}
				if agent == speaks { // passed on as it came
					if !strings.HasPrefix(r.text(), "<think>\nLet me think.\n</think>") {
						t.Fatalf("%s: %+v", name, r.Blocks)
					}
					continue
				}
				if r.Blocks[0].Kind != dialect.KindThinking || r.Blocks[0].Thinking.Text != "Let me think." || strings.Contains(r.text(), "think") || r.Blocks[1].Kind == dialect.KindThinking {
					t.Fatalf("%s: %+v", name, r.Blocks)
				}
				g.send(agent, talk(agent, true, user("Hi"), r.said(agent, true), user("Go on")))
				if sent := g.last(0); agent != dialect.Chat && !strings.Contains(sent, `<think>\nLet me think.\n</think>\n\n`) {
					t.Fatalf("%s: the reasoning didn't go back: %s", name, sent)
				}
			}
		}
	}
	// A provider's text is its own business.
	g := newRig(t, dialect.Chat)
	g.fakes[0].Reasons = "inline"
	g.fakes[0].Set("", fakellm.Think)
	if r := g.send(dialect.Messages, hello); !strings.HasPrefix(r.text(), "<think>") {
		t.Fatalf("%+v", r.Blocks)
	}
}

// An agent's reasoning field ends the conversation at a member that doesn't know
// the field, unless the router leaves it out.
func TestReasoningFieldThatIsNotKnown(t *testing.T) {
	g := newRig(t, dialect.Chat)
	g.fakes[0].Rule = func(ms []map[string]any, _ map[string]any) (int, string) {
		for i, m := range ms {
			if m["reasoning_content"] != nil {
				return 400, fmt.Sprintf("'messages.%d' : for 'role:assistant' the following must be satisfied[('messages.%d' : property 'reasoning_content' is unsupported)]", i, i)
			}
		}
		return 0, ""
	}
	body := talk(dialect.Chat, true, user("Hi"), `{"role":"assistant","content":"Hello","reasoning_content":"hm"}`, user("Go on"))
	for want := 2; want < 4; want++ {
		if r := g.send(dialect.Chat, body); r.text() != "Hello from a" || calls(g) != want {
			t.Fatalf("%+v after %d calls", r.Result.Err, calls(g))
		}
	}
	if sent := g.last(0); strings.Contains(sent, "hm") || !strings.Contains(sent, `"content":"Hello"`) {
		t.Fatalf("%s", sent)
	}
}
