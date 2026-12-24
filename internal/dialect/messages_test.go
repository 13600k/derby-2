package dialect

import (
	"slices"
	"strings"
	"testing"
)

const msgRequestBody = `{
 "model":"claude","max_tokens":2000,"stream":true,
 "system":[{"type":"text","text":"Be brief.","cache_control":{"type":"ephemeral","ttl":"1h"}}],
 "thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"high"},
 "tools":[{"name":"look","description":"Look at a file","input_schema":{"type":"object","properties":{"p":{"type":"string"}}}},
          {"type":"web_search_20250305","name":"web_search"}],
 "tool_choice":{"type":"auto","disable_parallel_tool_use":true},
 "context_management":{"edits":[]},
 "messages":[
  {"role":"user","content":"hi"},
  {"role":"assistant","content":[
    {"type":"thinking","thinking":"hm","signature":"SIG"},{"type":"redacted_thinking","data":"RED"},
    {"type":"text","text":"Looking."},
    {"type":"tool_use","id":"toolu_1","name":"look","input":{"p": "a.txt"}},
    {"type":"tool_use","id":"toolu_2","name":"look","input":{}}]},
  {"role":"user","content":[
    {"type":"tool_result","tool_use_id":"toolu_1","content":"A"},
    {"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":[{"type":"text","text":"no"},
      {"type":"image","source":{"type":"base64","media_type":"image/png","data":"aWk="}}]},
    {"type":"document","title":"Doc","source":{"type":"base64","media_type":"application/pdf","data":"cGRm"}},
    {"type":"text","text":"go on","cache_control":{"type":"ephemeral"}}]},
  {"role":"system","content":"New rule."}]}`

func TestMessagesDecodeRequest(t *testing.T) {
	r := decode(t, Messages, msgRequestBody)
	if r.System[0].Text != "Be brief." || r.System[0].Cache.TTL != "1h" {
		t.Fatalf("system %+v", r.System)
	}
	if len(r.Turns) != 4 || r.Turns[3].Role != System {
		t.Fatalf("turns %+v", r.Turns)
	}
	a := r.Turns[1].Blocks
	if a[0].Thinking.Opaque != "SIG" || !a[1].Thinking.Redacted || a[1].Thinking.Opaque != "RED" ||
		a[3].Call.Args != `{"p":"a.txt"}` || a[4].Call.Args != "{}" {
		t.Fatalf("assistant %+v", a)
	}
	u := r.Turns[2].Blocks
	if u[0].Result.Name != "look" || !u[1].Result.IsError || u[1].Result.Blocks[1].Media.MIME != "image/png" ||
		u[2].Media.Name != "Doc" || u[3].Cache == nil {
		t.Fatalf("user %+v", u)
	}
	if r.Reasoning.Effort != "high" || !r.Reasoning.Show || *r.ParallelTools || r.HostedTools[0] != "web_search_20250305" {
		t.Fatalf("settings %+v", r)
	}
	if !slices.Equal(r.Unmapped, []string{"context_management"}) {
		t.Fatalf("unmapped %v", r.Unmapped)
	}
}

func TestMessagesEncodeKeepsMeaning(t *testing.T) {
	r := decode(t, Messages, msgRequestBody)
	first, dropped := encode(t, Messages, r, EncodeOptions{})
	again := decode(t, Messages, string(first))
	again.HostedTools, again.Unmapped = r.HostedTools, r.Unmapped
	second, _ := encode(t, Messages, again, EncodeOptions{})
	if string(first) != string(second) {
		t.Fatalf("not stable:\n%s\n%s", first, second)
	}
	if !slices.Equal(dropped, []string{"context_management", "tools.web_search_20250305"}) {
		t.Fatalf("dropped %v", dropped)
	}
	if !strings.Contains(string(first), `"signature":"SIG"`) || field(t, first, "cache_control") != "" {
		t.Fatalf("lost reasoning, or added caching over the agent's own: %s", first)
	}
}

// Provider caches and Claude's check on earlier reasoning both need the start of
// a conversation to come out the same when it grows.
func TestEncodingIsStableAsItGrows(t *testing.T) {
	r := decode(t, Messages, msgRequestBody)
	for _, f := range []Format{Messages, Chat, Responses} {
		short, _ := encode(t, f, &Request{Format: r.Format, System: r.System, Tools: r.Tools, Turns: r.Turns[:2]}, EncodeOptions{})
		long, _ := encode(t, f, &Request{Format: r.Format, System: r.System, Tools: r.Tools, Turns: r.Turns}, EncodeOptions{})
		key := map[Format]string{Messages: "messages", Chat: "messages", Responses: "input", Gemini: "contents"}[f]
		s, l := field(t, short, key), field(t, long, key)
		if !strings.HasPrefix(l, strings.TrimSuffix(s, "]")) {
			t.Fatalf("%s: earlier turns changed\n%s\n%s", f, s, l)
		}
	}
}

func TestMessagesRespectsMemberLimits(t *testing.T) {
	r := decode(t, Messages, msgRequestBody)
	r.Temperature, r.TopP = ptr(0.2), ptr(0.9)
	b, dropped := encode(t, Messages, r, EncodeOptions{MaxOutput: 1500, Accepts: rejects(
		"thinking.adaptive", "temperature+top_p", "messages.system", "output_config.effort.high")})
	if field(t, b, "max_tokens") != "1500" || field(t, b, "top_p") != "" || field(t, b, "temperature") != "0.2" {
		t.Fatalf("limits ignored: %s", b)
	}
	if field(t, b, "output_config", "effort") != `"medium"` {
		t.Fatalf("effort: %s", field(t, b, "output_config"))
	}
	if strings.Contains(string(b), `"role":"system"`) || !strings.Contains(string(b), "system-message") {
		t.Fatal("system turn was not rewritten")
	}
	for _, want := range []string{"max_tokens (lowered to this member's limit)", "top_p", "reasoning effort (nearest level used)", "reasoning (max_tokens is too small for it)"} {
		if !slices.Contains(dropped, want) {
			t.Errorf("%q missing from %v", want, dropped)
		}
	}
	r.ToolChoice.Mode = "required"
	if _, _, err := For(Messages).EncodeRequest(r, EncodeOptions{Accepts: rejects("tool_choice.forced")}); err == nil {
		t.Fatal("a forced tool call was silently weakened")
	}
}

const msgRefusedStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":1,"service_tier":"standard"}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Plan."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"S1"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: ping
data: {"type":"ping"}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_9","name":"look","input":{},"caller":{"type":"direct"}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"p\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":" \"x\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber","explanation":"why"}},"usage":{"output_tokens":42}}

event: message_stop
data: {"type":"message_stop"}

`

func TestMessagesStream(t *testing.T) {
	evs, c := read(t, Messages, msgRefusedStream)
	if c.Stop.Reason != StopRefusal || c.Stop.Category != "cyber" || c.Usage != (Usage{Input: 10, CacheRead: 90, CacheWrite: 5, Output: 42}) {
		t.Fatalf("stop %+v usage %+v", c.Stop, c.Usage)
	}
	if c.Blocks[0].Thinking.Text != "Plan." || c.Blocks[0].Thinking.Opaque != "S1" || c.Blocks[1].Call.Args != `{"p": "x"}` {
		t.Fatalf("blocks %+v %+v", c.Blocks[0].Thinking, c.Blocks[1].Call)
	}
	if evs[3].Progress() {
		t.Fatal("an empty thinking delta counted as a token")
	}
	sameJSON(t, aggregate(t, Messages, msgRefusedStream), `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",
	 "content":[{"type":"thinking","thinking":"Plan.","signature":"S1"},{"type":"tool_use","id":"toolu_9","name":"look","input":{"p":"x"},"caller":{"type":"direct"}}],
	 "stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber","explanation":"why"},
	 "usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":42,"service_tier":"standard"}}`)
}

func TestCutStreamIsNotFinished(t *testing.T) {
	cut := msgRefusedStream[:strings.Index(msgRefusedStream, "event: message_delta")]
	if _, c := read(t, Messages, cut); c.Done {
		t.Fatal("a cut stream looked finished")
	}
}

func TestMessagesStripReasoning(t *testing.T) {
	in := `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"bad"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"y","signature":"good"},{"type":"text","text":"t"},{"type":"redacted_thinking","data":"bad"}]}],"z":1}`
	got, err := For(Messages).StripReasoning([]byte(in), func(s string) bool { return s == "good" })
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, got, `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"y","signature":"good"},{"type":"text","text":"t"}]}],"z":1}`)
}

func TestSealer(t *testing.T) {
	s := NewSealer([32]byte{1})
	in := SealedReasoning{Origin: Origin{Messages, "ep1", "m1"}, Text: "t", Token: "sig"}
	tok := s.Seal(in)
	if tok != s.Seal(in) || !Sealed(tok) {
		t.Fatal("sealing is not repeatable")
	}
	if got, err := s.Open(tok); err != nil || got != in {
		t.Fatalf("got %+v err %v", got, err)
	}
	b := []byte(tok)
	b[len(b)-3] ^= 1
	if _, err := s.Open(string(b)); err == nil {
		t.Fatal("a changed token opened")
	}
	if _, err := NewSealer([32]byte{2}).Open(tok); err == nil {
		t.Fatal("another key opened the token")
	}
}

func fix(m ReplyMeta, in ...Event) *Collector {
	c := &Collector{}
	for _, e := range NewFixer(m).Fix(in) {
		c.Add(e)
	}
	return c
}

func call(i int, id, name string) Event {
	return Event{Kind: EvBlockStart, Index: i, Block: &Block{Kind: KindToolCall, Call: &ToolCall{ID: id, Name: name}}}
}

func TestFixerRepairsToolCalls(t *testing.T) {
	req := &Request{Format: Chat, Tools: []Tool{{Name: "apply_patch", Freeform: true}, {Name: "run", Namespace: "shell"}},
		Turns: []Turn{{Role: Assistant, Blocks: []Block{{Kind: KindToolCall, Call: &ToolCall{ID: "call_0", Name: "x"}}}}}}
	stop := Event{Kind: EvStop, Stop: &Stop{Reason: StopTool}}
	in := []Event{call(0, "", "run"), call(1, "call_0", "shell__run"), call(2, "a", "apply_patch"),
		{Kind: EvDelta, Index: 2, Delta: `{"input":"*** Be`}, {Kind: EvDelta, Index: 2, Delta: `gin"}`}, stop}
	c := fix(ReplyMeta{ID: "r1", Request: req}, in...)
	if !c.Done || len(c.Blocks) != 3 {
		t.Fatalf("%+v", c)
	}
	a, b, p := c.Blocks[0].Call, c.Blocks[1].Call, c.Blocks[2].Call
	if a.ID == "" || a.Args != "{}" || b.ID == "call_0" || b.Name != "run" || b.Namespace != "shell" {
		t.Fatalf("a %+v b %+v", a, b)
	}
	if p.Args != "*** Begin" || !p.Freeform {
		t.Fatalf("patch %+v", p)
	}
	if again := fix(ReplyMeta{ID: "r1", Request: req}, in...); again.Blocks[0].Call.ID != a.ID {
		t.Fatal("the same reply got a different ID")
	}
}

func TestFixerTurnsSchemaFailureIntoError(t *testing.T) {
	c := fix(ReplyMeta{ID: "r"}, call(0, "a", "x"), Event{Kind: EvStop, Stop: &Stop{Reason: StopSchema}})
	if c.Err == nil || c.Done {
		t.Fatalf("%+v", c)
	}
}

func TestRepairIDs(t *testing.T) {
	build := func() []Turn {
		c := func(id string) Block {
			return Block{Kind: KindToolCall, Call: &ToolCall{ID: id, Name: "t", Args: "{}"}}
		}
		r := func(id string) Block { return Block{Kind: KindToolResult, Result: &ToolResult{ID: id}} }
		return []Turn{{Assistant, []Block{c("call_0"), c("")}}, {User, []Block{r("call_0"), r("")}},
			{Assistant, []Block{c("call_0")}}, {User, []Block{r("call_0")}}}
	}
	a, b := build(), build()
	repairIDs(a)
	repairIDs(b[:2])
	ids := map[string]bool{}
	for _, turn := range []int{0, 2} {
		for i, x := range a[turn].Blocks {
			if ids[x.Call.ID] || x.Call.ID == "" {
				t.Fatalf("ID %q is empty or repeated", x.Call.ID)
			}
			ids[x.Call.ID] = true
			if a[turn+1].Blocks[i].Result.ID != x.Call.ID {
				t.Fatalf("result %q does not match call %q", a[turn+1].Blocks[i].Result.ID, x.Call.ID)
			}
		}
	}
	if a[0].Blocks[1].Call.ID != b[0].Blocks[1].Call.ID {
		t.Fatal("an ID changed when the conversation grew")
	}
}
