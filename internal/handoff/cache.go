// Package handoff moves conversations between servers.
package handoff

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// Servers is what a cache move asks of llama.cpp servers.
type Servers interface {
	Llama(ctx context.Context, e *store.Endpoint) (upstream.Print, int, error)
	Held(ctx context.Context, e *store.Endpoint) ([]int, error)
	Slot(ctx context.Context, e *store.Endpoint, slot int, action, file string) (tokens int, size int64, err error)
}

// Move says how a conversation's cache got to the server that needed it.
type Move struct {
	How    string `json:"how"` // moved: from the last server. restored: from a saved copy. shared: through storage both servers use. failed: read again
	Tokens int    `json:"tokens"`
	MS     int64  `json:"ms"`
}

// slack is how far a saved cache may differ from the conversation's length.
// Servers leave out the last token, and some closing ones.
const slack = 16

// Cache knows which conversation sits in which slot of the llama.cpp servers
// that belong to a cache group, and moves it when it changes servers. Nothing
// here can fail a request: the server then reads the prompt again.
type Cache struct {
	Servers Servers
	Limit   time.Duration // the longest a move may take
	Min     int           // shorter conversations are read again faster
	Most    func() int64  // bytes that the copies of one group may take

	mu      sync.Mutex
	pools   map[string]*pool          // by group and kind of server
	servers map[string]*server        // by endpoint
	prints  map[string]upstream.Print // what each endpoint ran last, even if it has crashed since
	talks   map[string]*talk          // by conversation
	saving  sync.WaitGroup
	now     func() time.Time
}

func NewCache(s Servers) *Cache {
	return &Cache{Servers: s, Limit: 20 * time.Second, Min: 1024, Most: func() int64 { return 10 << 30 }, pools: map[string]*pool{}, servers: map[string]*server{}, prints: map[string]upstream.Print{}, talks: map[string]*talk{}, now: time.Now}
}

type server struct {
	addr   string
	print  upstream.Print
	slots  []slot
	asked  time.Time
	silent bool // it could not be asked
}

type slot struct {
	talk string // the conversation it holds
	busy int
	used time.Time
	runs time.Time // a request of the router's may run on until then, although it is over
}

// Seen is what a server said about its slots some time ago.
type Seen struct {
	Busy []int // those that ran a request, whoever sent it
	Ago  time.Duration
}

// foreign reports whether someone else uses a slot. Then it holds nothing of the
// router's any more.
func (s *server) foreign(n int, seen Seen, now time.Time) bool {
	return s.slots[n].busy == 0 && slices.Contains(seen.Busy, n) && now.Add(-seen.Ago).After(s.slots[n].runs)
}

type talk struct {
	moving   sync.Mutex // one move at a time; not guarded by Cache.mu
	endpoint string
	slot     int
	tokens   int
	used     time.Time
	copy     *copied // the saved copy, if it is still this conversation's
	saved    int
}

// Seat is a slot held for one request.
type Seat struct {
	Slot int
	Move *Move // nil when there was nothing to move

	c    *Cache
	e    *store.Endpoint
	srv  *server
	t    *talk
	name string
	was  string // the conversation the slot held before
}

// End is how a request left its slot.
type End int

const (
	Answered End = iota
	Refused      // turned away before it reached the slot
	Unclear      // broken off, so nobody knows how far it got
	Crashed      // the server may have lost every slot
)

// Sit chooses a slot for a conversation and brings its cache there if another
// server or a saved copy has it. seen is what the server said about its slots.
// other returns an endpoint that may still answer, or nil, and what that said.
// Sit returns nil for servers outside a cache group.
func (c *Cache) Sit(ctx context.Context, e *store.Endpoint, conversation string, seen Seen, other func(id string) (*store.Endpoint, Seen)) *Seat {
	if e.CacheGroup == "" || e.Kind != "llamacpp" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.Limit)
	defer cancel()
	srv := c.server(ctx, e)
	if srv == nil {
		return nil
	}

	c.mu.Lock()
	t := c.talk(conversation)
	n, stays := srv.choose(e.ID, conversation, t, func(n int) bool { return srv.foreign(n, seen, c.now()) })
	was := srv.slots[n].talk
	srv.slots[n].busy++
	srv.slots[n].talk = conversation
	from, kept := t.endpoint, t.copy.of(conversation)
	c.mu.Unlock()
	s := &Seat{Slot: n, c: c, e: e, srv: srv, t: t, name: conversation, was: was}
	if from == "" || !t.moving.TryLock() {
		return s
	}
	defer t.moving.Unlock()

	start := c.now()
	if stays {
		if !kept {
			return s
		}
		if held, err := c.Servers.Held(ctx, e); err != nil || n >= len(held) || held[n] > 0 {
			return s
		} // the server was restarted and has forgotten everything
	}
	how := "restored"
	if from != e.ID {
		if old, seen := other(from); c.fetch(ctx, old, seen, srv, t, conversation) {
			how = "moved"
		}
	}
	c.mu.Lock()
	f, tokens := t.copy, t.saved
	fits := f.of(conversation) && f.pool == poolName(e, srv.print) && srv.print.Known()
	if fits {
		f.busy++ // it must not be overwritten while the server reads it
	}
	c.mu.Unlock()
	if !fits {
		return s
	}
	got, _, err := c.Servers.Slot(ctx, e, n, "restore", f.name)
	c.mu.Lock()
	f.busy--
	f.used = c.now()
	c.mu.Unlock()
	if err != nil || got < tokens-slack {
		how = "failed"
	}
	s.was = conversation // whatever happens now, the earlier one is gone
	s.Move = &Move{How: how, Tokens: got, MS: c.now().Sub(start).Milliseconds()}
	return s
}

// fetch makes the server a conversation comes from save it.
func (c *Cache) fetch(ctx context.Context, old *store.Endpoint, seen Seen, to *server, t *talk, conversation string) bool {
	if old == nil || old.CacheGroup == "" || old.Kind != "llamacpp" {
		return false
	}
	srv := c.server(ctx, old)
	if srv == nil || srv.print != to.print || !srv.print.Known() {
		return false
	}
	c.mu.Lock()
	n := t.slot
	ready := t.endpoint == old.ID && t.tokens >= c.Min && n < len(srv.slots) && srv.slots[n].talk == conversation && srv.slots[n].busy == 0 && !srv.foreign(n, seen, c.now())
	if ready {
		srv.slots[n].busy++ // nobody else may take it meanwhile
	}
	c.mu.Unlock()
	if !ready {
		return false
	}
	defer c.leave(srv, n)
	return c.save(ctx, old, srv, n, t, conversation)
}

func (c *Cache) save(ctx context.Context, e *store.Endpoint, srv *server, n int, t *talk, conversation string) bool {
	if !srv.print.Known() {
		return false
	}
	c.mu.Lock()
	want := t.tokens
	f := c.pool(e, srv.print).take(conversation, t.copy, want, c.Most())
	if f == nil {
		c.mu.Unlock()
		return false
	}
	f.busy++
	c.mu.Unlock()
	got, size, err := c.Servers.Slot(ctx, e, n, "save", f.name)
	c.mu.Lock()
	defer c.mu.Unlock()
	f.busy--
	f.used = c.now()
	if err != nil {
		f.owner = "" // it may be half written
		return false
	}
	f.size, f.tokens = size, got
	if got < want-slack || got > want+slack { // someone else's conversation, from outside the router
		f.owner = ""
		return false
	}
	t.copy, t.saved = f, got
	return true
}

func (c *Cache) leave(srv *server, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, now := &srv.slots[n], c.now()
	at.busy--
	at.used = now
	if end := now.Add(100 * time.Millisecond); end.After(at.runs) {
		at.runs = end
	}
}

// Done gives the slot back. tokens is the length of the conversation with its
// new reply, if it was answered.
func (s *Seat) Done(end End, tokens int) {
	if s == nil {
		return
	}
	c := s.c
	c.mu.Lock()
	if end == Crashed && c.servers[s.e.ID] == s.srv {
		delete(c.servers, s.e.ID)
	}
	if end != Answered || tokens == 0 {
		at := &s.srv.slots[s.Slot]
		switch {
		case end != Refused:
			at.talk, at.runs = "", c.now().Add(time.Minute) // llama.cpp finishes a batch before it stops
		case at.busy == 1:
			at.talk = s.was
		}
		c.mu.Unlock()
		c.leave(s.srv, s.Slot)
		return
	}
	s.t.endpoint, s.t.slot, s.t.tokens, s.t.used = s.e.ID, s.Slot, tokens, c.now()
	c.mu.Unlock()
	if !s.e.SaveEveryTurn || tokens < c.Min {
		c.leave(s.srv, s.Slot)
		return
	}
	c.saving.Go(func() {
		defer c.leave(s.srv, s.Slot)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.t.moving.Lock()
		defer s.t.moving.Unlock()
		c.save(ctx, s.e, s.srv, s.Slot, s.t, s.name)
	})
}

// Wait returns when every copy being written is finished.
func (c *Cache) Wait() { c.saving.Wait() }

func (c *Cache) server(ctx context.Context, e *store.Endpoint) *server {
	usable := func(s *server) *server {
		if s.silent || len(s.slots) == 0 {
			return nil
		}
		return s
	}
	c.mu.Lock()
	s, now := c.servers[e.ID], c.now()
	if s != nil && s.addr == e.BaseURL && (now.Sub(s.asked) < 10*time.Second || !s.silent && now.Sub(s.asked) < time.Minute) {
		defer c.mu.Unlock()
		return usable(s)
	}
	c.mu.Unlock()
	p, n, err := c.Servers.Llama(ctx, e)
	c.mu.Lock()
	defer c.mu.Unlock()
	if was := c.servers[e.ID]; err == nil && was != nil && !was.silent && was.addr == e.BaseURL && was.print == p && len(was.slots) == n {
		was.asked = now
		return usable(was)
	}
	s = &server{addr: e.BaseURL, print: p, slots: make([]slot, max(n, 0)), asked: now, silent: err != nil}
	c.servers[e.ID] = s
	if err == nil {
		c.prints[e.ID] = p
	}
	return usable(s)
}

// Twins reports whether two endpoints may run the same model in the same way,
// as far as the settings tell.
func Twins(a, b *store.Endpoint) bool {
	return a.ID != b.ID && a.CacheGroup != "" && a.CacheGroup == b.CacheGroup && a.Kind == b.Kind && slices.Contains([]string{"llamacpp", "vllm", "sglang"}, a.Kind)
}

// Same reports whether server b can finish what a began to say. llama.cpp is
// asked what it runs. For the others the shared cache group has to do.
func (c *Cache) Same(ctx context.Context, a, b *store.Endpoint) bool {
	if !Twins(a, b) || a.Kind != "llamacpp" {
		return Twins(a, b)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := c.server(ctx, b)
	c.mu.Lock()
	defer c.mu.Unlock()
	return s != nil && s.print.Known() && s.print == c.prints[a.ID]
}

// choose returns the slot that holds the conversation, or else the one that is
// missed least. foreign tells which ones others use. It is called with the lock
// held.
func (s *server) choose(id, conversation string, t *talk, foreign func(n int) bool) (n int, stays bool) {
	if t.endpoint == id && t.slot < len(s.slots) && s.slots[t.slot].talk == conversation && !foreign(t.slot) {
		return t.slot, true
	}
	better := func(i, j int) bool {
		a, b := s.slots[i], s.slots[j]
		if foreign(i) {
			a.busy++
		}
		if foreign(j) {
			b.busy++
		}
		if a.busy != b.busy {
			return a.busy < b.busy
		}
		if (a.talk == "") != (b.talk == "") {
			return a.talk == ""
		}
		return a.used.Before(b.used)
	}
	for i := range s.slots {
		if better(i, n) {
			n = i
		}
	}
	return n, false
}

const mostTalks = 5000

func (c *Cache) talk(name string) *talk {
	if t := c.talks[name]; t != nil {
		return t
	}
	if len(c.talks) >= mostTalks {
		oldest := ""
		for k, t := range c.talks {
			if oldest == "" || t.used.Before(c.talks[oldest].used) {
				oldest = k
			}
		}
		delete(c.talks, oldest)
	}
	t := &talk{used: c.now()}
	c.talks[name] = t
	return t
}
