package fakellm

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Rule looks at a Chat request and refuses it with a status and a message, or
// takes it with status 0. In the other formats, servers turn the request into a
// Chat request first, which chatOf does here.
type Rule func(messages []map[string]any, in map[string]any) (status int, message string)

func (s *Server) breaks(w http.ResponseWriter, format string, in obj) bool {
	if s.Rule == nil {
		return false
	}
	status, msg := s.Rule(chatOf(format, in), in)
	if status == 0 {
		return false
	}
	switch {
	case status == 422: // a field that is not known, and what it held
		var loc []any
		for _, p := range strings.Split(msg, ".") {
			loc = append(loc, p)
		}
		reply(w, status, obj{"detail": []obj{{"type": "extra_forbidden", "loc": loc, "msg": "Extra inputs are not permitted", "input": "a secret of the user"}}})
	case format == messages:
		reply(w, status, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": msg}})
	case s.Bare: // the way Mistral writes errors
		reply(w, status, obj{"object": "error", "message": msg, "type": "invalid_request_message_order", "param": nil, "code": "3230"})
	default:
		reply(w, status, obj{"error": obj{"code": status, "message": msg, "type": "invalid_request_error"}})
	}
	return true
}

func objects(v any) (out []map[string]any) {
	l, _ := v.([]any)
	for _, x := range l {
		if o, ok := x.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

// chatOf turns a request into Chat messages, roughly like vLLM and llama.cpp do.
func chatOf(format string, in obj) (out []map[string]any) {
	call := func(id, name any) {
		c := obj{"id": id, "function": obj{"name": name}}
		if n := len(out); n > 0 && out[n-1]["role"] == "assistant" {
			l, _ := out[n-1]["tool_calls"].([]any)
			out[n-1]["tool_calls"] = append(l, c)
			return
		}
		out = append(out, obj{"role": "assistant", "content": nil, "tool_calls": []any{c}})
	}
	switch format {
	case chat:
		return objects(in["messages"])
	case messages:
		if in["system"] != nil {
			out = append(out, obj{"role": "system", "content": in["system"]})
		}
		for _, m := range objects(in["messages"]) {
			parts := objects(m["content"])
			if parts == nil {
				out = append(out, m)
			}
			var text []any
			for _, p := range parts {
				switch p["type"] {
				case "tool_use":
					if text != nil {
						out, text = append(out, obj{"role": m["role"], "content": text}), nil
					}
					call(p["id"], p["name"])
				case "tool_result":
					out = append(out, obj{"role": "tool", "tool_call_id": p["tool_use_id"], "content": p["content"]})
				default:
					text = append(text, p)
				}
			}
			if text != nil {
				out = append(out, obj{"role": m["role"], "content": text})
			}
		}
	case responses:
		if in["instructions"] != nil {
			out = append(out, obj{"role": "system", "content": in["instructions"]})
		}
		if t, ok := in["input"].(string); ok {
			return append(out, obj{"role": "user", "content": t})
		}
		for _, m := range objects(in["input"]) {
			switch m["type"] {
			case "function_call":
				call(m["call_id"], m["name"])
			case "function_call_output":
				out = append(out, obj{"role": "tool", "tool_call_id": m["call_id"], "content": m["output"]})
			case "reasoning":
			default:
				role := m["role"]
				if role == "developer" {
					role = "system"
				}
				out = append(out, obj{"role": role, "content": m["content"]})
			}
		}
	}
	return out
}

var nine = regexp.MustCompile(`^[a-zA-Z0-9]{9}$`)

// MistralRules are those of Mistral's API and of servers that use its
// tokenizer, in their words.
func MistralRules(ms []map[string]any, _ map[string]any) (int, string) {
	last, calls := "", map[string]bool{}
	for i, m := range ms {
		role := str(m["role"])
		for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
			if _, ok := m[k]; ok {
				return 422, fmt.Sprintf("body.messages.%d.%s.%s", i, role, k)
			}
		}
		if last == "tool" && role != "tool" && role != "assistant" {
			return 400, "Unexpected role '" + role + "' after role 'tool'"
		}
		if last == "assistant" && role == "system" {
			return 400, "Unexpected role 'system' after role 'assistant'"
		}
		for _, c := range objects(m["tool_calls"]) {
			id := str(c["id"])
			if !nine.MatchString(id) {
				return 400, "Tool call id was " + id + " but must be a-z, A-Z, 0-9, with a length of 9."
			}
			calls[id] = true
		}
		if id := str(m["tool_call_id"]); role == "tool" && !calls[id] {
			return 400, "Unexpected tool call id " + id + " in tool results"
		}
		last = role
	}
	if last == "assistant" {
		return 400, "Expected last role User or Tool (or Assistant with prefix True) for serving but got assistant"
	}
	return 0, ""
}

// SystemFirst is the rule in the templates of newer Qwen models. Servers pass
// the template's error on, llama.cpp often with a 500.
func SystemFirst(status int) Rule {
	return func(ms []map[string]any, _ map[string]any) (int, string) {
		for i, m := range ms {
			if i > 0 && m["role"] == "system" {
				return status, "\n------------\nWhile executing CallExpression at line 85, column 32 in source:\n...first %}↵            {{- raise_exception('System message must be at the beginnin...\n                                           ^\nError: Jinja Exception: System message must be at the beginning."
			}
		}
		return 0, ""
	}
}

// Alternate is the rule in the templates of Gemma and older Mistral models.
func Alternate(ms []map[string]any, _ map[string]any) (int, string) {
	want := "user"
	for i, m := range ms {
		role := str(m["role"])
		if role == "system" {
			if i > 0 {
				return 400, "Conversation roles must alternate user/assistant/user/assistant/..."
			}
			continue
		}
		if role == "tool" || m["tool_calls"] != nil {
			continue
		}
		if role != want {
			return 400, "Conversation roles must alternate user/assistant/user/assistant/..."
		}
		want = map[string]string{"user": "assistant", "assistant": "user"}[want]
	}
	return 0, ""
}

// PlainIDs is Claude's rule for tool call IDs. OpenAI's Chat API also has a
// longest length, as in ShortIDs.
func PlainIDs(ms []map[string]any, _ map[string]any) (int, string) {
	for i, m := range ms {
		for _, c := range objects(m["tool_calls"]) {
			if !plain.MatchString(str(c["id"])) {
				return 400, fmt.Sprintf("messages.%d.content.0.tool_use.id: String should match pattern '^[a-zA-Z0-9_-]+$'", i)
			}
		}
	}
	return 0, ""
}

var plain = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func ShortIDs(ms []map[string]any, _ map[string]any) (int, string) {
	for i, m := range ms {
		for k, c := range objects(m["tool_calls"]) {
			if n := len(str(c["id"])); n > 40 {
				return 400, fmt.Sprintf("Invalid 'messages[%d].tool_calls[%d].id': string too long. Expected a string with maximum length 40, but got a string with length %d instead.", i, k, n)
			}
		}
	}
	return 0, ""
}

// Stubborn refuses everything, like a template that is broken.
func Stubborn([]map[string]any, map[string]any) (int, string) {
	return 500, "Unable to generate parser for this template. Automatic parser generation failed: \n------------\nWhile executing FilterExpression at line 120"
}
