package upstream

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

func TestStartingAJob(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 8<<20)
	for name, x := range map[string]struct {
		body   []byte
		serve  func(w http.ResponseWriter, r *http.Request, c net.Conn)
		status int
		sent   bool
		class  dialect.Class
	}{
		"accepted": {nil, func(w http.ResponseWriter, _ *http.Request, _ net.Conn) {
			w.WriteHeader(202)
			_, _ = io.WriteString(w, `{"id":"key-of-a"}`)
		}, 202, true, ""},
		"turned away": {nil, func(w http.ResponseWriter, _ *http.Request, _ net.Conn) {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"message":"slow down key-of-a"}}`)
		}, 429, true, dialect.RateLimit},
		"no answer":         {nil, func(_ http.ResponseWriter, _ *http.Request, c net.Conn) { _ = c.Close() }, 0, true, dialect.Unreachable},
		"it takes too long": {nil, func(_ http.ResponseWriter, r *http.Request, _ net.Conn) { <-r.Context().Done() }, 0, true, dialect.Unreachable},
		"cut in the upload": {big, nil, 0, false, dialect.Unreachable},
		"cut in the response": {nil, func(w http.ResponseWriter, _ *http.Request, _ net.Conn) {
			w.Header().Set("Content-Length", "99")
			_, _ = io.WriteString(w, "{")
		}, 200, true, dialect.Unreachable},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if x.serve == nil { // hangs up when the request has only begun
				c, _, _ := w.(http.Hijacker).Hijack()
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			if r.Header.Get("Idempotency-Key") != "one" || r.Header.Get("Authorization") != "Bearer key-of-a" || r.URL.Path != "/sd/jobs" {
				t.Errorf("%s: got %s %v", name, r.URL, r.Header)
			}
			if name == "no answer" {
				c, _, _ := w.(http.Hijacker).Hijack()
				x.serve(nil, r, c)
				return
			}
			x.serve(w, r, nil)
		}))
		ctx, stop := context.WithTimeout(t.Context(), 400*time.Millisecond)
		if name == "cut in the upload" {
			ctx = t.Context()
		}
		e := &store.Endpoint{ID: "a", BaseURL: srv.URL + "/v1/", Auth: "bearer"}
		body, status, sent, fail := client("key-of-a").Start(ctx, Call{Endpoint: e, Body: x.body, Root: true, Once: "one"}, "/sd/jobs")
		stop()
		srv.CloseClientConnections()
		srv.Close()
		if status != x.status || sent != x.sent || (fail == nil) != (x.class == "") || fail != nil && fail.Class != x.class {
			t.Errorf("%s: %d sent %v %v", name, status, sent, fail)
		}
		if bytes.Contains(body, []byte("key-of-a")) || fail != nil && strings.Contains(fail.Message, "key-of-a") {
			t.Errorf("%s: the key came back", name)
		}
	}
	e := &store.Endpoint{ID: "a", BaseURL: "http://127.0.0.1:1/v1"}
	if _, status, sent, fail := client("").Start(t.Context(), Call{Endpoint: e}, "/videos"); sent || status != 0 || fail == nil {
		t.Errorf("nobody was there, but: %d sent %v %v", status, sent, fail)
	}
}

func TestAskingAboutAJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key-of-a" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/v1/videos/gone" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI())
	}))
	defer srv.Close()
	e := &store.Endpoint{ID: "a", BaseURL: srv.URL + "/v1", Auth: "bearer"}
	c := client("key-of-a")
	for _, x := range []struct {
		method, path string
		root         bool
		want         string
	}{{"GET", "/videos/a%2Fb/content?variant=thumbnail", false, "GET /v1/videos/a%2Fb/content?variant=thumbnail"}, {"DELETE", "/videos/%2E%2E", false, "DELETE /v1/videos/%2E%2E"}, {"POST", "/sdcpp/v1/jobs/1/cancel", true, "POST /sdcpp/v1/jobs/1/cancel"}} {
		s, fail := c.At(t.Context(), e, x.method, x.path, x.root)
		if fail != nil {
			t.Fatal(fail)
		}
		b, _ := io.ReadAll(s.Body)
		_ = s.Body.Close()
		if string(b) != x.want || s.Header.Get("Content-Type") != "video/mp4" {
			t.Errorf("got %s", b)
		}
	}
	if _, fail := c.At(t.Context(), e, "GET", "/videos/gone", false); fail == nil || fail.Status != 404 {
		t.Errorf("got %v", fail)
	}
}

func TestLinksToAFinishedVideo(t *testing.T) {
	seen := ""
	serve := func(w http.ResponseWriter, r *http.Request) {
		if seen = r.Header.Get("Authorization"); r.URL.Path == "/moved" {
			http.Redirect(w, r, "http://127.0.0.1:1/x.mp4", 302)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, "a film")
	}
	own, other := httptest.NewServer(http.HandlerFunc(serve)), httptest.NewServer(http.HandlerFunc(serve))
	defer own.Close()
	defer other.Close()
	e, c, f := &store.Endpoint{ID: "a", BaseURL: own.URL + "/v1", Auth: "bearer"}, client("key-of-a"), NewFetcher()
	open := func(link string) (string, *dialect.APIError) {
		seen = "-"
		s, fail := c.File(t.Context(), e, f, link)
		if fail != nil {
			return "", fail
		}
		defer s.Body.Close()
		b, _ := io.ReadAll(s.Body)
		return string(b), nil
	}
	if b, fail := open(own.URL + "/files/a.mp4"); fail != nil || b != "a film" || seen != "Bearer key-of-a" {
		t.Errorf("its own: %q %v with %q", b, fail, seen)
	}
	// Anything else has to be public, and never gets the key.
	for _, link := range []string{other.URL + "/a.mp4", "file:///etc/passwd", "http://169.254.169.254/latest", strings.Replace(own.URL, "http://", "http://user:pass@", 1) + "/a.mp4"} {
		if b, fail := open(link); fail == nil || seen != "-" {
			t.Errorf("%s was opened: %q with %q", link, b, seen)
		}
	}
	at := netip.MustParseAddrPort(strings.TrimPrefix(other.URL, "http://"))
	f.allow = func(a netip.AddrPort) error {
		if a == at {
			return nil
		}
		return publicOnly(a)
	}
	if b, fail := open(other.URL + "/a.mp4"); fail != nil || b != "a film" || seen != "" {
		t.Errorf("a public one: %q %v with %q", b, fail, seen)
	}
	if _, fail := open(other.URL + "/moved"); fail == nil {
		t.Error("a redirect to a private address was followed")
	}
	if _, fail := open(own.URL + "/moved"); fail == nil {
		t.Error("a redirect was followed with the key")
	}
}
