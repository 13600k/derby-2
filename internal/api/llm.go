package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// stream writes a reply as it arrives.
type stream struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	info route.Info
}

func (s *stream) Open(i route.Info) {
	s.info = i
	h := s.w.Header()
	h.Set("Content-Type", cmp.Or(i.Type, "text/event-stream"))
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	describe(h, i)
	s.w.WriteHeader(200)
}

func (s *stream) Write(b []byte) error {
	// An agent that stops reading must not hold a member's slot forever.
	_ = s.rc.SetWriteDeadline(time.Now().Add(time.Minute))
	if _, err := s.w.Write(b); err != nil {
		return err
	}
	return s.rc.Flush()
}

func describe(h http.Header, i route.Info) {
	maps.Copy(h, i.Header)
	if i.Member != "" {
		h.Set("X-Derby2-Member", header(i.Member))
		h.Set("X-Derby2-Attempts", strconv.Itoa(i.Attempts))
	}
	if len(i.Dropped) > 0 {
		h.Set("X-Derby2-Dropped", header(strings.Join(i.Dropped, ", ")))
	}
	if i.Shortened > 0 {
		h.Set("X-Derby2-Shortened", strconv.Itoa(i.Shortened))
	}
}

// header makes text safe for a header.
func header(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r > 126 {
			return '?'
		}
		return r
	}, s)
}

func newID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) model(f dialect.Format) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start, id := time.Now(), newID()
		for _, h := range []string{"X-Derby2-Request-Id", "Request-Id", "X-Request-Id"} {
			w.Header().Set(h, id)
		}
		k, fail := s.key(r)
		if fail != nil {
			s.refuse(w, f, fail)
			return
		}
		rec := &obs.Record{ID: id, At: start.UTC(), KeyID: k.ID, API: string(f), Trace: r.Header.Get("traceparent"), Flags: []string{}}
		if fail := s.serve(w, r, f, k, rec); fail != nil {
			rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
			s.refuse(w, f, fail)
		}
		rec.DurationMS = time.Since(start).Milliseconds()
		s.Recorder.Record(rec)
	}
}

// serve handles a model request. It returns an error only if nothing was
// written yet.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, f dialect.Format, k *store.APIKey, rec *obs.Record) *dialect.APIError {
	raw, fail := body(w, r)
	if fail != nil {
		return fail
	}
	codec := dialect.For(f)
	req, err := codec.DecodeRequest(raw)
	if err != nil {
		return asFailure(err)
	}
	cfg := s.Store.Snapshot()
	rec.Model = clip(req.Model)
	m, fail := s.find(cfg, k, req.Model)
	if fail != nil {
		return fail
	}
	rec.Model = m.ID
	if fail := fits(m, ""); fail != nil {
		return fail
	}

	keep := false
	if f == dialect.Responses {
		if raw, keep, fail = s.resume(cfg, k, req, raw); fail != nil {
			return fail
		}
		if req, err = codec.DecodeRequest(raw); err != nil {
			return asFailure(err)
		}
	}
	who := s.Index.Identify(r.Header, k.ID, req)
	rec.Session, rec.Agent, rec.Parent, rec.Client = who.Session, who.Agent, who.Parent, who.Client
	w.Header().Set("X-Derby2-Session", who.Session)

	if k.LogPrompt {
		rec.Prompt, rec.Flags = raw, append(rec.Flags, "prompt")
	}
	received := raw
	trail := session.Before(req) // without the router's note, which the agent won't send next time
	if found := guard.Loops(req); found != nil {
		rec.Detail.Loop, rec.Flags = found, append(rec.Flags, "loop")
		switch k.Loop {
		case store.LoopStop:
			return stopped(found)
		case store.LoopNote:
			if noted, err := guard.Note(f, raw, found); err == nil {
				if again, err := codec.DecodeRequest(noted); err == nil {
					raw, req = noted, again
				}
			}
		}
	}
	release, fail := s.Limiter.Admit(k, who.Session)
	if fail != nil {
		return fail
	}
	defer release()

	// In the other APIs, agents carry the reasoning themselves.
	var remember func(*dialect.Response)
	if f == dialect.Chat && !cfg.Settings.ForgetReasoning {
		remember = s.Recall.Restore(k.ID, trail, req)
	}

	ctx, done := s.track(r.Context(), k.ID)
	defer done()
	out := &stream{w: w, rc: http.NewResponseController(w)}
	res := s.Engine.Serve(ctx, &route.Job{ID: rec.ID, Config: cfg, Model: m, Format: f, Body: raw, Request: req, Header: r.Header, Identity: who, Sink: out, Keep: keep,
		Login: loginOf(r), Query: r.URL.RawQuery, Received: received, Remember: remember})
	s.note(rec, k, res)

	switch {
	case res.Gone:
		rec.Status, rec.Class = 499, "agent_left"
		return nil
	case res.Err != nil && res.Opened:
		rec.Status, rec.Class, rec.Detail.Message = 200, string(res.Err.Class), res.Err.Message
		return nil
	case res.Err != nil && (res.Direct || res.Raw && (res.Err.Class == dialect.BadRequest || res.Err.Class == dialect.Policy)):
		// The provider's own words, in the agent's own format.
		rec.Status, rec.Class, rec.Detail.Message = res.Err.Status, string(res.Err.Class), res.Err.Message
		describe(w.Header(), route.Info{Member: last(res).Name, Attempts: len(res.Attempts), Header: res.Err.Header})
		writeJSON(w, res.Err.Status, res.Err.Raw)
		return nil
	case res.Err != nil:
		if len(res.Attempts) > 0 {
			describe(w.Header(), route.Info{Member: last(res).Name, Attempts: len(res.Attempts)})
		}
		return res.Err
	}
	rec.Status = 200
	if keep && res.Body != nil {
		s.save(cfg, k, raw, res.Body)
	}
	if !req.Stream {
		describe(w.Header(), res.Info)
		writeJSON(w, 200, res.Body)
	}
	return nil
}

func last(res *route.Result) route.Attempt { return res.Attempts[len(res.Attempts)-1] }

func clip(s string) string { return s[:min(len(s), 128)] }

func asFailure(err error) *dialect.APIError {
	if e, ok := err.(*dialect.APIError); ok {
		return e
	}
	return invalid(err.Error())
}

// note copies what the engine found out into the record.
func (s *Server) note(rec *obs.Record, k *store.APIKey, res *route.Result) {
	rec.Tries = len(res.Attempts)
	rec.Detail.Attempts, rec.Detail.Dropped, rec.Detail.WaitedMS = res.Attempts, res.Info.Dropped, res.Waited.Milliseconds()
	rec.Detail.Recalled = res.Info.Recalled
	rec.FirstMS, rec.Cost = res.First.Milliseconds(), res.Cost
	if len(res.Attempts) > 0 {
		rec.Member = last(res).Member
	}
	if slices.ContainsFunc(res.Attempts, func(a route.Attempt) bool { return a.Short != nil }) {
		rec.Flags = append(rec.Flags, "shortened")
	}
	if res.Reply == nil {
		s.Limiter.Spend(k.ID, rec.Session, res.Cost, res.Extra)
		return
	}
	u := res.Reply.Usage
	rec.Input, rec.CacheRead, rec.CacheWrite, rec.Output, rec.Reasoning = u.Input, u.CacheRead, u.CacheWrite, u.Output, u.Reasoning
	rec.Stop = string(res.Reply.Stop.Reason)
	if res.Estimated {
		rec.Flags = append(rec.Flags, "estimated")
	}
	if res.Reply.Stop.Reason == dialect.StopRefusal && !slices.Contains(rec.Flags, "refusal") {
		rec.Flags = append(rec.Flags, "refusal")
	}
	s.Limiter.Spend(k.ID, rec.Session, res.Cost, u.Prompt()+u.Output+res.Extra)
}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	f := dialect.Messages
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, f, fail)
		return
	}
	raw, fail := body(w, r)
	if fail != nil {
		s.refuse(w, f, fail)
		return
	}
	// Decoding wants max_tokens, which a count does not have.
	full, err := dialect.EditTop(raw, map[string]any{"max_tokens": 1}, nil)
	if err != nil {
		s.refuse(w, f, invalid("The request body is not valid JSON."))
		return
	}
	req, err := dialect.For(f).DecodeRequest(full)
	if err != nil {
		s.refuse(w, f, asFailure(err))
		return
	}
	cfg := s.Store.Snapshot()
	m, fail := s.find(cfg, k, req.Model)
	if fail != nil {
		s.refuse(w, f, fail)
		return
	}
	if fail := fits(m, ""); fail != nil {
		s.refuse(w, f, fail)
		return
	}
	n := s.Engine.Count(r.Context(), &route.Job{Config: cfg, Model: m, Format: f, Body: full, Request: req, Header: r.Header, Login: loginOf(r), Query: r.URL.RawQuery, Received: raw})
	writeJSON(w, 200, encode(map[string]int{"input_tokens": n}))
}

// legacy forwards the old completions API unchanged.
func (s *Server) legacy(w http.ResponseWriter, r *http.Request) {
	start, f := time.Now(), dialect.Chat
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, f, fail)
		return
	}
	rec := &obs.Record{ID: newID(), At: start.UTC(), KeyID: k.ID, API: "completions", Status: 200, Flags: []string{}}
	w.Header().Set("X-Derby2-Request-Id", rec.ID)
	defer func() {
		rec.DurationMS = time.Since(start).Milliseconds()
		s.Recorder.Record(rec)
	}()
	fail = func() *dialect.APIError {
		raw, fail := body(w, r)
		if fail != nil {
			return fail
		}
		name, err := dialect.ModelOf(raw)
		if err != nil {
			return invalid("The request body is not valid JSON.")
		}
		cfg := s.Store.Snapshot()
		m, fail := s.find(cfg, k, name)
		if fail != nil {
			return fail
		}
		rec.Model = m.ID
		if fail := fits(m, ""); fail != nil {
			return fail
		}
		release, fail := s.Limiter.Admit(k, "completions")
		if fail != nil {
			return fail
		}
		defer release()
		ctx, done := s.track(r.Context(), k.ID)
		defer done()
		reply, member, fail := s.Engine.Legacy(ctx, &route.Job{Config: cfg, Model: m, Body: raw, Header: r.Header})
		if fail != nil {
			return fail
		}
		defer reply.Body.Close()
		w.Header().Set("Content-Type", reply.Header.Get("Content-Type"))
		w.Header().Set("X-Derby2-Member", header(member))
		w.WriteHeader(200)
		out := &stream{w: w, rc: http.NewResponseController(w)}
		buf := make([]byte, 32<<10)
		for {
			n, err := reply.Body.Read(buf)
			if n > 0 && out.Write(buf[:n]) != nil {
				rec.Status, rec.Class = 499, "agent_left"
				return nil
			}
			if err != nil {
				if err != io.EOF && context.Cause(ctx) == nil {
					rec.Class = string(dialect.Stalled)
					panic(http.ErrAbortHandler) // the only way to show that it is incomplete
				}
				return nil
			}
		}
	}()
	if fail != nil {
		rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
		s.refuse(w, f, fail)
	}
}
