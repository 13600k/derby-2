package route

import (
	"context"
	"slices"
	"strings"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/handoff"
	"github.com/13600k/derby-2/internal/store"
)

// half is a reply that broke off in the middle of its text. Another server that
// runs the same model can finish it, and the agent notices nothing.
type half struct {
	x      *exchange
	tokens int // about how long it is
}

// Settings whose results can't be joined from two replies.
var indivisible = []string{"n", "logprobs", "top_logprobs", "audio", "modalities", "grammar", "json_schema", "structured_outputs", "guided_json", "guided_regex", "guided_grammar", "guided_choice", "regex", "ebnf"}

// resumable reports whether another member may be able to finish a reply of this
// one. Such replies are written anew for the agent from the start, because the
// two halves need the same IDs.
func (j *Job) resumable(c *candidate) bool {
	r := j.Request
	if !r.Stream || r.Output != nil || len(r.Needs) > 0 || r.ToolChoice.Mode == "required" || r.ToolChoice.Mode == "tool" ||
		slices.ContainsFunc(r.Unmapped, func(s string) bool { return slices.Contains(indivisible, s) }) {
		return false
	}
	return slices.ContainsFunc(j.Model.Members, func(m store.Member) bool {
		o := j.Config.Endpoint(m.EndpointID)
		return o != nil && o.Enabled && m.Enabled && handoff.Twins(c.e, o)
	})
}

// leave keeps a reply that broke off, if it can be finished.
func (x *exchange) leave(err *dialect.APIError) {
	x.j.half = nil
	if x.j.broke == nil {
		x.j.broke = err
	}
	if x.w.ended || !x.j.resumable(x.c) || x.fixer == nil || !x.fixer.Midway() {
		return
	}
	for i, b := range x.col.Blocks {
		if last := i == len(x.col.Blocks)-1; last != (b.Kind == dialect.KindText) || !last && b.Kind != dialect.KindThinking {
			return // a tool call can't be taken up again in the middle
		}
	}
	if text := x.col.Blocks[len(x.col.Blocks)-1].Text; strings.TrimSpace(text) == "" {
		return
	}
	n := int(float64(dialect.Size(&dialect.Request{System: x.col.Blocks}))/x.e.State.charsPerToken(4, x.c)) + 1
	x.j.half = &half{x: x, tokens: n}
}

// heir reserves a member that can finish the reply, or returns nil.
func (e *Engine) heir(ctx context.Context, j *Job, all []*candidate, skip map[string]bool) *candidate {
	if j.half == nil {
		return nil
	}
	from := j.half.x.c
	for _, o := range all {
		if skip[o.m.ID] || !e.Cache.Same(ctx, from.e, o.e) {
			continue
		}
		own := *o
		own.heir, own.short = true, from.short
		if slices.Contains(own.e.Formats, dialect.Chat) {
			own.format = dialect.Chat // the one API in which all of them can do it
		}
		if got := e.State.pick(j, []*candidate{&own}, nil); got != nil {
			return got
		}
	}
	return nil
}

// extend adds the reply so far to the request, as its last turn.
func (h *half) extend(r *dialect.Request, to dialect.Origin, sealer *dialect.Sealer) *dialect.Request {
	out := *r
	var said []dialect.Block
	for _, b := range h.x.col.Blocks {
		if b.Kind == dialect.KindThinking {
			// The same model thought this, so the next server may see it.
			own, _ := sealer.Open(b.Thinking.Opaque)
			b = dialect.Block{Kind: b.Kind, Thinking: &dialect.Thinking{Opaque: sealer.Seal(dialect.SealedReasoning{Origin: to, Text: b.Thinking.Text, Token: dialect.Place(own.Token)})}}
		}
		said = append(said, b)
	}
	out.Turns = append(slices.Clip(r.Turns), dialect.Turn{Role: dialect.Assistant, Blocks: said})
	if out.MaxTokens > 0 {
		out.MaxTokens = max(out.MaxTokens-h.tokens, 1)
	}
	return &out
}

// follow makes an exchange go on with a reply.
func (x *exchange) follow(h *half) {
	x.before = h
	x.fixer, x.enc, x.meta, x.col = h.x.fixer, h.x.enc, h.x.meta, h.x.col
	x.col.Err = nil
	x.fixer.Resume()
}

// join fits the events of the second half to the first. It returns nil when the
// member begins anew instead of going on.
func (x *exchange) join(evs []dialect.Event) []dialect.Event {
	out := make([]dialect.Event, 0, len(evs))
	for _, e := range evs {
		switch {
		case e.Kind == dialect.EvBlockStart && e.Block.Kind == dialect.KindThinking && x.first == 0:
			return nil
		case e.Kind == dialect.EvUsage: // the agent sees one reply
			u := *e.Usage
			x.usage = u
			n := min(x.before.tokens, u.Prompt())
			fresh := min(n, u.Input)
			u.Input -= fresh
			u.CacheRead = max(u.CacheRead-(n-fresh), 0)
			u.Output += x.before.tokens
			e.Usage = &u
		}
		out = append(out, e)
	}
	return out
}
