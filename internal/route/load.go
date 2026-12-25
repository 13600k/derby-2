package route

import (
	"cmp"
	"context"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/handoff"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

const (
	askLimit = 500 * time.Millisecond // the longest that a request waits for servers to say how busy they are
	valid    = 500 * time.Millisecond // how long their word counts, so that requests that come together share it
	shown    = 30 * time.Second       // how long people get to see it
	silence  = 30 * time.Second       // how long a server that didn't answer isn't asked again
	lingers  = time.Minute            // how long a server may go on with a request after the router hung up
	patient  = 600                    // seconds for the first token when the server is busy, or has to load the model
)

// word is what a server said about how busy it is.
type word struct {
	upstream.Load
	asked, at time.Time
	others    int // requests that this router didn't send
}

// room is how many requests the server takes at once, as far as anyone knows.
func (w *word) room(c *candidate) int { return cmp.Or(w.Slots, c.m.Slots, c.m.MaxConcurrent) }

// past notes that a request ended, and how many the router had there until then.
type past struct {
	at   time.Time
	ours int
}

// look asks the server that would get a request how busy it is. If that puts
// another one first, it asks that one too. A server that nobody uses isn't
// asked, because that would keep it from going to sleep.
func (e *Engine) look(ctx context.Context, j *Job, all []*candidate, skip map[string]bool) {
	var limit <-chan time.Time
	for {
		var answer <-chan struct{}
		e.State.mu.Lock()
		if free := e.State.rank(j, all, skip); len(free) > 0 {
			answer = e.ask(free[0])
		}
		e.State.mu.Unlock()
		if answer == nil {
			return
		}
		if limit == nil {
			t := time.NewTimer(askLimit)
			defer t.Stop()
			limit = t.C
		}
		select {
		case <-answer:
		case <-limit:
			return
		case <-ctx.Done():
			return
		}
	}
}

// ask has a server say how busy it is, unless it did so just now. The channel
// closes when the question is over. It is called with the lock held.
func (e *Engine) ask(c *candidate) <-chan struct{} {
	h, now := e.State.at(target(c.e, c.m)), e.State.now()
	switch {
	case !c.kind.Tells() || now.Before(h.mute) || !h.said.at.IsZero() && now.Sub(h.said.at) < valid:
		return nil
	case h.asking != nil:
		return h.asking
	}
	done := make(chan struct{})
	h.asking = done
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), askLimit)
		defer cancel()
		l, err := e.Client.Load(ctx, c.e, c.m.Model)
		e.State.hear(c, l, err, now)
	}()
	return done
}

// hear notes what a server said when it was asked at some time. It counts the
// router's own requests too, and for a while some that are over.
func (s *State) hear(c *candidate, l upstream.Load, err error, asked time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(c.e, c.m))
	if h.asking = nil; err != nil { // that says nothing about how well it serves requests
		h.said, h.mute = word{}, s.now().Add(silence)
		return
	}
	if h.age(s.now()); l.Counted && len(h.cut) > l.Running {
		h.cut = h.cut[len(h.cut)-l.Running:] // it is done with the rest
	}
	ours := h.ours()
	for _, p := range h.ended {
		if asked.Sub(p.at) <= max(l.Lag, askLimit) {
			ours = max(ours, p.ours)
		}
	}
	h.said = word{l, asked, s.now(), max(l.Running-ours, 0)}
}

// age forgets the requests that no server can still be counting.
func (h *health) age(now time.Time) {
	for len(h.cut) > 0 && now.Sub(h.cut[0]) >= lingers {
		h.cut = h.cut[1:]
	}
	for len(h.ended) > 0 && now.Sub(h.ended[0].at) >= lingers {
		h.ended = h.ended[1:]
	}
}

// word returns what a member's server said last, if that still counts. Like the
// functions below, it is called with the lock held.
func (s *State) word(c *candidate) *word {
	h := s.health[target(c.e, c.m)]
	if h == nil || h.said.at.IsZero() || s.now().Sub(h.said.at) >= valid {
		return nil
	}
	return &h.said
}

// filled reports whether a server has no room, although the router has not sent
// it more than it takes.
func (s *State) filled(c *candidate) bool {
	w := s.word(c)
	return w != nil && (w.Full || w.others > 0 && w.room(c) > 0 && s.of(c).active+w.others >= w.room(c))
}

func (s *State) unloaded(c *candidate) bool {
	w := s.word(c)
	return w != nil && w.Loaded != nil && !*w.Loaded
}

// slow reports whether the first token of a new request may take long although
// nothing is wrong.
func (s *State) slow(c *candidate) bool {
	w, h := s.word(c), s.at(target(c.e, c.m))
	if w != nil && (s.unloaded(c) || w.Full || w.Counted && w.room(c) > 0 && h.ours()+w.others >= w.room(c)) {
		return true
	}
	// Some programs run one request after the other, and don't say so.
	return c.kind.Own && h.active > 0 && (w == nil || !w.Counted) && cmp.Or(c.m.Slots, c.m.MaxConcurrent) == 0
}

// seen is what is known about the slots of an endpoint that runs a member.
func (s *State) seen(e *store.Endpoint, m *store.Member) handoff.Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.word(&candidate{e: e, m: m})
	if w == nil {
		return handoff.Seen{}
	}
	return handoff.Seen{Busy: w.Taken, Ago: s.now().Sub(w.asked)}
}

// ours is how many requests of the router's a server may be working on.
func (h *health) ours() int { return h.active + h.trials + len(h.cut) }

// over notes that requests ended, before they are taken off the count. The
// server may go on with those that were cut off.
func (h *health) over(now time.Time, cut int) {
	h.age(now)
	h.ended = append(h.ended, past{now, h.ours()})
	h.cut = append(h.cut, slices.Repeat([]time.Time{now}, cut)...)
}

// trial counts requests that test a member until they are done. They take no
// place from agents.
func (s *State) trial(ctx context.Context, e *store.Endpoint, m *store.Member, n int) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(e, m))
	h.trials += n
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		cut := 0
		if ctx.Err() != nil {
			cut = n
		}
		h.over(s.now(), cut)
		h.trials -= n
	}
}

// counted is a reply whose request counts as running until it is closed.
type counted struct {
	io.ReadCloser
	c     *candidate
	s     *State
	whole bool
	once  sync.Once
}

func (r *counted) Read(b []byte) (int, error) {
	n, err := r.ReadCloser.Read(b)
	r.whole = r.whole || err == io.EOF
	return n, err
}

func (r *counted) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(func() {
		r.c.cut = !r.whole
		r.s.release(r.c)
	})
	return err
}

// first moves one of a list to its front.
func first(l []*candidate, i int) {
	c := l[i]
	copy(l[1:i+1], l[:i])
	l[0] = c
}

// lead counts the members at the front of a list for which ok holds.
func lead(l []*candidate, ok func(*candidate) bool) int {
	if n := slices.IndexFunc(l, func(c *candidate) bool { return !ok(c) }); n >= 0 {
		return n
	}
	return len(l)
}
