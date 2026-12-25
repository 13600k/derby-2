package upstream

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/coder/websocket"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// maxLive is the largest realtime event. OpenAI's limit for audio is 15 MB.
const maxLive = 32 << 20

// Live opens a realtime session at a member.
func (c *Client) Live(ctx context.Context, call Call) (*websocket.Conn, *dialect.APIError) {
	if call.Connect > 0 {
		ctx = context.WithValue(ctx, connectKey{}, call.Connect)
	}
	return c.dial(ctx, call.Endpoint, c.secret(call.Endpoint.ID), call.Model)
}

func (c *Client) dial(ctx context.Context, e *store.Endpoint, secret, model string) (*websocket.Conn, *dialect.APIError) {
	addr := strings.TrimRight(e.BaseURL, "/") + "/realtime"
	if model != "" {
		addr += "?model=" + url.QueryEscape(model)
	}
	req := &http.Request{Header: http.Header{}}
	c.sign(req, e, "", secret)
	conn, res, err := websocket.Dial(ctx, addr, &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: req.Header})
	if err == nil {
		conn.SetReadLimit(maxLive)
		return conn, nil
	}
	if res == nil || res.StatusCode == http.StatusSwitchingProtocols {
		return nil, unreachable(ctx, err)
	}
	if res.StatusCode < 300 {
		return nil, &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Message: "The endpoint has no realtime API at this address."}
	}
	if res.Body == nil {
		res.Body = http.NoBody
	}
	defer func() { _, _ = io.Copy(io.Discard, res.Body) }()
	return nil, c.failure(Call{Endpoint: e, Format: dialect.Chat}, res)
}
