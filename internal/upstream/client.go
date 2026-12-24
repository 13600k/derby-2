package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

type Client struct {
	http    *http.Client
	secret  func(endpointID string) string
	version string
}

type connectKey struct{}

// NewClient returns a client that looks up credentials with secret.
func NewClient(version string, secret func(endpointID string) string) *Client {
	dial := &net.Dialer{KeepAlive: 30 * time.Second}
	t := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := *dial
			d.Timeout, _ = ctx.Value(connectKey{}).(time.Duration)
			return d.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, DisableCompression: true, MaxResponseHeaderBytes: 1 << 20,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return &Client{version: version, secret: secret, http: &http.Client{
		Transport: t,
		// Following a redirect could hand the credential to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Call is one request to a member.
type Call struct {
	Endpoint *store.Endpoint
	Model    string
	Format   dialect.Format
	Body     []byte
	// Header holds the agent's headers. Only a short list is passed on.
	Header  http.Header
	Connect time.Duration
}

// Stream is a reply that has started.
type Stream struct {
	Header http.Header
	Body   io.ReadCloser
}

// Headers of the agent that a member of the same format gets to see.
var passed = map[dialect.Format][]string{
	dialect.Messages:  {"anthropic-version", "anthropic-beta"},
	dialect.Responses: {"openai-beta"},
}

const maxErrorBody = 1 << 20

func path(f dialect.Format, model string) string {
	switch f {
	case dialect.Chat:
		return "/chat/completions"
	case dialect.Responses:
		return "/responses"
	case dialect.Messages:
		return "/messages"
	}
	return "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + ":streamGenerateContent?alt=sse"
}

// Open sends a call and returns once the reply starts.
func (c *Client) Open(ctx context.Context, call Call) (*Stream, *dialect.APIError) {
	if call.Connect > 0 {
		ctx = context.WithValue(ctx, connectKey{}, call.Connect)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(call.Endpoint.BaseURL, "/")+path(call.Format, call.Model), bytes.NewReader(call.Body))
	if err != nil {
		return nil, &dialect.APIError{Class: dialect.Unreachable, Message: "The endpoint's address is not valid."}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for _, h := range passed[call.Format] {
		for _, v := range call.Header.Values(h) {
			req.Header.Add(h, v)
		}
	}
	c.sign(req, call.Endpoint, call.Format, c.secret(call.Endpoint.ID))
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode == 200 && (kind == "text/event-stream" || kind == "") {
		return &Stream{Header: res.Header, Body: res.Body}, nil
	}
	defer res.Body.Close()
	return nil, c.failure(call.Endpoint, call.Format, res)
}

// Post sends a body to a path of an endpoint and returns the reply as it comes.
func (c *Client) Post(ctx context.Context, e *store.Endpoint, f dialect.Format, path string, body []byte, agent http.Header) (*Stream, *dialect.APIError) {
	ctx = context.WithValue(ctx, connectKey{}, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(e.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, &dialect.APIError{Class: dialect.Unreachable, Message: "The endpoint's address is not valid."}
	}
	req.Header.Set("Content-Type", "application/json")
	for _, h := range passed[f] {
		for _, v := range agent.Values(h) {
			req.Header.Add(h, v)
		}
	}
	c.sign(req, e, f, c.secret(e.ID))
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	if res.StatusCode != 200 {
		defer res.Body.Close()
		return nil, c.failure(e, f, res)
	}
	return &Stream{Header: res.Header, Body: res.Body}, nil
}

func (c *Client) failure(e *store.Endpoint, f dialect.Format, res *http.Response) *dialect.APIError {
	body, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
	body = redact(body, c.secret(e.ID))
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return &dialect.APIError{Class: dialect.Unreachable, Status: 502, Message: "The endpoint answered with a redirect. Enter its final address instead."}
	}
	if res.StatusCode < 300 {
		if a := dialect.Classify(f, 0, res.Header, body); a.Status != 0 {
			return a
		}
		return &dialect.APIError{Class: dialect.Server, Status: 502, Message: "The endpoint did not stream its reply."}
	}
	return dialect.Classify(f, res.StatusCode, res.Header, body)
}

// redact removes a credential that a server repeats in its reply.
func redact(b []byte, secret string) []byte {
	if len(secret) < 6 {
		return b
	}
	return bytes.ReplaceAll(b, []byte(secret), []byte("[removed]"))
}

func (c *Client) sign(req *http.Request, e *store.Endpoint, f dialect.Format, secret string) {
	for k, v := range e.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "derby2/"+c.version)
	if f == dialect.Messages && req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if secret == "" {
		return
	}
	switch e.Auth {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+secret)
	case "x-api-key", "x-goog-api-key":
		req.Header.Set(e.Auth, secret)
	}
}

// unreachable words a transport error without the internal address in it.
func unreachable(ctx context.Context, err error) *dialect.APIError {
	why := "the connection failed"
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var ne net.Error
	switch {
	case ctx.Err() != nil:
		why = "the request was cancelled"
	case errors.As(err, &dns):
		why = "its host name could not be found"
	case errors.As(err, &cert):
		why = "its certificate is not trusted"
	case errors.Is(err, syscall.ECONNREFUSED):
		why = "it refused the connection"
	case errors.As(err, &ne) && ne.Timeout():
		why = "it did not answer in time"
	case errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET):
		why = "it closed the connection"
	}
	return &dialect.APIError{Class: dialect.Unreachable, Status: 502, Type: "api_error", Message: "Can't reach this endpoint: " + why + "."}
}

// get reads a small JSON document from an endpoint.
func (c *Client) get(ctx context.Context, e *store.Endpoint, secret, addr string) (status int, h http.Header, body []byte, err error) {
	ctx = context.WithValue(ctx, connectKey{}, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	f := dialect.Format("")
	if slices.Contains(e.Formats, dialect.Messages) {
		f = dialect.Messages
	}
	c.sign(req, e, f, secret)
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, unreachable(ctx, err)
	}
	defer res.Body.Close()
	body, err = io.ReadAll(io.LimitReader(res.Body, 32<<20))
	return res.StatusCode, res.Header, redact(body, secret), err
}
