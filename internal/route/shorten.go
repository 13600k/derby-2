package route

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/handoff"
	"github.com/13600k/derby-2/internal/store"
)

// noRoom marks an error of a conversation that could not be shortened. Agents
// get it as their API's own "too long" error.
const noRoom = "cannot_shorten"

// maxCuts is how often a conversation is shortened further when the member still
// finds it too long.
const maxCuts = 2

// advertised returns the context window agents were told about when it is larger
// than some members have, and 0 when all of them can take it.
func (j *Job) advertised() (top int) {
	if j.Model.Window != store.Largest {
		return 0
	}
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		if e := j.Config.Endpoint(m.EndpointID); e == nil || !e.Enabled || !m.Enabled {
			continue
		}
		n, _ := m.Caps().Int("context_window")
		top = max(top, n)
	}
	return top
}

// smaller reports whether the member has a smaller window than agents were told.
func (c *candidate) smaller(top int) bool {
	n, ok := c.caps.Int("context_window")
	return ok && n < top
}

// tight reports whether the conversation has to be shortened for the member.
func (e *Engine) tight(j *Job, c *candidate, top int) bool {
	return c.smaller(top) && (c.tight || j.chars > e.room(j, c))
}

// room is how many characters of a request the member can take, with space left
// for its reply.
func (e *Engine) room(j *Job, c *candidate) int {
	window, _ := c.caps.Int("context_window")
	reply := j.Request.MaxTokens
	if reply == 0 {
		reply = 4096
	}
	return int(float64(window-min(reply, window/4)) * e.State.charsPerToken(3.5, c))
}

// shorten replaces the conversation's earlier turns with a summary that the
// member itself writes, and keeps the agent on the line meanwhile.
func (e *Engine) shorten(ctx context.Context, j *Job, c *candidate, w *writer) (fail *dialect.APIError, gone bool) {
	c.short = nil
	window, _ := c.caps.Int("context_window")
	no := func(why string) *dialect.APIError {
		return &dialect.APIError{Class: dialect.TooLong, Status: 400, Type: "invalid_request_error", Code: noRoom,
			Message: fmt.Sprintf("This conversation is too long for the members that are available now (%d tokens), and the router could not shorten it: %s.", window, why)}
	}
	if c.login != "" {
		return no("a Claude plan only gets what Claude Code sends"), false
	}
	if len(j.Request.Needs) > 0 {
		return no("it uses " + strings.Join(j.Request.Needs, ", ") + ", which has to be passed on unchanged"), false
	}
	room := float64(e.room(j, c)) * math.Pow(0.6, float64(c.cuts))
	s, err := e.Summaries.Plan(j.conversation(), j.Request, int(room), e.State.charsPerToken(3.5, c))
	if err != nil {
		return no(err.Error()), false
	}
	w.info = Info{Shortened: s.Turns}
	if !s.Ready() {
		start, clock := time.Now(), e.State.now()
		if err, gone = e.write(ctx, c, s, w); gone {
			return nil, true
		}
		w.res.Cost += cost(c.caps, s.Usage)
		w.res.Extra += s.Tokens
		if err != nil {
			var bad *dialect.APIError
			if !errors.As(err, &bad) {
				return no(err.Error()), false
			}
			w.res.Attempts = append(w.res.Attempts, Attempt{Member: c.m.ID, Endpoint: c.e.ID, Name: c.name(), Model: c.m.Model, Format: c.format, Start: start.UTC(),
				MS: time.Since(start).Milliseconds(), Status: bad.Status, Class: bad.Class, Message: "While writing a summary: " + bad.Message, Short: s})
			if !bad.Class.FailOver() {
				return no("the summary failed with \"" + bad.Message + "\""), false
			}
			e.State.Fail(c, bad, clock)
			return bad, false
		}
	}
	c.short = s
	return nil, false
}

// write has the member write the summary while the agent gets signs of life.
func (e *Engine) write(ctx context.Context, c *candidate, s *handoff.Short, w *writer) (error, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := c.m.Timers.OrDefault()
	if c.slow {
		t.FirstToken = max(patient, t.FirstToken)
	}
	ask := func(ctx context.Context, r *dialect.Request) (*dialect.Response, error) {
		ctx, cancel := context.WithTimeout(ctx, seconds(t.FirstToken+t.Thinking))
		defer cancel()
		own := *c.m
		own.Format = c.format
		got, fail := e.Client.Ask(ctx, c.e, &own, r)
		if fail != nil {
			if ctx.Err() == context.DeadlineExceeded {
				return nil, &dialect.APIError{Class: dialect.FirstToken, Status: 504, Type: "api_error", Message: "The member took too long."}
			}
			return nil, fail
		}
		return got, nil
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				done <- unreadable(c.e.Name, v)
			}
		}()
		done <- s.Write(ctx, ask)
	}()
	alive := time.NewTicker(max(e.KeepAlive/3, time.Millisecond))
	defer alive.Stop()
	for {
		select {
		case err := <-done:
			return err, ctx.Err() != nil
		case <-ctx.Done():
			return nil, true
		case <-alive.C:
			if w.quiet(e.KeepAlive) && w.ping() != nil {
				return nil, true
			}
		}
	}
}
