package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/fakellm"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/store"
)

type obj = map[string]any

// newVoice is a rig with realtime members that fail fast.
func newVoice(t *testing.T, n int) *rig {
	g := newRig(t, slices.Repeat([]dialect.Format{dialect.Chat}, n)...)
	g.s.Engine.Opening = time.Second
	g.edit(func(e *store.Edit) {
		m := store.LogicalModel{ID: "voice", Type: caps.RealtimeVoice, Placement: store.InOrder, Stickiness: store.NotSticky}
		for _, o := range e.Models[0].Members {
			o.ID = "v-" + o.EndpointID
			o.Override, o.Timers = nil, store.Timers{FirstToken: 0.4, Gap: 0.4}
			m.Members = append(m.Members, o)
		}
		e.Models = append(e.Models, m)
	})
	return g
}

// phone is an agent in a conversation.
type phone struct {
	t    *testing.T
	c    *websocket.Conn
	res  *http.Response
	seen []obj
	end  websocket.StatusCode
}

func (g *rig) dial(query string, o *websocket.DialOptions) (*phone, error) {
	if o == nil {
		o = &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + g.key}}}
	}
	c, res, err := websocket.Dial(g.t.Context(), g.url+"/v1/realtime"+query, o)
	if err != nil {
		return &phone{t: g.t, res: res}, err
	}
	c.SetReadLimit(64 << 20)
	g.t.Cleanup(func() { _ = c.CloseNow() })
	return &phone{t: g.t, c: c, res: res}, nil
}

func (g *rig) talk() *phone {
	g.t.Helper()
	p, err := g.dial("?model=voice", nil)
	if err != nil {
		g.t.Fatal(err)
	}
	p.until("session.created")
	return p
}

func (p *phone) send(evs ...string) {
	p.t.Helper()
	for _, ev := range evs {
		if err := p.c.Write(p.t.Context(), websocket.MessageText, []byte(ev)); err != nil {
			p.t.Fatal(err)
		}
	}
}

// next reads one event, or returns nil at the end.
func (p *phone) next() obj {
	p.t.Helper()
	ctx, stop := context.WithTimeout(p.t.Context(), 10*time.Second)
	defer stop()
	_, b, err := p.c.Read(ctx)
	if err != nil {
		if p.end = websocket.CloseStatus(err); p.end < 0 {
			p.t.Fatalf("%v after %v", err, p.types())
		}
		return nil
	}
	var ev obj
	if err := json.Unmarshal(b, &ev); err != nil {
		p.t.Fatalf("not JSON: %s", b)
	}
	p.seen = append(p.seen, ev)
	return ev
}

func (p *phone) until(kind string) obj {
	p.t.Helper()
	for {
		ev := p.next()
		if ev == nil {
			p.t.Fatalf("the conversation ended with %d before %s; got %v", p.end, kind, p.types())
		}
		if ev["type"] == kind {
			return ev
		}
	}
}

// hangup reads up to the end and returns its code.
func (p *phone) hangup() websocket.StatusCode {
	p.t.Helper()
	for p.next() != nil {
	}
	return p.end
}

// types lists what came since the last call.
func (p *phone) types() (out []string) {
	for _, e := range p.seen {
		out = append(out, e["type"].(string))
	}
	p.seen = nil
	return out
}

func write(text string) string {
	return `{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}`
}

const reply = `{"type":"response.create"}`

func sound(ms int, v byte) string {
	return `{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{v}, 48*ms)) + `"}`
}

// said is the transcript of a finished reply.
// asked returns the messages in text that a fake server was sent.
func asked(f *fakellm.Server) (out []string) {
	for _, h := range f.Heard() {
		it, _ := h.Event["item"].(obj)
		if parts, _ := it["content"].([]any); h.Type == "conversation.item.create" {
			for _, p := range parts {
				out = append(out, fmt.Sprint(p.(obj)["text"]))
			}
		}
	}
	return out
}

func said(done obj) string {
	r := done["response"].(obj)
	for _, x := range r["output"].([]any) {
		if parts, ok := x.(obj)["content"].([]any); ok && len(parts) > 0 {
			return fmt.Sprint(parts[0].(obj)["transcript"])
		}
	}
	return ""
}

func count(list []string, kind string) (n int) {
	for _, k := range list {
		if k == kind {
			n++
		}
	}
	return n
}

func TestTalk(t *testing.T) {
	g := newVoice(t, 2)
	g.edit(func(e *store.Edit) {
		o := caps.Set{}
		for k, v := range map[string]float64{"price_input": 4, "price_cache_read": 0.4, "price_output": 24, "price_audio_input": 32, "price_audio_output": 64} {
			o.Put(k, v, caps.Override)
		}
		e.Models[1].Members[0].Override, e.Keys[0].LogPrompt = o, true
	})
	p := g.talk()
	if s := p.seen[0]["session"].(obj); s["model"] != "voice" || p.res.Header.Get("X-Derby2-Member") != "a" || p.res.Header.Get("X-Derby2-Request-Id") == "" {
		t.Errorf("got %v, headers %v", s, p.res.Header)
	}
	p.send(write("Hi."), reply)
	if got := said(p.until("response.done")); got != "a knows: Hi." {
		t.Errorf("got %q", got)
	}
	p.send(sound(300, 7), sound(300, 0))
	if got := said(p.until("response.done")); !strings.Contains(got, "Hi.; a knows: Hi.; sound 7") {
		t.Errorf("got %q", got)
	}
	if err := p.c.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Error(err)
	}
	l := g.records(2)
	if len(l) != 2 {
		t.Fatalf("%d records", len(l))
	}
	r := l[1]
	if r.API != "realtime" || r.Model != "voice" || r.Member != "v-a" || r.Status != 200 || r.Class != "" || r.Stop != "completed" || r.Input != 60 || r.CacheRead != 10 || r.Output != 30 || r.Tries != 1 || r.Session == "" || r.Session != l[0].Session || r.FirstMS < 0 {
		t.Errorf("got %+v", r)
	}
	if want := (16*4 + 44*32 + 10*0.4 + 5*24 + 25*64) / 1e6; r.Cost < want*0.999 || r.Cost > want*1.001 {
		t.Errorf("cost %v, want %v", r.Cost, want)
	}
	if text, err := g.s.Recorder.Prompt(r.ID); err != nil || !strings.Contains(string(text), "sound 7") {
		t.Errorf("logged %s, %v", text, err)
	}
}

func TestATalkBeginsWithAMemberThatWorks(t *testing.T) {
	for _, mode := range []string{fakellm.RateLimit, fakellm.Broken, fakellm.Auth, fakellm.NoModel, fakellm.SlowFirst} {
		g := newVoice(t, 2)
		g.fakes[0].Set("", mode)
		p := g.talk()
		p.send(write("Hi."), reply)
		if got := said(p.until("response.done")); got != "b knows: Hi." || p.res.Header.Get("X-Derby2-Attempts") != "2" {
			t.Errorf("%s: got %q, headers %v", mode, got, p.res.Header)
		}
		if l := g.records(1); len(l) != 1 || l[0].Tries != 2 || l[0].Detail.Attempts[0].Class == "" {
			t.Errorf("%s: got %+v", mode, l[0])
		}
	}
}

func TestATalkThatCannotBegin(t *testing.T) {
	g := newVoice(t, 2)
	g.edit(func(e *store.Edit) {
		e.Models[0].Members = e.Models[0].Members[:1]
		e.Models[1].HoldSeconds = 0
	})
	refused := func(query string, o *websocket.DialOptions, status int, holds string) {
		t.Helper()
		p, err := g.dial(query, o)
		if err == nil {
			t.Fatalf("%s was let in", query)
		}
		b := new(bytes.Buffer)
		_, _ = b.ReadFrom(p.res.Body)
		if p.res.StatusCode != status || !strings.Contains(b.String(), holds) {
			t.Errorf("%s: %d %s", query, p.res.StatusCode, b)
		}
	}
	refused("?model=voice", &websocket.DialOptions{}, 401, "API key")
	refused("?model=nothing", nil, 404, "Available: coder, voice")
	refused("", nil, 404, "does not name a model")
	refused("?model=coder", nil, 400, "/v1/responses")
	refused("?model=voice&call_id=x", nil, 400, "call_id")
	refused("?model=voice&intent=transcription", nil, 400, "/v1/audio/transcriptions")
	if res, body := g.call("GET", "/v1/realtime?model=voice", ""); res.StatusCode != 426 || !strings.Contains(body, "WebSocket") {
		t.Errorf("a plain request: %d %s", res.StatusCode, body)
	}
	if res, body := g.call("POST", "/v1/responses", `{"model":"voice","input":"Hi"}`); res.StatusCode != 400 || !strings.Contains(body, "/v1/realtime") {
		t.Errorf("the wrong API: %d %s", res.StatusCode, body)
	}
	for _, f := range g.fakes {
		f.Set("", fakellm.Overloaded)
	}
	refused("?model=voice", nil, 503, "No member of")
	eventually(t, "it is logged", func() bool { // the newest comes first
		l, _ := g.s.Recorder.List(obs.Filter{})
		return len(l) > 0 && l[0].Status == 503 && l[0].Tries == 2 && l[0].API == "realtime"
	})
}

func TestBrowsersSendTheKeyAsAProtocol(t *testing.T) {
	g := newVoice(t, 1)
	p, err := g.dial("?model=voice", &websocket.DialOptions{Subprotocols: []string{"realtime", "openai-insecure-api-key." + g.key}, HTTPHeader: http.Header{"Origin": {"https://elsewhere.example"}}})
	if err != nil || p.c.Subprotocol() != "realtime" {
		t.Fatalf("got %v", err)
	}
	p.until("session.created")
}

func TestATalkGoesOnElsewhere(t *testing.T) {
	for _, x := range []struct {
		mode string
		seen bool // the agent had some of the reply already
		// class of the failure in the log
		class dialect.Class
	}{
		{fakellm.CutEarly, false, dialect.Unreachable}, {fakellm.Pings, false, dialect.FirstToken}, {fakellm.ErrorFirst, false, dialect.Server},
		{fakellm.Cut, true, dialect.Unreachable}, {fakellm.Stall, true, dialect.Stalled}, {fakellm.ErrorMid, true, dialect.Server},
	} {
		g := newVoice(t, 2)
		p := g.talk()
		p.send(`{"type":"session.update","session":{"type":"realtime","instructions":"Be kind."}}`, write("I live in Lisbon."), reply)
		p.until("response.done")
		p.types()
		g.fakes[0].Set("", x.mode)
		p.send(write("Where do I live?"), reply)
		done := p.until("response.done")
		if x.seen {
			if r := done["response"].(obj); r["status"] != "failed" || strings.Contains(fmt.Sprint(r), secret) {
				t.Errorf("%s: got %v", x.mode, r)
			}
			done = p.until("response.done")
		}
		if got := said(done); got != "b knows: Be kind.; I live in Lisbon.; a knows: Be kind.; I live in Lisbon.; Where do I live?" {
			t.Errorf("%s: got %q", x.mode, got)
		}
		replies, gone := 1, 0
		if x.seen {
			replies, gone = 2, 1
		}
		if l := p.types(); count(l, "response.created") != replies || count(l, "conversation.item.deleted") != gone || slices.Contains(l, "session.created") || slices.Contains(l, "error") {
			t.Errorf("%s: the agent saw %v", x.mode, l)
		}
		l := g.records(1 + replies)
		if len(l) != 1+replies {
			t.Fatalf("%s: %d records", x.mode, len(l))
		}
		if r := l[1]; r.Detail.Attempts[0].Class != x.class || r.Detail.Attempts[0].Member != "v-a" {
			t.Errorf("%s: got %+v", x.mode, r.Detail.Attempts)
		}
		if r := l[len(l)-1]; r.Member != "v-b" || r.Class != "" || r.Status != 200 {
			t.Errorf("%s: got %+v", x.mode, r)
		}
	}
}

func TestALossBetweenTurnsGoesUnnoticed(t *testing.T) {
	for _, code := range []int{0, 1000, 1001, 1011} {
		g := newVoice(t, 2)
		p := g.talk()
		p.send(write("I live in Lisbon."), reply)
		p.until("response.done")
		p.types()
		g.fakes[0].Hangup(code)
		p.send(write("Where do I live?"), reply)
		if got := said(p.until("response.done")); !strings.HasPrefix(got, "b knows: I live in Lisbon.; a knows: I live in Lisbon.; Where") {
			// It may go on with the same one, if that merely closed the session.
			if code != 1000 && code != 1001 || !strings.HasPrefix(got, "a knows: I live in Lisbon.; a knows: I live in Lisbon.; Where") {
				t.Errorf("%d: got %q", code, got)
			}
		}
		if l := p.types(); slices.Contains(l, "session.created") || slices.Contains(l, "error") || count(l, "response.created") != 1 {
			t.Errorf("%d: the agent saw %v", code, l)
		}
		cfg := g.s.Store.Snapshot()
		if st := g.s.Engine.State.Statuses(cfg)["v-a"]; (st.State == "ready") != (code != 0) {
			t.Errorf("%d: the member is %s", code, st.State)
		}
	}
}

func TestSessionsOutliveTheProvidersLimit(t *testing.T) {
	g := newVoice(t, 1)
	g.fakes[0].Voice.Limit = 300 * time.Millisecond
	p := g.talk()
	p.send(write("I live in Lisbon."), reply)
	p.until("response.done")
	time.Sleep(700 * time.Millisecond) // two sessions later
	p.types()
	p.send(write("Where?"), reply)
	if got := said(p.until("response.done")); got != "a knows: I live in Lisbon.; a knows: I live in Lisbon.; Where?" {
		t.Errorf("got %q", got)
	}
	if l := p.types(); slices.Contains(l, "error") {
		t.Errorf("the agent saw %v", l)
	}
}

func TestToolsAreCalledOnce(t *testing.T) {
	g := newVoice(t, 2)
	g.fakes[0].Set("", fakellm.Tool)
	p := g.talk()
	p.send(`{"type":"session.update","session":{"type":"realtime","tools":[{"type":"function","name":"look","parameters":{}}]}}`, write("Look."), reply)
	done := p.until("response.done")
	call := done["response"].(obj)["output"].([]any)[0].(obj)
	g.fakes[0].Hangup(0)
	p.send(`{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"`+call["call_id"].(string)+`","output":"a horse"}}`, reply)
	if got := said(p.until("response.done")); got != `b knows: Look.; call look({"x":1}); result a horse` {
		t.Errorf("got %q", got)
	}
}

func TestWhatIsSaidMeanwhileIsNotLost(t *testing.T) {
	g := newVoice(t, 2)
	g.s.Engine.Opening = 5 * time.Second
	g.fakes[1].Set("", fakellm.SlowFirst)
	p := g.talk()
	p.send(sound(1000, 0), sound(200, 5))
	p.until("input_audio_buffer.speech_started")
	g.fakes[0].Hangup(0)
	for range 10 {
		p.send(sound(20, 5))
		time.Sleep(20 * time.Millisecond)
	}
	g.fakes[1].Set("", fakellm.OK)
	g.fakes[1].Release()
	p.send(sound(20, 5), sound(300, 0))
	if got := said(p.until("response.done")); got != "b knows: sound 5" {
		t.Errorf("got %q", got)
	}
	n := 0
	for _, h := range g.fakes[1].Heard() {
		if h.Type == "input_audio_buffer.append" {
			b, _ := base64.StdEncoding.DecodeString(h.Event["audio"].(string))
			n += bytes.Count(b, []byte{5})
		}
	}
	if n != 420*48 {
		t.Errorf("%d ms of 420 arrived", n/48)
	}
}

func TestNobodyIsLeft(t *testing.T) {
	g := newVoice(t, 2)
	g.edit(func(e *store.Edit) { e.Models[1].HoldSeconds = 0 })
	p := g.talk()
	g.fakes[1].Set("", fakellm.Overloaded)
	g.fakes[0].Set("", fakellm.Overloaded)
	g.fakes[0].Hangup(0)
	if code := p.hangup(); code != 1013 {
		t.Errorf("closed with %d", code)
	}
	last := p.seen[len(p.seen)-1]
	if last["type"] != "error" || last["error"].(obj)["code"] != "all_members_unavailable" {
		t.Errorf("got %v", last)
	}
	if l := g.records(1); len(l) != 1 || l[0].Status != 503 || l[0].Tries < 2 {
		t.Errorf("got %+v", l)
	}
}

func TestAFailureThatNobodyElseCanMakeGood(t *testing.T) {
	g := newVoice(t, 1)
	p := g.talk()
	g.fakes[0].Set("", fakellm.ErrorFirst)
	p.send(write("Hi."), reply)
	if r := p.until("response.done")["response"].(obj); r["status"] != "failed" || strings.Contains(fmt.Sprint(r), secret) || !strings.Contains(fmt.Sprint(r), "[removed]") {
		t.Errorf("got %v", r)
	}
	g.fakes[0].Set("", fakellm.OK)
	p.send(reply)
	if got := said(p.until("response.done")); got != "a knows: Hi." || len(g.fakes[0].Heard()) != 3 {
		t.Errorf("got %q after %d events", got, len(g.fakes[0].Heard()))
	}
	if l := g.records(2); len(l) != 2 || l[0].Class != "server_error" || l[1].Class != "" {
		t.Errorf("got %+v", l)
	}
}

func TestServersThatTakeNoItems(t *testing.T) {
	g := newVoice(t, 2)
	g.fakes[1].Voice.Plain = true
	silent := `{"type":"session.update","session":{"type":"realtime","instructions":"Be kind.","audio":{"input":{"turn_detection":null}}}}`
	for range 2 { // the second time, it is known
		p := g.talk()
		p.send(silent, write("I live in Lisbon."), reply)
		p.until("response.done")
		p.send(sound(200, 6), `{"type":"input_audio_buffer.commit"}`)
		p.until("conversation.item.input_audio_transcription.completed")
		g.fakes[0].Hangup(0)
		p.send(write("Where?"), reply)
		got := said(p.until("response.done"))
		var text string
		for _, h := range g.fakes[1].Heard() {
			if in, _ := h.Event["session"].(obj); h.Type == "session.update" && in["instructions"] != nil {
				text = fmt.Sprint(in["instructions"])
			}
		}
		if got != "" || !strings.Contains(text, "User: I live in Lisbon.") || !strings.HasPrefix(text, "Be kind.") || !strings.HasSuffix(fmt.Sprint(asked(g.fakes[1])), "sound 6 Where?]") {
			t.Errorf("got %q from %q and %q", got, text, asked(g.fakes[1]))
		}
		_ = p.c.CloseNow()
		g.s.Engine.State.Recover("a")
	}
	cfg := g.s.Store.Snapshot()
	if st := g.s.Engine.State.Statuses(cfg)["v-b"]; !slices.Contains(st.Learned, "items") || st.State != "ready" {
		t.Errorf("got %+v", st)
	}
	if n := g.fakes[1].Heard()[len(g.fakes[1].Heard())-1].Session; n != 3 {
		t.Errorf("%d sessions were opened", n)
	}
}

func TestAQuestionIsAskedAgainWhereNoItemsAreTaken(t *testing.T) {
	g := newVoice(t, 2)
	g.fakes[0].Voice.Plain, g.fakes[1].Voice.Plain = true, true
	g.fakes[0].Set("", fakellm.Cut)
	p := g.talk()
	p.send(write("Where do I live?"), reply)
	if r := p.until("response.done")["response"].(obj); r["status"] != "failed" {
		t.Fatalf("got %v", r)
	}
	if r := p.until("response.done")["response"].(obj); r["status"] != "completed" {
		t.Errorf("got %v", r)
	}
	if got := asked(g.fakes[1]); !slices.Equal(got, []string{"Where do I live?"}) {
		t.Errorf("the second server was asked %q", got)
	}
}

func TestTurnDetectionIsKept(t *testing.T) {
	g := newVoice(t, 2)
	g.fakes[0].Voice.Plain = true
	p := g.talk()
	p.send(`{"type":"session.update","session":{"type":"realtime","audio":{"input":{"turn_detection":{"type":"server_vad"}}}}}`)
	p.until("session.updated")
	p.send(sound(300, 7), sound(300, 0)) // only the second member hears that this is a turn
	if got := said(p.until("response.done")); got != "b knows: sound 7" {
		t.Errorf("got %q", got)
	}
	g.fakes[1].Hangup(0)
	if code := p.hangup(); code != 1013 {
		t.Errorf("closed with %d", code)
	}
	if last := p.seen[len(p.seen)-1]; !strings.Contains(fmt.Sprint(last), "turn detection") {
		t.Errorf("got %v", last)
	}
}

func TestRevokingEndsATalk(t *testing.T) {
	g := newVoice(t, 1)
	p := g.talk()
	now := time.Now()
	g.edit(func(e *store.Edit) { e.Keys[0].Revoked = &now })
	if code := p.hangup(); code != 1008 || p.seen[len(p.seen)-1]["error"].(obj)["code"] != "invalid_api_key" {
		t.Errorf("closed with %d after %v", code, p.seen)
	}
	eventually(t, "the member's session is closed", func() bool { return g.s.Engine.State.Statuses(g.s.Store.Snapshot())["v-a"].Active == 0 })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not true: " + what)
		}
	}
}

func TestLimitsInATalk(t *testing.T) {
	g := newVoice(t, 1)
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.RequestsPerTalk = 3 }) // one is the call itself
	p := g.talk()
	for range 2 {
		p.send(reply)
		p.until("response.done")
	}
	p.send(`{"type":"response.create","event_id":"e9"}`)
	if e := p.until("error")["error"].(obj); e["code"] != "key_limit_reached" || e["event_id"] != "e9" {
		t.Errorf("got %v", e)
	}
	p.send(sound(300, 7), sound(300, 0)) // a reply that nobody can keep from coming
	if code := p.hangup(); code != 1008 {
		t.Errorf("closed with %d", code)
	}
	g = newVoice(t, 1)
	g.edit(func(e *store.Edit) { e.Keys[0].Limits.Conversations = 1 })
	first := g.talk()
	if q, err := g.dial("?model=voice", nil); err == nil || q.res.StatusCode != 429 {
		t.Errorf("a second conversation was let in: %v", err)
	}
	_ = first.c.CloseNow()
}

func TestLoopsInATalk(t *testing.T) {
	for _, act := range []store.LoopAction{store.LoopFlag, store.LoopNote, store.LoopStop} {
		g := newVoice(t, 1)
		g.edit(func(e *store.Edit) { e.Keys[0].Loop = act })
		p := g.talk()
		p.send(`{"type":"session.update","session":{"type":"realtime","tools":[{"type":"function","name":"look","parameters":{}}]}}`)
		g.fakes[0].Set("", fakellm.Tool)
		var stopped obj
		asked := 0
		for range 10 { // the fake speaks after every call
			asked++
			p.send(reply)
			ev := p.next()
			for ev["type"] != "response.done" && ev["type"] != "error" {
				ev = p.next()
			}
			if ev["type"] == "error" {
				stopped = ev["error"].(obj)
				break
			}
			if call := ev["response"].(obj)["output"].([]any)[0].(obj); call["call_id"] != nil {
				p.send(`{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"` + call["call_id"].(string) + `","output":"same"}}`)
			}
		}
		if (stopped != nil) != (act == store.LoopStop) || stopped != nil && stopped["code"] != "loop_detected" {
			t.Errorf("%s: got %v", act, stopped)
		}
		noted := false
		for _, h := range g.fakes[0].Heard() {
			if it, _ := h.Event["item"].(obj); it != nil {
				noted = noted || strings.HasPrefix(fmt.Sprint(it["output"]), "same\n\nNote from the router:")
			}
		}
		if noted != (act == store.LoopNote) {
			t.Errorf("%s: noted %v", act, noted)
		}
		_ = p.c.CloseNow()
		if l := g.records(asked); act != store.LoopStop && !slices.Contains(l[len(l)-1].Flags, "loop") || act == store.LoopStop && l[len(l)-1].Class != "loop" {
			t.Errorf("%s: got %+v", act, l[len(l)-1])
		}
	}
}

func TestARestartWaitsForTheReply(t *testing.T) {
	g := newVoice(t, 1)
	idle, busy := g.talk(), g.talk()
	g.fakes[0].Delay = 100 * time.Millisecond
	busy.send(write("Hi."), reply)
	busy.until("response.output_audio.delta")
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	left := make(chan bool, 1)
	go func() { left <- g.s.Leave(ctx) }()
	if code := idle.hangup(); code != 1012 {
		t.Errorf("the idle one was closed with %d", code)
	}
	if got := said(busy.until("response.done")); got != "a knows: Hi." {
		t.Errorf("got %q", got)
	}
	if code := busy.hangup(); code != 1012 || !<-left {
		t.Errorf("the busy one was closed with %d", code)
	}
	if p, err := g.dial("?model=voice", nil); err == nil || p.res.StatusCode != 503 {
		t.Errorf("a new one was let in: %v", err)
	}
}

func TestOneSeatPerTalk(t *testing.T) {
	g := newVoice(t, 2)
	g.edit(func(e *store.Edit) { e.Models[1].Members[0].MaxConcurrent = 1 })
	first, second := g.talk(), g.talk()
	if a, b := first.res.Header.Get("X-Derby2-Member"), second.res.Header.Get("X-Derby2-Member"); a != "a" || b != "b" {
		t.Errorf("got %s and %s", a, b)
	}
	_ = first.c.CloseNow()
	eventually(t, "the seat is free", func() bool { return g.s.Engine.State.Statuses(g.s.Store.Snapshot())["v-a"].Active == 0 })
	if third := g.talk(); third.res.Header.Get("X-Derby2-Member") != "a" {
		t.Error("the seat was not used again")
	}
}

func TestHangingUpEndsTheSearch(t *testing.T) {
	g := newVoice(t, 2)
	p := g.talk()
	p.send(write("Hi."), reply)
	p.until("response.done")
	g.fakes[1].Set("", fakellm.SlowFirst)
	g.fakes[0].Hangup(0)
	eventually(t, "the next member is being asked", func() bool { return g.fakes[1].Talking() == 1 })
	_ = p.c.CloseNow()
	eventually(t, "its seat is free", func() bool { return g.s.Engine.State.Statuses(g.s.Store.Snapshot())["v-b"].Active == 0 })
	g.fakes[1].Release()
	eventually(t, "no session is open", func() bool { return g.fakes[0].Talking()+g.fakes[1].Talking() == 0 })
	if st := g.s.Engine.State.Statuses(g.s.Store.Snapshot())["v-b"]; st.State != "ready" || len(g.fakes[1].Heard()) != 0 {
		t.Errorf("the next member was blamed: %+v", st)
	}
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if !g.s.Leave(ctx) {
		t.Error("the conversation is still counted")
	}
}

func TestATalkInWriting(t *testing.T) {
	g := newVoice(t, 2)
	p := g.talk()
	p.send(`{"type":"session.update","session":{"type":"realtime","output_modalities":["text"]}}`, write("I live in Lisbon."), reply)
	p.until("response.output_text.delta")
	p.until("response.done")
	g.fakes[0].Hangup(1011) // another member goes on, in writing too
	p.send(write("Where?"), reply)
	p.until("response.output_text.delta")
	done := p.until("response.done")
	part := done["response"].(obj)["output"].([]any)[0].(obj)["content"].([]any)[0].(obj)
	if part["type"] != "output_text" || part["text"] != "b knows: I live in Lisbon.; a knows: I live in Lisbon.; Where?" {
		t.Errorf("got %v", part)
	}
	if l := p.types(); slices.Contains(l, "response.output_audio.delta") {
		t.Errorf("got sound: %v", l)
	}
}

func TestATalkInWhichNothingIsSaid(t *testing.T) {
	g := newVoice(t, 1)
	g.s.Engine.Silence = 200 * time.Millisecond
	p := g.talk()
	for range 3 {
		time.Sleep(100 * time.Millisecond)
		p.send(sound(10, 0))
	}
	if code := p.hangup(); code != 1000 || p.seen[len(p.seen)-1]["error"].(obj)["code"] != "session_expired" {
		t.Errorf("closed with %d after %v", code, p.seen)
	}
	if l := g.records(0); len(l) != 0 {
		t.Errorf("logged %+v", l[0])
	}
}

func TestOddThingsAnAgentSends(t *testing.T) {
	g := newVoice(t, 1)
	p := g.talk()
	p.send(`nonsense`, `{"type":"session.update","session":{"type":"transcription"}}`)
	p.until("error")
	if e := p.until("error")["error"].(obj); !strings.Contains(fmt.Sprint(e["message"]), "/v1/audio/transcriptions") {
		t.Errorf("got %v", e)
	}
	if err := p.c.Write(t.Context(), websocket.MessageBinary, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	p.until("error")
	p.send(write("Hi."), reply)
	if got := said(p.until("response.done")); got != "a knows: Hi." {
		t.Errorf("got %q", got)
	}
}
