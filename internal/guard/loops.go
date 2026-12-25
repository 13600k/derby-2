// Package guard notices agents that go in circles and keeps keys within their
// limits.
package guard

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/13600k/derby-2/internal/dialect"
)

// Finding is a loop an agent is in right now.
type Finding struct {
	Kind  string `json:"kind"` // repeat or cycle
	Tool  string `json:"tool"`
	Count int    `json:"count"`
}

const (
	repeats  = 4 // the same call with the same result
	rounds   = 3 // times a short cycle of calls comes round
	maxCycle = 4
)

type step struct{ tool, call, result string }

// Loops looks at the calls made since a person last wrote something. The same
// call counts only when it also gave the same result, so waiting for a build to
// finish is not a loop.
func Loops(r *dialect.Request) *Finding {
	var steps []step
	at := map[string]int{}
	for _, t := range r.Turns {
		for _, b := range t.Blocks {
			switch {
			case b.Kind == dialect.KindToolCall:
				at[b.Call.ID] = len(steps)
				steps = append(steps, step{tool: b.Call.Name, call: b.Call.Name + "\x00" + b.Call.Args})
			case b.Kind == dialect.KindToolResult:
				if i, ok := at[b.Result.ID]; ok && i < len(steps) {
					steps[i].result = "=" + dialect.PlainText(b.Result.Blocks)
				}
			case t.Role == dialect.User && b.Kind == dialect.KindText && !results(t):
				steps = steps[:0]
				clear(at)
			}
		}
	}
	for len(steps) > 0 && steps[len(steps)-1].result == "" {
		steps = steps[:len(steps)-1] // still open
	}
	if len(steps) == 0 {
		return nil
	}
	last, n := steps[len(steps)-1], 0
	for _, s := range steps {
		if s == last {
			n++
		}
	}
	if n >= repeats {
		return &Finding{"repeat", last.tool, n}
	}
	for size := 2; size <= maxCycle; size++ {
		n := 1
		for end := len(steps) - size; end >= size && same(steps[end-size:end], steps[len(steps)-size:]); end -= size {
			n++
		}
		if n >= rounds {
			return &Finding{"cycle", last.tool, n}
		}
	}
	return nil
}

// results reports whether a turn carries tool results. Text next to them is
// usually a reminder added by the agent program, not a person.
func results(t dialect.Turn) bool {
	for _, b := range t.Blocks {
		if b.Kind == dialect.KindToolResult {
			return true
		}
	}
	return false
}

func same(a, b []step) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (f *Finding) String() string {
	if f.Kind == "cycle" {
		return fmt.Sprintf("the same short series of tool calls came round %d times with the same results, last %q", f.Count, f.Tool)
	}
	return fmt.Sprintf("the tool %q was called %d times with the same arguments and the same result", f.Tool, f.Count)
}

// Note is a hint for the model.
func (f *Finding) Note() string {
	return "Note from the router: " + f.String() + ". Repeating it will not help. Try a different approach, or say what is blocking you."
}

// Note adds a hint for the model at the very end of a request, so everything
// before it stays cached.
func Note(f dialect.Format, body []byte, find *Finding) ([]byte, error) {
	text := find.Note()
	key := "messages"
	if f == dialect.Responses {
		key = "input"
	}
	var top map[string]jsontext.Value
	lenient := jsontext.AllowInvalidUTF8(true)
	if err := json.Unmarshal(body, &top, lenient); err != nil {
		return nil, err
	}
	var items []jsontext.Value
	if err := json.Unmarshal(top[key], &items, lenient); err != nil || len(items) == 0 {
		return body, nil
	}
	add := func(v any) error {
		raw, err := json.Marshal(v)
		items = append(items, raw)
		return err
	}
	var err error
	switch f {
	case dialect.Responses:
		err = add(map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": text}}})
	case dialect.Chat:
		err = add(map[string]string{"role": "user", "content": text})
	default: // Messages wants turns to alternate, so the note joins the last one
		var last map[string]jsontext.Value
		var content []jsontext.Value
		if json.Unmarshal(items[len(items)-1], &last, lenient) != nil || !bytes.Equal(last["role"], []byte(`"user"`)) || json.Unmarshal(last["content"], &content, lenient) != nil {
			return body, nil
		}
		block, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		if last["content"], err = json.Marshal(append(content, block), lenient); err == nil {
			items[len(items)-1], err = json.Marshal(last, json.Deterministic(true), lenient)
		}
	}
	if err != nil {
		return nil, err
	}
	return dialect.EditTop(body, map[string]any{key: items}, nil)
}
