package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

const secret = "sk-provider-secret-1234"

type rig struct {
	stop   func() // following videos
	t      *testing.T
	s      *Server
	url    string
	key    string
	keyID  string
	fakes  []*fakellm.Server
	log    *bytes.Buffer
	finish func()
}

type lockedWriter struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func newRig(t *testing.T, formats ...dialect.Format) *rig {
	t.Helper()
	g := &rig{t: t, log: &bytes.Buffer{}}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{b: g.log}, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	st, err := store.Open(t.TempDir(), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	g.s = &Server{Store: st, Index: session.NewIndex(), Limiter: guard.NewLimiter(), Recorder: obs.NewRecorder(st, "test"), Version: "test",
		Engine: route.NewEngine(upstream.NewClient("test", st.Secret), upstream.NewFetcher(), dialect.NewSealer(st.Box.Derive("reasoning")))}
	g.s.Engine.Client.Anthropic = "http://127.0.0.1:1/v1" // no test may reach the real one
	g.s.Recall = session.NewRecall(g.s.Engine.Sealer)
	st.OnChange(g.s.Enforce)
	model := store.LogicalModel{ID: "coder", Aliases: []string{"claude-coder"}, Placement: store.InOrder, Stickiness: store.WhileCached}
	err = st.Update("test", "setup", "", func(e *store.Edit) error {
		for i, f := range formats {
			name := string(rune('a' + i))
			fake := fakellm.New(fakellm.Options{Name: name, Key: secret})
			srv := httptest.NewServer(fake)
			t.Cleanup(func() { fake.Release(); srv.CloseClientConnections(); srv.Close() })
			g.fakes = append(g.fakes, fake)
			e.Endpoints = append(e.Endpoints, store.Endpoint{ID: name, Name: name, Kind: "custom", BaseURL: srv.URL + "/v1", Formats: []dialect.Format{f}, Auth: "bearer", Enabled: true})
			e.SetSecret(name, secret)
			o := caps.Set{}
			o.Put("context_window", 100000*(i+1), caps.Override)
			model.Members = append(model.Members, store.Member{ID: "m-" + name, EndpointID: name, Model: "ok", Enabled: true, Override: o})
		}
		e.Models = append(e.Models, model)
		plain, k := store.NewKey("test")
		g.key, g.keyID = plain, k.ID
		e.Keys = append(e.Keys, k)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	go g.s.Recorder.Run(ctx)
	g.finish = sync.OnceFunc(func() { stop(); g.s.Recorder.Wait() })
	srv := httptest.NewServer(g.s.Handler())
	g.url = srv.URL
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); g.finish(); st.Close() })
	return g
}

func (g *rig) edit(fn func(*store.Edit)) {
	g.t.Helper()
	if err := g.s.Store.Update("test", "x", "", func(e *store.Edit) error { fn(e); return nil }); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) call(method, path, body string, h ...string) (*http.Response, string) {
	g.t.Helper()
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.url+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+g.key)
	for i := 0; i < len(h); i += 2 {
		if h[i+1] == "" {
			req.Header.Del(h[i])
		} else {
			req.Header.Set(h[i], h[i+1])
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

const (
	msg     = `{"model":"coder","max_tokens":100,"stream":%v,"messages":[{"role":"user","content":"Hi"}]}`
	respond = `{"model":"coder","stream":%v,"input":"Hi"}`
)

func bodyFor(f dialect.Format, stream bool) string {
	if f == dialect.Responses {
		return fmt.Sprintf(respond, stream)
	}
	return fmt.Sprintf(msg, stream)
}

var agents = []dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages}

func TestAllAPIs(t *testing.T) {
	for _, member := range agents {
		g := newRig(t, member)
		for _, f := range agents {
			for _, stream := range []bool{true, false} {
				res, body := g.call("POST", f.Path(), bodyFor(f, stream))
				kind := "application/json"
				if stream {
					kind = "text/event-stream"
				}
				if res.StatusCode != 200 || !strings.Contains(strings.NewReplacer(`"}}`, "").Replace(body), "from ") || res.Header.Get("Content-Type") != kind {
					t.Errorf("%s to %s, stream %v: %d %s\n%s", f, member, stream, res.StatusCode, res.Header, body)
				}
				if h := res.Header; h.Get("X-Derby2-Member") != "a" || h.Get("X-Derby2-Attempts") != "1" || h.Get("X-Derby2-Request-Id") == "" || h.Get("X-Derby2-Session") == "" {
					t.Errorf("headers %v", h)
				}
			}
		}
	}
}

func TestKeys(t *testing.T) {
	g := newRig(t, dialect.Messages)
	if res, _ := g.call("POST", "/v1/messages", bodyFor(dialect.Messages, false), "Authorization", "", "x-api-key", g.key); res.StatusCode != 200 {
		t.Fatal("x-api-key was not accepted")
	}
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses", "/v1/messages/count_tokens", "/v1/completions"} {
		for _, bad := range []string{"", "Bearer d2_wrong", "Basic " + g.key} {
			if res, body := g.call("POST", path, bodyFor(dialect.Chat, false), "Authorization", bad); res.StatusCode != 401 {
				t.Errorf("%s with %q: %d %s", path, bad, res.StatusCode, body)
			}
		}
	}
	if res, _ := g.call("GET", "/v1/models", "", "Authorization", ""); res.StatusCode != 401 {
		t.Fatal("the model list is public")
	}
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.Models = []string{"other"} })
	if res, body := g.call("POST", "/v1/messages", bodyFor(dialect.Messages, false)); res.StatusCode != 404 || strings.Contains(body, "Available: coder") {
		t.Fatalf("a key used a model it may not: %d %s", res.StatusCode, body)
	}
	past := time.Now().Add(-time.Minute)
	g.edit(func(e *store.Edit) { e.Keys[0].Expires = &past })
	if res, _ := g.call("GET", "/v1/models", ""); res.StatusCode != 401 {
		t.Fatal("an expired key works")
	}
}

// TestRevokingEndsStreams is two agents that share a key.
func TestRevokingEndsStreams(t *testing.T) {
	for _, f := range agents {
		g := newRig(t, f)
		g.fakes[0].Delay = 10 * time.Millisecond
		g.fakes[0].Set("", fakellm.Long)
		started, done := make(chan bool, 2), make(chan string, 2)
		for range 2 {
			go func() {
				req, _ := http.NewRequestWithContext(t.Context(), "POST", g.url+f.Path(), strings.NewReader(bodyFor(f, true)))
				req.Header.Set("Authorization", "Bearer "+g.key)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				defer res.Body.Close()
				rd := bufio.NewReader(res.Body)
				_, _ = rd.ReadString('\n')
				started <- true
				rest, _ := io.ReadAll(rd)
				done <- string(rest)
			}()
		}
		<-started
		<-started
		g.edit(func(e *store.Edit) { now := time.Now(); e.Keys[0].Revoked = &now })
		for range 2 {
			select {
			case rest := <-done:
				if !strings.Contains(rest, "revoked") || strings.Contains(rest, "199 ") {
					t.Errorf("%s: the stream ended with %q", f, rest[max(0, len(rest)-300):])
				}
			case <-time.After(time.Second):
				t.Fatalf("%s: a stream outlived its key", f)
			}
		}
		if n := len(g.s.Running()); n != 0 {
			t.Fatalf("%d keys still have requests", n)
		}
	}
}

func TestStoredRepliesMoveBetweenMembers(t *testing.T) {
	for _, member := range [][]dialect.Format{{dialect.Responses, dialect.Messages}, {dialect.Messages, dialect.Responses}, {dialect.Chat, dialect.Responses}} {
		for _, stream := range []bool{false, true} {
			g := newRig(t, member...)
			g.fakes[0].Set("", fakellm.Think)
			_, body := g.call("POST", "/v1/responses", bodyFor(dialect.Responses, stream))
			id := idOf(t, body, stream)
			g.fakes[0].Set("", fakellm.Overloaded)
			next := fmt.Sprintf(`{"model":"coder","previous_response_id":%q,"input":"And now?"}`, id)
			res, body := g.call("POST", "/v1/responses", next)
			if res.StatusCode != 200 || res.Header.Get("X-Derby2-Member") != "b" {
				t.Fatalf("%v: %d %s", member, res.StatusCode, body)
			}
			sent := string(g.fakes[1].Requests()[0].Body)
			hi, answer, now := strings.Index(sent, "Hi"), strings.Index(sent, "Hello from a"), strings.Index(sent, "And now?")
			if hi < 0 || answer < hi || now < answer || strings.Contains(sent, "previous_response_id") {
				t.Fatalf("%v: the new member got %s", member, sent)
			}
			if res, body := g.call("GET", "/v1/responses/"+id, ""); res.StatusCode != 200 || !strings.Contains(body, "Hello from a") {
				t.Fatalf("%d %s", res.StatusCode, body)
			}
			if _, body := g.call("GET", "/v1/responses/"+id+"/input_items", ""); !strings.Contains(body, "Hi") {
				t.Fatal(body)
			}

			var other string
			g.edit(func(e *store.Edit) {
				plain, k := store.NewKey("other")
				other = plain
				e.Keys = append(e.Keys, k)
			})
			if res, body := g.call("POST", "/v1/responses", next, "Authorization", "Bearer "+other); res.StatusCode != 400 || !strings.Contains(body, "previous_response_not_found") {
				t.Fatalf("another key continued the conversation: %d %s", res.StatusCode, body)
			}
			if res, _ := g.call("GET", "/v1/responses/"+id, "", "Authorization", "Bearer "+other); res.StatusCode != 404 {
				t.Fatal("another key read the reply")
			}
			if res, _ := g.call("DELETE", "/v1/responses/"+id, "", "Authorization", "Bearer "+other); res.StatusCode != 404 {
				t.Fatal("another key deleted the reply")
			}
			if res, _ := g.call("DELETE", "/v1/responses/"+id, ""); res.StatusCode != 200 {
				t.Fatal("the owner can't delete it")
			}
		}
	}
	g := newRig(t, dialect.Responses)
	_, body := g.call("POST", "/v1/responses", `{"model":"coder","input":"Hi","store":false}`)
	if res, _ := g.call("GET", "/v1/responses/"+idOf(t, body, false), ""); res.StatusCode != 404 {
		t.Fatal("stored a reply it was asked not to store")
	}
	if sent := string(g.fakes[0].Requests()[0].Body); sent != `{"model":"ok","input":"Hi","store":false,"stream":true}` {
		t.Fatalf("a request that asks for nothing special was changed: %s", sent)
	}
	g.edit(func(e *store.Edit) { e.Settings.StoreReplies = false })
	_, body = g.call("POST", "/v1/responses", `{"model":"coder","input":"Hi"}`)
	if res, _ := g.call("GET", "/v1/responses/"+idOf(t, body, false), ""); res.StatusCode != 404 {
		t.Fatal("stored a reply although storing is off")
	}
	if sent := string(g.fakes[0].Requests()[1].Body); !strings.Contains(sent, `"store":false`) {
		t.Fatalf("the provider was asked to store it instead: %s", sent)
	}
}

func idOf(t *testing.T, body string, stream bool) string {
	t.Helper()
	if stream {
		i := strings.LastIndex(body, "data: ")
		body = strings.TrimSpace(body[i+6:])
		var v struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil || v.Response.ID == "" {
			t.Fatalf("%v in %s", err, body)
		}
		return v.Response.ID
	}
	var v struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil || v.ID == "" {
		t.Fatalf("%v in %s", err, body)
	}
	return v.ID
}

func TestErrorsFitTheAPI(t *testing.T) {
	g := newRig(t, dialect.Messages)
	for _, f := range agents {
		check := func(name, body string, status int, words ...string) {
			t.Helper()
			res, got := g.call("POST", f.Path(), body)
			var v map[string]any
			if err := json.Unmarshal([]byte(got), &v); err != nil || res.StatusCode != status || v["error"] == nil || (f == dialect.Messages) != (v["type"] == "error") {
				t.Errorf("%s %s: %d %s", f, name, res.StatusCode, got)
			}
			for _, w := range words {
				if !strings.Contains(got, w) {
					t.Errorf("%s %s: no %q in %s", f, name, w, got)
				}
			}
		}
		check("unknown model", strings.Replace(bodyFor(f, false), "coder", "nope", 1), 404, "nope", "Available: coder")
		check("not JSON", `{"model":`, 400)
		check("nested", `{"model":"coder","x":`+strings.Repeat("[", 300)+strings.Repeat("]", 300)+`}`, 400, "nested")
		g.fakes[0].Set("", fakellm.TooLong)
		long := "context_length_exceeded"
		if f == dialect.Messages {
			long = "prompt is too long"
		}
		check("too long", bodyFor(f, false), 400, long)
		g.fakes[0].Set("", fakellm.RateLimit)
		g.fakes[0].RetryAfter("40")
		check("resting", bodyFor(f, false), 503, "back in")
		if res, _ := g.call("POST", f.Path(), bodyFor(f, false)); res.Header.Get("Retry-After") == "" {
			t.Error("no retry-after")
		}
		g.s.Engine.State.Clear("a")
	}
	if res, body := g.call("POST", "/v1/moderations", "{}"); res.StatusCode != 404 || !strings.Contains(body, "/llms.txt") {
		t.Errorf("%d %s", res.StatusCode, body)
	}
}

func TestBodies(t *testing.T) {
	g := newRig(t, dialect.Messages)
	pack := func(s string) string {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = io.WriteString(z, s)
		z.Close()
		return b.String()
	}
	if res, body := g.call("POST", "/v1/messages", pack(bodyFor(dialect.Messages, false)), "Content-Encoding", "gzip"); res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if res, _ := g.call("POST", "/v1/messages", pack(strings.Repeat(" ", maxBody+10)), "Content-Encoding", "gzip"); res.StatusCode != 413 {
		t.Fatalf("a zip bomb gave %d", res.StatusCode)
	}
	if res, _ := g.call("POST", "/v1/messages", "x", "Content-Encoding", "br"); res.StatusCode != 415 {
		t.Fatalf("%d", res.StatusCode)
	}
}

// TestDeclaredSizeIsRefusedAtOnce sends only the head of a request that is too
// large. Waiting for the rest would tie up the agent's connection for nothing.
func TestDeclaredSizeIsRefusedAtOnce(t *testing.T) {
	g := newRig(t, dialect.Messages)
	c, err := net.Dial("tcp", strings.TrimPrefix(g.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nx-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{", g.key, maxBody+1)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal("no answer before the body was sent: ", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 413 || !strings.Contains(string(b), "request_too_large") {
		t.Errorf("%d %s", res.StatusCode, b)
	}
}

// TestToolsSurviveOwnServers: llama.cpp answers 200 to tool types it doesn't
// know and leaves them out, so the router must send tools it does know, and
// give the agent its own names back.
func TestToolsSurviveOwnServers(t *testing.T) {
	g := newRig(t, dialect.Responses)
	g.edit(func(e *store.Edit) { e.Endpoints[0].Kind, e.Models[0].Members[0].Model = "llamacpp", "tool" })
	const schema = `"parameters":{"type":"object","properties":{"path":{"type":"string"}}}`
	for _, stream := range []bool{false, true} {
		for name, c := range map[string]struct{ tool, sent, want string }{
			"grouped": {`{"type":"namespace","name":"files","description":"d","tools":[{"type":"function","name":"open","strict":false,` + schema + `}]}`, `"name":"files__open"`, `"namespace":"files"`},
			"custom":  {`{"type":"custom","name":"open","description":"d","format":{"type":"text"}}`, `"name":"open"`, `"custom_tool_call"`},
		} {
			res, body := g.call("POST", "/v1/responses", fmt.Sprintf(`{"model":"coder","stream":%v,"input":"Hi","tools":[%s,{"type":"web_search"}]}`, stream, c.tool))
			seen := g.fakes[0].Requests()
			sent := string(seen[len(seen)-1].Body)
			if res.StatusCode != 200 || !strings.Contains(sent, c.sent) || strings.Contains(sent, `"type":"namespace"`) || strings.Contains(sent, `"type":"custom"`) || strings.Contains(sent, "web_search") {
				t.Errorf("%s, stream %v: the server was sent %s", name, stream, sent)
			}
			if !strings.Contains(body, c.want) || !strings.Contains(body, `"name":"open"`) || strings.Contains(body, "files__open") {
				t.Errorf("%s, stream %v: the agent got %s", name, stream, body)
			}
			if got := res.Header.Get("X-Derby2-Dropped"); !strings.Contains(got, "tools.web_search") {
				t.Errorf("%s, stream %v: dropped %q", name, stream, got)
			}
		}
	}
}

func TestNothingSecretGetsOut(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Chat)
	g.edit(func(e *store.Edit) { e.SetSecret("a", "sk-wrong-secret-999") }) // a answers with an error that repeats the key
	res, body := g.call("POST", "/v1/messages", bodyFor(dialect.Messages, true), "Cookie", "c=1", "X-Forwarded-For", "9.9.9.9")
	if res.StatusCode != 200 || res.Header.Get("X-Derby2-Attempts") != "2" {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	g.edit(func(e *store.Edit) { e.SetSecret("b", "sk-wrong-secret-999") })
	_, refused := g.call("POST", "/v1/messages", bodyFor(dialect.Messages, false))
	_, listed := g.call("GET", "/v1/models", "")
	g.finish()
	l, err := g.s.Recorder.List(obs.Filter{})
	if err != nil || len(l) != 2 {
		t.Fatalf("%v, %d records", err, len(l))
	}
	records, _ := json.Marshal(l)
	for name, text := range map[string]string{"reply": body, "error": refused, "model list": listed, "log": g.log.String(), "records": string(records)} {
		for _, s := range []string{secret, "wrong-secret", g.key} {
			if strings.Contains(text, s) {
				t.Errorf("the %s contains %q", name, s)
			}
		}
	}
	for _, r := range g.fakes[1].Requests() {
		for k, v := range r.Header {
			if s := strings.Join(v, " "); strings.Contains(s, g.key) || k == "Cookie" || k == "X-Forwarded-For" {
				t.Errorf("the member got %s: %s", k, s)
			}
		}
	}
	if l[1].Prompt != nil || strings.Contains(string(records), `"Hi"`) {
		t.Error("prompt text is in the records")
	}
}

func TestLoopActions(t *testing.T) {
	g := newRig(t, dialect.Messages)
	var sb strings.Builder
	sb.WriteString(`{"model":"coder","max_tokens":9,"messages":[{"role":"user","content":"Go"}`)
	for i := range 4 {
		fmt.Fprintf(&sb, `,{"role":"assistant","content":[{"type":"tool_use","id":"t%d","name":"ls","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":"x"}]}`, i, i)
	}
	body := sb.String() + "]}"
	noted := func() bool {
		all := g.fakes[0].Requests()
		return strings.Contains(string(all[len(all)-1].Body), "Note from the router")
	}
	if res, _ := g.call("POST", "/v1/messages", body); res.StatusCode != 200 || noted() {
		t.Fatal("flagging must not change anything")
	}
	g.edit(func(e *store.Edit) { e.Keys[0].Loop = store.LoopNote })
	if res, _ := g.call("POST", "/v1/messages", body); res.StatusCode != 200 || !noted() {
		t.Fatal("no note was added")
	}
	g.edit(func(e *store.Edit) { e.Keys[0].Loop = store.LoopStop })
	if res, got := g.call("POST", "/v1/messages", body); res.StatusCode != 400 || !strings.Contains(got, "go in circles") || res.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("%d %s", res.StatusCode, got)
	}
	g.finish()
	l, _ := g.s.Recorder.List(obs.Filter{Problems: true})
	if len(l) != 3 || !slices.Contains(l[0].Flags, "loop") {
		t.Fatalf("%+v", l)
	}
}

func TestLimitsAndPromptLogging(t *testing.T) {
	g := newRig(t, dialect.Messages)
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.RequestsPerMin, e.Keys[0].LogPrompt = 1, true })
	g.call("POST", "/v1/messages", bodyFor(dialect.Messages, false))
	if res, body := g.call("POST", "/v1/messages", bodyFor(dialect.Messages, false)); res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || !strings.Contains(body, "rate_limit_error") {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	g.finish()
	l, _ := g.s.Recorder.List(obs.Filter{})
	if p, err := g.s.Recorder.Prompt(l[1].ID); err != nil || !strings.Contains(string(p), "Hi") {
		t.Fatalf("%q %v", p, err)
	}
}

func TestModelLists(t *testing.T) {
	g := newRig(t, dialect.Messages, dialect.Chat)
	_, body := g.call("GET", "/v1/models?limit=1000", "")
	var v struct {
		Data []struct {
			ID     string `json:"id"`
			Max    int    `json:"max_input_tokens"`
			Derby2 struct {
				AliasOf *string             `json:"alias_of"`
				Limited map[string][]string `json:"limited_by"`
				Ready   int                 `json:"members_ready"`
			} `json:"derby2"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Data) != 2 || v.Data[0].ID != "coder" || v.Data[0].Max != 100000 || v.Data[1].ID != "claude-coder" || *v.Data[1].Derby2.AliasOf != "coder" ||
		v.Data[0].Derby2.Ready != 2 || !slices.Equal(v.Data[0].Derby2.Limited["context_window"], []string{"a"}) {
		t.Fatalf("%s", body)
	}
	if res, body := g.call("GET", "/v1/models/claude-coder", ""); res.StatusCode != 200 || !strings.Contains(body, `"id":"claude-coder"`) {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if res, _ := g.call("GET", "/v1/models/nope", ""); res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}
	if _, body := g.call("GET", "/v1/models?client_version=0.99.0", ""); !strings.HasPrefix(body, `{"models":[{`) || !strings.Contains(body, `"slug":"coder"`) || !strings.Contains(body, `"context_window":100000`) {
		t.Fatal(body)
	}
	if _, body := g.call("GET", "/llms.txt", ""); !strings.Contains(body, "- coder: 100000 tokens") {
		t.Fatal(body)
	}
	if _, body := g.call("GET", "/llms.txt", "", "Authorization", ""); strings.Contains(body, "coder") {
		t.Fatal("the guide shows models to anyone")
	}
}

func TestCountTokens(t *testing.T) {
	g := newRig(t, dialect.Messages)
	res, body := g.call("POST", "/v1/messages/count_tokens", `{"model":"coder","messages":[{"role":"user","content":"`+strings.Repeat("word ", 700)+`"}]}`)
	var v struct {
		N int `json:"input_tokens"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil || res.StatusCode != 200 || v.N < 800 || v.N > 1200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	g.edit(func(e *store.Edit) { e.Endpoints[0].Kind = "anthropic" }) // now the member counts
	if _, exact := g.call("POST", "/v1/messages/count_tokens", `{"model":"coder","messages":[{"role":"user","content":"Hi"}]}`); exact == body || !strings.Contains(exact, "input_tokens") {
		t.Fatal(exact)
	}
}

// TestLargestWindow: agents are told the largest window, and hear about it when
// a smaller member had to get a summary.
func TestLargestWindow(t *testing.T) {
	g := newRig(t, dialect.Chat, dialect.Messages)
	window := func(id string) string {
		_, body := g.call("GET", "/v1/models/"+id, "")
		var v struct {
			N int `json:"context_length"`
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(v.N)
	}
	if got := window("coder"); got != "100000" {
		t.Errorf("by default the smallest window counts, not %s", got)
	}
	g.edit(func(e *store.Edit) {
		e.Models[0].Window = store.Largest
		e.Models[0].Members[0].Override.Put("context_window", 4000, caps.Override)
	})
	if got := window("coder"); got != "200000" {
		t.Errorf("window %s", got)
	}
	g.fakes[1].Set("", fakellm.Overloaded)
	secret := "the-blue-heron"
	body := `{"model":"coder","stream":STREAM,"messages":[` + strings.Repeat(`{"role":"user","content":"`+secret+strings.Repeat(" blah", 100)+`"},{"role":"assistant","content":"ok"},`, 60) + `{"role":"user","content":"go on"}]}`
	for _, stream := range []string{"true", "false"} {
		res, got := g.call("POST", "/v1/chat/completions", strings.Replace(body, "STREAM", stream, 1))
		if n := res.Header.Get("X-Derby2-Shortened"); res.StatusCode != 200 || n == "" || n == "0" || res.Header.Get("X-Derby2-Member") != "a" {
			t.Errorf("stream %s: %d, shortened %q: %s", stream, res.StatusCode, n, got)
		}
	}
	g.finish()
	rows, err := g.s.Store.DB().Query("SELECT flags, detail FROM requests")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var flags, detail string
		if err := rows.Scan(&flags, &detail); err != nil {
			t.Fatal(err)
		}
		n++
		if !strings.Contains(flags, "shortened") || strings.Contains(detail, secret) || strings.Contains(detail, "Hello from") {
			t.Errorf("the log must say that a summary was used, and not what is in it: %s %s", flags, detail)
		}
	}
	if n != 2 || strings.Contains(g.log.String(), secret) {
		t.Errorf("%d records", n)
	}
}
