package route

import "time"

// waiter is a request that waits for room on a full server.
type waiter struct {
	since time.Time
	wants map[string]bool // the targets that could serve it
}

// patience is how long anyone waits before going ahead of everyone else.
const patience = time.Minute

// join puts a request in the queue, or updates what it waits for. The channel
// closes when it is worth trying again.
func (s *State) join(j *Job, all []*candidate, skip map[string]bool) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.queue[j]
	if w == nil {
		w = &waiter{since: s.now()}
		s.queue[j] = w
	}
	w.wants = map[string]bool{}
	for _, c := range all {
		if !skip[c.m.ID] {
			w.wants[target(c.e, c.m)] = true
		}
	}
	// A place that opened since the last look would otherwise be missed.
	for _, c := range all {
		if n := c.m.Room(); !skip[c.m.ID] && s.resting(c.e, c.m) == nil && (n == 0 || s.at(target(c.e, c.m)).active < n && !s.behind(j, target(c.e, c.m))) {
			now := make(chan struct{})
			close(now)
			return now
		}
	}
	return s.changed
}

// leave takes a request out of the queue, whether or not it was served.
func (s *State) leave(j *Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queue[j] != nil {
		delete(s.queue, j)
		s.wake() // the ones behind it move up
	}
	if len(s.queue) == 0 {
		clear(s.turns)
	}
}

// served notes whose turn it was. It is called with the lock held.
func (s *State) served(j *Job) {
	if s.queue[j] != nil {
		delete(s.queue, j)
		s.wake()
	}
	if len(s.queue) > 0 || s.turns[j.Identity.Session] != (time.Time{}) {
		s.turns[j.Identity.Session] = s.now()
	}
}

// behind reports whether someone else in the queue should get the next place at
// a target. It is called with the lock held.
func (s *State) behind(j *Job, target string) bool {
	mine := s.queue[j]
	if mine == nil {
		mine = &waiter{since: s.now()}
	}
	for o, w := range s.queue {
		if o != j && w.wants[target] && s.before(o, w, j, mine) {
			return true
		}
	}
	return false
}

// before orders the queue: whoever has waited too long, then main agents before
// their helpers, then the conversation that was served least recently.
func (s *State) before(a *Job, wa *waiter, b *Job, wb *waiter) bool {
	rank := func(j *Job, w *waiter) int {
		switch {
		case s.now().Sub(w.since) >= patience:
			return 0
		case j.Identity.Main():
			return 1
		}
		return 2
	}
	if x, y := rank(a, wa), rank(b, wb); x != y {
		return x < y
	}
	if x, y := s.turns[a.Identity.Session], s.turns[b.Identity.Session]; !x.Equal(y) && wa.since.Add(patience).After(s.now()) {
		return x.Before(y)
	}
	return wa.since.Before(wb.since)
}

// Waiting returns the length of the queue.
func (s *State) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}
