package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/realtime"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// maxSaid is the largest event an agent may send. OpenAI allows 15 MB of sound,
// which is 20 MB as text.
const maxSaid = 32 << 20

// protocolKey is how browsers send a key, since they can't set headers.
const protocolKey = "openai-insecure-api-key."

func fromProtocol(r *http.Request) string {
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(v, ",") {
			if k, ok := strings.CutPrefix(strings.TrimSpace(p), protocolKey); ok {
				return k
			}
		}
	}
	return ""
}

// talking is one conversation of an agent.
type talking struct {
	s     *Server
	k     *store.APIKey
	first obs.Record // what all records of it have in common
	call  *route.Call
	loop  *guard.Finding // since the last record
}

// realtime handles a voice conversation.
func (s *Server) realtime(w http.ResponseWriter, r *http.Request) {
	start, id := time.Now(), newID()
	for _, h := range []string{"X-Derby2-Request-Id", "Request-Id", "X-Request-Id"} {
		w.Header().Set(h, id)
	}
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	x := &talking{s: s, k: k, first: obs.Record{KeyID: k.ID, API: string(caps.Realtime), Trace: r.Header.Get("traceparent")}}
	if fail := x.open(w, r, id); fail != nil {
		rec := x.record(id, start)
		rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
		if x.call != nil {
			x.fill(rec, x.call.Rest())
		}
		s.Recorder.Record(rec)
		s.refuse(w, dialect.Chat, fail)
	}
}

// open finds a member and then holds the conversation. It returns an error only
// if the agent has not been let in.
func (x *talking) open(w http.ResponseWriter, r *http.Request, id string) *dialect.APIError {
	s, q := x.s, r.URL.Query()
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.Header().Set("Upgrade", "websocket")
		return &dialect.APIError{Class: dialect.BadRequest, Status: http.StatusUpgradeRequired, Type: "invalid_request_error", Message: "This address is for WebSocket connections, like wss://…/v1/realtime?model=<model>."}
	}
	switch {
	case q.Has("call_id"):
		return invalid("Calls over WebRTC or a telephone (call_id) are not supported. Connect with ?model=<model>.")
	case q.Get("intent") == "transcription":
		return invalid("This server has no realtime transcription sessions. Send recordings to /v1/audio/transcriptions, or use a conversation.")
	}
	cfg := s.Store.Snapshot()
	x.first.Model = clip(q.Get("model"))
	m, fail := s.find(cfg, x.k, q.Get("model"))
	if fail != nil {
		return fail
	}
	x.first.Model = m.ID
	if fail := fits(m, caps.Realtime); fail != nil {
		return fail
	}
	who := session.Named(r.Header, x.k.ID)
	if who.Session == "" {
		who.Session = "call " + id
	}
	x.first.Session, x.first.Agent, x.first.Parent, x.first.Client = who.Session, who.Agent, who.Parent, who.Client
	w.Header().Set("X-Derby2-Session", who.Session)

	if !s.enter() {
		return restarting()
	}
	defer s.talks.Done()
	release, fail := s.Limiter.Admit(x.k, who.Session)
	if fail != nil {
		return fail
	}
	defer release()
	ctx, done := s.track(r.Context(), x.k.ID)
	defer done()

	// From here on, conn is set before anything can be sent.
	var conn *websocket.Conn
	send := func(raw []byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return conn.Write(ctx, websocket.MessageText, raw)
	}
	to := &route.Caller{Inbox: route.NewInbox(), Send: send, Allow: x.allow, Review: x.review, Replied: x.replied, Leaving: s.leaving(),
		Latest: func(j *route.Job) {
			if cfg := s.Store.Snapshot(); cfg.Model(j.Model.ID) != nil {
				j.Config, j.Model = cfg, cfg.Model(j.Model.ID)
			}
		}}
	x.call, fail = s.Engine.Call(ctx, &route.Job{ID: id, Config: cfg, Model: m, Media: &media.Request{Service: caps.Realtime}, Header: r.Header, Identity: who}, to)
	if fail != nil {
		return fail
	}
	defer x.call.Close()
	describe(w.Header(), x.call.Info())
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"realtime"},
		// Any page may connect. What counts is the key, which no browser sends by itself.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil // it has been told
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxSaid)

	ctx, leave := context.WithCancel(ctx)
	defer leave()
	// A connection is gone when a read is cancelled, and the agent still has to
	// hear why the router ends the conversation.
	reading, enough := context.WithCancel(context.Background())
	defer enough()
	go func() {
		defer leave()
		for {
			kind, raw, err := conn.Read(reading)
			if err != nil {
				return
			}
			if kind != websocket.MessageText {
				raw = nil // which is refused as an event
			}
			if to.Inbox.Put(ctx, raw) != nil {
				return
			}
		}
	}()
	go func() {
		if route.Pinging(ctx, conn.Ping) {
			leave()
		}
	}()
	x.end(conn, send, x.call.Run(ctx))
	return nil
}

// end tells the agent why the conversation is over, and logs what is left.
func (x *talking) end(conn *websocket.Conn, send func([]byte) error, why *dialect.APIError) {
	x.call.Close()
	rest := x.call.Rest()
	rec := x.record(newID(), time.Now())
	x.fill(rec, rest)
	rec.Status = 200
	failed := why != nil && !slices.Contains([]dialect.Class{dialect.Expired, dialect.Limited, dialect.Loop}, why.Class) && why.Code != route.Restarting
	if failed { // the others are logged already, or no failure
		rec.Status, rec.Class, rec.Detail.Message = why.HTTPStatus(), string(why.Class), why.Message
	}
	if failed || rest.Cost > 0 {
		x.s.Recorder.Record(rec)
		x.s.Limiter.Spend(x.k.ID, x.first.Session, rest.Cost, 0)
	}
	if why == nil {
		return
	}
	code, reason := websocket.StatusInternalError, "The router failed in this conversation."
	switch {
	case why.Code == route.Restarting:
		code, reason = websocket.StatusServiceRestart, "The router is restarting."
	case why.Class == dialect.Denied, why.Class == dialect.Limited, why.Class == dialect.Loop:
		code, reason = websocket.StatusPolicyViolation, "The API key does not allow more."
	case why.Class == dialect.Expired:
		code, reason = websocket.StatusNormalClosure, "Nothing was said for too long."
	case why.Class == dialect.Resting, why.Class == dialect.BadRequest:
		code, reason = websocket.StatusTryAgainLater, "No member can go on with the conversation."
	}
	if send(realtime.Problem(why, "")) == nil {
		_ = conn.Close(code, reason)
	}
}

func (x *talking) record(id string, at time.Time) *obs.Record {
	rec := x.first
	rec.ID, rec.At, rec.Flags = id, at.UTC(), []string{}
	return &rec
}

func (x *talking) fill(rec *obs.Record, t *route.Turn) {
	rec.Tries, rec.Cost, rec.Detail.Attempts, rec.Detail.WaitedMS = len(t.Attempts), t.Cost, t.Attempts, t.Waited.Milliseconds()
	if len(t.Attempts) > 0 {
		rec.Member = t.Attempts[len(t.Attempts)-1].Member
	}
	if x.loop != nil {
		rec.Detail.Loop, rec.Flags, x.loop = x.loop, append(rec.Flags, "loop"), nil
	}
}

// replied logs a reply.
func (x *talking) replied(t *route.Turn) {
	r, u := t.Reply, t.Reply.Usage
	rec := x.record(newID(), r.Began)
	x.fill(rec, t)
	rec.Status, rec.Stop, rec.FirstMS, rec.DurationMS = 200, r.Status, r.First.Milliseconds(), r.Took.Milliseconds()
	rec.Input, rec.CacheRead, rec.Output = u.Text+u.Audio+u.Image-u.Cached, u.Cached, u.OutText+u.OutAudio
	if r.Fail != nil {
		rec.Class, rec.Detail.Message = string(r.Fail.Class), r.Fail.Message
	}
	if k := x.key(); k.LogPrompt {
		rec.Prompt, rec.Flags = x.call.Talk.Log(), append(rec.Flags, "prompt")
	}
	x.s.Recorder.Record(rec)
	x.s.Limiter.Spend(x.k.ID, x.first.Session, t.Cost, rec.Input+rec.CacheRead+rec.Output)
}

// key returns the API key with its present settings.
func (x *talking) key() *store.APIKey {
	if k := x.s.Store.Snapshot().Key(x.k.ID); k != nil {
		return k
	}
	return x.k
}

// allow checks the limits before a reply, and whether the agent goes in circles.
func (x *talking) allow() *dialect.APIError {
	k := x.key()
	var fail *dialect.APIError
	if found := guard.Loops(x.call.Talk.Request()); found != nil && k.Loop == store.LoopStop {
		x.loop, fail = found, stopped(found)
	} else if release, full := x.s.Limiter.Admit(k, x.first.Session); full != nil {
		fail = full
	} else {
		release() // the conversation itself counts as running
		return nil
	}
	rec := x.record(newID(), time.Now())
	x.fill(rec, &route.Turn{})
	rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
	x.s.Recorder.Record(rec)
	return fail
}

func (x *talking) review(r *dialect.Request) string {
	found := guard.Loops(r)
	if found == nil {
		return ""
	}
	if x.loop = found; x.key().Loop == store.LoopNote {
		return found.Note()
	}
	return ""
}

func stopped(f *guard.Finding) *dialect.APIError {
	no := false
	return &dialect.APIError{Class: dialect.Loop, Status: 400, Type: "invalid_request_error", Code: "loop_detected", ShouldRetry: &no,
		Message: "Stopped by the router: " + f.String() + ". This API key ends sessions that go in circles."}
}

func restarting() *dialect.APIError {
	return &dialect.APIError{Class: dialect.Overloaded, Status: 503, Type: "overloaded_error", Code: route.Restarting, Message: "The router is restarting. Send the request again."}
}

// leaving is closed once the router is about to stop.
func (s *Server) leaving() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quit == nil {
		s.quit = make(chan struct{})
	}
	return s.quit
}

// enter counts a conversation, unless the router is about to stop.
func (s *Server) enter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left {
		return false
	}
	s.talks.Add(1)
	return true
}

// Leave ends all conversations, each after the reply that is being made. It
// returns false if ctx was over first. http.Server.Shutdown knows nothing of
// them.
func (s *Server) Leave(ctx context.Context) bool {
	quit := s.leaving()
	s.mu.Lock()
	if !s.left {
		s.left = true
		close(quit)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.talks.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
