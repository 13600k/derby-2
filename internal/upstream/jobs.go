package upstream

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// MaxFilm is the largest video that is held in memory. As base64 inside JSON it
// is a third larger.
const MaxFilm = 200 << 20

// Start sends a job that costs money and returns the answer. status is 0 if none
// came. sent is false only if the member can't have received the whole request,
// so that it certainly has not begun.
func (c *Client) Start(ctx context.Context, call Call, path string) (body []byte, status int, sent bool, fail *dialect.APIError) {
	ctx = context.WithValue(ctx, connectKey{}, cmp.Or(call.Connect, 5*time.Second))
	var out atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { out.Store(true) },
		WroteRequest: func(i httptrace.WroteRequestInfo) { out.Store(i.Err == nil) },
	})
	req, fail := c.request(ctx, call, path)
	if fail != nil {
		return nil, 0, false, fail
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, 0, out.Load(), unreachable(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, res.StatusCode, true, c.failure(call, res)
	}
	body, err = io.ReadAll(io.LimitReader(res.Body, 2*MaxFilm))
	if err != nil {
		return nil, res.StatusCode, true, unreachable(ctx, err)
	}
	return redact(body, c.secret(call.Endpoint.ID)), res.StatusCode, true, nil
}

// At calls an address of an endpoint that belongs to one of its jobs. path is
// escaped. root means that it counts from the server's address, without its /v1.
func (c *Client) At(ctx context.Context, e *store.Endpoint, method, path string, root bool) (*Stream, *dialect.APIError) {
	base := strings.TrimRight(e.BaseURL, "/")
	if root {
		base = rootOf(e)
	}
	return c.do(ctx, e, method, base+path)
}

func (c *Client) do(ctx context.Context, e *store.Endpoint, method, addr string) (*Stream, *dialect.APIError) {
	ctx = context.WithValue(ctx, connectKey{}, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, method, addr, nil)
	if err != nil {
		return nil, &dialect.APIError{Class: dialect.Unreachable, Message: "The endpoint's address is not valid."}
	}
	c.sign(req, e, "", c.secret(e.ID))
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		defer res.Body.Close()
		return nil, c.failure(Call{Endpoint: e}, res)
	}
	return &Stream{Header: res.Header, Body: res.Body}, nil
}

// All reads a whole answer.
func (c *Client) All(ctx context.Context, e *store.Endpoint, s *Stream) ([]byte, *dialect.APIError) {
	defer s.Body.Close()
	b, err := io.ReadAll(io.LimitReader(s.Body, 2*MaxFilm))
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	return redact(b, c.secret(e.ID)), nil
}

// File opens a link to a finished video. The endpoint's key goes along only if
// the link leads to the endpoint itself. Any other has to be public.
func (c *Client) File(ctx context.Context, e *store.Endpoint, f *Fetcher, link string) (*Stream, *dialect.APIError) {
	to, err := url.Parse(link)
	base, bad := url.Parse(e.BaseURL)
	if err == nil && bad == nil && to.User == nil && to.Scheme == base.Scheme && strings.EqualFold(to.Host, base.Host) {
		return c.do(ctx, e, "GET", link)
	}
	res, err := f.Open(ctx, link)
	if err != nil {
		return nil, &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member's link to the video could not be opened: " + err.Error() + "."}
	}
	return &Stream{Header: res.Header, Body: res.Body}, nil
}
