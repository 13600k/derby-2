package caps

import (
	"encoding/json/v2"
	"slices"
	"time"
)

// Live is what the router has measured across a model's members.
type Live struct {
	FirstTokenMS *Spread  `json:"first_token_ms"`
	TokensPerSec *Spread  `json:"tokens_per_second"`
	CacheHitRate *float64 `json:"cache_hit_rate"`
	Uptime       *float64 `json:"uptime"`
}

type MemberInfo struct {
	Name   string         `json:"name"`
	State  string         `json:"state"`
	Format string         `json:"api"`
	Values map[string]any `json:"values"`
}

// Entry is one logical model as agents see it.
type Entry struct {
	ID          string
	Type        Type
	AliasOf     string // set when this entry is another name for a model
	Aliases     []string
	Name        string
	Description string
	Created     time.Time
	Merged      Merged
	Live        Live
	Members     []MemberInfo
	Ready       int
}

type obj = map[string]any

func has(ok bool) obj { return obj{"supported": ok} }

func orNil(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// entry gives one shape that OpenAI and Anthropic clients both read, with the
// detail under "derby2".
func (e Entry) entry() obj {
	m := e.Merged
	in, levels := m.List("input_modalities"), m.List("reasoning_efforts")
	reasoning := m.Bool("reasoning")
	effort := obj{"supported": len(levels) > 0}
	for _, l := range []string{"low", "medium", "high", "xhigh", "max"} {
		effort[l] = has(slices.Contains(levels, l))
	}
	name := e.Name
	if name == "" {
		name = e.ID
	}
	info := InfoOf(e.Type)
	detail := obj{
		"type": e.Type.String(), "description": e.Description, "aliases": append([]string{}, e.Aliases...), "alias_of": nil,
		"apis":       info.APIs,
		"limited_by": m.LimitedBy, "unknown": m.Unknown, "live": e.Live, "members": e.Members,
		"members_ready": e.Ready,
	}
	if e.AliasOf != "" {
		detail["alias_of"] = e.AliasOf
	}
	for _, k := range info.Fields {
		detail[k] = m.Values[k]
	}
	return obj{
		"id": e.ID, "object": "model", "type": "model", "owned_by": "derby2", "display_name": name,
		"created": e.Created.Unix(), "created_at": e.Created.UTC().Format(time.RFC3339),
		"lifecycle": "active", "line": nil, "deprecated_at": nil, "retires_at": nil,
		"context_length":   orNil(m.Int("context_window")),
		"max_input_tokens": orNil(m.Int("context_window")), "max_tokens": orNil(m.Int("max_output_tokens")),
		"capabilities": obj{
			"async_tools": has(false), "batch": has(false), "citations": has(false), "code_execution": has(false),
			"context_management": obj{"supported": false, "clear_thinking_20251015": nil, "clear_tool_uses_20250919": nil, "compact_20260112": nil},
			"effort":             effort,
			"image_input":        has(slices.Contains(in, "image")), "pdf_input": has(slices.Contains(in, "pdf")),
			"server_tools":       obj{"supported": false, "code_execution": has(false), "web_search": has(false)},
			"structured_outputs": has(m.Bool("structured_output")),
			"thinking": obj{"supported": reasoning, "types": obj{
				"adaptive": has(reasoning), "enabled": has(reasoning), "between_tools": has(false),
				"disabled": has(!m.Bool("reasoning_always_on")),
			}},
		},
		"derby2": detail,
	}
}

// Listing is the body of GET /v1/models.
func Listing(entries []Entry) []byte {
	data := []obj{}
	for _, e := range entries {
		data = append(data, e.entry())
	}
	out := obj{"object": "list", "data": data, "has_more": false, "first_id": nil, "last_id": nil}
	if n := len(entries); n > 0 {
		out["first_id"], out["last_id"] = entries[0].ID, entries[n-1].ID
	}
	return mustJSON(out)
}

// One is the body of GET /v1/models/{id}.
func One(e Entry) []byte { return mustJSON(e.entry()) }

func mustJSON(v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		panic("caps: encoding own types: " + err.Error())
	}
	return b
}
