package route

import (
	"fmt"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
)

// newLlamas is two servers that share a folder for their caches.
func newLlamas(t *testing.T, f dialect.Format) *rig {
	g := newRig(t, f, f)
	folder := &fakellm.Folder{}
	for i := range g.fakes {
		g.fakes[i].Llama = &fakellm.Llama{Quant: "Q8_0", Build: "b1", Folder: folder}
		g.cfg.Endpoints[i].Kind, g.cfg.Endpoints[i].CacheGroup = "llamacpp", "shared"
	}
	t.Cleanup(g.e.Cache.Wait)
	return g
}

// turn is a conversation long enough to be worth moving.
func turn(f dialect.Format, who string, n int) string {
	long := strings.Repeat(who+" says a lot. ", 500)
	msgs := fmt.Sprintf(`{"role":"user","content":%q}`, long)
	for i := range n - 1 {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"Hello from a"},{"role":"user","content":"more %d"}`, i)
	}
	if f == dialect.Responses {
		return `{"model":"coder","stream":true,"input":[` + msgs + `]}`
	}
	return `{"model":"coder","max_tokens":100,"stream":true,"messages":[` + msgs + `]}`
}

func (g *rig) did() string { return g.fakes[0].Llama.Did() + "|" + g.fakes[1].Llama.Did() }

func TestCacheMoves(t *testing.T) {
	for _, f := range []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages} {
		t.Run(string(f), func(t *testing.T) {
			g := newLlamas(t, f)
			if r := g.send(f, turn(f, "ann", 1)); r.by() != "a" || r.Attempts[0].Cache != nil || g.did() != "|" {
				t.Fatalf("a first turn has nothing to move: %+v", r.Attempts)
			}
			if r := g.send(f, turn(f, "ann", 2)); r.by() != "a" || r.Reply.Usage.CacheRead == 0 || g.did() != "|" {
				t.Fatalf("a conversation that stays keeps its slot: %+v", r.Attempts)
			}
			g.fakes[0].Set("", fakellm.Overloaded) // busy, but alive
			r := g.send(f, turn(f, "ann", 3))
			if r.by() != "b" || r.Reply.Usage.CacheRead == 0 {
				t.Fatalf("the cache did not come along: %+v", r.Attempts)
			}
			if m := r.Attempts[len(r.Attempts)-1].Cache; m == nil || m.How != "moved" || m.Tokens < 1000 {
				t.Fatalf("the log must say so: %+v", m)
			}
			if did := g.did(); did != "save|restore" {
				t.Fatalf("%s", did)
			}
		})
	}
}

func TestCacheStaysWithItsKind(t *testing.T) {
	for name, change := range map[string]func(*rig){
		"another quantization": func(g *rig) { g.fakes[1].Llama.Quant = "Q4_K_M" },
		"another build":        func(g *rig) { g.fakes[1].Llama.Build = "b2" },
		"another group":        func(g *rig) { g.cfg.Endpoints[1].CacheGroup = "other" },
		"no build known":       func(g *rig) { g.fakes[0].Llama.Build, g.fakes[1].Llama.Build = "", "" },
	} {
		g := newLlamas(t, dialect.Chat)
		g.cfg.Endpoints[0].SaveEveryTurn = true
		change(g)
		g.send(dialect.Chat, turn(dialect.Chat, "ann", 1))
		g.e.Cache.Wait()
		g.fakes[0].Set("", fakellm.Overloaded)
		if r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2)); r.by() != "b" || r.Reply.Usage.CacheRead != 0 || strings.Contains(g.did(), "restore") {
			t.Errorf("%s: a cache was loaded that does not fit: %+v", name, r.Attempts)
		}
	}
}

func TestCrashedServer(t *testing.T) {
	for _, saved := range []bool{true, false} {
		g := newLlamas(t, dialect.Chat)
		g.cfg.Endpoints[0].SaveEveryTurn = saved
		g.send(dialect.Chat, turn(dialect.Chat, "ann", 1))
		g.e.Cache.Wait()
		g.fakes[0].Set("", fakellm.CutEarly)
		r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2))
		m := r.Attempts[len(r.Attempts)-1].Cache
		if r.by() != "b" || (m != nil && m.How == "restored") != saved || (r.Reply.Usage.CacheRead > 0) != saved {
			t.Errorf("saved %v: %+v, cache %+v", saved, r.Attempts, m)
		}
	}
	// The same server, restarted between turns.
	g := newLlamas(t, dialect.Chat)
	g.cfg.Endpoints[0].SaveEveryTurn = true
	g.send(dialect.Chat, turn(dialect.Chat, "ann", 1))
	g.e.Cache.Wait()
	g.fakes[0].Llama.Restart()
	if r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2)); r.by() != "a" || r.Reply.Usage.CacheRead == 0 {
		t.Errorf("a restarted server must load the copy: %+v", r.Attempts)
	}
}

func TestMoveNeverFailsARequest(t *testing.T) {
	for _, action := range []string{"save", "restore"} {
		g := newLlamas(t, dialect.Chat)
		g.fakes[0].Llama.Break, g.fakes[1].Llama.Break = action, action
		g.send(dialect.Chat, turn(dialect.Chat, "ann", 1))
		g.fakes[0].Set("", fakellm.Overloaded)
		if r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2)); r.Result.Err != nil || r.by() != "b" {
			t.Errorf("%s fails: %+v", action, r.Attempts)
		}
	}
	// Someone called the server directly, so the slot holds something else.
	g := newLlamas(t, dialect.Chat)
	g.send(dialect.Chat, turn(dialect.Chat, "ann", 1))
	g.fakes[0].Llama.Intrude(0, 90)
	g.fakes[0].Llama.Intrude(1, 90)
	g.fakes[0].Set("", fakellm.Overloaded)
	if r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2)); r.by() != "b" || g.did() != "save|" {
		t.Errorf("another conversation's cache must not be used: %+v", r.Attempts)
	}
}

func TestConversationsKeepApart(t *testing.T) {
	g := newLlamas(t, dialect.Chat)
	for _, who := range []string{"ann", "bob"} {
		g.send(dialect.Chat, turn(dialect.Chat, who, 1))
	}
	for _, who := range []string{"ann", "bob"} {
		if r := g.send(dialect.Chat, turn(dialect.Chat, who, 2)); r.Reply.Usage.CacheRead == 0 {
			t.Errorf("%s lost the slot", who)
		}
	}
	g.fakes[0].Set("", fakellm.Overloaded)
	for _, who := range []string{"ann", "bob"} {
		if r := g.send(dialect.Chat, turn(dialect.Chat, who, 3)); r.by() != "b" || r.Reply.Usage.CacheRead == 0 {
			t.Errorf("%s got the wrong cache: %+v", who, r.Attempts)
		}
	}
}

// TestSharedStore is for vLLM and SGLang, which reach the shared cache by
// themselves. The router only has to choose well, and say what came of it.
func TestSharedStore(t *testing.T) {
	for _, cached := range []bool{true, false} {
		g := newRig(t, dialect.Chat, dialect.Chat, dialect.Chat)
		for i := range g.cfg.Endpoints {
			g.cfg.Endpoints[i].Kind = "vllm"
		}
		g.cfg.Endpoints[0].CacheGroup, g.cfg.Endpoints[2].CacheGroup = "gpu", "gpu"
		body := turn(dialect.Chat, "ann", 1)
		if cached { // the store has it, so the third server finds it there
			j := g.job(dialect.Chat, body, nil)
			only := *g.model()
			only.Members = only.Members[2:]
			j.Model, j.Identity.Session = &only, "someone else"
			g.do(t.Context(), j)
		}
		g.send(dialect.Chat, body)
		g.fakes[0].Set("", fakellm.Overloaded)
		r := g.send(dialect.Chat, turn(dialect.Chat, "ann", 2))
		if r.by() != "c" {
			t.Fatalf("it should go to the server that shares the cache, not to %s", r.by())
		}
		if m := r.Attempts[len(r.Attempts)-1].Cache; (m != nil) != cached || cached && (m.How != "shared" || m.Tokens == 0) {
			t.Errorf("cached %v: %+v", cached, m)
		}
	}
}
