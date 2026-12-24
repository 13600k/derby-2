package caps

import (
	"encoding/json/v2"
	"fmt"
	"strings"
)

// Directory is the public models.dev list, reduced to what the router uses.
type Directory struct {
	// Providers maps provider ID to model ID to facts.
	Providers map[string]map[string]Set `json:"providers"`
}

type devModel struct {
	ID               string `json:"id"`
	Attachment       bool   `json:"attachment"`
	Reasoning        bool   `json:"reasoning"`
	ToolCall         bool   `json:"tool_call"`
	StructuredOutput *bool  `json:"structured_output"`
	Temperature      *bool  `json:"temperature"`
	Knowledge        string `json:"knowledge"`
	ReasoningOptions []struct {
		Type   string `json:"type"`
		Values []any  `json:"values"`
	} `json:"reasoning_options"`
	Modalities struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Cost *struct {
		Input      *float64 `json:"input"`
		Output     *float64 `json:"output"`
		CacheRead  *float64 `json:"cache_read"`
		CacheWrite *float64 `json:"cache_write"`
	} `json:"cost"`
}

// ParseDirectory reads models.dev's api.json. Entries that do not parse are
// skipped, so one bad row does not lose the rest.
func ParseDirectory(body []byte) (*Directory, error) {
	var raw map[string]struct {
		Models map[string]devModel `json:"models"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("reading the models.dev list: %w", err)
	}
	d := &Directory{Providers: map[string]map[string]Set{}}
	for id, p := range raw {
		models := map[string]Set{}
		for mid, m := range p.Models {
			models[mid] = m.set()
		}
		d.Providers[id] = models
	}
	return d, nil
}

func (m devModel) set() Set {
	s := Set{}
	s.Put("context_window", m.Limit.Context, Catalog)
	s.Put("max_output_tokens", m.Limit.Output, Catalog)
	if len(m.Modalities.Input) > 0 {
		s.Put("input_modalities", m.Modalities.Input, Catalog)
	}
	if len(m.Modalities.Output) > 0 {
		s.Put("output_modalities", m.Modalities.Output, Catalog)
	}
	s.Put("tools", m.ToolCall, Catalog)
	s.Put("reasoning", m.Reasoning, Catalog)
	if m.StructuredOutput != nil {
		s.Put("structured_output", *m.StructuredOutput, Catalog)
	}
	if m.Temperature != nil {
		s.Put("sampling", *m.Temperature, Catalog)
	}
	for _, o := range m.ReasoningOptions {
		if o.Type == "effort" {
			s.Put("reasoning_efforts", o.Values, Catalog)
		}
	}
	if c := m.Cost; c != nil {
		for key, v := range map[string]*float64{"price_input": c.Input, "price_output": c.Output, "price_cache_read": c.CacheRead, "price_cache_write": c.CacheWrite} {
			if v != nil {
				s.Put(key, *v, Catalog)
			}
		}
		if c.CacheRead != nil {
			s.Put("prompt_cache", true, Catalog)
		}
	}
	s.Put("knowledge", m.Knowledge, Catalog)
	return s
}

// Find returns a provider's facts about a model. Dated versions such as
// "claude-x-20260101" fall back to the undated entry.
func (d *Directory) Find(provider, model string) Set {
	if d == nil {
		return nil
	}
	models := d.Providers[provider]
	if s, ok := models[model]; ok {
		return s
	}
	if i := strings.LastIndexByte(model, '-'); i > 0 && len(model)-i == 9 && strings.Trim(model[i+1:], "0123456789") == "" {
		return models[model[:i]]
	}
	return nil
}
