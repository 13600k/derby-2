package upstream

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/coder/websocket"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// maxLive is the largest realtime event. OpenAI's limit for audio is 15 MB.
const maxLive = 32 << 20

// Session is an open realtime session at a member.
type Session struct {
	conn   *websocket.Conn
	secret string
}

// Live opens a realtime session at a member.
func (c *Client) Live(ctx context.Context, call Call) (*Session, *dialect.APIError) {
	if call.Connect > 0 {
		ctx = context.WithValue(ctx, connectKey{}, call.Connect)
	}
	secret := c.secret(call.Endpoint.ID)
	conn, fail := c.dial(ctx, call.Endpoint, secret, call.Model)
	if fail != nil {
		return nil, fail
	}
	return &Session{conn, secret}, nil
}

// Recv returns the next event. The session is over after an error, which is an
// *APIError.
func (s *Session) Recv(ctx context.Context) ([]byte, error) {
	for {
		kind, b, err := s.conn.Read(ctx)
		if err != nil {
			return nil, ended(err)
		}
		if kind != websocket.MessageText {
			continue
		}
		if s.secret != "" && bytes.Contains(b, []byte(s.secret)) {
			b = redact(b, s.secret)
		}
		return b, nil
	}
}

func ended(err error) *dialect.APIError {
	e := &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error"}
	switch code := websocket.CloseStatus(err); code {
	case -1:
		e.Class, e.Message = dialect.Unreachable, "The connection to the member broke."
	case websocket.StatusNormalClosure, websocket.StatusGoingAway:
		e.Class, e.Message = dialect.Expired, "The member ended the session."
	case websocket.StatusTryAgainLater, websocket.StatusServiceRestart:
		e.Class, e.Status, e.Message = dialect.Overloaded, 503, "The member ended the session because it is busy or restarting."
	default:
		e.Message = "The member ended the session with code " + strconv.Itoa(int(code)) + "."
	}
	return e
}

// Send sends an event.
func (s *Session) Send(ctx context.Context, raw []byte) error {
	if err := s.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return ended(err)
	}
	return nil
}

// Ping waits for a sign of life. Recv has to be running.
func (s *Session) Ping(ctx context.Context) error { return s.conn.Ping(ctx) }

// Close ends the session politely, which may take a moment.
func (s *Session) Close() { _ = s.conn.Close(websocket.StatusNormalClosure, "") }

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
