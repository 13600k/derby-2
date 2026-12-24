package dialect

import (
	"slices"
	"strings"
	"testing"
)

// The same conversation as each agent would write it.
var sameTalk = map[Format]string{
	Messages: `{"model":"m","max_tokens":100,"system":"Be brief.","tools":[{"name":"look","description":"d","input_schema":{"type":"object"}}],
	 "messages":[{"role":"user","content":[{"type":"text","text":"see"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aWk="}}]},
	  {"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"c1","name":"look","input":{"p":1}},{"type":"tool_use","id":"c2","name":"look","input":{"p":2}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"A"},{"type":"tool_result","tool_use_id":"c2","content":"B"},{"type":"text","text":"next"}]}]}`,
	Chat: `{"model":"m","max_tokens":100,"tools":[{"type":"function","function":{"name":"look","description":"d","parameters":{"type":"object"}}}],
	 "messages":[{"role":"system","content":"Be brief."},{"role":"user","content":[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aWk="}}]},
	  {"role":"assistant","content":"ok","tool_calls":[{"id":"c1","type":"function","function":{"name":"look","arguments":"{\"p\":1}"}},{"id":"c2","type":"function","function":{"name":"look","arguments":"{\"p\":2}"}}]},
	  {"role":"tool","tool_call_id":"c1","content":"A"},{"role":"tool","tool_call_id":"c2","content":"B"},{"role":"user","content":"next"}]}`,
	Responses: `{"model":"m","max_output_tokens":100,"instructions":"Be brief.","tools":[{"type":"function","name":"look","description":"d","parameters":{"type":"object"}}],
	 "input":[{"role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:image/png;base64,aWk="}]},
	  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]},
	  {"type":"function_call","call_id":"c1","name":"look","arguments":"{\"p\":1}"},{"type":"function_call","call_id":"c2","name":"look","arguments":"{\"p\":2}"},
	  {"type":"function_call_output","call_id":"c1","output":"A"},{"type":"function_call_output","call_id":"c2","output":"B"},{"role":"user","content":"next"}]}`,
}

// Every agent format reaches every member format with the same bytes, so the
// provider's cache still matches when an agent of another kind asks the same.
func TestEveryPairKeepsTheConversation(t *testing.T) {
	key := map[Format]string{Messages: "messages", Chat: "messages", Responses: "input", Gemini: "contents"}
	for _, member := range []Format{Messages, Chat, Responses, Gemini} {
		want := ""
		for _, agent := range []Format{Messages, Chat, Responses} {
			body, dropped := encode(t, member, decode(t, agent, sameTalk[agent]), EncodeOptions{})
			got := field(t, body, key[member])
			if want == "" {
				want = got
			}
			if got != want {
				t.Errorf("%s to %s differs:\n%s\n%s", agent, member, got, want)
			}
			if len(dropped) > 0 {
				t.Errorf("%s to %s dropped %v", agent, member, dropped)
			}
			if member == Gemini {
				continue
			}
			back := decode(t, member, string(body))
			if joinText(back.System) != "Be brief." || len(back.Turns) != 3 || back.MaxTokens != 100 ||
				back.Turns[0].Blocks[1].Media.Data != "aWk=" || back.Turns[1].Blocks[2].Call.Args != `{"p":2}` ||
				back.Turns[2].Blocks[1].Result.ID != "c2" || back.Turns[2].Blocks[2].Text != "next" || back.Tools[0].Name != "look" {
				t.Errorf("%s to %s lost something: %s", agent, member, body)
			}
		}
	}
}

func TestReasoningOnlyReturnsToWhoWroteIt(t *testing.T) {
	sealer := NewSealer([32]byte{9})
	home := Origin{Messages, "ep1", "claude"}
	for _, agent := range []Format{Chat, Responses, Messages} {
		m := ReplyMeta{ID: "r1", Sealer: sealer, Origin: home, Request: &Request{Format: agent}}
		stream := translate(t, Messages, agent, strings.Replace(msgRefusedStream, "refusal\",\"stop_seq", "tool_use\",\"stop_seq", 1), m)
		_, c := read(t, agent, stream)
		th := *c.Blocks[0].Thinking
		if agent == Chat {
			continue // chat has no place for a token, so its reasoning is not returned
		}
		if agent == Responses {
			th.Opaque = strings.Trim(field(t, []byte(th.Opaque), "encrypted_content"), `"`)
		}
		req := &Request{Format: agent, Turns: []Turn{{User, []Block{{Kind: KindText, Text: "q"}}}, {Assistant, []Block{{Kind: KindThinking, Thinking: &th}, {Kind: KindText, Text: "a"}}}, {User, []Block{{Kind: KindText, Text: "q2"}}}}}
		body, dropped := encode(t, Messages, req, EncodeOptions{Sealer: sealer, Origin: home})
		if !strings.Contains(string(body), `"signature":"S1"`) || !strings.Contains(string(body), "Plan.") || len(dropped) > 0 {
			t.Fatalf("%s: reasoning did not come home: %s", agent, body)
		}
		for _, other := range []Origin{{Messages, "ep2", "claude"}, {Messages, "ep1", "other"}} {
			body, dropped := encode(t, Messages, req, EncodeOptions{Sealer: sealer, Origin: other})
			if strings.Contains(string(body), "Plan.") || !slices.Contains(dropped, "earlier reasoning") {
				t.Fatalf("%s: reasoning went to %+v", agent, other)
			}
		}
		th.Opaque = th.Opaque[:len(th.Opaque)-4] + "AAAA"
		if body, _ := encode(t, Messages, req, EncodeOptions{Sealer: sealer, Origin: home}); strings.Contains(string(body), "Plan.") {
			t.Fatalf("%s: a changed token was accepted", agent)
		}
	}
}

func TestRefusalStaysMarkedEverywhere(t *testing.T) {
	gemini := sse(`{"responseId":"g","candidates":[{"content":{"parts":[{"functionCall":{"name":"look","args":{"p":1}}}]}}]}`,
		`{"candidates":[{"finishReason":"SAFETY","finishMessage":"no"}],"usageMetadata":{"promptTokenCount":5}}`)
	chat := sse(chunk(`{"content":"part"}`, "null"), chunk(`{}`, "content_filter"), "[DONE]")
	for from, stream := range map[Format]string{Messages: msgRefusedStream, Gemini: gemini, Chat: chat} {
		for _, to := range []Format{Messages, Chat, Responses} {
			_, c := read(t, to, translate(t, from, to, stream, ReplyMeta{ID: "r"}))
			if c.Stop.Reason != StopRefusal {
				t.Errorf("%s to %s: %+v", from, to, c.Stop)
			}
		}
	}
}

// A non-streamed reply says the same as a streamed one.
func TestWholeRepliesMatchStreams(t *testing.T) {
	stream := strings.Replace(msgRefusedStream, "refusal\",\"stop_seq", "tool_use\",\"stop_seq", 1)
	_, c := read(t, Messages, stream)
	resp := c.Finish()
	m := ReplyMeta{ID: "r", Model: "coder"}
	sameJSON(t, []byte(field(t, For(Responses).EncodeResponse(resp, m), "usage")), `{"input_tokens":105,"output_tokens":42,"total_tokens":147,"input_tokens_details":{"cached_tokens":90,"cache_write_tokens":5},"output_tokens_details":{"reasoning_tokens":0}}`)
	chat := string(For(Chat).EncodeResponse(resp, m))
	if !strings.Contains(chat, `"finish_reason":"tool_calls"`) || !strings.Contains(chat, `"reasoning_content":"Plan."`) {
		t.Fatal(chat)
	}
	resp.Stop.Reason = StopRefusal
	if chat := string(For(Chat).EncodeResponse(resp, m)); strings.Contains(chat, "tool_calls") || !strings.Contains(chat, "content_filter") {
		t.Fatalf("a refused call was handed over: %s", chat)
	}
}

func TestGeminiRequest(t *testing.T) {
	r := decode(t, Responses, respRequestBody)
	r.Turns = r.Turns[:3]
	r.Turns[1].Blocks[4].Call.ID = "kept"
	body, _ := encode(t, Gemini, r, EncodeOptions{CallSignature: func(id string) string {
		return map[string]string{"kept": "SIG"}[id]
	}})
	s := string(body)
	if strings.Count(s, foreignCall) != 1 || !strings.Contains(s, `"thoughtSignature":"SIG"`) {
		t.Fatalf("signatures: %s", s)
	}
	if field(t, body, "generationConfig", "thinkingConfig") != `{"includeThoughts":true,"thinkingLevel":"MEDIUM"}` {
		t.Fatalf("thinking: %s", field(t, body, "generationConfig"))
	}
	if !strings.Contains(s, `"parts":[{"inlineData":{"data":"aWk=","mimeType":"image/png"}}]`) {
		t.Fatalf("image in a tool result was lost: %s", s)
	}
}

func TestGeminiStream(t *testing.T) {
	stream := sse(
		`{"responseId":"g1","modelVersion":"gemini-x","candidates":[{"content":{"parts":[{"text":"Hmm","thought":true}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"Hi"}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"look","args":{"p": 1}},"thoughtSignature":"SG"},{"functionCall":{"name":"look"}}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"TX"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4,"candidatesTokenCount":3,"thoughtsTokenCount":2}}`)
	kept := map[string]string{}
	_, c := read(t, Messages, translate(t, Gemini, Messages, stream, ReplyMeta{ID: "r", KeepSignature: func(id, tok string) { kept[id] = tok }}))
	if len(c.Blocks) != 5 || c.Blocks[0].Thinking.Text != "Hmm" || c.Blocks[1].Text != "Hi" || c.Blocks[2].Call.Args != `{"p":1}` ||
		c.Blocks[3].Call.Args != "{}" || c.Blocks[2].Call.ID == c.Blocks[3].Call.ID || c.Stop.Reason != StopTool {
		t.Fatalf("%+v", c)
	}
	if kept[c.Blocks[2].Call.ID] != "SG" || c.Usage != (Usage{Input: 6, CacheRead: 4, Output: 5}) {
		t.Fatalf("kept %v usage %+v", kept, c.Usage)
	}
	if _, c := read(t, Gemini, sse(`{"promptFeedback":{"blockReason":"SAFETY"}}`)); c.Stop.Reason != StopRefusal {
		t.Fatalf("%+v", c)
	}
	if _, c := read(t, Gemini, sse(`{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`)); c.Err == nil {
		t.Fatalf("%+v", c)
	}
}
