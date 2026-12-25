package route

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// Take is a video job at a member. It stays there, whatever happens.
type Take struct {
	Endpoint, Member string // IDs
	Name             string // of the endpoint
	Native           string // the member's name for the model
	Remote           string // the member's ID for the job
	Clip             *media.Clip
}

func (t *Take) target() string { return t.Endpoint + " " + t.Native }

// Unclear is what an agent hears when nobody can say whether a job was begun.
func Unclear(name, why string) *dialect.APIError {
	no := false
	return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Code: dialect.OutcomeUnknown, ShouldRetry: &no,
		Message: "It is not known whether " + name + " has begun to make this video: " + strings.TrimRight(why, ". ") + ". It was not sent to anyone else, so that you don't pay twice. Ask for it again only if that is all right."}
}

// film starts a video job. A second member is only asked if the first certainly
// has not begun, because every job costs money.
func (x *relay) film(ctx context.Context, c *candidate) *dialect.APIError {
	r := x.j.Media
	if r.Source != "" && !r.HasFilm() && x.target(c).Source == "" {
		if fail := x.source(ctx); fail != nil {
			return fail
		}
	}
	p, fail := x.plan(c, nil)
	if fail != nil {
		return fail
	}
	if ctx.Err() != nil {
		return left()
	}
	x.res.Info.Dropped = p.Dropped
	t := c.m.Timers.For(x.j.Model.Type)
	call := upstream.Call{Endpoint: c.e, Model: c.m.Model, Parts: p.Parts, Type: p.Type, Root: p.Root, Connect: seconds(t.Connect)}
	repeats := c.e.Kind == "openrouter" // it knows a repeated request by its key
	if repeats {
		call.Once = x.j.ID
	}
	var unclear *dialect.APIError
	for {
		// The agent may leave, but the router has to know what became of the job.
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), seconds(t.FirstToken))
		body, status, sent, fail := x.e.Client.Start(ctx, call, p.Path)
		if status == 0 && ctx.Err() != nil {
			fail = noAnswer()
		}
		stop()
		var clip *media.Clip
		if fail == nil {
			clip, fail = media.ReadClip(c.e.Kind, body, false)
		}
		if fail == nil && clip.ID == "" {
			fail = &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member gave the video no ID."}
		}
		if fail == nil {
			x.res.Take = &Take{Endpoint: c.e.ID, Member: c.m.ID, Name: c.name(), Native: c.m.Model, Remote: clip.ID, Clip: clip}
			return nil
		}
		if refused := status >= 300 && status < 500 || status == 503; unclear == nil && (!sent || refused) {
			return fail
		}
		if unclear == nil {
			unclear = fail
		}
		if !repeats {
			break
		}
		repeats = false
	}
	x.res.Unclear = true
	out := Unclear(c.name(), unclear.Message)
	if out.Class = unclear.Class; !out.Class.FailOver() {
		out.Class = dialect.Server
	}
	return out
}

// source fetches the video to work on from the member that made it, for one that
// has never seen it.
func (x *relay) source(ctx context.Context) *dialect.APIError {
	s := x.j.Source
	ctx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	bad := func(why string) *dialect.APIError {
		return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: unsupported, Message: "The video to work on could not be fetched from " + s.Name + ": " + why}
	}
	from, fail := x.e.Play(ctx, x.j.Config, s, "")
	if fail != nil {
		return bad(fail.Message)
	}
	defer from.Body.Close()
	b, err := io.ReadAll(io.LimitReader(from.Body, upstream.MaxFilm+1))
	switch {
	case err != nil || len(b) == 0:
		return bad("the download broke off.")
	case len(b) > upstream.MaxFilm:
		return bad("it is too large.")
	}
	x.j.Media.Film(media.File{Type: from.Header.Get("Content-Type"), Data: b})
	return nil
}

// Removed is the code of a failure because the endpoint is no longer set up.
const Removed = "endpoint_removed"

func (t *Take) endpoint(cfg *store.Config) (*store.Endpoint, *dialect.APIError) {
	if e := cfg.Endpoint(t.Endpoint); e != nil {
		return e, nil
	}
	return nil, &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Code: Removed, Message: "The endpoint " + t.Name + " was removed from the router."}
}

// Ask finds out how far a job is. whole also fetches the video, if the member
// sends it along.
func (e *Engine) Ask(ctx context.Context, cfg *store.Config, t *Take, whole bool) (*media.Clip, *dialect.APIError) {
	at, fail := t.endpoint(cfg)
	if fail != nil {
		return nil, fail
	}
	ctx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	d := media.ClipState(at.Kind, t.Remote)
	s, fail := e.Client.At(ctx, at, d.Method, d.Path, d.Root)
	if fail != nil {
		return nil, fail
	}
	b, fail := e.Client.All(ctx, at, s)
	if fail != nil {
		return nil, fail
	}
	return media.ReadClip(at.Kind, b, whole)
}

// Stop ends a job, or deletes a finished one. over reports that nothing more
// will be heard of it.
func (e *Engine) Stop(ctx context.Context, cfg *store.Config, t *Take, done bool) (over bool, fail *dialect.APIError) {
	at, fail := t.endpoint(cfg)
	if fail != nil {
		return false, fail
	}
	d := media.ClipEnd(at.Kind, t.Remote, done)
	if d.Path == "" {
		return false, nil
	}
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	s, fail := e.Client.At(ctx, at, d.Method, d.Path, d.Root)
	if fail != nil {
		return false, fail
	}
	_ = s.Body.Close()
	return d.Method == "DELETE", nil
}

// Play opens a finished video. variant is for members with OpenAI's API, which
// may also have a thumbnail.
func (e *Engine) Play(ctx context.Context, cfg *store.Config, t *Take, variant string) (*upstream.Stream, *dialect.APIError) {
	at, fail := t.endpoint(cfg)
	if fail != nil {
		return nil, fail
	}
	d := media.ClipFile(at.Kind, t.Remote)
	if variant != "" && variant != "video" {
		if d.Path == "" || strings.Contains(d.Path, "?") {
			return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Param: "variant", Message: t.Name + " only has the video itself."}
		}
		d.Path += "?variant=" + url.QueryEscape(variant)
	}
	if d.Path != "" {
		return e.Client.At(ctx, at, d.Method, d.Path, d.Root)
	}
	clip, fail := e.Ask(ctx, cfg, t, true)
	switch {
	case fail != nil:
		return nil, fail
	case clip.File != nil:
		return &upstream.Stream{Header: http.Header{"Content-Type": {clip.Type}}, Body: io.NopCloser(bytes.NewReader(clip.File))}, nil
	case clip.Link != "":
		return e.Client.File(ctx, at, e.Fetcher, clip.Link)
	}
	return nil, &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Message: t.Name + " no longer has this video."}
}

// Hold takes a job's place at its member again, after a restart.
func (e *Engine) Hold(t *Take) {
	e.State.mu.Lock()
	defer e.State.mu.Unlock()
	e.State.at(t.target()).active++
}

// Done frees a job's place, and notes how the member has done. fail is nil if
// there is a video, or if the member had no part in how it ended.
func (e *Engine) Done(cfg *store.Config, model string, t *Take, began time.Time, made bool, fail *dialect.APIError) {
	s := e.State
	s.mu.Lock()
	s.at(t.target()).active--
	s.wake()
	s.mu.Unlock()
	m, at := cfg.Model(model), cfg.Endpoint(t.Endpoint)
	if m == nil || at == nil {
		return
	}
	for i := range m.Members {
		if mem := &m.Members[i]; mem.ID == t.Member {
			c := &candidate{e: at, m: mem, kind: upstream.KindOf(at.Kind), caps: mem.Caps(), index: i, model: m}
			if made {
				s.Succeed(c, Outcome{Started: began, First: s.now().Sub(began)})
			} else if fail != nil && fail.Class.FailOver() {
				s.Fail(c, fail, s.now())
			}
		}
	}
}
