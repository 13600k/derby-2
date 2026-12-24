package dialect

import (
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
)

const chatRequestBody = `{
 "model":"gpt","stream":true,"stream_options":{"include_usage":true},"max_completion_tokens":500,"reasoning_effort":"xhigh",
 "temperature":0.5,"seed":7,"stop":"END","parallel_tool_calls":true,"service_tier":"auto",
 "response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}},
 "tools":[{"type":"function","function":{"name":"look","description":"d","parameters":{"type":"object"},"strict":true}},
          {"type":"custom","custom":{"name":"patch","description":"p","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: x"}}}}],
 "tool_choice":{"type":"function","function":{"name":"look"}},
 "messages":[
  {"role":"developer","content":"Be brief."},
  {"role":"user","content":[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aWk=","detail":"low"}},
    {"type":"input_audio","input_audio":{"data":"YQ==","format":"wav"}}]},
  {"role":"assistant","content":null,"reasoning_content":"hm","tool_calls":[
    {"id":"c1","type":"function","function":{"name":"look","arguments":"{\"p\":1}"}},
    {"id":"c2","type":"function","function":{"name":"look","arguments":""}},
    {"id":"c3","type":"custom","custom":{"name":"patch","input":"*** x"}}]},
  {"role":"tool","tool_call_id":"c1","content":"A"},
  {"role":"tool","tool_call_id":"c2","content":[{"type":"text","text":"B"}]},
  {"role":"tool","tool_call_id":"c3","content":"C"},
  {"role":"user","content":"next"}]}`

func TestChatDecodeRequest(t *testing.T) {
	r := decode(t, Chat, chatRequestBody)
	if r.System[0].Text != "Be brief." || len(r.Turns) != 3 || !r.WantUsage || r.MaxTokens != 500 || r.Stop[0] != "END" {
		t.Fatalf("%+v", r)
	}
	u := r.Turns[0].Blocks
	if u[1].Media.MIME != "image/png" || u[1].Media.Detail != "low" || u[2].Media.MIME != "audio/wav" {
		t.Fatalf("media %+v %+v", u[1].Media, u[2].Media)
	}
	a := r.Turns[1].Blocks
	if a[0].Thinking.Text != "hm" || a[1].Call.Args != `{"p":1}` || a[2].Call.Args != "{}" || !a[3].Call.Freeform || a[3].Call.Args != "*** x" {
		t.Fatalf("assistant %+v", a)
	}
	if len(r.Turns[2].Blocks) != 4 || r.ToolChoice != (ToolChoice{Mode: "tool", Name: "look"}) || !r.Tools[1].Freeform {
		t.Fatalf("%+v %+v", r.Turns[2], r.ToolChoice)
	}
	if r.Output.Name != "out" || !slices.Equal(r.Unmapped, []string{"service_tier"}) {
		t.Fatalf("%+v %v", r.Output, r.Unmapped)
	}
}

func TestChatEncode(t *testing.T) {
	r := decode(t, Messages, msgRequestBody)
	r.Turns = r.Turns[:3]
	b, dropped := encode(t, Chat, r, EncodeOptions{Accepts: rejects("max_tokens", "reasoning_effort.high")})
	sameJSON(t, []byte(field(t, b, "messages")), `[
	 {"role":"system","content":"Be brief."},{"role":"user","content":"hi"},
	 {"role":"assistant","content":"Looking.","tool_calls":[
	  {"id":"toolu_1","type":"function","function":{"name":"look","arguments":"{\"p\":\"a.txt\"}"}},
	  {"id":"toolu_2","type":"function","function":{"name":"look","arguments":"{}"}}]},
	 {"role":"tool","tool_call_id":"toolu_1","content":"A"},
	 {"role":"tool","tool_call_id":"toolu_2","content":"[error] no"},
	 {"role":"user","content":[
	  {"type":"text","text":"Returned by tool call toolu_2:"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aWk="}},
	  {"type":"file","file":{"filename":"Doc","file_data":"data:application/pdf;base64,cGRm"}},{"type":"text","text":"go on"}]}]`)
	if field(t, b, "max_completion_tokens") != "2000" || field(t, b, "reasoning_effort") != `"medium"` || field(t, b, "parallel_tool_calls") != "false" {
		t.Fatalf("settings: %s", b)
	}
	if !slices.Contains(dropped, "earlier reasoning") {
		t.Fatalf("dropped %v", dropped)
	}
}

func TestChatNeedsOwnFormat(t *testing.T) {
	r := decode(t, Chat, `{"model":"m","n":3,"logprobs":true,"messages":[{"role":"user","content":"a"}]}`)
	if _, _, err := For(Messages).EncodeRequest(r, EncodeOptions{}); err == nil || !strings.Contains(err.Error(), "logprobs") {
		t.Fatalf("got %v", err)
	}
}

func chunk(delta, finish string) string {
	if finish != "null" {
		finish = `"` + finish + `"`
	}
	return `{"id":"x1","object":"chat.completion.chunk","created":5,"model":"real","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`
}

func TestChatStream(t *testing.T) {
	stream := sse(
		chunk(`{"role":"assistant","content":""}`, "null"),
		chunk(`{"reasoning":"Let me","reasoning_content":"Let me"}`, "null"),
		chunk(`{"reasoning_content":" see"}`, "null"),
		chunk(`{"content":"Hi"}`, "null"),
		chunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":""}}]}`, "null"),
		chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"x\":"}}]}`, "null"),
		chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`, "null"),
		chunk(`{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"g","arguments":""}}]}`, "null"),
		chunk(`{}`, "tool_calls"),
		`{"id":"x1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":3}}}`,
		`[DONE]`)
	_, c := read(t, Chat, stream)
	if len(c.Blocks) != 4 || c.Blocks[0].Thinking.Text != "Let me see" || c.Blocks[0].Thinking.Opaque != "reasoning_content" ||
		c.Blocks[2].Call.Args != `{"x":1}` || c.Blocks[3].Call.Args != "{}" || c.Stop.Reason != StopTool {
		t.Fatalf("%+v", c)
	}
	if c.Usage != (Usage{Input: 20, CacheRead: 80, Output: 9, Reasoning: 3}) {
		t.Fatalf("usage %+v", c.Usage)
	}
	sameJSON(t, aggregate(t, Chat, stream), `{"id":"x1","object":"chat.completion","created":5,"model":"real","choices":[{"index":0,"finish_reason":"tool_calls","logprobs":null,
	 "message":{"role":"assistant","content":"Hi","reasoning":"Let me","reasoning_content":"Let me see","tool_calls":[
	  {"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}},{"id":"b","type":"function","function":{"name":"g","arguments":"{}"}}]}}],
	 "usage":{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":3}}}`)
}

// Servers that leave the index out, or send 0 for every call, still give
// separate calls. Some also say "stop" after a tool call.
func TestChatStreamOddToolCalls(t *testing.T) {
	for name, index := range map[string]string{"none": "", "always 0": `"index":0,`} {
		_, c := read(t, Chat, sse(
			chunk(`{"tool_calls":[{`+index+`"id":"a","function":{"name":"f","arguments":"{\"x\":1}"}}]}`, "null"),
			chunk(`{"tool_calls":[{`+index+`"id":"b","function":{"name":"f","arguments":{"x": 2}}}]}`, "null"),
			chunk(`{}`, "stop")))
		if len(c.Blocks) != 2 || c.Blocks[0].Call.Args != `{"x":1}` || c.Blocks[1].Call.Args != `{"x":2}` || c.Stop.Reason != StopTool || !c.Done {
			t.Fatalf("%s: %+v", name, c)
		}
	}
}

func TestChatStreamRefusals(t *testing.T) {
	if _, c := read(t, Chat, sse(chunk(`{"refusal":"No."}`, "null"), chunk(`{}`, "stop"))); c.Stop.Reason != StopRefusal || c.Blocks[0].Kind != KindRefusal {
		t.Fatalf("%+v", c)
	}
	if _, c := read(t, Chat, sse(chunk(`{"content":"x"}`, "content_filter"))); c.Stop.Reason != StopRefusal {
		t.Fatalf("%+v", c)
	}
	if _, c := read(t, Chat, sse(chunk(`{"content":"x"}`, "error"))); c.Err == nil {
		t.Fatalf("%+v", c)
	}
	if _, c := read(t, Chat, sse(chunk(`{"content":"x"}`, "null"))); c.Done {
		t.Fatal("a cut stream looked finished")
	}
}

func TestOpenRouterReasoningDetails(t *testing.T) {
	_, c := read(t, Chat, sse(
		chunk(`{"reasoning":"a","reasoning_details":[{"type":"reasoning.text","index":0,"text":"a"}]}`, "null"),
		chunk(`{"reasoning":"b","reasoning_details":[{"type":"reasoning.text","index":0,"text":"b","signature":"S"}]}`, "null"),
		chunk(`{"content":"hi"}`, "stop")))
	sameJSON(t, []byte(c.Blocks[0].Thinking.Opaque), `[{"type":"reasoning.text","index":0,"text":"ab","signature":"S"}]`)
}

// translate runs a member's stream through to an agent of another format.
func translate(t *testing.T, from, to Format, stream string, m ReplyMeta) string {
	t.Helper()
	d, f, x := For(from).NewDecoder(), NewFixer(m), For(to).NewEncoder(m)
	var out []byte
	push := func(evs []Event) {
		for _, e := range f.Fix(evs) {
			out = append(out, x.Encode(e)...)
		}
	}
	for _, s := range events(t, stream) {
		evs, err := d.Decode(s)
		if err != nil {
			t.Fatal(err)
		}
		push(evs)
	}
	push(d.End())
	return string(out)
}

func TestRefusedToolCallCannotRunInChat(t *testing.T) {
	out := translate(t, Messages, Chat, msgRefusedStream, ReplyMeta{ID: "chatcmpl-1", Model: "coder"})
	_, c := read(t, Chat, out)
	if c.Stop.Reason != StopRefusal {
		t.Fatalf("stop %+v", c.Stop)
	}
	var v any
	for _, b := range c.Blocks {
		if b.Call != nil && json.Unmarshal([]byte(b.Call.Args), &v) == nil {
			t.Fatalf("the refused call can still be run: %q", b.Call.Args)
		}
	}
	accepted := strings.Replace(msgRefusedStream, `"stop_reason":"refusal"`, `"stop_reason":"tool_use"`, 1)
	if _, c := read(t, Chat, translate(t, Messages, Chat, accepted, ReplyMeta{ID: "chatcmpl-1"})); c.Blocks[1].Call.Args != `{"p": "x"}` || c.Usage.CacheRead != 90 {
		t.Fatalf("an accepted call was damaged: %+v %+v", c.Blocks[1].Call, c.Usage)
	}
}

func TestChatStripReasoning(t *testing.T) {
	got, err := For(Chat).StripReasoning([]byte(`{"messages":[{"role":"assistant","content":"a","reasoning":"r","reasoning_details":[]}],"q":1}`), func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, got, `{"messages":[{"role":"assistant","content":"a"}],"q":1}`)
}
