// Package route picks a member for each request, carries the request there, and
// moves on to another member when one fails.
package route

import (
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// health is what has been learned about one place requests can go: an endpoint
// as a whole, or one model on it.
type health struct {
	Class   dialect.Class `json:"class,omitzero"`
	Message string        `json:"message,omitzero"`
	Since   time.Time     `json:"since,omitzero"`    // when the current trouble was last seen
	Until   time.Time     `json:"until,omitzero"`    // resting until then
	ResetAt time.Time     `json:"reset_at,omitzero"` // when the provider says it ends
	Fails   int           `json:"fails,omitzero"`    // in a row
	Test    bool          `json:"test,omitzero"`     // must pass a test before agents use it again

	Learned map[dialect.Format][]string `json:"learned,omitzero"` // settings it refused

	FirstMS   float64 `json:"first_ms,omitzero"` // moving averages
	PerSecond float64 `json:"per_second,omitzero"`
	Chars     float64 `json:"chars_per_token,omitzero"`
	Good      float64 `json:"good,omitzero"` // fading counts
	Bad       float64 `json:"bad,omitzero"`
	Cached    float64 `json:"cached,omitzero"`
	Prompt    float64 `json:"prompt,omitzero"`

	Alike map[string]likeness `json:"alike,omitzero"` // to the reference vectors with this ID

	active int
	trials int           // requests that test it
	cut    []time.Time   // when requests were broken off that its server may still run
	ended  []past        // the latest ends of requests
	said   word          // about its load
	asking chan struct{} // closes when the question about its load is over
	mute   time.Time     // it isn't asked again before this

	looked  time.Time // when its vectors were last compared, or that was tried
	testing bool
	told    bool // Claude Code has heard that this login was refused
}

// likeness says how close a member's vectors are to a reference.
type likeness struct {
	Value  float64   `json:"value"`
	At     time.Time `json:"at"`
	Tokens int       `json:"tokens"` // in the text that goes along with requests
}

// place is where a conversation was last served.
type place struct {
	Member string    `json:"m"`
	At     time.Time `json:"t"`
	Until  time.Time `json:"u"` // its cache is probably gone after this
}

// State is everything the router learns while running.
type State struct {
	mu      sync.Mutex
	health  map[string]*health
	places  map[string]place // by conversation and logical model
	starts  map[string]place // by instructions and tools, for subagents
	changed chan struct{}    // closed and replaced when a member may be free again
	queue   map[*Job]*waiter
	turns   map[string]time.Time // when a session last got a place, while anyone waits
	logins  map[string]*health   // trouble of one login on a Claude plan; never saved
	recent  map[string]string    // the login used last, by target
	wary    map[string]int       // how often a member refused remembered reasoning, by conversation
	now     func() time.Time
}

func NewState() *State {
	return &State{health: map[string]*health{}, places: map[string]place{}, starts: map[string]place{}, queue: map[*Job]*waiter{}, turns: map[string]time.Time{}, logins: map[string]*health{}, recent: map[string]string{}, wary: map[string]int{}, changed: make(chan struct{}), now: time.Now}
}

func target(e *store.Endpoint, m *store.Member) string { return e.ID + " " + m.Model }

func (s *State) at(key string) *health {
	h := s.health[key]
	if h == nil {
		h = &health{}
		s.health[key] = h
	}
	return h
}

// of returns what has been learned about a member, only to read it.
func (s *State) of(c *candidate) *health {
	if h := s.health[target(c.e, c.m)]; h != nil {
		return h
	}
	return &health{}
}

// account is what is known about the candidate's login. A limit or a refusal is
// that person's own, and others may use the same endpoint.
func (s *State) account(c *candidate) *health {
	k := target(c.e, c.m)
	s.recent[k] = c.login
	h := s.logins[k+" "+c.login]
	if h == nil {
		if len(s.logins) >= 1000 {
			clear(s.logins) // at worst, each is refused once more
		}
		h = &health{}
		s.logins[k+" "+c.login] = h
	}
	return h
}

func (s *State) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Changed is closed when a member may have become available.
func (s *State) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// resting returns the health record that keeps a member out of use, or nil.
func (s *State) resting(c *candidate) *health {
	var worst *health
	for _, h := range []*health{s.health[c.e.ID], s.health[target(c.e, c.m)], s.logins[target(c.e, c.m)+" "+c.login]} {
		if h == nil || !(h.Test && c.testable()) && !h.Until.After(s.now()) {
			continue
		}
		if worst == nil || h.Until.After(worst.Until) {
			worst = h
		}
	}
	return worst
}

// testable reports whether the router may test a member by itself. It can't use
// another person's login, and pictures cost money. Nothing is made to test a
// video model.
func (c *candidate) testable() bool {
	return c.login == "" && (c.model == nil || c.model.Type != caps.Image)
}

func double(base, most time.Duration, n int) time.Duration {
	return min(time.Duration(float64(base)*math.Pow(2, float64(max(n, 1)-1))), most)
}

// remedy says how long a failure rests a member, whether that covers the whole
// endpoint, and whether a test must pass before agents use it again. n counts
// failures in a row.
func remedy(err *dialect.APIError, kind string, n int, now time.Time) (rest time.Duration, wide, test bool) {
	asked := err.RetryAfter
	if d := err.ResetAt.Sub(now); !err.ResetAt.IsZero() && d > asked {
		asked = d
	}
	switch err.Class {
	case dialect.RateLimit:
		if asked == 0 {
			asked = double(10*time.Second, 2*time.Minute, n)
		}
		return asked, false, false
	case dialect.Quota:
		if asked == 0 {
			asked = time.Hour
		}
		return asked, kind != "gemini" && kind != store.ClaudeCode, false
	case dialect.Overloaded:
		return max(asked, double(5*time.Second, 5*time.Minute, n)), false, false
	case dialect.Auth:
		if kind == store.ClaudeCode {
			return double(5*time.Minute, time.Hour, n), false, false
		}
		if err.Status == 403 { // may concern only this request or model
			if n < 3 {
				return 0, false, false
			}
			return double(5*time.Minute, time.Hour, n-2), false, true
		}
		return double(5*time.Minute, time.Hour, n), true, true
	case dialect.NotFound:
		return double(10*time.Minute, time.Hour, n), false, true
	case dialect.Unreachable:
		return double(5*time.Second, 5*time.Minute, n), true, n >= 3
	case dialect.FirstToken:
		return double(30*time.Second, 10*time.Minute, n), false, n >= 2
	case dialect.Stalled:
		return double(15*time.Second, 5*time.Minute, n), false, n >= 3
	case dialect.Server:
		if n < 3 {
			return 0, false, false
		}
		return double(10*time.Second, 5*time.Minute, n-2), false, n >= 5
	}
	return 0, false, false
}

// recheck caps every rest, so a wrong or very distant reset time costs one
// quick failed request an hour instead of parking a member for good.
const recheck = time.Hour

// Fail records a failure of a request that began at started. It reports whether
// the agent has to hear of it even if others could answer: Claude Code renews
// its login only when it is told that the old one was refused.
func (s *State) Fail(c *candidate, err *dialect.APIError, started time.Time) (tell bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, now := c.e, s.now()
	t := s.at(target(e, c.m))
	t.Good, t.Bad = t.Good*0.98, t.Bad*0.98+1
	_, wide, _ := remedy(err, e.Kind, 1, now)
	h := t
	if wide {
		h = s.at(e.ID)
	}
	if c.login != "" {
		switch own := s.account(c); err.Class {
		case dialect.Auth:
			if err.Status == 401 && !own.told {
				own.told = true
				return true
			}
			h = own
		case dialect.RateLimit, dialect.Quota, dialect.NotFound:
			h = own
		}
	}
	if h.Class == "" || h.Since.IsZero() || !started.Before(h.Since) {
		h.Fails++ // requests that were already under way count as one failure
	}
	rest, _, test := remedy(err, e.Kind, h.Fails, now)
	test = test && c.testable() // otherwise the next request does it
	h.Class, h.Message, h.Since, h.ResetAt, h.Test = err.Class, err.Message, now, err.ResetAt, test
	if h.ResetAt.IsZero() && err.RetryAfter > 0 {
		h.ResetAt = now.Add(err.RetryAfter)
	}
	if until := now.Add(min(rest, recheck)); rest > 0 && until.After(h.Until) {
		h.Until = until
	}
	return false
}

// Outcome is what a finished reply teaches about its member.
type Outcome struct {
	Started time.Time
	First   time.Duration
	Total   time.Duration
	Usage   dialect.Usage
	Chars   int
}

func average(old *float64, v float64) {
	if *old == 0 {
		*old = v
		return
	}
	*old += 0.2 * (v - *old)
}

// Succeed records a complete reply.
func (s *State) Succeed(c *candidate, o Outcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(c.e, c.m))
	var own *health
	if c.login != "" {
		own = s.account(c)
	}
	h.Good, h.Bad = h.Good*0.98+1, h.Bad*0.98
	if o.First > 0 {
		average(&h.FirstMS, float64(o.First.Milliseconds()))
	}
	if d := (o.Total - o.First).Seconds(); d > 0.5 && o.Usage.Output > 20 {
		average(&h.PerSecond, float64(o.Usage.Output)/d)
	}
	if p := o.Usage.Prompt(); p > 0 {
		h.Cached, h.Prompt = h.Cached*0.98+float64(o.Usage.CacheRead), h.Prompt*0.98+float64(p)
		if p > 500 && o.Chars > 1000 {
			average(&h.Chars, min(max(float64(o.Chars)/float64(p), 1), 8))
		}
	}
	for _, h := range []*health{h, s.health[c.e.ID], own} {
		// A long reply that began before the trouble says nothing about it.
		if h != nil && !o.Started.Before(h.Since) {
			h.recover()
		}
	}
	s.wake()
}

func (h *health) recover() {
	h.Class, h.Message, h.Fails, h.Test, h.told = "", "", 0, false, false
	h.Since, h.Until, h.ResetAt = time.Time{}, time.Time{}, time.Time{}
}

// Clear forgets the trouble of an endpoint and of all its models, after its
// settings changed or a person asked for it.
func (s *State) Clear(endpointID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, h := range s.health {
		if k == endpointID || len(k) > len(endpointID) && k[:len(endpointID)+1] == endpointID+" " {
			h.recover()
			h.Learned, h.Alike, h.looked = nil, nil, time.Time{}
			h.said, h.mute = word{}, time.Time{}
		}
	}
	maps.DeleteFunc(s.logins, func(k string, _ *health) bool { return strings.HasPrefix(k, endpointID+" ") })
	s.wake()
}

// Recover ends the rest of an endpoint after a test passed. What was learned
// stays.
func (s *State) Recover(endpointID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, h := range s.health {
		if k == endpointID || strings.HasPrefix(k, endpointID+" ") {
			h.recover()
		}
	}
	s.wake()
}

// forget drops the settings a member once refused, so that they are tried again.
func (s *State) forget(e *store.Endpoint, m *store.Member) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at(target(e, m)).Learned = nil
}

// Compare has the vectors of a model's members compared again soon.
func (s *State) Compare(cfg *store.Config, m *store.LogicalModel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range m.Members {
		if e := cfg.Endpoint(m.Members[i].EndpointID); e != nil {
			h := s.at(target(e, &m.Members[i]))
			h.Alike, h.looked = nil, time.Time{}
		}
	}
}

// Learn remembers settings a member refused.
func (s *State) Learn(e *store.Endpoint, m *store.Member, f dialect.Format, names []string) (fresh bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(e, m))
	if h.Learned == nil {
		h.Learned = map[dialect.Format][]string{}
	}
	for _, n := range names {
		if !slices.Contains(h.Learned[f], n) {
			// A new slice each time: requests read the old one without the lock.
			h.Learned[f] = append(slices.Clone(h.Learned[f]), n)
			fresh = true
		}
	}
	return fresh
}

// enough refusals of remembered reasoning, and a conversation goes on without it.
// They may be about something that stays the same in it, such as a clock in its
// instructions, which Claude's signatures don't allow.
const enough = 2

func (s *State) dislikes(j *Job, c *candidate) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wary[j.conversation()+" "+c.m.ID] >= enough
}

func (s *State) disliked(j *Job, c *candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.wary) >= 10_000 {
		clear(s.wary) // at worst, each is refused twice more
	}
	s.wary[j.conversation()+" "+c.m.ID]++
}

func (s *State) learned(e *store.Endpoint, m *store.Member, f dialect.Format) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.health[target(e, m)]; h != nil {
		return h.Learned[f]
	}
	return nil
}

func (s *State) release(c *candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(c.e, c.m))
	cut := 0
	if c.cut {
		cut = 1
	}
	h.over(s.now(), cut)
	h.active--
	s.wake()
}

// take reserves a member that no other rule chose.
func (s *State) take(c *candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at(target(c.e, c.m)).active++
}

const maxPlaces = 50_000

func (s *State) remember(m map[string]place, key string, p place) {
	m[key] = p
	if len(m) <= maxPlaces {
		return
	}
	for age := 24 * time.Hour; len(m) > maxPlaces*3/4; age /= 2 {
		for k, p := range m {
			if s.now().Sub(p.At) >= age {
				delete(m, k)
			}
		}
	}
}

// Status is a member's condition, for people and metrics.
type Status struct {
	State     string        `json:"state"` // ready, resting, testing, different or off
	Class     dialect.Class `json:"class"`
	Message   string        `json:"message"`
	Since     *time.Time    `json:"since"`
	Until     *time.Time    `json:"until"`
	ResetAt   *time.Time    `json:"reset_at"`
	Active    int           `json:"active"`
	Others    int           `json:"others"`        // requests on its server that this router didn't send
	Loaded    *bool         `json:"loaded"`        // whether its model is in memory, if the server said so lately
	Waiting   int           `json:"waiting"`       // requests in the queue that it could take
	Warm      int           `json:"conversations"` // conversations whose cache is probably warm here
	FirstMS   float64       `json:"first_token_ms"`
	PerSecond float64       `json:"tokens_per_second"`
	CacheRate float64       `json:"cache_hit_rate"`
	Success   float64       `json:"success_rate"`
	Measured  bool          `json:"measured"`
	Learned   []string      `json:"learned"`
	Alike     *float64      `json:"alike"` // how close its vectors are to the reference, if they were compared
}

func when(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// Statuses reports on every member of a config.
func (s *State) Statuses(cfg *store.Config) map[string]Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	warm := map[string]int{}
	for _, p := range s.places {
		if s.now().Before(p.Until) {
			warm[p.Member]++
		}
	}
	out := map[string]Status{}
	for i := range cfg.Models {
		for j := range cfg.Models[i].Members {
			model := &cfg.Models[i]
			m := &model.Members[j]
			e := cfg.Endpoint(m.EndpointID)
			if e == nil {
				continue
			}
			st := Status{State: "ready", Warm: warm[m.ID]}
			if h := s.health[target(e, m)]; h != nil {
				st.Active, st.FirstMS, st.PerSecond = h.active, h.FirstMS, h.PerSecond
				if s.now().Sub(h.said.at) < shown {
					st.Others, st.Loaded = h.said.others, h.said.Loaded
				}
				if h.Prompt > 0 {
					st.CacheRate = h.Cached / h.Prompt
				}
				if n := h.Good + h.Bad; n > 0 {
					st.Success, st.Measured = h.Good/n, true
				}
				for _, l := range h.Learned {
					st.Learned = append(st.Learned, l...)
				}
			}
			for _, w := range s.queue {
				if w.wants[target(e, m)] {
					st.Waiting++
				}
			}
			if h := s.resting(&candidate{e: e, m: m, model: model, login: s.recent[target(e, m)]}); h != nil {
				st.State, st.Class, st.Message = "resting", h.Class, h.Message
				st.Since, st.Until, st.ResetAt = when(h.Since), when(h.Until), when(h.ResetAt)
				if h.Test {
					st.State = "testing"
				}
			}
			if l, ok := s.alike(model, e, m); ok {
				if st.Alike = &l.Value; l.Value < store.SameVectors {
					st.State, st.Class = "different", dialect.Different
					st.Message = "Its vectors are not those of the other members, so it is not used. It probably runs another model."
				}
			}
			if !e.Enabled || !m.Enabled {
				st.State = "off"
			}
			out[m.ID] = st
		}
	}
	return out
}

// Saved is the part of the state that survives a restart.
type Saved struct {
	Health map[string]*health `json:"health"`
	Places map[string]place   `json:"places"`
	Starts map[string]place   `json:"starts"`
}

func (s *State) Export() Saved {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Saved{Health: map[string]*health{}, Places: map[string]place{}, Starts: map[string]place{}}
	for k, h := range s.health {
		c := *h
		c.Learned = map[dialect.Format][]string{}
		for f, l := range h.Learned {
			c.Learned[f] = l
		}
		out.Health[k] = &c
	}
	for k, p := range s.places {
		out.Places[k] = p
	}
	for k, p := range s.starts {
		out.Starts[k] = p
	}
	return out
}

func (s *State) Import(in Saved) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, h := range in.Health {
		if h != nil {
			s.health[k] = h
		}
	}
	for k, p := range in.Places {
		s.places[k] = p
	}
	for k, p := range in.Starts {
		s.starts[k] = p
	}
}

// alike returns what is known about a member's vectors. It is called with the
// lock held.
func (s *State) alike(m *store.LogicalModel, e *store.Endpoint, mem *store.Member) (l likeness, ok bool) {
	if h := s.health[target(e, mem)]; h != nil && m.Reference != nil && m.Type == caps.Embedding {
		l, ok = h.Alike[m.Reference.ID]
	}
	return l, ok
}

const (
	compareEvery = 24 * time.Hour
	compareAgain = 10 * time.Minute // when it could not be done
)

// due returns the members whose rest is over and that need a test, and those
// whose vectors should be compared.
func (s *State) due(cfg *store.Config) (out []candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken, now := map[*health]bool{}, s.now()
	for i := range cfg.Models {
		model := &cfg.Models[i]
		for j := range model.Members {
			m := &model.Members[j]
			e := cfg.Endpoint(m.EndpointID)
			if e == nil || !e.Enabled || !m.Enabled {
				continue
			}
			c := candidate{e: e, m: m, model: model, kind: upstream.KindOf(e.Kind), caps: m.Caps()}
			h := s.resting(&c)
			switch {
			case h != nil && (!h.Test || h.Until.After(now)):
				continue
			case h == nil && model.Type != caps.Embedding:
				continue
			case h == nil:
				h = s.at(target(e, m))
				if l, ok := s.alike(model, e, m); ok && now.Sub(l.At) < compareEvery || now.Sub(h.looked) < compareAgain {
					continue
				}
			}
			if h.testing || taken[h] {
				continue
			}
			c.health = h
			taken[h], h.testing = true, true
			if out = append(out, c); model.Type == caps.Embedding && model.Reference == nil {
				break // the first member makes the reference
			}
		}
	}
	return out
}

func (s *State) tested(c candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.health.testing = false
}
