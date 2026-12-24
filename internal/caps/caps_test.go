package caps

import (
	"encoding/json/v2"
	"reflect"
	"testing"
	"time"
)

func set(kv ...any) Set {
	s := Set{}
	for i := 0; i < len(kv); i += 2 {
		if !s.Put(kv[i].(string), kv[i+1], Reported) {
			panic(kv[i])
		}
	}
	return s
}

func TestMergeKeepsWhatAllShare(t *testing.T) {
	m := Merge([]Named{
		{"big", set("context_window", 1000000, "input_modalities", []string{"image", "text"}, "tools", true, "strict_tools", true, "price_input", 5, "reasoning_always_on", true, "quantization", "fp8", "cache_min_tokens", 1024, "knowledge", "2026-10")},
		{"small", set("context_window", 128000, "input_modalities", []string{"text"}, "tools", true, "price_input", 0.5, "reasoning_always_on", false, "quantization", "q4", "cache_min_tokens", 4096, "knowledge", "2025-01")},
	}, false)
	want := map[string]any{
		"context_window": 128000, "input_modalities": []string{"text"}, "tools": true, "price_input": Spread{0.5, 5},
		"reasoning_always_on": true, "quantization": []string{"fp8", "q4"}, "cache_min_tokens": 4096, "knowledge": "2025-01",
	}
	if !reflect.DeepEqual(m.Values, want) {
		t.Fatalf("got  %v\nwant %v", m.Values, want)
	}
	for key, by := range map[string]string{"context_window": "small", "input_modalities": "small", "reasoning_always_on": "big", "cache_min_tokens": "small"} {
		if !reflect.DeepEqual(m.LimitedBy[key], []string{by}) {
			t.Errorf("%s limited by %v, want %s", key, m.LimitedBy[key], by)
		}
	}
	if _, ok := m.Values["strict_tools"]; ok || !reflect.DeepEqual(m.Unknown["strict_tools"], []string{"small"}) {
		t.Fatalf("an unknown value was advertised: %v", m.Values["strict_tools"])
	}
}

func TestOneNoSettlesIt(t *testing.T) {
	m := Merge([]Named{{"a", set("tools", false)}, {"b", Set{}}, {"c", set("tools", true)}}, false)
	if v, ok := m.Values["tools"].(bool); !ok || v || m.Unknown["tools"] != nil || !reflect.DeepEqual(m.LimitedBy["tools"], []string{"a"}) {
		t.Fatalf("%+v", m)
	}
}

func TestOverlayOrder(t *testing.T) {
	a, b, c := Set{}, Set{}, Set{}
	a.Put("context_window", 10, Catalog)
	b.Put("context_window", 20, Tested)
	c.Put("context_window", 30, Override)
	if v := Overlay(a, b, c)["context_window"]; v.V != 30 || v.Source != Override {
		t.Fatalf("%+v", v)
	}
}

func TestSetSurvivesJSON(t *testing.T) {
	in := set("context_window", 5, "price_input", 1.5, "input_modalities", []string{"text"}, "tools", true)
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Set
	if err := json.Unmarshal(raw, &out); err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("%v\n%v\n%v", err, in, out)
	}
	for _, bad := range []any{-1, 0, "x", nil} {
		if in.Put("context_window", bad, Reported) {
			t.Fatalf("%v was accepted as a context window", bad)
		}
	}
}

func TestListingReadsAsBothAPIs(t *testing.T) {
	m := Merge([]Named{{"a", set("context_window", 128000, "max_output_tokens", 8000, "reasoning", true, "reasoning_efforts", []string{"low", "high"}, "input_modalities", []string{"text", "pdf"})}}, false)
	body := Listing([]Entry{{ID: "coder", Created: time.Unix(1700000000, 0), Merged: m}, {ID: "claude-coder", AliasOf: "coder", Merged: m}})

	var openai struct {
		Object string
		Data   []struct {
			ID, Object string
			Created    int64
			OwnedBy    string `json:"owned_by"`
		}
	}
	if err := json.Unmarshal(body, &openai, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	if openai.Object != "list" || len(openai.Data) != 2 || openai.Data[0].Object != "model" || openai.Data[0].Created != 1700000000 || openai.Data[0].OwnedBy == "" {
		t.Fatalf("%+v", openai)
	}

	type yes struct {
		Supported *bool `json:"supported"`
	}
	var anthropic struct {
		Data []struct {
			Type           string `json:"type"`
			DisplayName    string `json:"display_name"`
			CreatedAt      string `json:"created_at"`
			MaxInputTokens int    `json:"max_input_tokens"`
			MaxTokens      int    `json:"max_tokens"`
			Lifecycle      string `json:"lifecycle"`
			Capabilities   struct {
				Batch, Citations, CodeExecution, ImageInput, PDFInput, StructuredOutputs, AsyncTools, ContextManagement, ServerTools yes
				Effort                                                                                                               struct{ Low, Medium, High, Xhigh, Max yes }
				Thinking                                                                                                             struct {
					Supported bool
					Types     struct{ Adaptive, Enabled, Disabled, BetweenTools yes }
				}
			} `json:"capabilities"`
		} `json:"data"`
		HasMore bool   `json:"has_more"`
		FirstID string `json:"first_id"`
		LastID  string `json:"last_id"`
	}
	if err := json.Unmarshal(body, &anthropic, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	d := anthropic.Data[0]
	c := d.Capabilities
	if d.Type != "model" || d.MaxInputTokens != 128000 || d.MaxTokens != 8000 || anthropic.LastID != "claude-coder" || !c.Thinking.Supported {
		t.Fatalf("%+v", anthropic)
	}
	for name, v := range map[string]yes{"batch": c.Batch, "citations": c.Citations, "code_execution": c.CodeExecution, "image_input": c.ImageInput, "structured_outputs": c.StructuredOutputs,
		"async_tools": c.AsyncTools, "context_management": c.ContextManagement, "server_tools": c.ServerTools, "between_tools": c.Thinking.Types.BetweenTools, "disabled": c.Thinking.Types.Disabled} {
		if v.Supported == nil {
			t.Errorf("%s is missing", name)
		}
	}
	if !*c.PDFInput.Supported || *c.ImageInput.Supported || !*c.Effort.High.Supported || *c.Effort.Max.Supported {
		t.Fatalf("%+v", c)
	}
}

func TestDirectory(t *testing.T) {
	d, err := ParseDirectory([]byte(`{"anthropic":{"models":{"claude-x":{"id":"claude-x","reasoning":true,"tool_call":true,"temperature":false,
	 "reasoning_options":[{"type":"effort","values":["low","max",null]}],"modalities":{"input":["text","pdf"],"output":["text"]},
	 "limit":{"context":1000,"output":0},"cost":{"input":4,"output":20,"cache_read":0.2,"tiers":[]}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s := d.Find("anthropic", "claude-x-20260101")
	if n, _ := s.Int("context_window"); n != 1000 {
		t.Fatalf("%+v", s)
	}
	if _, ok := s["max_output_tokens"]; ok {
		t.Fatal("a limit of 0 means unknown")
	}
	if l, _ := s.List("reasoning_efforts"); !reflect.DeepEqual(l, []string{"low", "max"}) {
		t.Fatalf("%v", l)
	}
	if d.Find("anthropic", "other") != nil || (*Directory)(nil).Find("a", "b") != nil {
		t.Fatal("found a model that is not there")
	}
}
