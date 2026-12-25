package fakellm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
)

// The rules that Claude has for its reasoning. A signature belongs to all that
// came before it, and between two pieces of reasoning none may be missing.

// before is what a signature covers: instructions, tools, and earlier messages
// without their reasoning and caching hints.
func before(in obj, messages []any) string {
	var strip func(v any) any
	strip = func(v any) any {
		switch v := v.(type) {
		case []any:
			out := []any{}
			for _, x := range v {
				if o, ok := x.(map[string]any); !ok || o["type"] != "thinking" && o["type"] != "redacted_thinking" {
					out = append(out, strip(x))
				}
			}
			return out
		case map[string]any:
			out := obj{}
			for k, x := range v {
				if k != "cache_control" {
					out[k] = strip(x)
				}
			}
			return out
		}
		return v
	}
	sum := sha256.Sum256(js([]any{strip(in["system"]), strip(in["tools"]), strip(messages)}))
	return hex.EncodeToString(sum[:8])
}

func (s *Server) sign(in obj, said []any, text string) string {
	l, _ := in["messages"].([]any)
	if len(said) > 0 {
		l = append(slices.Clone(l), obj{"role": "assistant", "content": said})
	}
	at := before(in, l)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signed == nil {
		s.signed = map[string]bool{}
	}
	s.signed[at] = true
	return signature(at, text)
}

func signature(at, text string) string {
	sum := sha256.Sum256([]byte(at + text))
	return "sig-" + hex.EncodeToString(sum[:8])
}

func (s *Server) signatures(in obj) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, _ := in["messages"].([]any)
	begun, missing := false, ""
	for i, m := range l {
		m, _ := m.(map[string]any)
		parts, _ := m["content"].([]any)
		if m["role"] != "assistant" {
			continue
		}
		var said []any
		thought := false
		for k, p := range parts {
			p, _ := p.(map[string]any)
			at := l[:i]
			if len(said) > 0 {
				at = append(slices.Clone(at), obj{"role": "assistant", "content": said})
			}
			if p["type"] != "thinking" {
				if s.signed[before(in, at)] && !thought && begun && missing == "" {
					missing = fmt.Sprintf("messages.%d.content.%d", i, k)
				}
				said, thought = append(said, p), false
				continue
			}
			wrong := fmt.Sprintf("messages.%d.content.%d", i, k)
			if missing != "" {
				wrong = missing
			} else if str(p["signature"]) == signature(before(in, at), str(p["thinking"])) {
				begun, thought = true, true
				continue
			}
			return wrong + ": Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \"drop_block\"."
		}
	}
	return ""
}

// DeepSeekRules want the reasoning of every earlier answer back when there are
// tools, unless thinking is off. takes says which text will do.
func DeepSeekRules(takes func(string) bool) Rule {
	return func(ms []map[string]any, in map[string]any) (int, string) {
		if t, _ := in["thinking"].(map[string]any); t["type"] == "disabled" || in["tools"] == nil {
			return 0, ""
		}
		for _, m := range ms {
			if r := str(m["reasoning_content"]); m["role"] == "assistant" && (r == "" || !takes(r)) {
				return 400, "The `reasoning_content` in the thinking mode must be passed back to the API."
			}
		}
		return 0, ""
	}
}
