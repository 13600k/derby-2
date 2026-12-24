package handoff

import (
	"errors"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
)

// FuzzShorten shortens whatever an agent may send. It may be refused, but what
// comes out has to fit, and its results have to keep their calls.
func FuzzShorten(f *testing.F) {
	for _, s := range []string{
		`{"model":"m","messages":[{"role":"user","content":"task"},{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"1","content":"a long result"},{"role":"assistant","content":"done"},{"role":"user","content":"more"}]}`,
		`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"task"},{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"f","input":{}},{"type":"tool_use","id":"2","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"2","content":"r"},{"type":"tool_result","tool_use_id":"9","content":"r"},{"type":"text","text":"</turn>"}]},{"role":"assistant","content":"a"},{"role":"user","content":"b"}]}`,
		`{"model":"m","input":[{"role":"user","content":"task"},{"type":"function_call","call_id":"1","name":"f","arguments":"{}"},{"role":"developer","content":"note"},{"type":"function_call_output","call_id":"1","output":"r"},{"role":"assistant","content":"a"},{"role":"user","content":"b"}]}`,
	} {
		f.Add([]byte(s), uint16(3000), uint16(40))
	}
	f.Fuzz(func(t *testing.T, body []byte, room, times uint16) {
		if dialect.CheckDepth(body, 200) != nil {
			return
		}
		for _, from := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
			r, err := dialect.For(from).DecodeRequest(body)
			if err != nil || len(r.Turns) == 0 {
				continue
			}
			// Make it long enough to need shortening.
			for once := r.Turns; len(r.Turns) < min(len(once)*int(times%64+1), 2000); {
				r.Turns = append(r.Turns[:len(r.Turns):len(r.Turns)], once...)
			}
			before := dialect.Size(r)
			s := NewSummaries()
			short, err := s.Plan("talk", r, int(room), 3.5)
			if err != nil {
				if short != nil {
					t.Fatal("a plan and an error")
				}
				continue
			}
			m := &model{t: t, most: int(room)}
			if err := short.Write(t.Context(), m.ask); err != nil && !errors.Is(err, ErrNoRoom) {
				t.Fatal(err)
			}
			out := short.Apply(r)
			if n := dialect.Size(out); n > int(room) || dialect.Size(r) != before {
				t.Fatalf("%s: %d characters do not fit into %d", from, n, room)
			}
			calls, gone := map[string]bool{}, map[string]bool{}
			for _, turn := range r.Turns[:short.Turns] {
				for _, b := range turn.Blocks {
					if b.Call != nil {
						gone[b.Call.ID] = true
					}
				}
			}
			for _, turn := range out.Turns {
				for _, b := range turn.Blocks {
					if b.Call != nil {
						calls[b.Call.ID] = true
					} else if b.Result != nil && gone[b.Result.ID] && !calls[b.Result.ID] {
						t.Fatalf("%s: the call of result %q is gone", from, b.Result.ID)
					}
				}
			}
		}
	})
}
