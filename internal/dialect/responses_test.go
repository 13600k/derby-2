package dialect

import (
	"slices"
	"strings"
	"testing"
)

const respRequestBody = `{
 "model":"gpt","stream":true,"store":false,"instructions":"Be brief.","include":["reasoning.encrypted_content"],
 "reasoning":{"effort":"medium","summary":"auto"},"text":{"verbosity":"low"},"prompt_cache_key":"k","max_output_tokens":900,
 "tool_choice":"auto","parallel_tool_calls":true,"client_metadata":{"a":"b"},
 "tools":[{"type":"function","name":"look","description":"d","strict":false,"parameters":{"type":"object"}},
  {"type":"custom","name":"apply_patch","description":"Edit files","format":{"type":"grammar","syntax":"lark","definition":"start: x"}},
  {"type":"namespace","name":"mcp__git","description":"n","tools":[{"type":"function","name":"log","description":"l","strict":false,"parameters":{"type":"object"}}]},
  {"type":"web_search"}],
 "input":[
  {"type":"message","role":"developer","content":[{"type":"input_text","text":"Rules."}]},
  {"role":"user","content":"hi"},
  {"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"hm"}],"encrypted_content":"ENC"},
  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]},
  {"type":"function_call","call_id":"c1","name":"look","arguments":"{\"p\":1}"},
  {"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"*** x"},
  {"type":"function_call","call_id":"c3","name":"log","namespace":"mcp__git","arguments":"{}"},
  {"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"A"},{"type":"input_image","image_url":"data:image/png;base64,aWk="}]},
  {"type":"custom_tool_call_output","call_id":"c2","output":"done"},
  {"type":"function_call_output","call_id":"c3","output":"log"},
  {"type":"message","role":"developer","content":"Later rule."}]}`

func TestResponsesDecodeRequest(t *testing.T) {
	r := decode(t, Responses, respRequestBody)
	if joinText(r.System) != "Be brief.\n\nRules." || len(r.Turns) != 4 || r.Turns[3].Role != System {
		t.Fatalf("%+v", r.Turns)
	}
	a := r.Turns[1].Blocks
	if a[0].Thinking.Opaque != "ENC" || a[2].Call.Args != `{"p":1}` || !a[3].Call.Freeform || a[4].Call.Namespace != "mcp__git" {
		t.Fatalf("%+v", a)
	}
	res := r.Turns[2].Blocks
	if res[0].Result.Blocks[1].Media.MIME != "image/png" || !res[1].Result.Freeform || res[2].Result.Name != "mcp__git__log" {
		t.Fatalf("%+v", res)
	}
	if len(r.Tools) != 3 || r.Tools[2].Namespace != "mcp__git" || !slices.Equal(r.HostedTools, []string{"web_search"}) || !r.Reasoning.Show {
		t.Fatalf("%+v", r.Tools)
	}
}

// A freeform tool becomes an ordinary function for members without them.
func TestFreeformToolsForOtherMembers(t *testing.T) {
	r := decode(t, Responses, respRequestBody)
	for f, key := range map[Format]string{Chat: "parameters", Messages: "input_schema", Responses: "parameters"} {
		b, dropped := encode(t, f, r, EncodeOptions{Accepts: rejects("tools.custom")})
		s := string(b)
		if !strings.Contains(s, "mcp__git__log") || !strings.Contains(s, "lark grammar") || !strings.Contains(s, `*** x`) ||
			!strings.Contains(s, `"`+key+`":{"type":"object","properties":{"input"`) || strings.Contains(s, `"custom"`) {
			t.Fatalf("%s: %s", f, s)
		}
		if !slices.Contains(dropped, "tools.web_search") || !slices.Contains(dropped, "client_metadata") {
			t.Fatalf("%s dropped %v", f, dropped)
		}
	}
	b, _ := encode(t, Responses, r, EncodeOptions{})
	if !strings.Contains(string(b), `"type":"custom_tool_call"`) || !strings.Contains(string(b), `"encrypted_content":"ENC"`) || field(t, b, "store") != "false" {
		t.Fatalf("%s", b)
	}
}

func TestResponsesNeedsProviderState(t *testing.T) {
	r := decode(t, Responses, `{"model":"m","input":[{"type":"compaction","encrypted_content":"x"},{"role":"user","content":"a"}]}`)
	if _, _, err := For(Chat).EncodeRequest(r, EncodeOptions{}); err == nil {
		t.Fatal("compacted history was silently dropped")
	}
}

const respStream = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","model":"real","status":"in_progress","output":[]}}

data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}

data: {"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":0}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"One"}

data: {"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":1}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"Two"}

data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"One"},{"type":"summary_text","text":"Two"}],"encrypted_content":"ENC"}}

data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}

data: {"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"output_text","text":""}}

data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"Hi"}

data: {"type":"response.content_part.done","output_index":1,"content_index":0,"part":{"type":"output_text","text":"Hi"}}

data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hi"}]}}

data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_1","type":"function_call","call_id":"c9","name":"look","arguments":""}}

data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_1","type":"function_call","call_id":"c9","name":"look","arguments":"{\"p\":2}"}}

event: response.completed
data: {"type":"response.completed","sequence_number":14,"response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":40},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2}}}}

`

func TestResponsesStream(t *testing.T) {
	_, c := read(t, Responses, respStream)
	if len(c.Blocks) != 3 || c.Blocks[0].Thinking.Text != "One\n\nTwo" || !strings.Contains(c.Blocks[0].Thinking.Opaque, `"encrypted_content":"ENC"`) ||
		c.Blocks[1].Text != "Hi" || c.Blocks[2].Call.Args != `{"p":2}` || c.Stop.Reason != StopTool {
		t.Fatalf("%+v", c)
	}
	if c.Usage != (Usage{Input: 10, CacheRead: 40, Output: 7, Reasoning: 2}) {
		t.Fatalf("%+v", c.Usage)
	}
	if got := field(t, aggregate(t, Responses, respStream), "output"); !strings.Contains(got, `"msg_1"`) || !strings.Contains(got, `"fc_1"`) {
		t.Fatalf("output %s", got)
	}
	incomplete := strings.Replace(respStream, `"status":"completed","output":[]`, `"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]`, 1)
	if _, c := read(t, Responses, incomplete); c.Stop.Reason != StopRefusal {
		t.Fatalf("%+v", c.Stop)
	}
}

func TestResponsesHoldsToolCallsUntilTheReplyIsGood(t *testing.T) {
	m := ReplyMeta{ID: "resp_9", Model: "coder", Sealer: NewSealer([32]byte{3}), Origin: Origin{Messages, "e", "m"}}
	refused := translate(t, Messages, Responses, msgRefusedStream, m)
	for _, ev := range events(t, refused) {
		if ev.Event == "response.output_item.done" && strings.Contains(string(ev.Data), `"function_call"`) {
			t.Fatal("the refused call was reported as finished")
		}
	}
	if _, c := read(t, Responses, refused); c.Stop.Reason != StopRefusal {
		t.Fatalf("%+v", c.Stop)
	}

	good := translate(t, Messages, Responses, strings.Replace(msgRefusedStream, `"stop_reason":"refusal"`, `"stop_reason":"tool_use"`, 1), m)
	_, c := read(t, Responses, good)
	if c.Stop.Reason != StopTool || c.Blocks[1].Call.Args != `{"p": "x"}` || c.Blocks[0].Thinking.Text != "Plan." {
		t.Fatalf("%+v", c)
	}
	var sent []SSE
	for _, ev := range events(t, good) {
		if !ev.Comment() {
			sent = append(sent, ev)
		}
	}
	for seq, ev := range sent {
		if got := field(t, ev.Data, "sequence_number"); got != string(marshal(seq)) {
			t.Fatalf("sequence %s, want %d", got, seq)
		}
	}
	last := sent[len(sent)-1]
	if last.Event != "response.completed" || !strings.Contains(field(t, last.Data, "response", "output"), "toolu_9") {
		t.Fatalf("last event %s", last.Data)
	}
}

func TestResponsesStripReasoning(t *testing.T) {
	got, err := For(Responses).StripReasoning([]byte(`{"input":[{"type":"reasoning","id":"rs","encrypted_content":"d2r1_x"},{"type":"function_call","id":"fc_1","call_id":"c"}],"a":1}`),
		func(s string) bool { return !Sealed(s) })
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, got, `{"input":[{"type":"function_call","call_id":"c"}],"a":1}`)
}
