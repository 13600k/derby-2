package dialect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"strconv"
	"strings"
)

const maxToolName = 64

func shortHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p))))
		h.Write([]byte{':'})
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func plainName(s string) bool {
	for _, c := range []byte(s) {
		if !(c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return s != ""
}

// wireName flattens a tool name into what every provider accepts.
func wireName(namespace, name string) string {
	full := name
	if namespace != "" && namespace != "functions" {
		full = namespace + "__" + name
	}
	if plainName(full) && len(full) <= maxToolName {
		return full
	}
	safe := []byte(full)
	for i, c := range safe {
		if !plainName(string(c)) {
			safe[i] = '_'
		}
	}
	if len(safe) > maxToolName-9 {
		safe = safe[:maxToolName-9]
	}
	return string(safe) + "_" + shortHash(full)[:8]
}

// wireID makes a tool call ID safe for every provider. It depends only on the
// ID, so a call and its result always agree.
func wireID(id string) string {
	if plainName(id) && len(id) <= 64 {
		return id
	}
	return "call_" + shortHash(id)
}

// wireID is the ID in the form that the member takes.
func (o EncodeOptions) wireID(id string) string {
	switch {
	case !(len(id) == 9 && plainName(id) && !strings.ContainsAny(id, "_-")) && !o.accepts("tool_ids"):
		const letters = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
		sum := sha256.Sum256([]byte(id))
		short := sum[:9]
		for i, c := range short {
			short[i] = letters[int(c)%len(letters)]
		}
		return string(short)
	case !(len(id) <= 40 && plainName(id)) && !o.accepts("tool_ids.plain"):
		return "call_" + shortHash(id)
	}
	return wireID(id)
}

// RenameIDs gives the tool calls in a request the IDs that the member takes. It
// leaves messages without one as they were.
func RenameIDs(f Format, body []byte, o EncodeOptions) ([]byte, error) {
	key := "messages"
	if f == Responses {
		key = "input"
	}
	var w map[string]jsontext.Value
	if err := unmarshal(body, &w); err != nil || w[key].Kind() != '[' {
		return body, err
	}
	items, _, err := o.renameIn(w[key], false)
	if err != nil {
		return nil, err
	}
	return EditTop(body, map[string]any{key: items}, nil)
}

func (o EncodeOptions) renameIn(list jsontext.Value, calls bool) (jsontext.Value, bool, error) {
	var items []jsontext.Value
	if err := unmarshal(list, &items); err != nil {
		return nil, false, err
	}
	any := false
	for i, raw := range items {
		if raw.Kind() != '{' {
			continue
		}
		var m map[string]jsontext.Value
		if err := unmarshal(raw, &m); err != nil {
			return nil, false, err
		}
		changed := false
		names := []string{"tool_call_id", "tool_use_id", "call_id"}
		if calls || string(m["type"]) == `"tool_use"` {
			names = append(names, "id")
		}
		for _, k := range names {
			var id string
			if m[k].Kind() != '"' || unmarshal(m[k], &id) != nil {
				continue
			}
			if own := o.wireID(id); own != id {
				m[k], changed = marshal(own), true
			}
		}
		for _, k := range []string{"tool_calls", "content"} {
			if m[k].Kind() != '[' {
				continue
			}
			inner, did, err := o.renameIn(m[k], k == "tool_calls")
			if err != nil {
				return nil, false, err
			}
			if did {
				m[k], changed = inner, true
			}
		}
		if changed {
			items[i], any = marshal(m), true
		}
	}
	return marshal(items), any, nil
}

// toolNames maps flattened names back to the agent's own tools.
type toolNames map[string]*Tool

func newToolNames(tools []Tool) toolNames {
	m := toolNames{}
	for i := range tools {
		m[wireName(tools[i].Namespace, tools[i].Name)] = &tools[i]
	}
	return m
}

// repairIDs gives every tool call in the history a unique ID and matches results
// to calls. The outcome depends only on the turns so far.
func repairIDs(turns []Turn) {
	used := map[string]bool{}
	current := map[string]string{} // the agent's ID -> ID in use
	var waiting []string           // calls without a result yet, oldest first
	n := 0
	for t := range turns {
		for i := range turns[t].Blocks {
			b := &turns[t].Blocks[i]
			switch b.Kind {
			case KindToolCall:
				given := b.Call.ID
				id := given
				if id == "" {
					id = "call_" + shortHash(strconv.Itoa(n), b.Call.Name, b.Call.Args)
				}
				n++
				for base, k := id, 2; used[id]; k++ {
					id = base + "_" + strconv.Itoa(k)
				}
				used[id] = true
				b.Call.ID = id
				if given != "" {
					current[given] = id
				}
				waiting = append(waiting, id)
			case KindToolResult:
				id, known := current[b.Result.ID]
				if !known && b.Result.ID == "" && len(waiting) > 0 {
					id, known = waiting[0], true
				}
				if known {
					b.Result.ID = id
				}
				for k, w := range waiting {
					if w == b.Result.ID {
						waiting = append(waiting[:k:k], waiting[k+1:]...)
						break
					}
				}
			}
		}
	}
	// Results name their tool only in some formats; fill it in for the others.
	names := map[string]string{}
	for _, t := range turns {
		for _, b := range t.Blocks {
			if b.Kind == KindToolCall {
				names[b.Call.ID] = wireName(b.Call.Namespace, b.Call.Name)
			}
			if b.Kind == KindToolResult {
				b.Result.Name = names[b.Result.ID]
			}
		}
	}
}

// freeformSchema describes a freeform tool to members without support for them.
var freeformSchema = jsontext.Value(`{"type":"object","properties":{"input":{"type":"string","description":"The tool's input, exactly as it should receive it."}},"required":["input"],"additionalProperties":false}`)

func freeformArgs(text string) string { return string(marshal(obj{"input": text})) }

func freeformText(args string) string {
	var v struct {
		Input *string `json:"input"`
	}
	if unmarshal([]byte(args), &v) != nil || v.Input == nil {
		return args
	}
	return *v.Input
}

// describe returns a tool's description, with the grammar of a freeform tool
// spelled out for members that cannot enforce it.
func (t *Tool) describe() string {
	if !t.Freeform || isNull(t.Grammar) {
		return t.Description
	}
	var g struct {
		Syntax     string `json:"syntax"`
		Definition string `json:"definition"`
	}
	if unmarshal(t.Grammar, &g) != nil || g.Definition == "" {
		return t.Description
	}
	return strings.TrimSpace(t.Description + "\n\nThe input must follow this " + g.Syntax + " grammar:\n" + g.Definition)
}
