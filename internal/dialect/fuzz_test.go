package dialect

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"testing"
)

var fuzzFormats = []Format{Chat, Responses, Messages, Gemini}

func fuzzSealer() *Sealer { return NewSealer([32]byte{1}) }

func FuzzSSE(f *testing.F) {
	f.Add([]byte("event: a\r\ndata: {\"x\":1}\r\ndata: 2\r\n\r\n: ping\n\ndata: [DONE]"))
	f.Add([]byte("\n\n\ndata\ndata:\n\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		r, total := NewSSEReader(bytes.NewReader(raw), 4096), 0
		for n := 0; ; n++ {
			ev, err := r.Next()
			if errors.Is(err, io.EOF) || errors.Is(err, ErrLineTooLong) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if total += len(ev.Raw); total > len(raw) || len(ev.Raw) > 4096 {
				t.Fatalf("event of %d bytes, %d in all, from %d", len(ev.Raw), total, len(raw))
			}
			if n > len(raw)+1 {
				t.Fatal("it never ends")
			}
		}
	})
}

// FuzzRequest feeds one body to every agent API and sends what comes out to
// every kind of member. A body may be refused, but never crash the router or
// turn into something that isn't JSON.
func FuzzRequest(f *testing.F) {
	for _, s := range []string{
		`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]},{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"1","content":"r"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":"auto","response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{}}},"reasoning_effort":"high","stop":["x"]}`,
		`{"model":"m","max_tokens":5,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"},{"type":"redacted_thinking","data":"d"},{"type":"tool_use","id":"1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","is_error":true,"content":[{"type":"text","text":"r"}]}]}],"thinking":{"type":"adaptive"},"tool_choice":{"type":"tool","name":"f"},"tools":[{"name":"f","input_schema":{"type":"object"}}]}`,
		`{"model":"m","instructions":"i","input":[{"role":"user","content":[{"type":"input_text","text":"a"}]},{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"t"}],"encrypted_content":"e"},{"type":"function_call","call_id":"1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"r"}],"tools":[{"type":"custom","name":"c"},{"type":"web_search"}],"text":{"format":{"type":"json_object"}},"reasoning":{"effort":"low"}}`,
		`{"model":"m","input":"a","messages":"b"}`, `{"model":"m","messages":[null,1,{"role":null}],"tools":{}}`, `[]`, `null`,
	} {
		f.Add([]byte(s))
	}
	sealer := fuzzSealer()
	f.Fuzz(func(t *testing.T, body []byte) {
		if CheckDepth(body, 200) != nil {
			return
		}
		for _, from := range fuzzFormats[:3] {
			r, err := For(from).DecodeRequest(body)
			if err != nil {
				continue
			}
			for _, to := range fuzzFormats {
				out, _, err := For(to).EncodeRequest(r, EncodeOptions{Model: "x", MaxOutput: 1000, Sealer: sealer, Origin: Origin{}})
				if err != nil {
					continue
				}
				if !jsontext.Value(out).IsValid(lenientText) {
					t.Fatalf("%s to %s is not JSON: %q", from, to, out)
				}
			}
			_, _ = For(from).StripReasoning(body, func(string) bool { return false })
		}
	})
}

// FuzzReply treats a hostile member's stream as each format in turn and writes
// it out for every kind of agent.
func FuzzReply(f *testing.F) {
	f.Add([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"a\",\"reasoning_content\":\"r\",\"tool_calls\":[{\"index\":0,\"id\":\"c\",\"function\":{\"name\":\"f\",\"arguments\":\"{\"}}]},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1}}\n\ndata: [DONE]\n\n"))
	f.Add([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"x\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Add([]byte("data: {\"type\":\"response.output_item.added\",\"output_index\":3,\"item\":{\"type\":\"function_call\",\"name\":\"f\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":3,\"delta\":\"{\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{}}}\n\n"))
	f.Add([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"a\",\"thought\":true},{\"functionCall\":{\"name\":\"f\"}}]},\"finishReason\":\"SAFETY\"}]}\n\n"))
	sealer := fuzzSealer()
	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, from := range fuzzFormats {
			dec, agg := For(from).NewDecoder(), For(from).NewAggregator()
			r := NewSSEReader(bytes.NewReader(raw), 1<<20)
			var events []Event
			for {
				ev, err := r.Next()
				if err != nil {
					break
				}
				if agg != nil { // nothing is ever returned to an agent in Gemini's format
					_ = agg.Add(ev)
				}
				out, err := dec.Decode(ev)
				events = append(events, out...)
				if err != nil {
					break
				}
			}
			events = append(events, dec.End()...)
			if agg != nil {
				if whole, err := agg.Result(); err == nil && !jsontext.Value(whole).IsValid(lenientText) {
					t.Fatalf("%s: the whole reply is not JSON: %q", from, whole)
				}
			}
			for _, to := range fuzzFormats[:3] {
				meta := ReplyMeta{ID: "id", Model: "m", Request: &Request{Format: to}, Sealer: sealer}
				enc := For(to).NewEncoder(meta)
				var stream []byte
				var whole Collector
				for _, e := range events {
					stream = append(stream, enc.Encode(e)...)
				}
				for _, e := range NewFixer(meta).Fix(events) {
					whole.Add(e)
				}
				for back := NewSSEReader(bytes.NewReader(stream), 1<<24); ; {
					ev, err := back.Next()
					if err != nil {
						break
					}
					if len(ev.Data) > 0 && string(ev.Data) != "[DONE]" && !jsontext.Value(ev.Data).IsValid(lenientText) {
						t.Fatalf("%s to %s sent %q", from, to, ev.Data)
					}
				}
				if out := For(to).EncodeResponse(&whole.Response, meta); !jsontext.Value(out).IsValid(lenientText) {
					t.Fatalf("%s to %s: the whole reply is not JSON: %q", from, to, out)
				}
			}
		}
	})
}
