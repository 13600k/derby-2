package guard

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// history writes a Messages conversation from "tool:args=result" steps.
func history(steps ...string) string {
	var sb strings.Builder
	sb.WriteString(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"Go"}`)
	for i, s := range steps {
		if s == "person" {
			sb.WriteString(`,{"role":"assistant","content":"ok"},{"role":"user","content":"Again please"}`)
			continue
		}
		call, result, _ := strings.Cut(s, "=")
		tool, arg, _ := strings.Cut(call, ":")
		fmt.Fprintf(&sb, `,{"role":"assistant","content":[{"type":"tool_use","id":"t%d","name":%q,"input":{"x":%q}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":%q}]}`, i, tool, arg, i, result)
	}
	return sb.String() + `]}`
}

func TestLoops(t *testing.T) {
	for name, c := range map[string]struct {
		steps []string
		want  string
	}{
		"three is fine":        {[]string{"ls:a=x", "ls:a=x", "ls:a=x"}, ""},
		"four is a loop":       {[]string{"ls:a=x", "ls:a=x", "ls:a=x", "ls:a=x"}, "repeat ls 4"},
		"with others between":  {[]string{"ls:a=x", "cat:b=y", "ls:a=x", "ls:a=x", "cat:c=z", "ls:a=x"}, "repeat ls 4"},
		"changing results":     {[]string{"ps:a=1", "ps:a=2", "ps:a=3", "ps:a=4", "ps:a=5"}, ""},
		"changing arguments":   {[]string{"ls:a=x", "ls:b=x", "ls:c=x", "ls:d=x"}, ""},
		"over already":         {[]string{"ls:a=x", "ls:a=x", "ls:a=x", "ls:a=x", "cat:b=y"}, ""},
		"cycle":                {[]string{"a:1=x", "b:2=y", "a:1=x", "b:2=y", "a:1=x", "b:2=y"}, "cycle b 3"},
		"two rounds are fine":  {[]string{"a:1=x", "b:2=y", "a:1=x", "b:2=y"}, ""},
		"a person asked again": {[]string{"ls:a=x", "ls:a=x", "person", "ls:a=x", "ls:a=x"}, ""},
	} {
		r, err := dialect.For(dialect.Messages).DecodeRequest([]byte(history(c.steps...)))
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if f := Loops(r); f != nil {
			got = fmt.Sprint(f.Kind, " ", f.Tool, " ", f.Count)
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestNoteOnlyTouchesTheEnd(t *testing.T) {
	f := &Finding{"repeat", "ls", 4}
	chat := `{"model":"m","messages":[{"role":"user","content":"Go"},{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"ls","arguments":"{}"}}]},{"role":"tool","tool_call_id":"1","content":"x"}]}`
	resp := `{"model":"m","input":[{"role":"user","content":"Go"},{"type":"function_call","call_id":"1","name":"ls","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"x"}]}`
	for format, body := range map[dialect.Format]string{dialect.Messages: history("ls:a=x"), dialect.Chat: chat, dialect.Responses: resp} {
		out, err := Note(format, []byte(body), f)
		if err != nil {
			t.Fatal(err)
		}
		same := body[:len(body)-6]
		if format == dialect.Messages {
			same = body[:strings.LastIndex(body, `{"role"`)]
		}
		if !bytes.HasPrefix(out, []byte(same)) || !bytes.Contains(out, []byte("Note from the router")) {
			t.Errorf("%s:\n%s\n%s", format, body, out)
		}
		r, err := dialect.For(format).DecodeRequest(out)
		if err != nil {
			t.Fatal(err)
		}
		last := r.Turns[len(r.Turns)-1]
		if last.Role != dialect.User || !strings.Contains(dialect.PlainText(last.Blocks), "4 times") {
			t.Errorf("%s: %+v", format, last)
		}
	}
}

func TestLimits(t *testing.T) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	fresh := func(lim store.Limits) (*Limiter, *store.APIKey) {
		l := NewLimiter()
		l.now = func() time.Time { return now }
		return l, &store.APIKey{ID: "k", Limits: lim}
	}
	ok := func(l *Limiter, k *store.APIKey, s string) bool {
		rel, err := l.Admit(k, s)
		if err == nil {
			rel()
		}
		return err == nil
	}

	l, k := fresh(store.Limits{})
	for range 1000 {
		if !ok(l, k, "s") {
			t.Fatal("a key without limits was limited")
		}
	}

	l, k = fresh(store.Limits{RequestsPerMin: 2})
	if !ok(l, k, "a") || !ok(l, k, "b") || ok(l, k, "c") {
		t.Fatal("requests per minute")
	}
	now = now.Add(61 * time.Second)
	if !ok(l, k, "c") {
		t.Fatal("the minute never ended")
	}

	l, k = fresh(store.Limits{SpendPerDay: 1, SpendPerTalk: 0.5})
	ok(l, k, "a")
	l.Spend("k", "a", 0.6, 10)
	if ok(l, k, "a") || !ok(l, k, "b") {
		t.Fatal("spend per session")
	}
	l.Spend("k", "b", 0.45, 10)
	if _, err := l.Admit(k, "c"); err == nil || err.HTTPStatus() != 429 || err.RetryAfter > time.Hour || *err.ShouldRetry {
		t.Fatalf("spend per day: %+v", err)
	}
	now = now.Add(time.Hour)
	if !ok(l, k, "c") {
		t.Fatal("the day never ended")
	}

	l, k = fresh(store.Limits{Conversations: 2})
	ok(l, k, "a")
	ok(l, k, "b")
	if ok(l, k, "c") || !ok(l, k, "a") {
		t.Fatal("simultaneous conversations")
	}
	now = now.Add(6 * time.Minute)
	if !ok(l, k, "c") {
		t.Fatal("idle conversations still count")
	}

	l, k = fresh(store.Limits{RequestsPerTalk: 1})
	if !ok(l, k, "a") || ok(l, k, "a") || !ok(l, k, "b") {
		t.Fatal("requests per session")
	}
}
