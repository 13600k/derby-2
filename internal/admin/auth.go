// Package admin is the server behind the web UI.
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/13600k/derby-2/internal/store"
)

const (
	cookie     = "derby2_session"
	idle       = 12 * time.Hour
	longest    = 7 * 24 * time.Hour
	metaAdmin  = "admin_password"
	metaCode   = "setup_code"
	minPass    = 10
	maxPass    = 256
	freeTries  = 5
	argonTime  = 3
	argonMem   = 64 << 10 // KiB
	argonLanes = 2
)

type passHash struct {
	Salt []byte `json:"salt"`
	Hash []byte `json:"hash"`
	Time uint32 `json:"t"`
	Mem  uint32 `json:"m"`
	Lane uint8  `json:"p"`
}

func hashPassword(p string) []byte {
	h := passHash{Salt: make([]byte, 16), Time: argonTime, Mem: argonMem, Lane: argonLanes}
	rand.Read(h.Salt)
	h.Hash = argon2.IDKey([]byte(p), h.Salt, h.Time, h.Mem, h.Lane, 32)
	b, err := json.Marshal(h)
	if err != nil {
		panic(err)
	}
	return b
}

func checkPassword(stored []byte, p string) bool {
	var h passHash
	if json.Unmarshal(stored, &h) != nil || len(h.Hash) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare(h.Hash, argon2.IDKey([]byte(p), h.Salt, h.Time, h.Mem, h.Lane, uint32(len(h.Hash)))) == 1
}

// SetupCode returns a fresh one-time code when no admin password exists yet, and
// an empty string otherwise.
func SetupCode(st *store.Store) (string, error) {
	if v, err := st.Meta(metaAdmin); err != nil || len(v) > 0 {
		return "", err
	}
	b := make([]byte, 10)
	rand.Read(b)
	raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	code := raw[:4] + "-" + raw[4:8] + "-" + raw[8:12] + "-" + raw[12:]
	sum := sha256.Sum256([]byte(code))
	return code, st.SetMeta(metaCode, sum[:])
}

// ResetAdmin removes the admin password, so that the next SetupCode works.
func ResetAdmin(st *store.Store) error {
	return errors.Join(st.SetMeta(metaAdmin, []byte{}), st.Audit("console", "admin password reset", "", ""))
}

type login struct{ made, used time.Time }

// gate holds sign-ins and slows down guessing.
type gate struct {
	mu     sync.Mutex
	logins map[[32]byte]*login
	fails  map[string]*fails
	busy   chan struct{} // one password check at a time: each takes 64 MB
	now    func() time.Time
}

type fails struct {
	n     int
	until time.Time
}

func newGate() *gate {
	return &gate{logins: map[[32]byte]*login{}, fails: map[string]*fails{}, busy: make(chan struct{}, 1), now: time.Now}
}

func (g *gate) start() string {
	b := make([]byte, 32)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for k, l := range g.logins {
		if now.Sub(l.used) > idle || now.Sub(l.made) > longest {
			delete(g.logins, k)
		}
	}
	g.logins[sha256.Sum256([]byte(token))] = &login{now, now}
	return token
}

func (g *gate) valid(r *http.Request) bool {
	c, err := r.Cookie(cookie)
	if err != nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	l, now := g.logins[sha256.Sum256([]byte(c.Value))], g.now()
	if l == nil || now.Sub(l.used) > idle || now.Sub(l.made) > longest {
		return false
	}
	l.used = now
	return true
}

func (g *gate) end(r *http.Request) {
	if c, err := r.Cookie(cookie); err == nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.logins, sha256.Sum256([]byte(c.Value)))
	}
}

// endAll signs everyone out, after the password changed.
func (g *gate) endAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.logins)
}

func source(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// wait says how long an address, or everyone together, must wait before the next
// attempt.
func (g *gate) wait(from string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	var d time.Duration
	for _, k := range []string{from, "*"} {
		if f := g.fails[k]; f != nil {
			d = max(d, f.until.Sub(g.now()))
		}
	}
	return d
}

func (g *gate) failed(from string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, free := range map[string]int{from: freeTries, "*": freeTries * 10} {
		f := g.fails[k]
		if f == nil {
			f = &fails{}
			g.fails[k] = f
		}
		if f.n++; f.n >= free {
			f.until = g.now().Add(min(time.Second<<min(f.n-free, 10), 15*time.Minute))
		}
	}
	if len(g.fails) > 10_000 {
		g.fails = map[string]*fails{"*": g.fails["*"]}
	}
}

func (g *gate) passed(from string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, from)
	delete(g.fails, "*")
}

// hostAllowed protects against web pages that point their own name at this
// server. Only names that can't belong to a public site are accepted, plus those
// listed in the settings.
func hostAllowed(host string, cfg *store.Config) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if host == "" {
		return false
	}
	if !strings.Contains(host, ".") {
		return true
	}
	for _, end := range []string{".ts.net", ".local", ".lan", ".internal", ".home.arpa", ".localhost"} {
		if strings.HasSuffix(host, end) {
			return true
		}
	}
	return slices.ContainsFunc(cfg.Settings.AllowedHosts, func(a string) bool { return strings.EqualFold(a, host) })
}

func passwordProblem(p string) error {
	if len(p) < minPass || len(p) > maxPass {
		return fmt.Errorf("the password must have %d to %d characters", minPass, maxPass)
	}
	return nil
}
