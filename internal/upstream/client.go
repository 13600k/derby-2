package upstream

import (
	"bytes"
	"cmp"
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
	// Anthropic is the only address that gets the login of Claude Code. Tests
	// put a server of their own here.
	Anthropic string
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
	return &Client{version: version, secret: secret, Anthropic: store.ClaudeCodeURL, http: &http.Client{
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
	// Header holds the agent's headers. Only some are passed on.
	Header  http.Header
	Connect time.Duration
	// Login is the agent's own, for a Claude plan. Other endpoints never get it.
	Login string
	Query string // of the agent's request, also only for a Claude plan

	// Parts are a body in pieces, instead of Body, so that a large upload need
	// not be copied. Type is its content type.
	Parts [][]byte
	Type  string
	// Bearer sends the key in Authorization, whatever the endpoint's usual way.
	Bearer bool
	// Root counts the path from the server's address, without its /v1.
	Root bool
	// Once is sent as Idempotency-Key.
	Once string
}

// body returns the request body and its length. It can be called again.
func (c *Call) body() (io.Reader, int64) {
	if c.Parts == nil {
		return bytes.NewReader(c.Body), int64(len(c.Body))
	}
	var all []io.Reader
	n := 0
	for _, p := range c.Parts {
		all, n = append(all, bytes.NewReader(p)), n+len(p)
	}
	return io.MultiReader(all...), int64(n)
}

// Stream is a reply that has started.
type Stream struct {
	Header http.Header
	Body   io.ReadCloser
}

// Headers of the agent that a member of the same format gets to see. Anthropic
// adds new ones to its API and asks gateways not to filter them.
var passed = map[dialect.Format]string{dialect.Messages: "anthropic-", dialect.Responses: "openai-beta"}

// With its own login, Claude Code also tells Anthropic about itself. Anything
// else may come from a proxy on the way, and is nobody's business there.
var (
	aboutClaude = []string{"anthropic-", "x-anthropic-", "x-claude-", "x-stainless-"}
	alsoClaude  = []string{"Accept", "User-Agent", "X-App", "X-Client-Request-Id"}
	fromClaude  = []string{"Retry-After", "X-Should-Retry", "Request-Id"} // in replies, beside anthropic-*
)

func startsWith(name string, with ...string) bool {
	return slices.ContainsFunc(with, func(p string) bool { return len(name) >= len(p) && strings.EqualFold(name[:len(p)], p) })
}

// kept returns the reply headers that Claude Code reads.
func kept(h http.Header) http.Header {
	out := http.Header{}
	for k, v := range h {
		if startsWith(k, "anthropic-") || slices.Contains(fromClaude, k) {
			out[k] = v
		}
	}
	return out
}

// noOAuth removes what announces a login from the list of beta features. The
// member has a key of its own.
func noOAuth(list string) string {
	names := strings.Split(list, ",")
	names = slices.DeleteFunc(names, func(n string) bool { return strings.HasPrefix(strings.TrimSpace(n), "oauth-") })
	return strings.Join(names, ",")
}

// request builds a call to a path of an endpoint, with everything but Accept.
func (c *Client) request(ctx context.Context, call Call, path string) (*http.Request, *dialect.APIError) {
	e := call.Endpoint
	addr, own := strings.TrimRight(e.BaseURL, "/")+path, e.Auth == store.AgentLogin
	if call.Root {
		addr = rootOf(e) + path
	}
	if own {
		if call.Login == "" {
			return nil, &dialect.APIError{Class: dialect.Auth, Status: 401, Type: "authentication_error", Message: "A Claude plan only works with the login that Claude Code sends."}
		}
		if addr = c.Anthropic + path; call.Query != "" {
			addr += "?" + call.Query
		}
	}
	body, size := call.body()
	req, err := http.NewRequestWithContext(ctx, "POST", addr, body)
	if err != nil {
		return nil, &dialect.APIError{Class: dialect.Unreachable, Message: "The endpoint's address is not valid."}
	}
	req.ContentLength = size
	req.GetBody = func() (io.ReadCloser, error) { b, _ := call.body(); return io.NopCloser(b), nil }
	if own {
		for k, v := range call.Header {
			if startsWith(k, aboutClaude...) || slices.Contains(alsoClaude, k) {
				req.Header[k] = slices.Clone(v)
			}
		}
		req.Header.Set("Authorization", "Bearer "+call.Login)
	} else {
		for k, v := range call.Header {
			if p := passed[call.Format]; p == "" || !startsWith(k, p) {
				continue
			}
			for _, one := range v {
				if k == "Anthropic-Beta" {
					one = noOAuth(one)
				}
				if one != "" {
					req.Header.Add(k, one)
				}
			}
		}
		if call.Bearer {
			own := *e
			own.Auth, e = "bearer", &own
		}
		c.sign(req, e, call.Format, c.secret(e.ID))
	}
	req.Header.Set("Content-Type", cmp.Or(call.Type, "application/json"))
	if call.Once != "" {
		req.Header.Set("Idempotency-Key", call.Once)
	}
	return req, nil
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
	req, fail := c.request(ctx, call, path(call.Format, call.Model))
	if fail != nil {
		return nil, fail
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode == 200 && (kind == "text/event-stream" || kind == "") {
		s := &Stream{Header: res.Header, Body: res.Body}
		if call.Endpoint.Auth == store.AgentLogin {
			s.Header = kept(res.Header)
		}
		return s, nil
	}
	defer res.Body.Close()
	return nil, c.failure(call, res)
}

// Post sends a call to another path and returns the reply as it comes.
func (c *Client) Post(ctx context.Context, call Call, path string) (*Stream, *dialect.APIError) {
	ctx = context.WithValue(ctx, connectKey{}, cmp.Or(call.Connect, 5*time.Second))
	req, fail := c.request(ctx, call, path)
	if fail != nil {
		return nil, fail
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	if res.StatusCode != 200 {
		defer res.Body.Close()
		return nil, c.failure(call, res)
	}
	return &Stream{Header: res.Header, Body: res.Body}, nil
}

func (c *Client) failure(call Call, res *http.Response) (fail *dialect.APIError) {
	f := call.Format
	body, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
	body = redact(redact(body, c.secret(call.Endpoint.ID)), call.Login)
	if call.Endpoint.Auth == store.AgentLogin {
		defer func() { fail.Header = kept(res.Header) }()
	}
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
	return c.call(ctx, "GET", e, secret, addr, nil)
}

func (c *Client) call(ctx context.Context, method string, e *store.Endpoint, secret, addr string, payload []byte) (status int, h http.Header, body []byte, err error) {
	ctx = context.WithValue(ctx, connectKey{}, 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, method, addr, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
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
