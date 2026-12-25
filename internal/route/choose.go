package route

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/handoff"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// candidate is a member that could serve a request.
type candidate struct {
	e      *store.Endpoint
	m      *store.Member
	kind   *upstream.Kind
	format dialect.Format
	caps   caps.Set
	index  int
	health *health
	login  string // stands for the agent's own login, on a Claude plan
	model  *store.LogicalModel
	why    string // why it can't be used at all

	plain  bool // send no earlier reasoning
	forget bool // send none that only the router remembers
	tight  bool // it found the conversation too long
	cuts   int  // how often that happened
	short  *handoff.Short
	heir   bool   // it finishes another member's reply
	by     string // the rule that puts it first
	slow   bool   // its first token may take a while: it is busy, or has to load the model
	cut    bool   // the router hung up on it, and it may not have noticed yet

	silent bool // it would cut a conversation that is too long without a word
}

func (c *candidate) name() string { return c.e.Name }

// claudeOnly is what other agents lack on a Claude plan.
const claudeOnly = "Claude Code with its own login"

// fingerprint tells logins apart without keeping them.
func fingerprint(login string) string {
	sum := sha256.Sum256([]byte(login))
	return hex.EncodeToString(sum[:8])
}

// candidates lists the members that can serve a request at all. For the others
// that are switched on it says what they lack.
func candidates(j *Job) (out []*candidate, lacking map[string]string) {
	lacking = map[string]string{}
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		e := j.Config.Endpoint(m.EndpointID)
		if e == nil || !e.Enabled || !m.Enabled {
			continue
		}
		c := &candidate{e: e, m: m, kind: upstream.KindOf(e.Kind), caps: m.Caps(), index: i, model: j.Model}
		switch {
		case m.Format != "":
			c.format = m.Format
		case slices.Contains(e.Formats, j.Format):
			c.format = j.Format
		default:
			c.format = e.Formats[0]
		}
		c.avoidCuts(j)
		if e.Auth == store.AgentLogin {
			if j.Login == "" || c.format != j.Format {
				lacking[m.ID] = claudeOnly
				continue
			}
			c.login = fingerprint(j.Login)
		}
		if len(j.Request.Needs) > 0 && c.format != j.Format {
			lacking[m.ID] = strings.Join(j.Request.Needs, ", ")
			continue
		}
		if what := missing(j.Request, c.caps); what != "" {
			lacking[m.ID] = what
			continue
		}
		out = append(out, c)
	}
	return out, lacking
}

// leastWindow is what Ollama gives a model on a small graphics card.
const leastWindow = 4096

// avoidCuts picks an API that refuses a conversation that is too long, if the
// member would otherwise cut it without a word. A token is at least one byte, so
// a request with fewer bytes than the window has tokens always fits.
func (c *candidate) avoidCuts(j *Job) {
	window, known := c.caps.Int("context_window")
	if !known {
		window = leastWindow
	}
	if !slices.Contains(c.kind.Cuts, c.format) || j.chars <= window {
		return
	}
	// The Responses API has no stop sequences.
	if c.m.Format == "" && slices.Contains(c.e.Formats, dialect.Responses) && !slices.Contains(c.kind.Cuts, dialect.Responses) && len(j.Request.Stop)+len(j.Request.Needs) == 0 {
		c.format = dialect.Responses
		return
	}
	c.silent = true
}

// overflows returns the error that a member should have given, if it would cut
// the conversation without a word.
func (e *Engine) overflows(j *Job, c *candidate, chars int) *dialect.APIError {
	window, known := c.caps.Int("context_window")
	tokens := int(float64(chars) / e.State.charsPerToken(3.5, c))
	if !c.silent || !known || tokens <= window {
		return nil
	}
	return &dialect.APIError{Class: dialect.TooLong, Status: 400, Type: "invalid_request_error", Code: "context_length_exceeded",
		Message: fmt.Sprintf("This conversation has about %d tokens, and %s has room for %d tokens. It would drop the oldest messages without saying so, so the router did not send the request.", tokens, c.name(), window)}
}

// missing names something the request depends on that the member is known to
// lack.
func missing(r *dialect.Request, s caps.Set) string {
	if len(r.Tools) > 0 && s.Lacks("tools", "") {
		return "tool calls"
	}
	if (r.ToolChoice.Mode == "required" || r.ToolChoice.Mode == "tool") && s.Lacks("forced_tool_choice", "") {
		return "forcing a tool call"
	}
	if o := r.Output; o != nil && s.Lacks("structured_output", "") && (o.Schema != nil || s.Lacks("json_mode", "")) {
		return "structured output"
	}
	found := ""
	eachMedia(r, func(k dialect.BlockKind, m *dialect.Media) {
		in, name := "", ""
		switch {
		case k == dialect.KindImage:
			in, name = "image", "image input"
		case k == dialect.KindAudio:
			in, name = "audio", "audio input"
		case k == dialect.KindFile && m.MIME == "application/pdf":
			in, name = "pdf", "PDF input"
		}
		if in != "" && s.Lacks("input_modalities", in) {
			found = name
		}
	})
	return found
}

func eachMedia(r *dialect.Request, fn func(dialect.BlockKind, *dialect.Media)) {
	var walk func([]dialect.Block)
	walk = func(bs []dialect.Block) {
		for i := range bs {
			if bs[i].Media != nil {
				fn(bs[i].Kind, bs[i].Media)
			}
			if bs[i].Result != nil {
				walk(bs[i].Result.Blocks)
			}
		}
	}
	walk(r.System)
	for _, t := range r.Turns {
		walk(t.Blocks)
	}
}

func (j *Job) conversation() string { return j.Model.ID + " " + j.Identity.Key() }

// pick reserves the best member that is free now, or returns nil. skip holds
// members that already failed this request.
func (s *State) pick(j *Job, all []*candidate, skip map[string]bool) *candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	free := s.rank(j, all, skip)
	if len(free) == 0 {
		return nil
	}
	best, now := free[0], s.now()
	best.slow = s.slow(best)
	s.at(target(best.e, best.m)).active++
	s.served(j)
	if j.Media == nil && !j.Identity.Main() {
		// Remember the start at once, so that subagents launched together meet.
		key := j.Model.ID + " " + j.Identity.Prefix
		if p, ok := s.starts[key]; !ok || !now.Before(p.Until) || p.Member == best.m.ID {
			s.remember(s.starts, key, place{best.m.ID, now, now.Add(j.warmth(best))})
		}
	}
	return best
}

// rank lists the members that are free now, the best first, and notes why that
// one is. It is called with the lock held, and changes nothing else.
func (s *State) rank(j *Job, all []*candidate, skip map[string]bool) []*candidate {
	now := s.now()
	var free []*candidate
	for _, c := range all {
		if skip[c.m.ID] || s.resting(c) != nil {
			continue
		}
		if n := c.m.Room(); n > 0 && (s.of(c).active >= n || s.behind(j, target(c.e, c.m))) {
			continue
		}
		free = append(free, c)
	}
	if len(free) == 0 {
		return nil
	}

	small := func(c *candidate) bool {
		window, ok := c.caps.Int("context_window")
		per := 4.0
		if h := s.of(c); h.Chars > 0 {
			per = h.Chars
		}
		return ok && float64(j.chars)/per > float64(window)
	}
	load := func(c *candidate) float64 {
		h, others := s.of(c), 0
		if w := s.word(c); w != nil {
			others = w.others
		}
		return float64(h.active+others) / float64(max(c.m.Room(), 1))
	}
	price := func(c *candidate) float64 { // agents read far more than they write
		for _, k := range []string{"price_image", "price_second", "price_minute", "price_characters", "price_search"} {
			if v, ok := c.caps.Num(k); ok {
				return v
			}
		}
		in, ok := c.caps.Num("price_input")
		out, _ := c.caps.Num("price_output")
		if !ok {
			return 1e9
		}
		return in + out/5
	}
	// A member with a window that is too small can only refuse, and one that
	// others have filled takes a while.
	last := func(c *candidate) (n int) {
		if small(c) {
			n = 2
		}
		if s.filled(c) {
			n++
		}
		return n
	}
	placed := func(a, b *candidate) int {
		switch j.Model.Placement {
		case store.ByLoad:
			return cmp.Compare(load(a), load(b))
		case store.Fastest: // unmeasured members go first, to be measured
			return cmp.Compare(s.of(a).FirstMS, s.of(b).FirstMS)
		case store.Cheapest:
			return cmp.Compare(price(a), price(b))
		}
		return 0
	}
	slices.SortStableFunc(free, func(a, b *candidate) int {
		return cmp.Or(cmp.Compare(last(a), last(b)), placed(a, b), cmp.Compare(a.index, b.index))
	})
	class, by := last(free[0]), string(j.Model.Placement)

	// A server that has the model in memory goes before one that has to load it.
	// This is only between the user's own servers at the front: a provider that
	// costs money never gets ahead of them.
	top := free[0]
	own := lead(free, func(c *candidate) bool {
		return c.kind.Own && last(c) == class && (j.Model.Placement == store.InOrder || j.Model.Placement == store.Fastest || placed(top, c) == 0)
	})
	slices.SortStableFunc(free[:own], func(a, b *candidate) int {
		switch x, y := s.unloaded(a), s.unloaded(b); {
		case x == y:
			return 0
		case x:
			return 1
		}
		return -1
	})
	if free[0] != top {
		by = "loaded"
	}

	if j.Media == nil && j.Model.Stickiness != store.NotSticky {
		cached := j.Model.Stickiness == store.WhileCached
		p, known := s.places[j.conversation()]
		home := "home"
		if known && cached && !now.Before(p.Until) {
			known = false
		}
		if !known && !j.Identity.Main() { // a new subagent joins others like it
			p, known = s.starts[j.Model.ID+" "+j.Identity.Prefix]
			known, home = known && now.Before(p.Until), "start"
		}
		if known {
			group := j.group(p.Member)
			fits := func(c *candidate) bool { return class < 2 && last(c) == class }
			at := slices.IndexFunc(free, func(c *candidate) bool {
				return c.m.ID == p.Member && fits(c) && !(cached && s.unloaded(c)) // with the model, the cache is gone
			})
			if at < 0 && group != "" { // the next best is a server that can get at the cache
				at = slices.IndexFunc(free, func(c *candidate) bool { return c.e.CacheGroup == group && fits(c) })
				home = "group"
			}
			if at >= 0 {
				first(free, at)
				by = home
			}
		}
	}
	switch class {
	case 0:
	case 1:
		by = "filled"
	default:
		by = "small"
	}
	free[0].by = by
	return free
}

// reads tells whose reasoning a member can use, beside its own: plain text that
// the same model wrote on another server.
func (j *Job) reads(c *candidate) func(dialect.Origin) bool {
	return func(from dialect.Origin) bool {
		e := j.Config.Endpoint(from.Endpoint)
		return e != nil && c.kind.Reasoning != "" && upstream.KindOf(e.Kind).Reasoning != "" && upstream.SameModel(from.Model, c.m.Model)
	}
}

// group returns the cache group of a member's endpoint.
func (j *Job) group(member string) string {
	for i := range j.Model.Members {
		if m := &j.Model.Members[i]; m.ID == member {
			if e := j.Config.Endpoint(m.EndpointID); e != nil {
				return e.CacheGroup
			}
		}
	}
	return ""
}

// lived returns the member that served a conversation last.
func (s *State) lived(j *Job) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.places[j.conversation()].Member
}

// warmth is how long a member probably keeps this conversation cached.
func (j *Job) warmth(c *candidate) time.Duration {
	d := c.kind.CacheTTL
	if n, ok := c.caps.Int("cache_ttl_seconds"); ok {
		d = time.Duration(n) * time.Second
	}
	if j.hour {
		d = max(d, time.Hour)
	}
	return d
}

// settle remembers where a conversation lives now.
func (s *State) settle(j *Job, c *candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remember(s.places, j.conversation(), place{c.m.ID, s.now(), s.now().Add(j.warmth(c))})
}

// insist returns a Claude plan that rests, when nobody else can answer.
// Anthropic then says itself what is wrong, in words that Claude Code
// understands, and a plan that works again is noticed at once.
func (s *State) insist(all []*candidate, skip map[string]bool) *candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range all {
		if c.login != "" && !skip[c.m.ID] && s.resting(c) != nil {
			return c
		}
	}
	return nil
}

// next says when the earliest of the members may be free again. ok is false when
// none will be without help, and full when one only lacks room. A Claude plan
// that rests is not worth waiting for: see insist.
func (s *State) next(all []*candidate, skip map[string]bool) (at time.Time, full, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range all {
		h := s.resting(c)
		if skip[c.m.ID] || h != nil && c.login != "" {
			continue
		}
		t := s.now().Add(time.Second) // full: a place may open any moment
		if h != nil {
			if t = h.Until; h.Test {
				t = later(t, s.now()).Add(time.Second) // the test takes a moment
			}
		} else {
			full = true
		}
		if !ok || t.Before(at) {
			at, ok = t, true
		}
	}
	return at, full, ok
}

// wait says when to look for a member again, if nobody is free. ok is false when
// that is no use. short means that a smaller member could have a summary now.
func (e *Engine) wait(j *Job, all []*candidate, not map[string]bool, began time.Time, short bool) (at time.Time, ok bool) {
	at, full, ok := e.State.next(all, not)
	until := began.Add(time.Duration(j.Model.HoldSeconds) * time.Second)
	if full && j.Model.HoldSeconds > 0 && !short {
		until = later(until, began.Add(e.Queue))
	}
	return at, ok && !at.After(until) && time.Now().Before(until)
}

// without adds the members to skip for which the conversation would have to be
// shortened.
func (e *Engine) without(j *Job, all []*candidate, skip map[string]bool, top int) map[string]bool {
	not := maps.Clone(skip)
	for _, c := range all {
		if e.tight(j, c, top) {
			not[c.m.ID] = true
		}
	}
	return not
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// exhausted explains to an agent why nobody can take its request.
func (s *State) exhausted(j *Job, all []*candidate, last *dialect.APIError) *dialect.APIError {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var why []string
	var soonest time.Time
	for _, c := range all {
		if c.why != "" {
			why = append(why, c.name()+": "+c.why)
			continue
		}
		reason := "failed on this request"
		if h := s.resting(c); h != nil {
			reason = strings.ReplaceAll(string(h.Class), "_", " ")
			if !h.Test {
				reason += ", back in " + max(h.Until.Sub(now), time.Second).Round(time.Second).String()
			}
			if soonest.IsZero() || h.Until.Before(soonest) {
				soonest = h.Until
			}
		} else if n := s.at(target(c.e, c.m)).active; c.m.Room() > 0 && n >= c.m.Room() {
			reason, soonest = "at its limit of simultaneous requests", now.Add(2*time.Second)
		}
		why = append(why, c.name()+": "+reason)
	}
	err := &dialect.APIError{Class: dialect.Resting, Status: 503, Type: "overloaded_error", Code: "all_members_unavailable",
		Message: fmt.Sprintf("No member of %q can take this request right now (%s).", j.Model.ID, strings.Join(why, "; "))}
	if !soonest.IsZero() {
		err.RetryAfter = max(soonest.Sub(now), time.Second)
	}
	if soonest.IsZero() && last != nil {
		err.RetryAfter = time.Second
	}
	return err
}
