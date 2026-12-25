package route

import (
	"context"
	"fmt"
	"slices"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// Probe finds out by trying what a member can do. It makes one picture at most,
// because those cost the most.
func (e *Engine) Probe(ctx context.Context, cfg *store.Config, m *store.LogicalModel, mem *store.Member) (caps.Set, []upstream.Test, *dialect.APIError) {
	ep := cfg.Endpoint(mem.EndpointID)
	if m.Type == caps.Language {
		defer e.State.trial(ctx, ep, mem, upstream.AtOnce)()
		return e.Client.Probe(ctx, ep, mem)
	}
	e.State.forget(ep, mem)
	if m.Type == caps.RealtimeVoice {
		turns, fail := e.greet(ctx, &candidate{e: ep, m: mem, kind: upstream.KindOf(ep.Kind), caps: mem.Caps(), model: m})
		if fail != nil {
			return nil, nil, fail
		}
		found := caps.Set{}
		found.Put("turn_detection", turns, caps.Tested)
		return found, []upstream.Test{{Name: "Holds a conversation", Result: "yes"}, {Name: "Notices when someone stops talking", Result: map[bool]string{true: "yes", false: "no"}[turns]}}, nil
	}
	first := m.Reference == nil
	if fail := e.Test(ctx, cfg, m, mem); fail != nil {
		return nil, nil, fail
	}
	found, tests, known := caps.Set{}, []upstream.Test{}, mem.Caps()
	note := func(name string, fail *dialect.APIError) (yes, sure bool) {
		t := upstream.Test{Name: name, Result: "yes"}
		if fail != nil {
			t.Result, t.Detail = "unclear", fail.Message
			if fail.Class == dialect.BadRequest || fail.Class == dialect.NotFound {
				t.Result = "no"
			}
		}
		tests = append(tests, t)
		return fail == nil, t.Result != "unclear"
	}
	// try leaves out what is known so far, so that everything is really tried.
	try := func(r *media.Request, audio string) *dialect.APIError {
		c := &candidate{e: ep, m: mem, kind: upstream.KindOf(ep.Kind), caps: caps.Set{}, model: m}
		x := &relay{e: e, j: &Job{Config: cfg, Model: m, Media: r, Header: map[string][]string{}, Sink: void{}}, res: &Result{}, audio: audio}
		fail, _ := x.try(ctx, c)
		return fail
	}

	switch m.Type {
	case caps.Embedding:
		if note("Gives vectors", nil); !first {
			e.State.mu.Lock()
			l, _ := e.State.alike(m, ep, mem)
			e.State.mu.Unlock()
			note("Same vectors as the other members", nil)
			tests[len(tests)-1].Detail = fmt.Sprintf("%.3f alike, at least %.2f is needed.", l.Value, store.SameVectors)
		}
		size, fail := e.shorter(ctx, cfg, m, mem)
		if size > 0 {
			found.Put("dimensions", size, caps.Tested)
		}
		if yes, sure := note("Shorter vectors on request", fail); sure {
			found.Put("shorter_vectors", yes, caps.Tested)
		}
	case caps.Rerank:
		note("Scores every document", nil)
	case caps.Transcription:
		note("Transcribes", nil)
		formats := []string{"json", "text"}
		if l, _ := known.List("transcript_formats"); slices.Contains(l, "diarized_json") {
			formats = append(formats, "diarized_json")
		}
		yes, sure := note("Times and subtitles", try(media.Sample(m.Type, known, "response_format", "verbose_json"), ""))
		if yes {
			formats = append(formats, "srt", "vtt", "verbose_json")
		}
		if sure {
			found.Put("transcript_formats", formats, caps.Tested)
		}
		r := media.Sample(m.Type, known)
		r.Service = caps.Translations
		if ep.Services != nil && !slices.Contains(ep.Services, r.Service) {
			found.Put("translates", false, caps.Tested)
		} else if yes, sure := note("Translates into English", try(r, "")); sure {
			found.Put("translates", yes, caps.Tested)
		}
	case caps.Speech:
		note("Speaks", nil)
		all, certain := []string{}, true
		for _, f := range caps.Lookup("audio_formats").Options {
			yes, sure := note(f+" audio", try(media.Sample(m.Type, known, "response_format", f), f))
			if certain = certain && sure; yes {
				all = append(all, f)
			}
		}
		if certain {
			found.Put("audio_formats", all, caps.Tested)
		}
	case caps.Image:
		note("Draws a picture", nil)
	case caps.Video:
		note("Takes requests for videos", nil)
		tests[0].Detail = "No video was made for this test, because that costs money and takes minutes."
	}
	return found, tests, nil
}

// shorter asks for vectors of half the length, and returns the full length.
func (e *Engine) shorter(ctx context.Context, cfg *store.Config, m *store.LogicalModel, mem *store.Member) (size int, fail *dialect.APIError) {
	ep := cfg.Endpoint(mem.EndpointID)
	c := &candidate{e: ep, m: mem, kind: upstream.KindOf(ep.Kind), caps: caps.Set{}, model: m}
	r := media.Sample(caps.Embedding, nil)
	x := &relay{e: e, j: &Job{Config: cfg, Model: m, Media: r, Header: map[string][]string{}, Sink: void{}}, res: &Result{}}
	got, _, fail := x.vectors(ctx, c, media.Strings(media.TestTexts[0]))
	if fail != nil {
		return 0, fail
	}
	size = len(got[0])
	if r.Dimensions = size / 2; r.Dimensions == 0 {
		return size, nil
	}
	_, _, fail = x.vectors(ctx, c, media.Strings(media.TestTexts[0]))
	return size, fail
}
