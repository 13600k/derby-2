package session

import (
	"container/list"
	"crypto/sha256"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/13600k/derby-2/internal/dialect"
)

const (
	maxReplies = 4096
	maxRecall  = 24 << 20
	recallFor  = 6 * time.Hour // since it was last used
	tellingLen = 200           // a text of so many bytes says by itself which reply it is
)

// Recall remembers the reasoning in replies to agents on the Chat API, which has
// no place for it, and puts it back when the reply returns as part of the
// conversation. It is kept in memory only, and apart for each API key.
type Recall struct {
	mu    sync.Mutex
	seal  *dialect.Sealer
	by    map[digest][]*memory
	order *list.List // of *memory, least recently used first
	bytes int
	now   func() time.Time
}

// memory is one reply: the names it is found by, and the reasoning in it.
type memory struct {
	key    string
	names  []digest
	pieces []piece
	shown  string // digest of the reasoning that the agent saw
	text   int    // length of the text
	calls  int
	size   int
	used   time.Time
	at     *list.Element
}

type piece struct {
	token string // sealed, so that it only opens for a member that can use it
	chars int
	text  int  // how much text comes before it
	calls int  // how many tool calls come before it
	plain bool // it has no signature
}

func NewRecall(seal *dialect.Sealer) *Recall {
	return &Recall{seal: seal, by: map[digest][]*memory{}, order: list.New(), now: time.Now}
}

// Size returns how many replies are remembered, and their size in bytes.
func (r *Recall) Size() (replies, bytes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.order.Len(), r.bytes
}

// Prune forgets what wasn't used for a while, and the replies to keys that are
// gone.
func (r *Recall) Prune(stays func(key string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire()
	for e := r.order.Front(); e != nil; {
		m := e.Value.(*memory)
		if e = e.Next(); !stays(m.key) {
			r.drop(m)
		}
	}
}

func (r *Recall) expire() {
	for e := r.order.Front(); e != nil && r.now().Sub(e.Value.(*memory).used) > recallFor; e = r.order.Front() {
		r.drop(e.Value.(*memory))
	}
}

func (r *Recall) drop(m *memory) {
	r.order.Remove(m.at)
	r.bytes -= m.size
	for _, n := range m.names {
		if l := slices.DeleteFunc(r.by[n], func(o *memory) bool { return o == m }); len(l) > 0 {
			r.by[n] = l
		} else {
			delete(r.by, n)
		}
	}
}

// Trail holds one value for each turn of a conversation, which depends on all
// that comes before the turn, and one more for the reply.
type Trail []digest

// Before returns the trail of a request.
func Before(req *dialect.Request) Trail {
	h := sha256.New()
	writeBlocks(h, req.System)
	from := sum(h)
	return append(Trail{from}, Chain(from, req)...)
}

func named(parts ...string) digest {
	h := sha256.New()
	write(h, parts...)
	return sum(h)
}

// args is a tool call's input without the freedom that JSON leaves.
func args(c *dialect.ToolCall) string {
	if c.Freeform {
		return strings.TrimSpace(c.Args)
	}
	v := jsontext.Value(dialect.ValidArgs(c.Args))
	if v.Canonicalize() != nil {
		return strings.TrimSpace(c.Args)
	}
	return string(v)
}

// telling reports whether an ID is long and random enough to be the only one of
// its kind, unlike call_0 or functions.read:0.
func telling(id string) bool {
	tail := id[strings.LastIndexFunc(id, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })+1:]
	return len(tail) >= 8 && strings.ContainsAny(tail, "0123456789")
}

// names returns what a reply can be found by: its exact place in a conversation,
// and what is telling enough by itself. Agents may trim the text, and write a
// call's input in their own way.
func names(key string, before digest, text string, calls []*dialect.ToolCall) (place digest, alone []digest) {
	text = strings.TrimSpace(text)
	parts := []string{"place", key, before.String(), text}
	for _, c := range calls {
		in := args(c)
		parts = append(parts, c.Name, in)
		if telling(c.ID) {
			alone = append(alone, named("call", key, c.ID, c.Name, in))
		}
	}
	if len(text) >= tellingLen {
		alone = append(alone, named("text", key, text))
	}
	return named(parts...), alone
}

func (r *Recall) find(key string, before digest, blocks []dialect.Block) *memory {
	text, calls, _ := split(blocks)
	place, alone := names(key, before, text, calls)
	if l := r.by[place]; len(l) > 0 {
		return l[len(l)-1]
	}
	for _, n := range alone {
		if l := r.by[n]; len(l) == 1 {
			return l[0]
		}
	}
	return nil
}

func split(blocks []dialect.Block) (text string, calls []*dialect.ToolCall, thought string) {
	var t, th strings.Builder
	for _, b := range blocks {
		switch b.Kind {
		case dialect.KindText:
			t.WriteString(b.Text)
		case dialect.KindToolCall:
			calls = append(calls, b.Call)
		case dialect.KindThinking:
			th.WriteString(b.Thinking.Text)
		}
	}
	return t.String(), calls, th.String()
}

// Restore puts reasoning back into the replies that a request repeats. trail
// comes from the request the way the agent sent it. The returned function
// remembers the reply to this request.
func (r *Recall) Restore(key string, trail Trail, req *dialect.Request) func(*dialect.Response) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire()
	found, seen := map[int]*memory{}, map[*memory]bool{}
	gap, open := -1, 0 // the last reply without its reasoning, and the last question
	for i, t := range req.Turns {
		if t.Role != dialect.Assistant {
			if slices.ContainsFunc(t.Blocks, func(b dialect.Block) bool { return b.Kind != dialect.KindToolResult }) {
				open = i
			}
			continue
		}
		if i >= len(trail) {
			break
		}
		m := r.find(key, trail[i], t.Blocks)
		if m == nil {
			gap = i
			continue
		}
		m.used = r.now()
		r.order.MoveToBack(m.at) // a conversation's oldest reply comes first, so it also goes first
		if seen[m] || len(m.pieces) == 0 {
			continue // the rest of a reply that the agent split, or nothing to put back
		}
		seen[m] = true
		if !m.fits(t.Blocks) {
			gap = i
			continue
		}
		found[i] = m
	}
	for i, m := range found {
		// Claude takes a conversation without its oldest reasoning, but not one
		// with a gap in between.
		req.Turns[i].Blocks = m.weave(req.Turns[i].Blocks, i > gap, i > open)
	}
	last, known := trail[len(trail)-1], len(seen) > 0
	return func(reply *dialect.Response) { r.keep(key, last, reply, known) }
}

// fits reports whether the reasoning has a place in the reply the way the agent
// wrote it. An agent that sends other reasoning than it was given knows better.
func (m *memory) fits(blocks []dialect.Block) bool {
	text, calls, thought := split(blocks)
	if thought = strings.TrimSpace(thought); thought != "" && named(thought).String() != m.shown {
		return false
	}
	return !slices.ContainsFunc(m.pieces, func(p piece) bool {
		return p.calls > 0 && len(calls) != m.calls || p.text > 0 && p.text < m.text && len(text) != m.text
	})
}

// weave returns the reply's blocks with the reasoning between them.
func (m *memory) weave(blocks []dialect.Block, signed, counts bool) []dialect.Block {
	text, _, thought := split(blocks)
	var out []dialect.Block
	next, chars, calls, message := 0, 0, 0, 0
	put := func() {
		for ; next < len(m.pieces); next++ {
			p := m.pieces[next]
			at := p.text
			if at == m.text {
				at = len(text)
			}
			if at > chars || p.calls > calls {
				return
			}
			if !p.plain && !signed {
				continue
			}
			th := &dialect.Thinking{Opaque: p.token, Sent: thought != ""}
			if counts || th.Sent {
				th.Chars = p.chars
			}
			out = append(out, dialect.Block{Kind: dialect.KindThinking, Thinking: th})
		}
	}
	put()
	for _, b := range blocks {
		message = b.Message
		switch b.Kind {
		case dialect.KindThinking:
			continue // the agent's copy of the same
		case dialect.KindToolCall:
			out, calls = append(out, b), calls+1
		case dialect.KindText:
			for next < len(m.pieces) && m.pieces[next].text > chars && m.pieces[next].text < chars+len(b.Text) && m.pieces[next].text < m.text {
				first := b
				first.Text, b.Text = b.Text[:m.pieces[next].text-chars], b.Text[m.pieces[next].text-chars:]
				out, chars, b.Rest = append(out, first), chars+len(first.Text), true
				put()
			}
			out, chars = append(out, b), chars+len(b.Text)
		default:
			out = append(out, b)
		}
		put()
	}
	for i := len(out) - 1; i >= 0; i-- { // reasoning belongs to what follows it
		if out[i].Kind == dialect.KindThinking {
			out[i].Message = message
		}
		message = out[i].Message
	}
	return out
}

func (r *Recall) keep(key string, before digest, reply *dialect.Response, known bool) {
	text, calls, thought := split(reply.Blocks)
	if text == "" && len(calls) == 0 {
		return // nothing that could come back
	}
	m := &memory{key: key, text: len(text), calls: len(calls), shown: named(strings.TrimSpace(thought)).String()}
	chars, n, usable := 0, 0, true
	for _, b := range reply.Blocks {
		switch b.Kind {
		case dialect.KindThinking:
			own, err := r.seal.Open(b.Thinking.Opaque)
			plain := !own.Redacted && own.Token == dialect.Place(own.Token)
			if err == nil && (own.Text != "" || !plain) {
				m.pieces = append(m.pieces, piece{token: b.Thinking.Opaque, chars: len(own.Text), text: chars, calls: n, plain: plain})
				m.size += len(b.Thinking.Opaque) + 64
			}
		case dialect.KindText:
			usable = usable && n == 0 // the agent can't tell that this came after a call
			chars += len(b.Text)
		case dialect.KindToolCall:
			n++
		default:
			usable = false
		}
	}
	if !usable {
		m.pieces, m.size = nil, 0
	}
	if len(m.pieces) == 0 && !known {
		return // most models never reason, and their replies need no place
	}
	place, alone := names(key, before, text, calls)
	slices.SortFunc(alone, func(a, b digest) int { return slices.Compare(a[:], b[:]) })
	m.names = append(slices.Compact(alone), place)
	m.size += 256 + 64*len(m.names)

	r.mu.Lock()
	defer r.mu.Unlock()
	m.used, m.at = r.now(), r.order.PushBack(m)
	r.bytes += m.size
	for _, d := range m.names {
		r.by[d] = append(r.by[d], m)
	}
	for r.order.Len() > maxReplies || r.bytes > maxRecall {
		r.drop(r.order.Front().Value.(*memory))
	}
}
