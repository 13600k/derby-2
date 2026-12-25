// Package api is the server agents talk to.
package api

import (
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

const (
	maxBody  = 64 << 20
	maxDepth = 200
)

type Server struct {
	Store    *store.Store
	Engine   *route.Engine
	Index    *session.Index
	Recall   *session.Recall
	Limiter  *guard.Limiter
	Recorder *obs.Recorder
	Version  string

	// Pace is how often members are asked about running videos.
	Pace   Pace
	studio studio

	mu   sync.Mutex
	open map[string]map[*call]bool // running requests by key

	talks sync.WaitGroup // realtime conversations
	quit  chan struct{}
	left  bool
}

// call is a request that is being served.
type call struct {
	stop context.CancelCauseFunc
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.model(dialect.Chat))
	mux.HandleFunc("POST /v1/responses", s.model(dialect.Responses))
	mux.HandleFunc("POST /v1/messages", s.model(dialect.Messages))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.countTokens)
	mux.HandleFunc("POST /v1/completions", s.legacy)
	for _, v := range caps.Relayed {
		mux.HandleFunc("POST "+v.Path(), s.other(v))
	}
	mux.HandleFunc("GET "+caps.Realtime.Path(), s.realtime)
	for _, v := range []caps.Service{caps.Videos, caps.VideoEdits, caps.VideoExtensions} {
		mux.HandleFunc("POST "+v.Path(), s.makeVideo(v))
	}
	mux.HandleFunc("POST /v1/videos/{id}/remix", s.makeVideo(caps.VideoEdits))
	mux.HandleFunc("GET /v1/videos", s.listVideos)
	mux.HandleFunc("GET /v1/videos/{id}", s.oneVideo)
	mux.HandleFunc("DELETE /v1/videos/{id}", s.deleteVideo)
	mux.HandleFunc("GET /v1/videos/{id}/content", s.videoContent)
	mux.HandleFunc("POST /v2/rerank", s.other(caps.Reranking)) // where Cohere's SDK looks for it
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /v1/models/{id...}", s.oneModel)
	mux.HandleFunc("GET /v1/responses/{id}", s.storedReply)
	mux.HandleFunc("DELETE /v1/responses/{id}", s.deleteReply)
	mux.HandleFunc("GET /v1/responses/{id}/input_items", s.storedInput)
	mux.HandleFunc("GET /llms.txt", s.llms)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, []byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "derby2. See /llms.txt for how to use it.\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.refuse(w, formatOf(r.URL.Path), &dialect.APIError{Class: dialect.BadRequest, Status: 404, Type: "invalid_request_error", Code: "unknown_url",
			Message: "There is nothing at " + r.Method + " " + r.URL.Path + ". This server offers " + offered() + ". See /llms.txt."})
	})
	return s.safe(mux)
}

// safe keeps one broken request from taking the server down.
func (s *Server) safe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("a request failed inside the router", "path", r.URL.Path, "panic", v)
				s.refuse(w, formatOf(r.URL.Path), &dialect.APIError{Class: dialect.Server, Status: 500, Type: "api_error", Message: "The router failed on this request."})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func offered() string {
	paths := []string{"/v1/responses", "/v1/messages", "/v1/chat/completions"}
	for _, v := range caps.Services {
		paths = append(paths, v.Path())
	}
	return strings.Join(paths, ", ") + " and /v1/models"
}

func formatOf(path string) dialect.Format {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return dialect.Messages
	case strings.HasPrefix(path, "/v1/responses"):
		return dialect.Responses
	}
	return dialect.Chat
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func encode(v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return b
}

// refuse writes an error in the format of the API that was called.
func (s *Server) refuse(w http.ResponseWriter, f dialect.Format, e *dialect.APIError) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.RetryAfter.Seconds()))))
	}
	if e.ShouldRetry != nil {
		w.Header().Set("X-Should-Retry", strconv.FormatBool(*e.ShouldRetry))
	}
	writeJSON(w, e.HTTPStatus(), dialect.For(f).EncodeError(e))
}

// ownKey is the header for the router's key when Authorization holds something
// else: the login that Claude Code keeps for a Claude plan.
const ownKey = "X-Derby2-Key"

func bearer(r *http.Request) string {
	if scheme, v, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "bearer") {
		return strings.TrimSpace(v)
	}
	return ""
}

// loginOf returns the login that Claude Code sent for a Claude plan. Anthropic
// allows it for Claude Code alone, so other agents never get to use theirs.
func loginOf(r *http.Request) string {
	v := bearer(r)
	if r.Header.Get(ownKey) == "" || store.IsKey(v) || !strings.HasPrefix(r.UserAgent(), "claude-cli/") {
		return ""
	}
	return v
}

// key finds the API key of a request.
func (s *Server) key(r *http.Request) (*store.APIKey, *dialect.APIError) {
	plain := r.Header.Get(ownKey)
	if plain == "" {
		plain = bearer(r)
	}
	if plain == "" {
		plain = r.Header.Get("x-api-key")
	}
	if plain == "" {
		plain = fromProtocol(r)
	}
	denied := func(msg string) *dialect.APIError {
		return &dialect.APIError{Class: dialect.Denied, Status: 401, Type: "authentication_error", Code: "invalid_api_key", Message: msg}
	}
	if plain == "" {
		return nil, denied("No API key was sent. Use the header \"Authorization: Bearer <key>\" or \"x-api-key: <key>\".")
	}
	k := s.Store.Snapshot().KeyByHash(store.HashKey(plain))
	switch {
	case k == nil && strings.HasPrefix(plain, "sk-ant-oat"):
		return nil, denied("This is a Claude login, not a key of this router. Send the router's key as well, in the header \"x-derby2-key: <key>\". In Claude Code, set it with ANTHROPIC_CUSTOM_HEADERS.")
	case k == nil:
		return nil, denied("This API key is not known. Keys are made in the router's web UI.")
	case k.Revoked != nil:
		return nil, denied("This API key was revoked.")
	case !k.Active(time.Now()):
		return nil, denied("This API key has expired.")
	}
	return k, nil
}

func tooLarge() *dialect.APIError {
	return &dialect.APIError{Class: dialect.TooLong, Status: 413, Type: "request_too_large", Message: "The request body is larger than 64 MB."}
}

func invalid(msg string) *dialect.APIError {
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: msg}
}

// body reads a request within limits on size, time and nesting.
func body(w http.ResponseWriter, r *http.Request) ([]byte, *dialect.APIError) {
	if r.ContentLength > maxBody { // don't make the agent send it all first
		w.Header().Set("Connection", "close")
		return nil, tooLarge()
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(2 * time.Minute))
	defer rc.SetReadDeadline(time.Time{})
	in := io.Reader(http.MaxBytesReader(w, r.Body, maxBody))
	switch enc := strings.ToLower(r.Header.Get("Content-Encoding")); enc {
	case "", "identity":
	case "gzip":
		z, err := gzip.NewReader(in)
		if err != nil {
			return nil, invalid("The request body is not valid gzip.")
		}
		in = io.LimitReader(z, maxBody+1) // a small archive can unpack to gigabytes
	default:
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 415, Type: "invalid_request_error", Message: "Send the request body uncompressed or as gzip."}
	}
	b, err := io.ReadAll(in)
	var big *http.MaxBytesError
	if errors.As(err, &big) || len(b) > maxBody {
		return nil, tooLarge()
	}
	if err != nil {
		return nil, invalid("The request body could not be read.")
	}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
		return b, nil // a sound file is no JSON
	}
	if err := dialect.CheckDepth(b, maxDepth); err != nil {
		return nil, invalid("The request body is nested too deeply.")
	}
	return b, nil
}

// track registers a running request, so that revoking its key can end it.
func (s *Server) track(ctx context.Context, keyID string) (context.Context, func()) {
	ctx, stop := context.WithCancelCause(ctx)
	c := &call{stop: stop}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]map[*call]bool{}
	}
	if s.open[keyID] == nil {
		s.open[keyID] = map[*call]bool{}
	}
	s.open[keyID][c] = true
	return ctx, func() {
		stop(nil)
		s.mu.Lock()
		defer s.mu.Unlock()
		if delete(s.open[keyID], c); len(s.open[keyID]) == 0 {
			delete(s.open, keyID)
		}
	}
}

func (s *Server) end(keyID string, why *dialect.APIError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.open[keyID] {
		c.stop(why)
	}
}

// Running counts open requests by key.
func (s *Server) Running() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, m := range s.open {
		out[k] = len(m)
	}
	return out
}

// Enforce ends the open requests of keys that are no longer valid, and forgets
// what was remembered for them. It runs after every change of settings, and now
// and then for keys that expire.
func (s *Server) Enforce(cfg *store.Config) {
	valid := func(id string) bool {
		k := cfg.Key(id)
		return k != nil && k.Active(time.Now())
	}
	for id := range s.Running() {
		if !valid(id) {
			s.end(id, &dialect.APIError{Class: dialect.Denied, Status: 401, Type: "authentication_error", Code: "invalid_api_key", Message: "This API key was revoked or has expired."})
		}
	}
	s.Recall.Prune(func(id string) bool { return !cfg.Settings.ForgetReasoning && valid(id) })
	s.stopFilms(cfg)
}

// StopAll ends every open request, when a shutdown has waited long enough.
func (s *Server) StopAll() {
	for id := range s.Running() {
		s.end(id, restarting())
	}
}

// find resolves a model name for a key.
func (s *Server) find(cfg *store.Config, k *store.APIKey, name string) (*store.LogicalModel, *dialect.APIError) {
	if m := cfg.Model(name); m != nil && k.Allows(m.ID) {
		return m, nil
	}
	var have []string
	for _, m := range cfg.Models {
		if k.Allows(m.ID) {
			have = append(have, m.ID)
		}
	}
	msg := "There is no model named " + strconv.Quote(name) + "."
	if name == "" {
		msg = "The request does not name a model."
	}
	if len(have) == 0 {
		msg += " No models are set up for this key yet."
	} else {
		msg += " Available: " + strings.Join(have, ", ") + "."
	}
	return nil, &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Code: "model_not_found", Message: msg}
}

// Entries describes the models a key may use.
func (s *Server) Entries(cfg *store.Config, allowed func(string) bool) []caps.Entry {
	states := s.Engine.State.Statuses(cfg)
	var out []caps.Entry
	for i := range cfg.Models {
		if m := &cfg.Models[i]; allowed(m.ID) {
			e := Describe(cfg, m, states, nil)
			out = append(out, e)
			for _, a := range m.Aliases {
				alias := e
				alias.ID, alias.AliasOf = a, m.ID
				out = append(out, alias)
			}
		}
	}
	return out
}

func widen(s **caps.Spread, v float64) {
	if v <= 0 {
		return
	}
	v = math.Round(v*10) / 10
	if *s == nil {
		*s = &caps.Spread{Min: v, Max: v}
		return
	}
	(*s).Min, (*s).Max = min((*s).Min, v), max((*s).Max, v)
}

// Describe sums up a logical model. leaveOut names members to ignore, for
// previews.
func Describe(cfg *store.Config, m *store.LogicalModel, states map[string]route.Status, leaveOut map[string]bool) caps.Entry {
	e := caps.Entry{ID: m.ID, Type: m.Type, Aliases: m.Aliases, Name: m.Name, Description: m.Description, Created: m.Created, Members: []caps.MemberInfo{}}
	var sets []caps.Named
	var cached, success, measured float64
	for i := range m.Members {
		x := &m.Members[i]
		ep := cfg.Endpoint(x.EndpointID)
		if ep == nil || !ep.Enabled || !x.Enabled || leaveOut[x.ID] {
			continue
		}
		set, st := x.Caps(), states[x.ID]
		if _, known := set.Int("dimensions"); !known && m.Type == caps.Embedding && m.Reference != nil {
			set.Put("dimensions", m.Reference.Size, caps.Tested) // others are not used
		}
		sets = append(sets, caps.Named{Name: ep.Name, Set: set})
		values := map[string]any{}
		for k, v := range set {
			values[k] = v.V
		}
		f := x.Format
		if f == "" && len(ep.Formats) > 0 {
			f = ep.Formats[0]
		}
		e.Members = append(e.Members, caps.MemberInfo{Name: ep.Name, State: st.State, Format: string(f), Values: values})
		if st.State == "ready" {
			e.Ready++
		}
		widen(&e.Live.FirstTokenMS, st.FirstMS)
		widen(&e.Live.TokensPerSec, st.PerSecond)
		if st.Measured {
			measured++
			cached += st.CacheRate
			success += st.Success
		}
	}
	if measured > 0 {
		a, b := math.Round(cached/measured*1000)/1000, math.Round(success/measured*1000)/1000
		e.Live.CacheHitRate, e.Live.Uptime = &a, &b
	}
	e.Merged = caps.MergeAs(m.Type, sets, m.Window == store.Largest)
	return e
}
