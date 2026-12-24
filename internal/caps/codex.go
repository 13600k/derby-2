package caps

import "slices"

var effortHelp = map[string]string{
	"minimal": "Barely any reasoning", "low": "Quick, with light reasoning", "medium": "Balanced", "high": "Thorough reasoning for hard problems",
	"xhigh": "Extra depth for very hard problems", "max": "As much reasoning as the model allows",
}

// CodexCatalog is the model list in the shape the Codex CLI asks for. Fields
// follow ModelInfo in the Codex source. It leaves out base_instructions, because
// Codex would use them in place of its own.
func CodexCatalog(entries []Entry) []byte {
	models := []obj{}
	entries = slices.DeleteFunc(slices.Clone(entries), func(e Entry) bool { return e.Type != Language })
	for i, e := range entries {
		m := e.Merged
		levels, usual := []obj{}, any(nil)
		for _, l := range m.List("reasoning_efforts") {
			levels = append(levels, obj{"effort": l, "description": effortHelp[l]})
			if usual == nil || l == "medium" {
				usual = l
			}
		}
		in := []string{"text"}
		for _, k := range []string{"image", "audio"} {
			if slices.Contains(m.List("input_modalities"), k) {
				in = append(in, k)
			}
		}
		name := e.Name
		if name == "" {
			name = e.ID
		}
		info := obj{
			"slug": e.ID, "display_name": name, "description": e.Description, "supported_reasoning_levels": levels,
			// The current name of this shell is "unified_exec"; it still reads the
			// old one, and older versions only know the old one.
			"shell_type": "shell_command", "visibility": "list", "supported_in_api": true, "priority": i, "availability_nux": nil, "upgrade": nil,
			"supports_reasoning_summaries": m.Bool("reasoning"), "supports_reasoning_summary_parameter": m.Bool("reasoning"),
			"support_verbosity": slices.Contains(m.List("settings"), "verbosity"), "default_verbosity": nil, "apply_patch_tool_type": nil,
			"truncation_policy": obj{"mode": "tokens", "limit": 10000}, "supports_parallel_tool_calls": m.Bool("parallel_tool_calls"),
			"experimental_supported_tools": []string{}, "input_modalities": in, "effective_context_window_percent": 95,
		}
		if usual != nil {
			info["default_reasoning_level"] = usual
		}
		if n := m.Int("context_window"); n > 0 {
			info["context_window"], info["max_context_window"] = n, n
		}
		models = append(models, info)
	}
	return mustJSON(obj{"models": models})
}
