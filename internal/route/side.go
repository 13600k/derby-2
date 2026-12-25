package route

import (
	"context"
	"encoding/json/v2"
	"io"
	"slices"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/upstream"
)

// Count returns the size of a prompt in tokens. It asks a member that offers
// counting, and otherwise estimates from what the members reported before.
func (e *Engine) Count(ctx context.Context, j *Job) int {
	j.chars = dialect.Size(j.Request)
	all, _ := candidates(j)
	for _, c := range all {
		if c.e.Kind != "anthropic" && c.login == "" || c.format != dialect.Messages || e.State.free(c) != nil {
			continue
		}
		body, err := j.received(c), error(nil)
		if c.login == "" {
			body, err = dialect.EditTop(j.Body, map[string]any{"model": c.m.Model}, []string{"max_tokens", "stream"})
		} else if j.Request.Model != c.m.Model {
			body, err = dialect.ReplaceModel(body, c.m.Model)
		}
		if err != nil {
			break
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		s, fail := e.Client.Post(ctx, upstream.Call{Endpoint: c.e, Format: dialect.Messages, Body: body, Header: j.Header, Login: j.Login, Query: j.Query}, "/messages/count_tokens")
		if fail != nil {
			break
		}
		defer s.Body.Close()
		var v struct {
			N int `json:"input_tokens"`
		}
		if json.UnmarshalRead(io.LimitReader(s.Body, 1<<16), &v) == nil && v.N > 0 {
			return v.N
		}
		break
	}
	per := e.State.charsPerToken(3.5, all...) // on the safe side, so agents compact early rather than late
	return int(float64(j.chars)/per) + 1
}

// charsPerToken is the lowest ratio seen at these members, and at most usual.
func (s *State) charsPerToken(usual float64, of ...*candidate) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range of {
		if h := s.health[target(c.e, c.m)]; h != nil && h.Chars > 0 {
			usual = min(usual, h.Chars)
		}
	}
	return usual
}

// free returns nil when a member is not resting.
func (s *State) free(c *candidate) *health {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resting(c)
}

// Legacy forwards a request of the old completions API, which only some servers
// still have. It moves on to the next member until one answers.
func (e *Engine) Legacy(ctx context.Context, j *Job) (*upstream.Stream, string, *dialect.APIError) {
	last := &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "invalid_request_error", Message: "No member of \"" + j.Model.ID + "\" offers the old completions API. Use /v1/chat/completions."}
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		ep := j.Config.Endpoint(m.EndpointID)
		if ep == nil || !ep.Enabled || !m.Enabled || !slices.Contains(ep.Formats, dialect.Chat) || e.State.free(&candidate{e: ep, m: m}) != nil {
			continue
		}
		body, err := dialect.ReplaceModel(j.Body, m.Model)
		if err != nil {
			return nil, "", &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: "The request body is not valid JSON."}
		}
		c, clock := &candidate{e: ep, m: m}, e.State.now()
		e.State.take(c)
		s, fail := e.Client.Post(ctx, upstream.Call{Endpoint: ep, Format: dialect.Chat, Body: body, Header: j.Header}, "/completions")
		if fail == nil {
			s.Body = &counted{ReadCloser: s.Body, c: c, s: e.State}
			return s, ep.Name, nil
		}
		c.cut = lost(fail.Class)
		e.State.release(c)
		switch {
		case fail.Status == 404 || fail.Status == 405: // the path is missing, which says nothing about its other APIs
		case !fail.Class.FailOver():
			return nil, "", fail
		default:
			e.State.Fail(c, fail, clock)
			last = fail
		}
	}
	return nil, "", last
}
