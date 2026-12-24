package session

import (
	"net/http"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
)

func request(t *testing.T, body string) *dialect.Request {
	t.Helper()
	r, err := dialect.For(dialect.Messages).DecodeRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const (
	turn1  = `{"model":"coder","max_tokens":9,"system":"Be good","messages":[{"role":"user","content":"Fix the bug"}]}`
	turn2  = `{"model":"coder","max_tokens":9,"system":[{"type":"text","text":"Be good","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Fix the bug","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"s"},{"type":"text","text":"Done"}]},{"role":"user","content":"Thanks"}]}`
	turn3  = `{"model":"coder","max_tokens":9,"system":"Be good","messages":[{"role":"user","content":"Fix the bug"},{"role":"assistant","content":"Done"},{"role":"user","content":"Thanks"},{"role":"assistant","content":"Sure"},{"role":"user","content":"Bye"}]}`
	strays = `{"model":"coder","max_tokens":9,"system":"Be good","messages":[{"role":"user","content":"Write a poem"}]}`
)

func TestFollowsAConversationWithoutAnID(t *testing.T) {
	x, h := NewIndex(), http.Header{}
	a := x.Identify(h, "k1", request(t, turn1))
	b := x.Identify(h, "k1", request(t, turn2))
	c := x.Identify(h, "k1", request(t, turn3))
	if a.Session == "" || a.Session != b.Session || b.Session != c.Session {
		t.Fatalf("%v %v %v", a, b, c)
	}
	if o := x.Identify(h, "k1", request(t, strays)); o.Session == a.Session || o.Prefix != a.Prefix {
		t.Fatalf("another conversation: %v", o)
	}
	if o := x.Identify(h, "k2", request(t, turn2)); o.Session == a.Session {
		t.Fatal("two keys share a conversation")
	}
	y := NewIndex()
	y.Import(x.Export())
	if d := y.Identify(h, "k1", request(t, turn3)); d.Session != a.Session {
		t.Fatal("the conversation was forgotten over a restart")
	}
}

func TestClientsThatSayWhoTheyAre(t *testing.T) {
	x := NewIndex()
	r := request(t, turn1)
	h := http.Header{}
	h.Set("X-Claude-Code-Session-Id", "abc-123")
	h.Set("User-Agent", "claude-cli/3.1 (external, cli)")
	main := x.Identify(h, "k1", r)
	h.Set("X-Claude-Code-Agent-Id", "sub-1")
	h.Set("X-Claude-Code-Parent-Agent-Id", "abc")
	sub := x.Identify(h, "k1", r)
	if main.Session != sub.Session || main.Key() == sub.Key() || !main.Main() || sub.Main() || main.Client != "claude-cli" {
		t.Fatalf("%+v %+v", main, sub)
	}
	if other := x.Identify(h, "k2", r); other.Session == sub.Session {
		t.Fatal("another key can name this key's session")
	}
	h.Set("X-Derby2-Session", "a\r\nb<script>")
	if odd := x.Identify(h, "k1", r); len(odd.Session) > 60 || http.CanonicalHeaderKey(odd.Session) == "" {
		t.Fatalf("%q", odd.Session)
	}
}
