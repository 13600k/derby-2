package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// Pace is how members are asked about running videos. Zero values mean the
// defaults.
type Pace struct {
	Every time.Duration // without anyone asking
	Least time.Duration // between two questions, however often an agent asks
	Lost  time.Duration // without an answer, after which a video counts as lost
	Most  time.Duration // that a video may take
	// Patience is how long an agent that asks about a video waits for the member.
	Patience time.Duration
}

func (p Pace) filled() Pace {
	return Pace{cmp.Or(p.Every, 10*time.Second), cmp.Or(p.Least, 2*time.Second), cmp.Or(p.Lost, time.Hour), cmp.Or(p.Most, 24*time.Hour), cmp.Or(p.Patience, 5*time.Second)}
}

// film is a video that is being made.
type film struct {
	asking sync.Mutex // held while its member is asked

	mu       sync.Mutex // guards the rest, and is never held for long
	v        store.Video
	asked    time.Time
	unknown  int  // how often in a row the member did not know the job
	unwanted bool // it is to be stopped
	stopping bool // its member has been told, or is being told
}

func (f *film) now() store.Video {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v
}

func takeOf(v *store.Video) *route.Take {
	return &route.Take{Endpoint: v.Endpoint, Member: v.Member, Name: v.Name, Native: v.Native, Remote: v.Remote}
}

// studio holds the videos that are being made. What is finished is only in the
// database.
type studio struct {
	mu       sync.Mutex
	films    map[string]*film
	starting map[string]chan struct{} // closed once it is known what became of the request
}

func (d *studio) get(id string) *film {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.films[id]
}

func (d *studio) all() (out []*film) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.films {
		out = append(out, f)
	}
	return out
}

func (d *studio) add(v *store.Video) *film {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.films == nil {
		d.films = map[string]*film{}
	}
	f := &film{v: *v}
	d.films[v.ID] = f
	return f
}

// begin notes that a request is on its way to a member.
func (d *studio) begin(id string) (done func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.starting == nil {
		d.starting = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	d.starting[id] = ch
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.starting, id)
		close(ch)
	}
}

func (d *studio) wait(ctx context.Context, id string) {
	d.mu.Lock()
	ch := d.starting[id]
	d.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

const (
	lost      = "member_lost"
	cancelled = "cancelled"
)

func noVideo(id string) *dialect.APIError {
	return &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Code: "video_not_found", Message: "There is no video " + strconv.Quote(clip(id)) + " that was made with this API key."}
}

// video finds a video of an API key.
func (s *Server) video(id, keyID string) (*store.Video, *film, *dialect.APIError) {
	if f := s.studio.get(id); f != nil {
		if v := f.now(); v.KeyID == keyID && !v.Deleted {
			return &v, f, nil
		}
		return nil, nil, noVideo(id)
	}
	v, err := s.Store.Video(id, keyID)
	if err != nil {
		slog.Error("a video job could not be read", "error", err)
		return nil, nil, &dialect.APIError{Class: dialect.Server, Status: 500, Type: "api_error", Message: "The router could not read its list of videos."}
	}
	if v == nil {
		return nil, nil, noVideo(id)
	}
	return v, nil, nil
}

// shown is a video as OpenAI's API describes it.
func shown(v *store.Video) map[string]any {
	out := map[string]any{
		"id": v.ID, "object": "video", "model": v.Model, "status": cmp.Or(v.State, media.Queued), "progress": v.Progress, "created_at": v.At.Unix(),
		"completed_at": nil, "expires_at": nil, "error": nil, "prompt": nil, "size": nil, "seconds": nil, "remixed_from_video_id": nil,
		"derby2": map[string]any{"member": v.Name, "cost": v.Cost},
	}
	if v.State == media.Completed {
		out["completed_at"] = v.Ended.Unix()
	}
	if v.Expires > 0 {
		out["expires_at"] = v.Expires
	}
	if v.State == media.Failed {
		out["error"] = map[string]any{"code": cmp.Or(v.Code, "failed"), "message": v.Message}
	}
	if v.Size != "" {
		out["size"] = v.Size
	}
	if n := cmp.Or(v.Seconds, float64(v.Asked)); n > 0 {
		out["seconds"] = strconv.FormatFloat(math.Round(n*100)/100, 'f', -1, 64)
	}
	if v.From != "" {
		out["remixed_from_video_id"] = v.From
	}
	return out
}

// makeVideo handles the APIs that begin a video.
func (s *Server) makeVideo(service caps.Service) http.HandlerFunc {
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
		v, again, fail := s.begin(w, r, service, k, rec)
		if rec.DurationMS = time.Since(start).Milliseconds(); !again {
			if fail != nil && rec.Class == "" {
				rec.Status, rec.Class, rec.Detail.Message = fail.HTTPStatus(), string(fail.Class), fail.Message
			}
			s.Recorder.Record(rec)
		}
		if fail != nil {
			s.refuse(w, dialect.Chat, fail)
			return
		}
		if !again {
			s.follow(v)
		}
		writeJSON(w, 200, encode(shown(v)))
	}
}

// begin starts a video, or finds the one that the same request has begun before.
// again is true then.
func (s *Server) begin(w http.ResponseWriter, r *http.Request, service caps.Service, k *store.APIKey, rec *obs.Record) (v *store.Video, again bool, fail *dialect.APIError) {
	raw, fail := body(w, r)
	if fail != nil {
		return nil, false, fail
	}
	kind := r.Header.Get("Content-Type")
	if id := r.PathValue("id"); id != "" { // OpenAI's older way to ask for an edit
		var in map[string]jsontext.Value
		if err := json.Unmarshal(raw, &in, lenient); err != nil || in == nil {
			return nil, false, invalid("The request body has to be a JSON object.")
		}
		in["video"] = encode(map[string]string{"id": id})
		out, err := json.Marshal(in, json.Deterministic(true), lenient)
		if err != nil {
			return nil, false, invalid("The request body is not valid: " + err.Error())
		}
		raw, kind = out, "application/json"
	}
	req, fail := media.Read(service, kind, raw)
	if fail != nil {
		return nil, false, fail
	}
	name, source := req.Model, (*store.Video)(nil)
	if req.Source != "" {
		if source, _, fail = s.video(req.Source, k.ID); fail != nil {
			return nil, false, fail
		}
		name = cmp.Or(name, source.Model)
	}
	cfg := s.Store.Snapshot()
	rec.Model = clip(name)
	m, fail := s.find(cfg, k, name)
	if fail != nil {
		return nil, false, fail
	}
	rec.Model = m.ID
	if fail := fits(m, service); fail != nil {
		return nil, false, fail
	}
	if source != nil && source.State != media.Completed {
		return nil, false, invalid("The video " + source.ID + " is not finished, so it can't be used yet.")
	}

	v = &store.Video{ID: "video_" + strings.ToLower(rand.Text()), KeyID: k.ID, Print: req.Print(), At: rec.At, Model: m.ID, Service: string(service), Request: rec.ID,
		Asked: req.Seconds, Size: req.Size, From: req.Source}
	if once := r.Header.Get("Idempotency-Key"); once != "" {
		h := sha256.Sum256([]byte(once))
		v.Once = hex.EncodeToString(h[:16])
	}
	if old, fail := s.before(r, v); old != nil || fail != nil {
		return old, true, fail
	}

	who := session.Named(r.Header, k.ID)
	v.Session, rec.Session, rec.Agent, rec.Parent, rec.Client = who.Session, who.Session, who.Agent, who.Parent, who.Client
	if who.Session != "" {
		w.Header().Set("X-Derby2-Session", who.Session)
	}
	if k.LogPrompt {
		rec.Prompt, rec.Flags = req.Log(), append(rec.Flags, "prompt")
	}
	release, fail := s.Limiter.Admit(k, who.Session)
	if fail != nil {
		return nil, false, fail
	}
	defer release()

	// From here on, the job is on record, whatever happens to the router.
	known := s.studio.begin(v.ID)
	defer known()
	for {
		other, err := s.Store.AddVideo(v)
		if err != nil {
			slog.Error("a video job could not be stored; a restart would lose it", "error", err)
		}
		if other == nil {
			break
		}
		if old, fail := s.before(r, v); old != nil || fail != nil { // it came at the same moment
			return old, true, fail
		}
	}

	ctx, done := s.track(r.Context(), k.ID)
	defer done()
	turn := who
	turn.Session = cmp.Or(who.Session, "key "+k.ID)
	job := &route.Job{ID: v.ID, Config: cfg, Model: m, Media: req, Header: r.Header, Identity: turn}
	if source != nil {
		job.Source = takeOf(source)
	}
	res := s.Engine.Relay(ctx, job)
	rec.Tries, rec.Detail.Attempts, rec.Detail.Dropped, rec.Detail.WaitedMS = len(res.Attempts), res.Attempts, res.Info.Dropped, res.Waited.Milliseconds()
	if len(res.Attempts) > 0 {
		rec.Member = last(res).Member
		describe(w.Header(), route.Info{Member: last(res).Name, Attempts: len(res.Attempts), Dropped: res.Info.Dropped})
	}

	switch t := res.Take; {
	case t != nil:
		c := t.Clip
		v.Endpoint, v.Member, v.Name, v.Native, v.Remote = t.Endpoint, t.Member, t.Name, t.Native, t.Remote
		v.State, v.Progress, v.Heard = media.Queued, c.Progress, time.Now().UTC()
		s.store(v)
		if rec.Status, rec.Stop = 200, obs.Running; r.Context().Err() != nil {
			rec.Status, rec.Class = 499, "agent_left" // it finds the video in its list
		}
		return v, false, nil
	case res.Unclear:
		if fail = res.Err; fail == nil { // the agent has left meanwhile
			fail = route.Unclear(last(res).Name, last(res).Message)
		}
		v.Name, v.State, v.Ended, v.Code, v.Message = last(res).Name, media.Failed, time.Now().UTC(), dialect.OutcomeUnknown, fail.Message
		s.store(v)
		return nil, false, fail
	}
	if err := s.Store.RemoveVideo(v.ID); err != nil {
		slog.Error("a video job that was not begun could not be removed", "error", err)
	}
	if res.Gone {
		rec.Status, rec.Class = 499, "agent_left"
		return nil, false, cmp.Or(res.Err, &dialect.APIError{Class: dialect.BadRequest, Status: 499, Message: "The agent hung up."})
	}
	return nil, false, res.Err
}

// before finds the job that the same request has begun already, and waits until
// it is known what became of it.
func (s *Server) before(r *http.Request, v *store.Video) (*store.Video, *dialect.APIError) {
	n, _ := strconv.Atoi(r.Header.Get("X-Stainless-Retry-Count")) // from the SDKs of OpenAI
	look := func() (*store.Video, error) {
		if v.Once != "" {
			return s.Store.VideoOnce(v.KeyID, v.Once)
		}
		if n > 0 {
			return s.Store.VideoLike(v.KeyID, v.Print, time.Now().Add(-15*time.Minute))
		}
		return nil, nil
	}
	old, err := look()
	if old != nil && old.State == "" {
		s.studio.wait(r.Context(), old.ID)
		old, err = look()
	}
	switch {
	case err != nil:
		slog.Error("earlier video jobs could not be read", "error", err)
		return nil, nil
	case old == nil:
		return nil, nil
	case old.Print != v.Print:
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 422, Type: "invalid_request_error", Code: "idempotency_key_reused", Message: "This Idempotency-Key was used for a different request."}
	case old.Code == dialect.OutcomeUnknown:
		no := false
		return nil, &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Code: old.Code, Message: old.Message, ShouldRetry: &no}
	case old.State == "": // the agent has left
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 409, Type: "invalid_request_error", Message: "The same request is still being handled."}
	}
	if f := s.studio.get(old.ID); f != nil {
		now := f.now()
		return &now, nil
	}
	return old, nil
}

func (s *Server) store(v *store.Video) {
	if err := s.Store.SaveVideo(v); err != nil {
		slog.Error("a video job could not be stored; a restart would lose it", "error", err)
	}
}

// follow keeps asking about a video from now on.
func (s *Server) follow(v *store.Video) {
	f := s.studio.add(v)
	if k := s.Store.Snapshot().Key(v.KeyID); k == nil || !k.Active(time.Now()) { // revoked while it was begun
		s.stopFilm(f)
	}
}

// Resume takes up the videos that were being made when the router stopped. It
// has to be called before the first request.
func (s *Server) Resume() {
	l, err := s.Store.UnfinishedVideos()
	if err != nil {
		slog.Error("the running video jobs could not be read", "error", err)
	}
	for _, v := range l {
		if v.State == "" {
			v.State, v.Ended, v.Code = media.Failed, time.Now().UTC(), dialect.OutcomeUnknown
			v.Message = "The router stopped while this video was being requested, so it is not known whether a member has begun to make it."
			s.store(v)
			continue
		}
		v.Heard = time.Now().UTC() // the router was away, not the member
		s.Engine.Hold(takeOf(v))
		s.studio.add(v)
	}
}

// Follow asks about running videos until ctx ends, so that they are finished
// and charged even if no agent asks.
func (s *Server) Follow(ctx context.Context) {
	tick := time.NewTicker(s.Pace.filled().Every)
	defer tick.Stop()
	for {
		var wg sync.WaitGroup
		gate := make(chan struct{}, 8)
		for _, f := range s.studio.all() {
			gate <- struct{}{}
			wg.Go(func() {
				defer func() { <-gate }()
				s.look(ctx, f)
				if f.again() {
					s.stopFilm(f)
				}
			})
		}
		wg.Wait()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// look asks the member about a video, unless that was just done.
func (s *Server) look(ctx context.Context, f *film) {
	defer func() { // one broken answer must not end the others
		if p := recover(); p != nil {
			slog.Error("a video could not be followed", "video", f.v.ID, "panic", p)
		}
	}()
	if !f.asking.TryLock() {
		return
	}
	defer f.asking.Unlock()
	f.mu.Lock()
	pace, now, old := s.Pace.filled(), time.Now(), f.v
	early := now.Sub(f.asked) < pace.Least
	f.mu.Unlock()
	if !old.Ended.IsZero() || early || ctx.Err() != nil {
		return
	}
	cfg := s.Store.Snapshot()
	c, fail := s.Engine.Ask(ctx, cfg, takeOf(&old), false)
	if ctx.Err() != nil {
		return
	}
	late := fail == nil && now.Sub(old.At) > pace.Most && c.State != media.Completed && c.State != media.Failed
	if late {
		_, _ = s.Engine.Stop(ctx, cfg, takeOf(&old), false)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	v := &f.v
	if f.asked = time.Now(); !v.Ended.IsZero() { // stopped meanwhile
		return
	}
	gone := func(why string) {
		v.State, v.Code, v.Message = media.Failed, lost, why
		s.finish(cfg, f, &dialect.APIError{Class: "member_lost", Message: why}, 0)
	}
	switch {
	case fail != nil && fail.Code == route.Removed:
		gone(fail.Message)
		return
	case fail != nil && (fail.Status == 404 || fail.Status == 410):
		if f.unknown++; f.unknown > 1 { // once could be a server that has just started
			gone(v.Name + " no longer knows this video. It may have been restarted.")
		}
		return
	case fail != nil:
		if now.Sub(v.Heard) > pace.Lost {
			gone(v.Name + " has not said anything about this video for too long: " + fail.Message)
		}
		return
	case late:
		gone(v.Name + " was still not done after " + strconv.Itoa(int(pace.Most.Hours())) + " hours.")
		return
	}
	f.unknown, v.Heard = 0, now.UTC()
	fresh := c.State != v.State
	v.State, v.Progress = c.State, max(v.Progress, c.Progress)
	v.Seconds, v.Expires = cmp.Or(c.Seconds, v.Seconds), cmp.Or(c.Expires, v.Expires)
	if c.Size != "" {
		v.Size = c.Size
	}
	switch v.State {
	case media.Completed:
		s.finish(cfg, f, nil, s.price(cfg, v, c))
	case media.Failed:
		v.Code, v.Message = cmp.Or(c.Fail.Code, "failed"), c.Fail.Message
		s.finish(cfg, f, c.Fail, s.price(cfg, v, c))
	default:
		if fresh {
			s.store(v)
		}
	}
}

// price is what the member says that a video costs, or else what it should.
func (s *Server) price(cfg *store.Config, v *store.Video, c *media.Clip) float64 {
	if c.Priced || c.State != media.Completed {
		return c.Cost
	}
	if m := cfg.Model(v.Model); m != nil {
		for i := range m.Members {
			if m.Members[i].ID == v.Member {
				per, _ := m.Members[i].Caps().Num("price_second")
				return math.Round(per*cmp.Or(v.Seconds, float64(v.Asked))*1e6) / 1e6
			}
		}
	}
	return 0
}

// finish closes a job for good. Its lock mu is held, so that this happens once.
func (s *Server) finish(cfg *store.Config, f *film, fail *dialect.APIError, cost float64) {
	v := &f.v
	v.Ended, v.Cost = time.Now().UTC(), cost
	s.store(v)
	s.Engine.Done(cfg, v.Model, takeOf(v), v.At, fail == nil, fail)
	s.Limiter.Spend(v.KeyID, v.Session, cost, 0)
	class, seconds, now := "", cmp.Or(v.Seconds, float64(v.Asked)), *v
	if fail != nil {
		class, seconds = string(fail.Class), 0
	}
	s.Recorder.Finish(v.Request, v.Model, v.Name, class, cost, func(rec *obs.Record) {
		rec.Stop, rec.Cost, rec.DurationMS, rec.Detail.Used.Seconds = "", cost, now.Ended.Sub(now.At).Milliseconds(), seconds
		if fail != nil {
			rec.Class, rec.Detail.Message = class, now.Message
		}
	})
	s.studio.mu.Lock()
	defer s.studio.mu.Unlock()
	delete(s.studio.films, v.ID)
}

// stopFilm ends a video that nobody wants any more. If the member has no way to
// do that, it is followed to its end, because it is paid for.
func (s *Server) stopFilm(f *film) {
	f.mu.Lock()
	f.unwanted = true
	busy, old := f.stopping || !f.v.Ended.IsZero(), f.v
	f.stopping = true
	f.mu.Unlock()
	if busy {
		return
	}
	cfg := s.Store.Snapshot()
	over, fail := s.Engine.Stop(context.Background(), cfg, takeOf(&old), false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if fail != nil { // it is tried again
		slog.Warn("a video could not be stopped", "member", old.Name, "error", fail.Message)
		f.stopping = false
		return
	}
	if over && f.v.Ended.IsZero() {
		f.v.State, f.v.Code, f.v.Message = media.Failed, cancelled, "The video was stopped before it was done."
		s.finish(cfg, f, &dialect.APIError{Class: cancelled, Message: f.v.Message}, 0)
	}
}

// again reports whether the member still has to be told to stop.
func (f *film) again() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unwanted && !f.stopping && f.v.Ended.IsZero()
}

// stopFilms ends the videos of keys that are no longer valid.
func (s *Server) stopFilms(cfg *store.Config) {
	for _, f := range s.studio.all() {
		if k := cfg.Key(f.v.KeyID); k == nil || !k.Active(time.Now()) { // KeyID never changes
			go s.stopFilm(f)
		}
	}
}

// Filming lists the videos that are being made, by model.
func (s *Server) Filming() map[string][]store.Video {
	out := map[string][]store.Video{}
	for _, f := range s.studio.all() {
		if v := f.now(); v.Ended.IsZero() {
			out[v.Model] = append(out[v.Model], v)
		}
	}
	for _, l := range out {
		slices.SortFunc(l, func(a, b store.Video) int { return a.At.Compare(b.At) })
	}
	return out
}

func (s *Server) listVideos(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	q, limit := r.URL.Query(), 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			s.refuse(w, dialect.Chat, invalid("\"limit\" has to be a number from 1 to 100."))
			return
		}
		limit = n
	}
	order := cmp.Or(q.Get("order"), "desc")
	if order != "asc" && order != "desc" {
		s.refuse(w, dialect.Chat, invalid("\"order\" can be \"asc\" or \"desc\"."))
		return
	}
	l, err := s.Store.Videos(k.ID, q.Get("after"), limit+1, order == "asc")
	if err != nil {
		slog.Error("the video jobs could not be read", "error", err)
		s.refuse(w, dialect.Chat, &dialect.APIError{Class: dialect.Server, Status: 500, Type: "api_error", Message: "The router could not read its list of videos."})
		return
	}
	out := map[string]any{"object": "list", "has_more": len(l) > limit, "first_id": nil, "last_id": nil}
	data := []map[string]any{}
	for _, v := range l[:min(len(l), limit)] {
		if f := s.studio.get(v.ID); f != nil {
			*v = f.now()
		}
		data = append(data, shown(v))
	}
	if len(data) > 0 {
		out["first_id"], out["last_id"] = data[0]["id"], data[len(data)-1]["id"]
	}
	out["data"] = data
	writeJSON(w, 200, encode(out))
}

func (s *Server) oneVideo(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	id := r.PathValue("id")
	v, f, fail := s.video(id, k.ID)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	if f != nil {
		done := make(chan struct{})
		go func() { s.look(context.WithoutCancel(r.Context()), f); close(done) }()
		select {
		case <-done:
		case <-time.After(s.Pace.filled().Patience):
		}
		*v = f.now()
	}
	writeJSON(w, 200, encode(shown(v)))
}

func (s *Server) deleteVideo(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	v, f, fail := s.video(r.PathValue("id"), k.ID)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	if f != nil {
		s.stopFilm(f)
		f.mu.Lock()
		f.v.Deleted = true
		s.store(&f.v)
		f.mu.Unlock()
	} else {
		if v.Remote != "" && v.Code != cancelled && v.Code != lost {
			_, _ = s.Engine.Stop(r.Context(), s.Store.Snapshot(), takeOf(v), true) // the member deletes it by itself sooner or later
		}
		v.Deleted = true
		s.store(v)
	}
	writeJSON(w, 200, encode(map[string]any{"id": v.ID, "object": "video.deleted", "deleted": true}))
}

// videoContent passes a finished video on. The router keeps no copy.
func (s *Server) videoContent(w http.ResponseWriter, r *http.Request) {
	k, fail := s.key(r)
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	v, _, fail := s.video(r.PathValue("id"), k.ID)
	if fail == nil && v.State != media.Completed {
		fail = &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Code: "video_not_ready", Message: "The video is not finished. Its status is " + cmp.Or(v.State, media.Queued) + "."}
	}
	if fail != nil {
		s.refuse(w, dialect.Chat, fail)
		return
	}
	ctx, done := s.track(r.Context(), k.ID)
	defer done()
	from, fail := s.Engine.Play(ctx, s.Store.Snapshot(), takeOf(v), r.URL.Query().Get("variant"))
	if fail != nil {
		if fail.Class == dialect.NotFound || fail.Status == 404 || fail.Status == 410 {
			fail = &dialect.APIError{Class: dialect.NotFound, Status: 410, Type: "not_found_error", Code: "video_expired", Message: v.Name + " no longer has this video. Members delete videos after a while, so fetch them soon."}
		}
		s.refuse(w, dialect.Chat, fail)
		return
	}
	defer from.Body.Close()
	kind, _, _ := mime.ParseMediaType(from.Header.Get("Content-Type"))
	if !strings.HasPrefix(kind, "video/") && !strings.HasPrefix(kind, "image/") || kind == "image/svg+xml" {
		kind = "video/mp4"
	}
	describe(w.Header(), route.Info{Member: v.Name, Attempts: 1})
	w.Header().Set("Content-Type", kind)
	if n, err := strconv.ParseInt(from.Header.Get("Content-Length"), 10, 64); err == nil && n > 0 && from.Header.Get("Content-Encoding") == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	}
	if err := pour(w, from.Body); err != nil && r.Context().Err() == nil {
		panic(http.ErrAbortHandler) // the only way to show that it is incomplete
	}
}

// pour copies a video to the agent. Neither side may pause for more than a
// minute.
func pour(w http.ResponseWriter, from io.ReadCloser) error {
	rc, buf := http.NewResponseController(w), make([]byte, 128<<10)
	quiet := time.AfterFunc(time.Minute, func() { _ = from.Close() })
	defer quiet.Stop()
	for {
		quiet.Reset(time.Minute)
		n, err := from.Read(buf)
		quiet.Stop()
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(time.Minute))
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
