package api

import (
	"cmp"
	"net/http"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// fits checks that a model is of a type that an API is for. service is empty
// for the APIs of language models.
func fits(m *store.LogicalModel, service caps.Service) *dialect.APIError {
	if service == "" && m.Type == caps.Language || m.Type.Offers(service) {
		return nil
	}
	paths := []string{"/v1/responses", "/v1/messages", "/v1/chat/completions"}
	if m.Type != caps.Language {
		paths = nil
		for _, a := range caps.InfoOf(m.Type).APIs {
			paths = append(paths, caps.Service(a).Path())
		}
	}
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: "wrong_api",
		Message: "The model \"" + m.ID + "\" doesn't work with this API. Its type is " + m.Type.String() + ", so call it at " + strings.Join(paths, " or ") + "."}
}

// other handles the APIs beside those for language models.
func (s *Server) other(service caps.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start, id := time.Now(), newID()
		for _, h := range []string{"X-Derby2-Request-Id", "Request-Id", "X-Request-Id"} {
			w.Header().Set(h, id)
		}
		k, fail := s.key(r)
		if fail != nil {
			s.refuse(w, dialect.Chat, fail)
			return
		}
		rec := &obs.Record{ID: id, At: start.UTC(), KeyID: k.ID, API: string(service), Trace: r.Header.Get("traceparent"), Flags: []string{}}
		cut, fail := s.relay(w, r, service, k, rec)
		if fail != nil {
			rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
			s.refuse(w, dialect.Chat, fail)
		}
		rec.DurationMS = time.Since(start).Milliseconds()
		s.Recorder.Record(rec)
		if cut {
			panic(http.ErrAbortHandler) // the only way to show that the audio is incomplete
		}
	}
}

// relay serves one request. It returns an error only if nothing was written
// yet. cut means that the reply has to end visibly broken.
func (s *Server) relay(w http.ResponseWriter, r *http.Request, service caps.Service, k *store.APIKey, rec *obs.Record) (cut bool, fail *dialect.APIError) {
	raw, fail := body(w, r)
	if fail != nil {
		return false, fail
	}
	req, fail := media.Read(service, r.Header.Get("Content-Type"), raw)
	if fail != nil {
		return false, fail
	}
	cfg := s.Store.Snapshot()
	rec.Model = clip(req.Model)
	m, fail := s.find(cfg, k, req.Model)
	if fail != nil {
		return false, fail
	}
	rec.Model = m.ID
	if fail := fits(m, service); fail != nil {
		return false, fail
	}
	who := session.Named(r.Header, k.ID)
	rec.Session, rec.Agent, rec.Parent, rec.Client = who.Session, who.Agent, who.Parent, who.Client
	if who.Session != "" {
		w.Header().Set("X-Derby2-Session", who.Session)
	}
	if k.LogPrompt {
		rec.Prompt, rec.Flags = req.Log(), append(rec.Flags, "prompt")
	}
	release, fail := s.Limiter.Admit(k, who.Session)
	if fail != nil {
		return false, fail
	}
	defer release()
	ctx, done := s.track(r.Context(), k.ID)
	defer done()

	turn := who
	turn.Session = cmp.Or(who.Session, "key "+k.ID) // in the queue, a key's unnamed requests count as one
	out := &stream{w: w, rc: http.NewResponseController(w)}
	res := s.Engine.Relay(ctx, &route.Job{ID: rec.ID, Config: cfg, Model: m, Media: req, Header: r.Header, Identity: turn, Sink: out})

	u := res.Used
	rec.Tries, rec.FirstMS, rec.Cost, rec.Input, rec.Output = len(res.Attempts), res.First.Milliseconds(), res.Cost, u.Input, u.Output
	rec.Detail.Attempts, rec.Detail.Dropped, rec.Detail.WaitedMS, rec.Detail.Used = res.Attempts, res.Info.Dropped, res.Waited.Milliseconds(), u
	if len(res.Attempts) > 0 {
		rec.Member = last(res).Member
	}
	s.Limiter.Spend(k.ID, who.Session, res.Cost, u.Input+u.Output)

	switch {
	case res.Gone:
		rec.Status, rec.Class = 499, "agent_left"
		return false, nil
	case res.Err != nil && res.Opened:
		rec.Status, rec.Class, rec.Detail.Message = 200, string(res.Err.Class), res.Err.Message
		return !strings.HasPrefix(res.Info.Type, "text/event-stream"), nil
	case res.Err != nil:
		if len(res.Attempts) > 0 {
			describe(w.Header(), route.Info{Member: last(res).Name, Attempts: len(res.Attempts)})
		}
		return false, res.Err
	}
	rec.Status = 200
	if !res.Opened {
		describe(w.Header(), res.Info)
		w.Header().Set("Content-Type", res.Info.Type)
		w.WriteHeader(200)
		_ = out.rc.SetWriteDeadline(time.Now().Add(5 * time.Minute)) // it may be large
		_, _ = w.Write(res.Body)
	}
	return false, nil
}
