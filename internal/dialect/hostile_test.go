package dialect

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
)

var oddValues = []any{nil, true, -1, 2147483647, 1e300, "", "{", "[", "x", []any{}, []any{nil}, []any{1}, map[string]any{}, map[string]any{"type": 1}}

// spoil calls fn with every variant of v in which one value was replaced or removed.
func spoil(v any, fn func(any)) {
	switch x := v.(type) {
	case map[string]any:
		for k, old := range x {
			delete(x, k)
			fn(v)
			for _, o := range oddValues {
				x[k] = o
				fn(v)
			}
			x[k] = old
			spoil(old, func(n any) { x[k] = n; fn(v); x[k] = old })
		}
	case []any:
		for i, old := range x {
			for _, o := range oddValues {
				x[i] = o
				fn(v)
			}
			x[i] = old
			spoil(old, func(n any) { x[i] = n; fn(v); x[i] = old })
		}
	}
}

func jsonOf(t testing.TB, v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHostileRequests(t *testing.T) {
	bodies := map[Format]string{
		Chat:      `{"model":"m","max_tokens":9,"temperature":0.5,"seed":1,"stop":["x"],"reasoning_effort":"high","stream_options":{"include_usage":true},"messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}},{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}},{"type":"file","file":{"filename":"f.pdf","file_data":"data:application/pdf;base64,AA=="}}]},{"role":"assistant","content":"t","reasoning_content":"r","reasoning_details":[{"type":"reasoning.text","text":"r"}],"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}},{"id":"2","type":"custom","custom":{"name":"c","input":"i"}}]},{"role":"tool","tool_call_id":"1","content":"r"},{"role":"tool","tool_call_id":"2","content":[{"type":"text","text":"r"}]}],"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":{"type":"object"}}},{"type":"custom","custom":{"name":"c","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"d"}}}}],"tool_choice":{"type":"function","function":{"name":"f"}},"parallel_tool_calls":false,"response_format":{"type":"json_schema","json_schema":{"name":"n","strict":true,"schema":{"type":"object"}}}}`,
		Messages:  `{"model":"m","max_tokens":5,"temperature":1,"top_k":3,"stop_sequences":["x"],"metadata":{"user_id":"u"},"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image","source":{"type":"url","url":"https://x/y.png"}},{"type":"document","title":"t","source":{"type":"base64","media_type":"application/pdf","data":"AA=="}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"},{"type":"redacted_thinking","data":"d"},{"type":"tool_use","id":"1","name":"f","input":{"a":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","is_error":true,"content":[{"type":"text","text":"r"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}],"thinking":{"type":"enabled","budget_tokens":2000},"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object"}}},"tool_choice":{"type":"tool","name":"f","disable_parallel_tool_use":true},"tools":[{"name":"f","description":"d","strict":true,"input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}]}`,
		Responses: `{"model":"m","instructions":"i","max_output_tokens":5,"input":[{"role":"developer","content":"d"},{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_image","image_url":"data:image/png;base64,AA=="},{"type":"input_file","filename":"f.pdf","file_data":"data:application/pdf;base64,AA=="}]},{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"t"}],"encrypted_content":"e"},{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"o","annotations":[]},{"type":"refusal","refusal":"no"}]},{"type":"function_call","call_id":"1","name":"f","namespace":"n","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":[{"type":"input_text","text":"r"}]},{"type":"custom_tool_call","call_id":"2","name":"c","input":"i"},{"type":"custom_tool_call_output","call_id":"2","output":"r"}],"tools":[{"type":"function","name":"f","strict":true,"parameters":{"type":"object"}},{"type":"custom","name":"c","format":{"type":"text"}},{"type":"namespace","name":"n","tools":[{"type":"function","name":"f"}]},{"type":"web_search"}],"tool_choice":{"type":"function","name":"f"},"text":{"verbosity":"low","format":{"type":"json_schema","name":"n","schema":{"type":"object"}}},"reasoning":{"effort":"low","summary":"auto"},"include":["reasoning.encrypted_content"],"previous_response_id":"p"}`,
	}
	try := func(t *testing.T, sealer *Sealer, body []byte) {
		defer func() {
			if v := recover(); v != nil {
				t.Errorf("%v\nfrom %s", v, body)
			}
		}()
		for _, from := range fuzzFormats[:3] {
			_, _ = For(from).StripReasoning(body, func(string) bool { return false })
			r, err := For(from).DecodeRequest(body)
			if err != nil {
				continue
			}
			for _, to := range fuzzFormats {
				if out, _, err := For(to).EncodeRequest(r, EncodeOptions{Model: "x", MaxOutput: 1000, Sealer: sealer}); err == nil && !jsontext.Value(out).IsValid(lenientText) {
					t.Errorf("%s to %s is not JSON: %s\nfrom %s", from, to, out, body)
				}
			}
		}
	}
	for f, s := range bodies {
		if r, err := For(f).DecodeRequest([]byte(s)); err != nil || len(r.Turns) == 0 {
			t.Fatalf("%s: the starting body must be good: %v", f, err)
		}
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			sealer, n := fuzzSealer(), 0
			spoil(v, func(v any) {
				if n++; !t.Failed() {
					try(t, sealer, jsonOf(t, v))
				}
			})
			t.Logf("%d bodies", n)
		})
	}
}

func TestHostileReplies(t *testing.T) {
	events := []Event{
		{Kind: EvBlockStart, Index: 0, Block: &Block{Kind: KindThinking, Thinking: &Thinking{}}}, {Kind: EvDelta, Index: 0, Delta: "hm"}, {Kind: EvBlockStop, Index: 0},
		{Kind: EvBlockStart, Index: 1, Block: &Block{Kind: KindText}}, {Kind: EvDelta, Index: 1, Delta: "hello"}, {Kind: EvBlockStop, Index: 1},
		{Kind: EvBlockStart, Index: 2, Block: &Block{Kind: KindToolCall, Call: &ToolCall{ID: "c1", Name: "f"}}}, {Kind: EvDelta, Index: 2, Delta: `{"a":`}, {Kind: EvDelta, Index: 2, Delta: `1}`}, {Kind: EvBlockStop, Index: 2},
	}
	streams := map[Format][][]byte{Gemini: {
		[]byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hm","thought":true}]}}],"usageMetadata":{"promptTokenCount":5},"responseId":"r","modelVersion":"g"}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"text":"hello","thoughtSignature":"AA=="},{"functionCall":{"id":"1","name":"f","args":{"a":1}},"thoughtSignature":"AA=="}]}}]}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"thoughtsTokenCount":2,"cachedContentTokenCount":1}}`),
	}}
	for _, f := range fuzzFormats[:3] {
		m := ReplyMeta{ID: "id", Model: "m", Request: &Request{Format: f}, Sealer: fuzzSealer()}
		enc := For(f).NewEncoder(m)
		var raw []byte
		stop := Event{Kind: EvStop, Stop: &Stop{Reason: StopTool}, Usage: &Usage{Input: 5, Output: 3}}
		for _, e := range NewFixer(m).Fix(append(append([]Event{}, events...), stop)) {
			raw = append(raw, enc.Encode(e)...)
		}
		for r := NewSSEReader(bytes.NewReader(raw), 1<<20); ; {
			ev, err := r.Next()
			if err != nil {
				break
			}
			if len(ev.Data) > 0 {
				streams[f] = append(streams[f], bytes.Clone(ev.Data))
			}
		}
	}
	run := func(t *testing.T, sealer *Sealer, from Format, stream [][]byte) (whole string) {
		defer func() {
			if v := recover(); v != nil {
				t.Errorf("%s: %v\nfrom %s", from, v, bytes.Join(stream, []byte("\n")))
			}
		}()
		dec, agg := For(from).NewDecoder(), For(from).NewAggregator()
		var got []Event
		for _, data := range stream {
			var typ struct {
				Type any `json:"type"`
			}
			_ = json.Unmarshal(data, &typ)
			ev := SSE{Data: data, Event: strings.Trim(fmt.Sprint(typ.Type), "<nil>")}
			if agg != nil && agg.Add(ev) != nil {
				agg = nil
			}
			out, err := dec.Decode(ev)
			got = append(got, out...)
			if err != nil {
				break
			}
		}
		got = append(got, dec.End()...)
		if agg != nil {
			if b, err := agg.Result(); err == nil && !jsontext.Value(b).IsValid(lenientText) {
				t.Errorf("%s: the whole reply is not JSON: %s", from, b)
			}
		}
		for _, to := range fuzzFormats[:3] {
			m := ReplyMeta{ID: "id", Model: "m", Request: &Request{Format: to}, Sealer: sealer}
			enc := For(to).NewEncoder(m)
			var c Collector
			var raw []byte
			for _, e := range NewFixer(m).Fix(got) {
				raw = append(raw, enc.Encode(e)...)
				c.Add(e)
			}
			for r := NewSSEReader(bytes.NewReader(raw), 1<<20); ; {
				ev, err := r.Next()
				if err != nil {
					break
				}
				if len(ev.Data) > 0 && string(ev.Data) != "[DONE]" && !jsontext.Value(ev.Data).IsValid(lenientText) {
					t.Errorf("%s to %s sent %s", from, to, ev.Data)
				}
			}
			if whole = string(For(to).EncodeResponse(&c.Response, m)); !jsontext.Value(whole).IsValid(lenientText) {
				t.Errorf("%s to %s: not JSON: %s", from, to, whole)
			}
		}
		return whole
	}
	for f, good := range streams {
		t.Run(string(f), func(t *testing.T) {
			if whole := run(t, fuzzSealer(), f, good); !strings.Contains(whole, "hello") || !strings.Contains(whole, `"f"`) {
				t.Fatalf("the starting stream must be good: %s", whole)
			}
			for i := range good {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					t.Parallel()
					sealer, n := fuzzSealer(), 0
					with := func(mid ...[]byte) [][]byte {
						return slices.Concat(good[:i], mid, good[i+1:])
					}
					run(t, sealer, f, with())
					run(t, sealer, f, with(good[i], good[i]))
					if i+1 < len(good) {
						run(t, sealer, f, slices.Concat(good[:i], [][]byte{good[i+1], good[i]}, good[i+2:]))
					}
					var v any
					if json.Unmarshal(good[i], &v) != nil {
						return
					}
					spoil(v, func(v any) {
						if n++; !t.Failed() {
							run(t, sealer, f, with(jsonOf(t, v)))
						}
					})
					t.Logf("%d streams", n)
				})
			}
		})
	}
}
