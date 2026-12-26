package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/api"
	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

type Server struct {
	Store   *store.Store
	Agents  *api.Server
	Client  *upstream.Client
	Catalog *Catalog
	Files   fs.FS
	Version string
	Started time.Time
	gate    *gate
}

type obj = map[string]any

// failure is an error for the person using the UI.
type failure struct {
	status int
	msg    string
}

func (f failure) Error() string { return f.msg }

func bad(format string, a ...any) error { return failure{422, fmt.Sprintf(format, a...)} }

var missing = failure{404, "That does not exist any more."}

func reply(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		slog.Error("an admin reply could not be written", "error", err)
		status, b = 500, []byte(`{"error":"The router could not write its answer."}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

type handler func(w http.ResponseWriter, r *http.Request) (any, error)

func (s *Server) wrap(open bool, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !open && !s.gate.valid(r) {
			reply(w, 401, obj{"error": "Please sign in."})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		v, err := h(w, r)
		var f failure
		switch {
		case errors.As(err, &f):
			reply(w, f.status, obj{"error": f.msg})
		case err != nil:
			reply(w, 422, obj{"error": err.Error()})
		case v != nil:
			reply(w, 200, v)
		}
	}
}

func read(r *http.Request, v any) error {
	if err := json.UnmarshalRead(r.Body, v); err != nil {
		return failure{400, "The request could not be read: " + err.Error()}
	}
	return nil
}

func (s *Server) Handler() http.Handler {
	s.gate = newGate()
	mux := http.NewServeMux()
	open := func(p string, h handler) { mux.HandleFunc(p, s.wrap(true, h)) }
	on := func(p string, h handler) { mux.HandleFunc(p, s.wrap(false, h)) }

	open("GET /api/session", s.session)
	open("POST /api/setup", s.setup)
	open("POST /api/login", s.login)
	on("POST /api/logout", s.logout)
	on("POST /api/password", s.password)
	on("GET /api/state", s.state)
	on("GET /api/live", s.live)
	on("POST /api/detect", s.detect)
	on("POST /api/endpoints", s.addEndpoint)
	on("PUT /api/endpoints/{id}", s.editEndpoint)
	on("DELETE /api/endpoints/{id}", s.deleteEndpoint)
	on("GET /api/endpoints/{id}/models", s.endpointModels)
	on("POST /api/endpoints/{id}/clear", s.clear)
	on("POST /api/endpoints/{id}/refresh", s.refresh)
	on("POST /api/models", s.addModel)
	on("PUT /api/models/{id...}", s.editModel)
	on("DELETE /api/models/{id...}", s.deleteModel)
	on("POST /api/preview", s.preview)
	on("POST /api/decide", s.decide)
	on("POST /api/start-over", s.startOver)
	on("POST /api/members/{id}/test", s.test)
	on("POST /api/keys", s.addKey)
	on("PUT /api/keys/{id}", s.editKey)
	on("POST /api/keys/{id}/revoke", s.revokeKey)
	on("DELETE /api/keys/{id}", s.deleteKey)
	on("PUT /api/settings", s.settings)
	on("GET /api/requests", s.requests)
	on("GET /api/requests/{id}", s.request)
	on("GET /api/requests/{id}/prompt", s.prompt)
	on("GET /api/sessions", s.sessions)
	on("GET /api/videos", s.videos)
	on("GET /api/summary", s.summary)
	on("GET /api/audit", func(http.ResponseWriter, *http.Request) (any, error) { return s.Store.AuditLog(200) })
	on("GET /api/export", s.export)
	on("POST /api/import", s.restore)
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, obj{"status": "ok"}) })
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) { reply(w, 404, obj{"error": "There is nothing here."}) })
	mux.HandleFunc("/", s.files)
	return s.guard(http.NewCrossOriginProtection().Handler(mux))
}

// guard applies to every reply of the admin port.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" { // browsers ignore it otherwise, and complain
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
		}
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if !hostAllowed(r.Host, s.Store.Snapshot()) {
			reply(w, 421, obj{"error": "This server does not answer to the name in the address bar. Open it by its IP address, then add the name under Settings."})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if st, err := fs.Stat(s.Files, name); name == "" || err != nil || st.IsDir() {
		name = "index.html" // the UI has its own paths
	}
	if strings.HasPrefix(name, "assets/") { // their names change with their content
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if _, err := fs.Stat(s.Files, name); err != nil {
		http.Error(w, "The web UI was not built into this program.", 404)
		return
	}
	http.ServeFileFS(w, r, s.Files, name)
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) (any, error) {
	v, err := s.Store.Meta(metaAdmin)
	if err != nil {
		return nil, err
	}
	return obj{"signed_in": s.gate.valid(r), "needs_setup": len(v) == 0, "version": s.Version}, nil
}

func (s *Server) welcome(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: s.gate.start(), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(longest / time.Second),
		Secure: r.TLS != nil || strings.HasPrefix(r.Header.Get("Origin"), "https://")})
}

// attempt runs one check of a code or password, slowed down after failures.
func (s *Server) attempt(r *http.Request, what string, check func() bool) error {
	from := source(r)
	if d := s.gate.wait(from); d > 0 {
		return failure{429, "Too many attempts. Try again in " + max(d, time.Second).Round(time.Second).String() + "."}
	}
	s.gate.busy <- struct{}{}
	ok := check()
	<-s.gate.busy
	if !ok {
		s.gate.failed(from)
		_ = s.Store.Audit(from, what+" failed", "", "")
		return failure{403, "That is not right."}
	}
	s.gate.passed(from)
	return nil
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Code, Password string }
	if err := json.UnmarshalRead(r.Body, &in, json.MatchCaseInsensitiveNames(true)); err != nil {
		return nil, failure{400, "The request could not be read."}
	}
	if v, err := s.Store.Meta(metaAdmin); err != nil || len(v) > 0 {
		return nil, failure{409, "An admin password is already set. Sign in instead."}
	}
	if err := passwordProblem(in.Password); err != nil {
		return nil, bad("%s", upper(err.Error())+".")
	}
	if err := s.attempt(r, "setup", func() bool {
		want, err := s.Store.Meta(metaCode)
		got := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(in.Code))))
		return err == nil && len(want) == 32 && subtle.ConstantTimeCompare(want, got[:]) == 1
	}); err != nil {
		return nil, err
	}
	if err := errors.Join(s.Store.SetMeta(metaAdmin, hashPassword(in.Password)), s.Store.SetMeta(metaCode, []byte{}), s.Store.Audit(source(r), "admin password set", "", "")); err != nil {
		return nil, err
	}
	s.welcome(w, r)
	return obj{"ok": true}, nil
}

func upper(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func (s *Server) login(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Password string `json:"password"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	if err := s.attempt(r, "sign-in", func() bool {
		v, err := s.Store.Meta(metaAdmin)
		return err == nil && len(in.Password) <= maxPass && checkPassword(v, in.Password)
	}); err != nil {
		return nil, err
	}
	_ = s.Store.Audit(source(r), "signed in", "", "")
	s.welcome(w, r)
	return obj{"ok": true}, nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) (any, error) {
	s.gate.end(r)
	http.SetCookie(w, &http.Cookie{Name: cookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	return obj{"ok": true}, nil
}

func (s *Server) password(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	if err := passwordProblem(in.New); err != nil {
		return nil, bad("%s", upper(err.Error())+".")
	}
	if err := s.attempt(r, "password change", func() bool {
		v, err := s.Store.Meta(metaAdmin)
		return err == nil && checkPassword(v, in.Old)
	}); err != nil {
		return nil, err
	}
	if err := errors.Join(s.Store.SetMeta(metaAdmin, hashPassword(in.New)), s.Store.Audit(source(r), "admin password changed", "", "")); err != nil {
		return nil, err
	}
	s.gate.endAll()
	s.welcome(w, r)
	return obj{"ok": true}, nil
}

// state is everything the UI shows apart from the request log.
func (s *Server) state(_ http.ResponseWriter, _ *http.Request) (any, error) {
	cfg := s.Store.Snapshot()
	states := s.Agents.Engine.State.Statuses(cfg)
	merged := obj{}
	for i := range cfg.Models {
		merged[cfg.Models[i].ID] = view(api.Describe(cfg, &cfg.Models[i], states, nil))
	}
	running := s.Agents.Running()
	keys := []obj{}
	for i := range cfg.Keys {
		k := &cfg.Keys[i]
		spend, tokens := s.Agents.Limiter.Today(k.ID)
		keys = append(keys, obj{"id": k.ID, "name": k.Name, "hint": k.Hint, "created": k.Created, "expires": k.Expires, "revoked": k.Revoked, "limits": k.Limits, "loop": k.Loop, "log_prompts": k.LogPrompt,
			"spend_today": spend, "tokens_today": tokens, "running": running[k.ID]})
	}
	models, timers := slices.Clone(cfg.Models), map[string]store.Timers{}
	for i, m := range models {
		if m.Reference != nil { // nobody reads the vectors, and they are long
			short := *m.Reference
			short.Vectors = nil
			models[i].Reference = &short
		}
	}
	for _, t := range caps.Types {
		timers[t.ID.String()] = store.TimersFor(t.ID)
	}
	return obj{"version": s.Version, "started": s.Started, "now": time.Now().UTC(), "endpoints": cfg.Endpoints, "models": models, "keys": keys, "settings": cfg.Settings,
		"status": states, "merged": merged, "fields": caps.Fields, "kinds": upstream.Kinds, "types": caps.Types, "timers": timers, "same_vectors": store.SameVectors, "lost_records": s.Agents.Recorder.Dropped(), "cache": s.Agents.Engine.Cache.Uses(cfg)}, nil
}

func view(e caps.Entry) obj {
	return obj{"values": e.Merged.Values, "limited_by": e.Merged.LimitedBy, "unknown": e.Merged.Unknown, "live": e.Live, "ready": e.Ready}
}

// videos lists what is being made now.
func (s *Server) videos(_ http.ResponseWriter, _ *http.Request) (any, error) {
	out := []obj{}
	for _, l := range s.Agents.Filming() {
		for _, v := range l {
			out = append(out, obj{"id": v.ID, "at": v.At, "model": v.Model, "member": v.Member, "key_id": v.KeyID, "state": v.State, "progress": v.Progress, "seconds": v.Asked})
		}
	}
	return obj{"videos": out}, nil
}

// live sends finished requests as they happen, and a nudge every few seconds.
func (s *Server) live(w http.ResponseWriter, r *http.Request) (any, error) {
	recs, stop := s.Agents.Recorder.Subscribe()
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	send := func(event string, v any) bool {
		b, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_, err = w.Write(dialect.AppendSSE(nil, event, b))
		return err == nil && rc.Flush() == nil
	}
	for {
		select {
		case <-r.Context().Done():
			return nil, nil
		case rec := <-recs:
			if !send("request", rec) {
				return nil, nil
			}
		case <-tick.C:
			if !s.gate.valid(r) || !send("tick", s.Agents.Engine.State.Statuses(s.Store.Snapshot())) {
				return nil, nil
			}
		}
	}
}

func (s *Server) detect(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Address string `json:"address"`
		Secret  string `json:"secret"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	d, err := s.Client.Detect(r.Context(), in.Address, strings.TrimSpace(in.Secret))
	if err != nil {
		if d != nil {
			return obj{"found": d, "problem": upper(err.Error()) + "."}, nil
		}
		return nil, bad("%s.", upper(err.Error()))
	}
	return obj{"found": d}, nil
}

type endpointIn struct {
	store.Endpoint
	Secret *string `json:"secret"` // nil keeps the stored one
}

func (s *Server) addEndpoint(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in endpointIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	in.ID, in.Hint, in.Tested = store.NewID("ep"), "", false
	err := s.Store.Update(source(r), "endpoint added", in.Name, func(e *store.Edit) error {
		if slices.ContainsFunc(e.Endpoints, func(x store.Endpoint) bool { return strings.EqualFold(x.Name, in.Name) }) {
			return bad("Another endpoint is already called %q.", in.Name)
		}
		e.Endpoints = append(e.Endpoints, in.Endpoint)
		if in.Secret != nil {
			e.SetSecret(in.ID, strings.TrimSpace(*in.Secret))
		}
		return nil
	})
	return obj{"id": in.ID}, err
}

func (s *Server) editEndpoint(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in endpointIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	err := s.Store.Update(source(r), "endpoint changed", in.Name, func(e *store.Edit) error {
		x := e.Endpoint(id)
		if x == nil {
			return missing
		}
		if in.Secret == nil && x.Hint != "" && origin(x.BaseURL) != origin(in.BaseURL) {
			// Otherwise a stolen session could have the stored key sent elsewhere.
			return bad("Enter the key again when you change the server's address.")
		}
		in.ID, in.Hint, in.Tested = id, x.Hint, x.Tested && origin(x.BaseURL) == origin(in.BaseURL)
		*x = in.Endpoint
		if in.Secret != nil {
			e.SetSecret(id, strings.TrimSpace(*in.Secret))
		}
		return nil
	})
	if err == nil {
		s.Agents.Engine.State.Clear(id)
	}
	return obj{"ok": true}, err
}

func origin(base string) string {
	scheme, rest, _ := strings.Cut(base, "://")
	host, _, _ := strings.Cut(rest, "/")
	return strings.ToLower(scheme + "://" + host)
}

func (s *Server) deleteEndpoint(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	return obj{"ok": true}, s.Store.Update(source(r), "endpoint deleted", id, func(e *store.Edit) error {
		if e.Endpoint(id) == nil {
			return missing
		}
		e.Endpoints = slices.DeleteFunc(e.Endpoints, func(x store.Endpoint) bool { return x.ID == id })
		for i := range e.Models {
			e.Models[i].Members = slices.DeleteFunc(e.Models[i].Members, func(m store.Member) bool { return m.EndpointID == id })
		}
		return nil
	})
}

func (s *Server) endpointModels(_ http.ResponseWriter, r *http.Request) (any, error) {
	cfg := s.Store.Snapshot()
	e := cfg.Endpoint(r.PathValue("id"))
	if e == nil {
		return nil, missing
	}
	if e.Auth == store.AgentLogin {
		return obj{"models": s.Catalog.Offers(cfg, e, s.Catalog.Known(e.Kind))}, nil
	}
	found, err := s.Client.Models(r.Context(), e, s.Store.Secret(e.ID))
	if err != nil {
		return nil, bad("%s.", upper(err.Error()))
	}
	return obj{"models": s.Catalog.Offers(cfg, e, found)}, nil
}

func (s *Server) clear(_ http.ResponseWriter, r *http.Request) (any, error) {
	e := s.Store.Snapshot().Endpoint(r.PathValue("id"))
	if e == nil {
		return nil, missing
	}
	s.Agents.Engine.State.Clear(e.ID)
	return obj{"ok": true}, s.Store.Audit(source(r), "rest ended", e.Name, "")
}

// refresh has an endpoint say again what its models can do.
func (s *Server) refresh(_ http.ResponseWriter, r *http.Request) (any, error) {
	e := s.Store.Snapshot().Endpoint(r.PathValue("id"))
	if e == nil {
		return nil, missing
	}
	if err := s.Catalog.Look(r.Context(), e, false); err != nil {
		return nil, bad("%s.", upper(err.Error()))
	}
	return obj{"ok": true}, nil
}

// complete fills in what the UI does not send: facts about members, which only
// the server may set.
func (s *Server) complete(ctx context.Context, m *store.LogicalModel, old *store.LogicalModel) {
	cfg := s.Store.Snapshot()
	lists := map[string]offered{}
	for i := range m.Members {
		x := &m.Members[i]
		x.Catalog, x.Reported, x.Tested, x.Rejects, x.Slots = nil, nil, nil, nil, 0
		if old != nil {
			if j := slices.IndexFunc(old.Members, func(o store.Member) bool {
				return o.ID == x.ID && o.EndpointID == x.EndpointID && o.Model == x.Model
			}); j >= 0 {
				o := old.Members[j]
				x.Catalog, x.Reported, x.Tested, x.Rejects, x.Slots = o.Catalog, o.Reported, o.Tested, o.Rejects, o.Slots
				continue
			}
		}
		x.ID = store.NewID("m")
		e := cfg.Endpoint(x.EndpointID)
		if e == nil {
			continue
		}
		if _, done := lists[e.ID]; !done {
			short, cancel := context.WithTimeout(ctx, 10*time.Second)
			lists[e.ID], _ = s.Catalog.list(short, e)
			cancel()
		}
		s.Catalog.fill(e, x, m.Type, lists[e.ID], true)
	}
}

func (s *Server) addModel(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in store.LogicalModel
	if err := read(r, &in); err != nil {
		return nil, err
	}
	in.Reference = nil
	s.complete(r.Context(), &in, nil)
	in.Created = time.Now().UTC()
	return obj{"id": in.ID}, s.Store.Update(source(r), "model added", in.ID, func(e *store.Edit) error {
		e.Models = append(e.Models, in)
		return nil
	})
}

func (s *Server) editModel(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in store.LogicalModel
	if err := read(r, &in); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	at := func(c *store.Config) int {
		return slices.IndexFunc(c.Models, func(m store.LogicalModel) bool { return m.ID == id })
	}
	now := s.Store.Snapshot()
	if i := at(now); i < 0 {
		return nil, missing
	} else if in.Type != now.Models[i].Type && len(now.Models[i].Members) > 0 {
		return nil, bad("The type of a model can't be changed. Add a new model instead.")
	} else {
		s.complete(r.Context(), &in, &now.Models[i])
	}
	return obj{"id": in.ID}, s.Store.Update(source(r), "model changed", id, func(e *store.Edit) error {
		i := at(e.Config)
		if i < 0 {
			return missing
		}
		in.Created, in.Reference = e.Models[i].Created, e.Models[i].Reference
		e.Models[i] = in
		for k := range e.Keys { // a renamed model keeps its keys
			for n, name := range e.Keys[k].Limits.Models {
				if name == id {
					e.Keys[k].Limits.Models[n] = in.ID
				}
			}
		}
		return nil
	})
}

func (s *Server) deleteModel(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	return obj{"ok": true}, s.Store.Update(source(r), "model deleted", id, func(e *store.Edit) error {
		n := len(e.Models)
		if e.Models = slices.DeleteFunc(e.Models, func(m store.LogicalModel) bool { return m.ID == id }); len(e.Models) == n {
			return missing
		}
		return nil
	})
}

func (s *Server) preview(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Model    string   `json:"model"`
		LeaveOut []string `json:"leave_out"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	cfg := s.Store.Snapshot()
	m := cfg.Model(in.Model)
	if m == nil {
		return nil, missing
	}
	out := map[string]bool{}
	for _, id := range in.LeaveOut {
		out[id] = true
	}
	return view(api.Describe(cfg, m, s.Agents.Engine.State.Statuses(cfg), out)), nil
}

// decide says who would get a request now. No model gets one.
func (s *Server) decide(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Model string `json:"model"`
		route.Question
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	cfg := s.Store.Snapshot()
	m := cfg.Model(in.Model)
	if m == nil {
		return nil, missing
	}
	out, fail := s.Agents.Engine.Preview(r.Context(), cfg, m, in.Question)
	if fail != nil {
		return nil, bad("%s", fail.Message)
	}
	return out, nil
}

// startOver forgets what an embedding model's vectors look like. The first
// member that answers sets it again.
func (s *Server) startOver(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Model string `json:"model"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	err := s.Store.Update(source(r), "reference vectors forgotten", in.Model, func(e *store.Edit) error {
		m := e.Model(in.Model)
		if m == nil {
			return missing
		}
		m.Reference = nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	cfg := s.Store.Snapshot()
	if m := cfg.Model(in.Model); m != nil {
		s.Agents.Engine.State.Compare(cfg, m)
	}
	return obj{"ok": true}, nil
}

// test tries a member's features with a few short real requests.
func (s *Server) test(_ http.ResponseWriter, r *http.Request) (any, error) {
	id, cfg := r.PathValue("id"), s.Store.Snapshot()
	for i := range cfg.Models {
		for j := range cfg.Models[i].Members {
			m := &cfg.Models[i].Members[j]
			e := cfg.Endpoint(m.EndpointID)
			if m.ID != id || e == nil {
				continue
			}
			if e.Auth == store.AgentLogin {
				return obj{"works": false, "problem": "Only Claude Code can test this, because the router has no login of its own. Send something from Claude Code, and the result shows here.", "tests": []upstream.Test{}}, nil
			}
			found, tests, fail := s.Agents.Engine.Probe(r.Context(), cfg, &cfg.Models[i], m)
			if fail != nil {
				return obj{"works": false, "problem": fail.Message, "class": fail.Class, "tests": []upstream.Test{}}, nil
			}
			if cfg.Models[i].Type != caps.Language { // the vectors were just compared
				s.Agents.Engine.State.Recover(e.ID)
			} else {
				s.Agents.Engine.State.Clear(e.ID)
			}
			err := s.Store.Update(source(r), "member tested", m.Model+" on "+e.Name, func(x *store.Edit) error {
				if ep := x.Endpoint(e.ID); ep != nil {
					ep.Tested = true
				}
				for i := range x.Models {
					for j := range x.Models[i].Members {
						if y := &x.Models[i].Members[j]; y.EndpointID == m.EndpointID && y.Model == m.Model {
							y.Tested = found
						}
					}
				}
				return nil
			})
			if err == nil && upstream.KindOf(e.Kind).Loads { // the model is loaded now, and has a window
				_ = s.Catalog.Look(r.Context(), e, true)
			}
			return obj{"works": true, "tests": tests}, err
		}
	}
	return nil, missing
}

type keyIn struct {
	Name      string           `json:"name"`
	Expires   *time.Time       `json:"expires"`
	Limits    store.Limits     `json:"limits"`
	Loop      store.LoopAction `json:"loop"`
	LogPrompt bool             `json:"log_prompts"`
}

func (in *keyIn) apply(k *store.APIKey) {
	k.Name, k.Expires, k.Limits, k.LogPrompt = in.Name, in.Expires, in.Limits, in.LogPrompt
	if k.Loop = in.Loop; k.Loop == "" {
		k.Loop = store.LoopFlag
	}
}

func (s *Server) addKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in keyIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	plain, k := store.NewKey(in.Name)
	in.apply(&k)
	err := s.Store.Update(source(r), "API key made", in.Name, func(e *store.Edit) error { e.Keys = append(e.Keys, k); return nil })
	return obj{"id": k.ID, "key": plain}, err
}

func (s *Server) changeKey(r *http.Request, action string, fn func(*store.APIKey) error) (any, error) {
	name := ""
	if k := s.Store.Snapshot().Key(r.PathValue("id")); k != nil {
		name = k.Name
	}
	return obj{"ok": true}, s.Store.Update(source(r), action, name, func(e *store.Edit) error {
		k := e.Key(r.PathValue("id"))
		if k == nil {
			return missing
		}
		return fn(k)
	})
}

func (s *Server) editKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in keyIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	return s.changeKey(r, "API key changed", func(k *store.APIKey) error { in.apply(k); return nil })
}

func (s *Server) revokeKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.changeKey(r, "API key revoked", func(k *store.APIKey) error {
		if k.Revoked == nil {
			now := time.Now().UTC()
			k.Revoked = &now
		}
		return nil
	})
}

func (s *Server) deleteKey(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	return obj{"ok": true}, s.Store.Update(source(r), "API key deleted", id, func(e *store.Edit) error {
		k := e.Key(id)
		if k == nil {
			return missing
		}
		if k.Active(time.Now()) {
			return bad("Revoke the key before deleting it.")
		}
		e.Keys = slices.DeleteFunc(e.Keys, func(x store.APIKey) bool { return x.ID == id })
		return nil
	})
}

func (s *Server) settings(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in store.Settings
	if err := read(r, &in); err != nil {
		return nil, err
	}
	return obj{"ok": true}, s.Store.Update(source(r), "settings changed", "", func(e *store.Edit) error { e.Settings = in; return nil })
}

func (s *Server) requests(_ http.ResponseWriter, r *http.Request) (any, error) {
	q := r.URL.Query()
	f := obs.Filter{Model: q.Get("model"), Member: q.Get("member"), KeyID: q.Get("key"), Session: q.Get("session"), Problems: q.Get("problems") != ""}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return nil, failure{400, "That is not a date."}
		}
		f.Before = t
	}
	l, err := s.Agents.Recorder.List(f)
	return obj{"requests": l}, err
}

func (s *Server) request(_ http.ResponseWriter, r *http.Request) (any, error) {
	x, err := s.Agents.Recorder.Get(r.PathValue("id"))
	if err == nil && x == nil {
		return nil, missing
	}
	return x, err
}

func (s *Server) prompt(_ http.ResponseWriter, r *http.Request) (any, error) {
	b, err := s.Agents.Recorder.Prompt(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, failure{404, "This prompt was not logged."}
	}
	return obj{"prompt": string(b)}, s.Store.Audit(source(r), "logged prompt opened", r.PathValue("id"), "")
}

func (s *Server) sessions(_ http.ResponseWriter, _ *http.Request) (any, error) {
	l, err := s.Agents.Recorder.Sessions(100)
	return obj{"sessions": l}, err
}

func (s *Server) summary(_ http.ResponseWriter, r *http.Request) (any, error) {
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	hours = min(max(hours, 1), 24*30)
	step := time.Hour
	switch {
	case hours <= 1:
		step = 2 * time.Minute
	case hours <= 24:
		step = 30 * time.Minute
	case hours > 24*7:
		step = 12 * time.Hour
	}
	l, err := s.Agents.Recorder.Summary(time.Duration(hours)*time.Hour, step)
	return obj{"buckets": l, "step_seconds": int(step / time.Second)}, err
}

// Export is a config without anything secret: no credentials, no key hashes.
func Export(cfg *store.Config, version string) ([]byte, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var c store.Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	for i := range c.Endpoints {
		c.Endpoints[i].Hint = ""
		for k := range c.Endpoints[i].Headers { // people put tokens in headers too
			c.Endpoints[i].Headers[k] = ""
		}
	}
	return json.Marshal(obj{"derby2": version, "endpoints": c.Endpoints, "models": c.Models, "settings": c.Settings}, json.Deterministic(true))
}

// Import replaces endpoints, models and settings. API keys stay, and so do the
// credentials of endpoints that are still there at the same address.
func Import(st *store.Store, actor string, raw []byte) error {
	var in store.Config
	if err := json.Unmarshal(raw, &in); err != nil {
		return failure{400, "That is not an export of this router: " + err.Error()}
	}
	if len(in.Endpoints) == 0 && len(in.Models) == 0 {
		return failure{400, "That file holds no endpoints or models."}
	}
	return st.Update(actor, "settings imported", "", func(e *store.Edit) error {
		for i := range in.Endpoints {
			x := &in.Endpoints[i]
			old := e.Endpoint(x.ID)
			if x.Hint = ""; old == nil || origin(old.BaseURL) != origin(x.BaseURL) {
				e.SetSecret(x.ID, "")
				continue
			}
			x.Hint = old.Hint
			for k, v := range x.Headers {
				if v == "" {
					x.Headers[k] = old.Headers[k]
				}
			}
		}
		e.Endpoints, e.Models, e.Settings = in.Endpoints, in.Models, in.Settings
		return nil
	})
}

func (s *Server) export(w http.ResponseWriter, r *http.Request) (any, error) {
	b, err := Export(s.Store.Snapshot(), s.Version)
	if err != nil {
		return nil, err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="derby2-settings.json"`)
	_, _ = w.Write(b)
	return nil, s.Store.Audit(source(r), "settings exported", "", "")
}

func (s *Server) restore(_ http.ResponseWriter, r *http.Request) (any, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, failure{400, "The file could not be read."}
	}
	return obj{"ok": true}, Import(s.Store, source(r), b)
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	cfg := s.Store.Snapshot()
	if !cfg.Settings.MetricsPublic && !s.gate.valid(r) {
		http.Error(w, "Sign in, or turn on open metrics under Settings.", 401)
		return
	}
	var ready, active []obs.Gauge
	states := s.Agents.Engine.State.Statuses(cfg)
	for _, m := range cfg.Models {
		for _, x := range m.Members {
			st, e := states[x.ID], cfg.Endpoint(x.EndpointID)
			l, up := []string{"model", m.ID, "member", e.Name}, 0.0
			if st.State == "ready" {
				up = 1
			}
			ready = append(ready, obs.Gauge{Name: "derby2_member_ready", Labels: l, Value: up})
			active = append(active, obs.Gauge{Name: "derby2_member_active_requests", Labels: l, Value: float64(st.Active)})
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.Agents.Recorder.Metrics.Write(w, append(append(ready, active...), obs.Gauge{Name: "derby2_lost_records", Value: float64(s.Agents.Recorder.Dropped())}))
}
