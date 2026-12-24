// Package session works out which conversation a request belongs to. Many agents
// may share a key, and most clients don't say.
package session

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"hash"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
)

// Identity names a conversation. Subagents count as conversations of their own.
type Identity struct {
	Session string // the whole piece of work, shared by an agent and its subagents
	Agent   string // the subagent, empty for the main one
	Parent  string
	Client  string // the program, from its User-Agent
	Prefix  string // equal for requests with the same instructions and tools
}

// Key identifies the conversation itself.
func (i Identity) Key() string { return i.Session + "/" + i.Agent }

// Main reports whether this is not known to be a subagent.
func (i Identity) Main() bool { return i.Agent == "" && i.Parent == "" }

type digest [16]byte

func (d digest) String() string { return base64.RawURLEncoding.EncodeToString(d[:]) }

func write(h hash.Hash, parts ...string) {
	var n [8]byte
	for _, p := range parts { // lengths keep "ab","c" apart from "a","bc"
		binary.LittleEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
}

func sum(h hash.Hash) (d digest) {
	copy(d[:], h.Sum(nil))
	return d
}

func writeBlocks(h hash.Hash, blocks []dialect.Block) {
	for _, b := range blocks {
		switch b.Kind {
		case dialect.KindThinking: // agents may drop old reasoning
		case dialect.KindToolCall:
			write(h, "call", b.Call.ID, b.Call.Name, b.Call.Args)
		case dialect.KindToolResult:
			write(h, "result", b.Result.ID)
			writeBlocks(h, b.Result.Blocks)
		default:
			write(h, string(b.Kind), b.Text)
			if m := b.Media; m != nil {
				write(h, m.MIME, m.URL, m.FileID, m.Data)
			}
		}
	}
}

// prefix covers what comes before the first turn.
func prefix(scope string, r *dialect.Request) digest {
	h := sha256.New()
	write(h, scope, r.Model)
	writeBlocks(h, r.System)
	for _, t := range r.Tools {
		write(h, t.Namespace, t.Name, t.Description, string(t.Schema))
	}
	return sum(h)
}

// Chain returns one value per turn that depends on that turn and all before it.
// Cache markers and reasoning don't count, since agents move or drop them.
func Chain(start digest, r *dialect.Request) []digest {
	out := make([]digest, 0, len(r.Turns))
	prev := start
	for _, t := range r.Turns {
		h := sha256.New()
		h.Write(prev[:])
		write(h, string(t.Role))
		writeBlocks(h, t.Blocks)
		prev = sum(h)
		out = append(out, prev)
	}
	return out
}

const maxTurns = 50_000

// Index remembers the turns of recent conversations, to recognise the next
// request of one whose client sends no ID.
type Index struct {
	mu   sync.Mutex
	seen map[string]entry
	now  func() time.Time
}

type entry struct {
	Session string    `json:"s"`
	At      time.Time `json:"t"`
}

func NewIndex() *Index { return &Index{seen: map[string]entry{}, now: time.Now} }

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._:-]`)

func clean(s string) string {
	s = unsafe.ReplaceAllString(strings.TrimSpace(s), "_")
	return s[:min(len(s), 100)]
}

func first(h http.Header, names ...string) string {
	for _, n := range names {
		if v := clean(h.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

var product = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,40}`)

func client(h http.Header) string {
	if v := first(h, "x-derby2-client", "originator"); v != "" {
		return v
	}
	name := product.FindString(h.Get("User-Agent"))
	return strings.TrimSpace(name)
}

// Named reads what an agent says about itself. The session is empty when it
// says nothing.
func Named(h http.Header, keyID string) Identity {
	id := Identity{
		Session: first(h, "x-derby2-session", "x-claude-code-session-id", "session-id", "session_id", "x-session-id", "conversation_id"),
		Agent:   first(h, "x-derby2-agent", "x-claude-code-agent-id"),
		Parent:  first(h, "x-derby2-parent", "x-claude-code-parent-agent-id", "x-codex-parent-thread-id"),
		Client:  client(h),
	}
	if id.Agent == "" { // Codex marks a subagent by naming its thread
		if thread := first(h, "thread-id", "thread_id"); thread != "" && thread != id.Session {
			id.Agent = thread
		}
	}
	if id.Session != "" {
		id.Session = digestOf(keyID, id.Session) + "~" + id.Session[:min(len(id.Session), 36)]
	}
	return id
}

// Identify names the conversation of a request made with key keyID.
func (x *Index) Identify(h http.Header, keyID string, r *dialect.Request) Identity {
	start := prefix(keyID, r)
	id := Named(h, keyID)
	if id.Prefix = start.String(); id.Session != "" {
		return id
	}
	if r.CacheKey != "" && strings.HasPrefix(strings.ToLower(id.Client), "codex") {
		id.Session = digestOf(keyID, r.CacheKey) + "~codex"
		return id
	}

	chain := Chain(start, r)
	x.mu.Lock()
	defer x.mu.Unlock()
	now := x.now()
	for i := len(chain) - 1; i >= 0; i-- {
		if e, ok := x.seen[chain[i].String()]; ok {
			id.Session = e.Session
			break
		}
	}
	if id.Session == "" {
		if len(chain) == 0 {
			chain = append(chain, start)
		}
		id.Session = digestOf(chain[0].String(), now.String())
	}
	// Only turns the agent sent can start a later match: the reply that follows
	// is not known yet, and all earlier turns are already here.
	if n := len(chain); n > 0 {
		x.seen[chain[n-1].String()] = entry{id.Session, now}
	}
	if len(x.seen) > maxTurns {
		x.trim(now)
	}
	return id
}

// digestOf keeps one key's sessions apart from another's.
func digestOf(parts ...string) string {
	h := sha256.New()
	write(h, parts...)
	return sum(h).String()[:12]
}

func (x *Index) trim(now time.Time) {
	for age := 7 * 24 * time.Hour; len(x.seen) > maxTurns*3/4 && age > time.Minute; age /= 2 {
		for k, e := range x.seen {
			if now.Sub(e.At) > age {
				delete(x.seen, k)
			}
		}
	}
	for k := range x.seen {
		if len(x.seen) <= maxTurns*3/4 {
			break
		}
		delete(x.seen, k)
	}
}

// Export and Import carry the index over a restart.
func (x *Index) Export() map[string]entry {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make(map[string]entry, len(x.seen))
	for k, e := range x.seen {
		if x.now().Sub(e.At) < 24*time.Hour {
			out[k] = e
		}
	}
	return out
}

func (x *Index) Import(in map[string]entry) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for k, e := range in {
		x.seen[k] = e
	}
}
