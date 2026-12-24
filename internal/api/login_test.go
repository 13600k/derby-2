package api

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/store"
)

const (
	login = "sk-ant-oat01-made-up-for-tests"
	// What Claude Code 2.1.358 sends, shortened.
	betas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14"
)

// plan stands in for api.anthropic.com. It knows people by their logins.
type plan struct {
	*fakellm.Server
	mu    sync.Mutex
	turn  map[string]string // login to "spent", "expired" or "busy"
	calls []*http.Request
}

const (
	spentBody   = `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit."},"request_id":"req_1"}`
	expiredBody = `{"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired."},"request_id":"req_2"}`
	busyBody    = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"},"request_id":"req_3"}`
)

func (p *plan) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.calls = append(p.calls, r.Clone(r.Context()))
	how := p.turn[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	p.mu.Unlock()
	fail := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	w.Header().Set("Set-Cookie", "tracker=1")
	switch how {
	case "spent":
		w.Header().Set("Retry-After", "9000")
		w.Header().Set("X-Should-Retry", "false")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "five_hour")
		w.Header().Set("Anthropic-Ratelimit-Unified-Reset", fmt.Sprint(time.Now().Add(150*time.Minute).Unix()))
		fail(429, spentBody)
	case "expired":
		fail(401, expiredBody)
	case "busy":
		fail(529, busyBody)
	default:
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		p.Server.ServeHTTP(w, r)
	}
}

func (p *plan) set(login, how string) { p.mu.Lock(); p.turn[login] = how; p.mu.Unlock() }
func (p *plan) count() int            { p.mu.Lock(); defer p.mu.Unlock(); return len(p.calls) }

// newPlanRig puts a Claude plan in front of the other members.
func newPlanRig(t *testing.T, others ...dialect.Format) (*rig, *plan) {
	t.Helper()
	g := newRig(t, others...)
	p := &plan{Server: fakellm.New(fakellm.Options{Name: "plan"}), turn: map[string]string{}}
	srv := httptest.NewServer(p)
	t.Cleanup(func() { p.Release(); srv.CloseClientConnections(); srv.Close() })
	g.s.Engine.Client.Anthropic = srv.URL + "/v1"
	g.edit(func(e *store.Edit) {
		e.Endpoints = append(e.Endpoints, store.Endpoint{ID: "plan", Name: "plan", Kind: store.ClaudeCode, BaseURL: store.ClaudeCodeURL, Formats: []dialect.Format{dialect.Messages}, Auth: store.AgentLogin, Enabled: true})
		o := caps.Set{}
		o.Put("context_window", 100000, caps.Override)
		e.Models[0].Members = append([]store.Member{{ID: "m-plan", EndpointID: "plan", Model: "coder", Enabled: true, Override: o}}, e.Models[0].Members...)
	})
	return g, p
}

// claude sends a request like Claude Code does.
func (g *rig) claude(login, body string, h ...string) (*http.Response, string) {
	g.t.Helper()
	return g.call("POST", "/v1/messages?beta=true", body, append([]string{"X-Derby2-Key", g.key, "Authorization", "Bearer " + login, "User-Agent", "claude-cli/2.1.358 (external, cli)",
		"Anthropic-Version", "2023-06-01", "Anthropic-Beta", betas, "Accept", "application/json", "Content-Type", "application/json"}, h...)...)
}

func served(res *http.Response) string { return res.Header.Get("X-Derby2-Member") }

func TestClaudeLoginPassesThroughUntouched(t *testing.T) {
	g, p := newPlanRig(t)
	body := ` { "model" : "coder", "future_field":{"b":1,"a":[2]},"stream":true,"max_tokens":100, "system":[{"type":"text","text":"x-anthropic-billing-header: 1"}],"messages":[{"role":"user","content":"Hi"}]} `
	res, got := g.claude(login, body, "X-Claude-Code-Session-Id", "s-1", "Anthropic-Something-New", "7", "X-Stainless-Os", "MacOS", "X-App", "cli",
		"Cookie", "c=1", "X-Forwarded-For", "9.9.9.9", "Tailscale-User-Login", "someone@example.com", "X-Derby2-Session", "mine", "X-Api-Key", "other")
	if res.StatusCode != 200 || served(res) != "plan" || !strings.Contains(got, "message_stop") {
		t.Fatalf("%d %v %s", res.StatusCode, res.Header, got)
	}
	if res.Header.Get("Anthropic-Ratelimit-Unified-Status") != "allowed" || res.Header.Get("Set-Cookie") != "" {
		t.Errorf("reply headers: %v", res.Header)
	}
	seen := p.Requests()[0]
	if string(seen.Body) != body {
		t.Errorf("the body was changed:\n%s\n%s", body, seen.Body)
	}
	if q := p.calls[0].URL.RawQuery; q != "beta=true" {
		t.Errorf("query %q", q)
	}
	for k, want := range map[string]string{"Authorization": "Bearer " + login, "Anthropic-Beta": betas, "Anthropic-Version": "2023-06-01", "Anthropic-Something-New": "7",
		"User-Agent": "claude-cli/2.1.358 (external, cli)", "X-Claude-Code-Session-Id": "s-1", "X-Stainless-Os": "MacOS", "X-App": "cli", "Accept": "application/json"} {
		if seen.Header.Get(k) != want {
			t.Errorf("%s: %q, not %q", k, seen.Header.Get(k), want)
		}
	}
	for k, v := range seen.Header {
		if strings.HasPrefix(k, "X-Derby2") || strings.HasPrefix(k, "Tailscale") || slices.Contains([]string{"Cookie", "X-Forwarded-For", "X-Api-Key"}, k) || strings.Contains(strings.Join(v, " "), g.key) {
			t.Errorf("Anthropic got %s: %v", k, v)
		}
	}
}

func TestClaudeLoginChangesOnlyWhatItMust(t *testing.T) {
	g, p := newPlanRig(t)
	g.edit(func(e *store.Edit) { e.Models[0].Members[0].Model = "claude-sonnet-5-6" })
	res, got := g.claude(login, `{"model":"coder","max_tokens":100,"odd":1.50,"messages":[{"role":"user","content":"Hi"}]}`)
	if res.StatusCode != 200 || !strings.Contains(got, `"type":"message"`) || res.Header.Get("Anthropic-Ratelimit-Unified-Status") != "allowed" {
		t.Fatalf("%d %v %s", res.StatusCode, res.Header, got)
	}
	if sent := string(p.Requests()[0].Body); sent != `{"model":"claude-sonnet-5-6","max_tokens":100,"odd":1.50,"messages":[{"role":"user","content":"Hi"}],"stream":true}` {
		t.Fatal(sent)
	}
}

func TestSpentPlanHandsOver(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	p.set(login, "spent")
	for i, tries := range []string{"2", "1"} { // then it is known to be spent
		res, got := g.claude(login, bodyFor(dialect.Messages, true))
		if res.StatusCode != 200 || served(res) != "a" || res.Header.Get("X-Derby2-Attempts") != tries || p.count() != 1 {
			t.Fatalf("%d: %d %v %s", i, res.StatusCode, res.Header, got)
		}
		if res.Header.Get("Anthropic-Ratelimit-Unified-Status") != "" {
			t.Error("the plan's limits were reported with another member's reply")
		}
	}
	for _, r := range g.fakes[0].Requests() {
		if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("Anthropic-Beta") != "claude-code-20250219,interleaved-thinking-2025-05-14" {
			t.Errorf("the other member got %v", r.Header)
		}
	}
	if st := g.s.Engine.State.Statuses(g.s.Store.Snapshot())["m-plan"]; st.State != "resting" || st.Class != dialect.Quota || st.ResetAt == nil {
		t.Errorf("%+v", st)
	}
	// Somebody else's plan has nothing to do with it.
	if res, _ := g.claude(login+"-2", bodyFor(dialect.Messages, true), "X-Derby2-Session", "2"); served(res) != "plan" {
		t.Error("another person's login has to pay for it")
	}
	if res, _ := g.claude(login, bodyFor(dialect.Messages, true), "X-Derby2-Session", "3"); served(res) != "a" || p.count() != 2 {
		t.Error("the spent login was forgotten")
	}
}

func TestPlanAloneSpeaksForItself(t *testing.T) {
	g, p := newPlanRig(t)
	for how, want := range map[string]struct {
		status int
		body   string
	}{"spent": {429, spentBody}, "busy": {529, busyBody}, "expired": {401, expiredBody}} {
		who := login + how
		p.set(who, how)
		for i := range 3 {
			before, start := p.count(), time.Now()
			res, got := g.claude(who, bodyFor(dialect.Messages, i%2 == 0))
			if res.StatusCode != want.status || got != want.body || p.count() != before+1 {
				t.Errorf("%s: %d %s, %d calls", how, res.StatusCode, got, p.count()-before)
			}
			if how == "spent" && (res.Header.Get("Retry-After") != "9000" || res.Header.Get("X-Should-Retry") != "false" || res.Header.Get("Anthropic-Ratelimit-Unified-Reset") == "") {
				t.Errorf("%s: %v", how, res.Header)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("%s: answered after %v", how, d)
			}
		}
		p.set(who, "")
		if res, _ := g.claude(who, bodyFor(dialect.Messages, true)); res.StatusCode != 200 {
			t.Errorf("%s: still refused afterwards", how)
		}
	}
}

func TestPlanSpeaksWhenNobodyElseCan(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	g.edit(func(e *store.Edit) { e.Models[0].HoldSeconds = 0 })
	g.fakes[0].Set("", fakellm.Quota)
	p.set(login, "spent")
	for range 2 {
		if res, got := g.claude(login, bodyFor(dialect.Messages, true)); res.StatusCode != 429 || got != spentBody {
			t.Fatalf("%d %s", res.StatusCode, got)
		}
	}
}

func TestExpiredLoginIsRenewed(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	p.set(login, "expired")
	if res, got := g.claude(login, bodyFor(dialect.Messages, true)); res.StatusCode != 401 || got != expiredBody {
		t.Fatalf("Claude Code does not learn that its login has expired: %d %s", res.StatusCode, got)
	}
	for range 2 {
		if res, got := g.claude(login, bodyFor(dialect.Messages, true)); res.StatusCode != 200 || served(res) != "a" {
			t.Fatalf("%d %s", res.StatusCode, got)
		}
	}
	if p.count() != 2 {
		t.Errorf("the refused login was sent %d times", p.count())
	}
	g.edit(func(e *store.Edit) { e.Models[0].Stickiness = store.NotSticky })
	if res, _ := g.claude(login+"-renewed", bodyFor(dialect.Messages, true)); served(res) != "plan" {
		t.Error("the renewed login is not used")
	}
}

func TestOnlyClaudeCodeUsesItsLogin(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	msgs := bodyFor(dialect.Messages, true)
	cases := map[string]func() (*http.Response, string){
		"another agent": func() (*http.Response, string) { return g.claude(login, msgs, "User-Agent", "my-agent/1.0") },
		"no login":      func() (*http.Response, string) { return g.claude(login, msgs, "Authorization", "") },
		"the key twice": func() (*http.Response, string) { return g.claude(g.key, msgs) },
		"no router key": func() (*http.Response, string) { return g.claude(g.key, msgs, "X-Derby2-Key", "") },
		"an API key": func() (*http.Response, string) {
			return g.claude("", msgs, "Authorization", "", "X-Api-Key", "sk-ant-api03-x")
		},
		"another format": func() (*http.Response, string) {
			return g.call("POST", "/v1/chat/completions", bodyFor(dialect.Chat, true), "X-Derby2-Key", g.key, "Authorization", "Bearer "+login, "User-Agent", "claude-cli/2.1.358")
		},
	}
	for name, call := range cases {
		if res, got := call(); res.StatusCode != 200 || served(res) != "a" {
			t.Errorf("%s: %d %s", name, res.StatusCode, got)
		}
	}
	if res, got := g.claude(login, msgs, "X-Derby2-Key", ""); res.StatusCode != 401 || !strings.Contains(got, "x-derby2-key") {
		t.Errorf("a login without the router's key: %d %s", res.StatusCode, got)
	}
	if res, _ := g.claude(login, msgs, "X-Derby2-Key", "d2_wrong"); res.StatusCode != 401 {
		t.Errorf("a wrong key: %d", res.StatusCode)
	}
	g.edit(func(e *store.Edit) { e.Models[0].Members = e.Models[0].Members[:1] })
	for name, call := range cases {
		if res, got := call(); res.StatusCode != 400 || !strings.Contains(got, "Claude Code") || !strings.Contains(got, "ANTHROPIC_AUTH_TOKEN") {
			t.Errorf("%s, without another member: %d %s", name, res.StatusCode, got)
		}
	}
	if p.count() != 0 {
		t.Errorf("Anthropic was called %d times", p.count())
	}
}

func TestRouterAddsNothingToAPlan(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	var sb strings.Builder
	sb.WriteString(`{"model":"coder","stream":true,"max_tokens":9,"messages":[{"role":"user","content":"Go"}`)
	for i := range 4 {
		fmt.Fprintf(&sb, `,{"role":"assistant","content":[{"type":"tool_use","id":"t%d","name":"ls","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":"x"}]}`, i, i)
	}
	body := sb.String() + "]}"
	g.edit(func(e *store.Edit) { e.Keys[0].Loop = store.LoopNote })
	if res, got := g.claude(login, body); served(res) != "plan" || string(p.Requests()[0].Body) != body {
		t.Fatalf("a note was added: %s", got)
	}
	p.set(login, "spent")
	if res, _ := g.claude(login, body, "X-Derby2-Session", "2"); served(res) != "a" || !strings.Contains(string(g.fakes[0].Requests()[0].Body), "Note from the router") {
		t.Fatal("the other member was not given the note")
	}
}

// A conversation longer than the plan's window goes to another member. The
// router never has the plan write a summary.
func TestPlanWritesNoSummaries(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	g.edit(func(e *store.Edit) {
		e.Models[0].Window = store.Largest
		e.Models[0].Members[0].Override.Put("context_window", 4000, caps.Override)
	})
	long := `{"model":"coder","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"Start"}`
	for i := range 20 {
		long += fmt.Sprintf(`,{"role":"assistant","content":"Step %d"},{"role":"user","content":"%s"}`, i, strings.Repeat("word ", 400))
	}
	long += "]}"
	if res, got := g.claude(login, long); served(res) != "a" {
		t.Fatalf("%d %s", res.StatusCode, got)
	}
	g.fakes[0].Set("", fakellm.Broken)
	g.edit(func(e *store.Edit) { e.Models[0].HoldSeconds = 0 })
	if res, got := g.claude(login, long); res.StatusCode != 400 || !strings.Contains(got, "too long") {
		t.Fatalf("%d %s", res.StatusCode, got)
	}
	if p.count() != 0 {
		t.Errorf("the plan got %d requests", p.count())
	}
}

func TestPlanGetsNoForeignReasoning(t *testing.T) {
	g, p := newPlanRig(t, dialect.Chat)
	p.set(login, "spent")
	g.edit(func(e *store.Edit) { e.Models[0].Members[1].Model = "think"; e.Models[0].Stickiness = store.NotSticky })
	_, got := g.claude(login, `{"model":"coder","max_tokens":100,"messages":[{"role":"user","content":"Hi"}]}`)
	var reply struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(got), &reply); err != nil || len(reply.Content) < 2 || reply.Content[0]["type"] != "thinking" {
		t.Fatalf("%v %s", err, got)
	}
	p.set(login, "")
	g.s.Engine.State.Clear("plan")
	said, _ := json.Marshal(reply.Content)
	res, got := g.claude(login, `{"model":"coder","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":`+string(said)+`},{"role":"user","content":"And now?"}]}`)
	if served(res) != "plan" {
		t.Fatalf("%d %s", res.StatusCode, got)
	}
	if sent := string(p.Requests()[0].Body); strings.Contains(sent, "thinking") || !strings.Contains(sent, "And now?") {
		t.Error(sent)
	}
}

func TestLoginLeavesNoTrace(t *testing.T) {
	g, p := newPlanRig(t, dialect.Messages)
	g.edit(func(e *store.Edit) { e.Keys[0].LogPrompt = true })
	p.set(login, "expired")
	_, first := g.claude(login, bodyFor(dialect.Messages, true))
	_, second := g.claude(login, bodyFor(dialect.Messages, true))
	p.set(login, "spent")
	g.s.Engine.State.Clear("plan")
	_, third := g.claude(login, bodyFor(dialect.Messages, true))
	g.finish()
	l, err := g.s.Recorder.List(obs.Filter{})
	if err != nil || len(l) != 3 {
		t.Fatalf("%v, %d records", err, len(l))
	}
	records, _ := json.Marshal(l)
	state, _ := json.Marshal(g.s.Engine.State.Export())
	config, _ := json.Marshal(g.s.Store.Snapshot())
	prompt, _ := g.s.Recorder.Prompt(l[0].ID)
	for name, text := range map[string]string{"replies": first + second + third, "log": g.log.String(), "records": string(records), "saved state": string(state), "settings": string(config), "logged prompt": string(prompt)} {
		if strings.Contains(text, login) || strings.Contains(text, g.key) {
			t.Errorf("the login or the key is in the %s", name)
		}
	}
	if strings.Contains(string(state), "quota") {
		t.Error("the saved state knows about a person's login")
	}
}

func TestCountTokensWithAPlan(t *testing.T) {
	g, p := newPlanRig(t)
	body := `{"model":"coder","odd":1.50,"messages":[{"role":"user","content":"Hi"}]}`
	res, got := g.call("POST", "/v1/messages/count_tokens?beta=true", body, "X-Derby2-Key", g.key, "Authorization", "Bearer "+login, "User-Agent", "claude-cli/2.1.358", "Anthropic-Beta", betas)
	if res.StatusCode != 200 || !strings.Contains(got, "input_tokens") || p.count() != 1 {
		t.Fatalf("%d %s", res.StatusCode, got)
	}
	if c := p.calls[0]; c.Header.Get("Authorization") != "Bearer "+login || c.Header.Get("Anthropic-Beta") != betas || c.URL.RequestURI() != "/v1/messages/count_tokens?beta=true" || c.ContentLength != int64(len(body)) {
		t.Errorf("%s %v", c.URL, c.Header)
	}
}
