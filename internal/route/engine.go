package route

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/handoff"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

type Engine struct {
	State   *State
	Client  *upstream.Client
	Fetcher *upstream.Fetcher
	Sealer  *dialect.Sealer
	Cache   *handoff.Cache

	Summaries *handoff.Summaries
	// KeepAlive is how long an agent may hear nothing before it gets a sign of
	// life.
	KeepAlive time.Duration
	// Queue is the longest a request waits for room on a full server.
	Queue time.Duration
	// Opening is the longest that a realtime session may take to begin. Agents
	// give up on the connection after some ten seconds.
	Opening time.Duration
	// Silence is how long an agent may say nothing in a realtime session.
	Silence time.Duration
	// Settle stores the reference of an embedding model that has none, and
	// returns the one that counts from now on.
	Settle func(modelID string, ref *store.Reference) (*store.Reference, error)

	refused *tokens
	sigMu   sync.Mutex
	sigs    map[string]string
}

func NewEngine(c *upstream.Client, f *upstream.Fetcher, s *dialect.Sealer) *Engine {
	return &Engine{State: NewState(), Client: c, Fetcher: f, Sealer: s, Cache: handoff.NewCache(c), Summaries: handoff.NewSummaries(), KeepAlive: 15 * time.Second, Queue: 10 * time.Minute, Opening: 8 * time.Second, Silence: 30 * time.Minute, refused: newTokens(), sigs: map[string]string{},
		Settle: func(_ string, ref *store.Reference) (*store.Reference, error) { return ref, nil }}
}

// Info describes a reply as it begins.
type Info struct {
	Member   string // the endpoint's name; empty if a keep-alive had to go out first
	Attempts int
	Dropped  []string
	// Shortened is how many turns were replaced by a summary.
	Shortened int
	// Recalled is how many earlier replies got their reasoning back.
	Recalled int
	Header   http.Header // what Anthropic said about a Claude plan
	// Type is the content type of a reply that is not a language model's.
	Type string
}

// Sink receives a streamed reply.
type Sink interface {
	// Open is called once, before the first Write.
	Open(Info)
	Write([]byte) error
}

// Job is one request from an agent.
type Job struct {
	ID       string
	Config   *store.Config
	Model    *store.LogicalModel
	Format   dialect.Format
	Body     []byte
	Request  *dialect.Request
	Header   http.Header
	Identity session.Identity
	Sink     Sink // needed when Request.Stream is set
	Keep     bool // also return the whole reply of a streamed request
	// Media is the request to a model of another type. Format, Body and Request
	// are empty then.
	Media *media.Request
	// Source is the job whose video this one edits or continues.
	Source *Take

	// Login is Claude Code's own, and only a Claude plan gets it. It is not
	// kept, logged or shown anywhere.
	Login    string
	Query    string // of the request's address, for a Claude plan
	Received []byte // the request as it came, if the router has changed Body

	// Remember gets a complete reply before the agent can send it back, for
	// agents that will leave out its reasoning.
	Remember func(*dialect.Response)

	chars    int
	hour     bool // the agent asked for a one-hour cache
	local    *dialect.Request
	localErr error
	half     *half             // the reply so far, if it broke off and can be finished
	broke    *dialect.APIError // why it broke off
}

// Attempt is one member's try at a request.
type Attempt struct {
	Member   string         `json:"member"`
	Endpoint string         `json:"endpoint"`
	Name     string         `json:"name"`
	Model    string         `json:"model"`
	Format   dialect.Format `json:"api"`
	Start    time.Time      `json:"start"`
	FirstMS  int64          `json:"first_token_ms"`
	MS       int64          `json:"duration_ms"`
	Status   int            `json:"status"`
	Class    dialect.Class  `json:"class"` // empty when it worked
	Message  string         `json:"message"`
	Cache    *handoff.Move  `json:"cache,omitempty"` // how its KV cache came along
	Short    *handoff.Short `json:"shortened,omitempty"`
	Resumed  bool           `json:"resumed,omitempty"` // it went on with a reply that had broken off
}

type Result struct {
	Err      *dialect.APIError
	Opened   bool // bytes were sent to the agent
	Gone     bool // the agent hung up, or was cut off
	Body     []byte
	Reply    *dialect.Response
	Attempts []Attempt
	Info     Info
	// Raw means Err.Raw is written in the agent's own format.
	Raw bool
	// Direct means Err is Anthropic's answer to Claude Code's own login, which
	// has to hear it unchanged.
	Direct bool
	Cost   float64    // of every attempt
	Used   media.Used // for models of other types
	// Extra is the number of tokens spent on summaries.
	Extra int
	// Estimated means a reply ended early and its tokens were counted from the
	// text, because members send their own count last.
	Estimated bool
	// Take is the video job that a member has begun. Its place there stays taken
	// until Done is called.
	Take *Take
	// Unclear means that a member may have begun a video job without saying so.
	Unclear bool
	First   time.Duration // from the request's arrival to its first output
	Waited  time.Duration // spent holding for a member
}

const (
	maxAttempts = 16
	maxEvent    = 32 << 20
	unsupported = dialect.UnsupportedFeature
)

// Serve carries a request to a member and its reply back. Cancelling ctx with an
// *APIError as its cause ends the reply with that error. For a streamed
// request it writes to the sink, except for an error before anything was sent,
// which it returns for the caller to write.
func (e *Engine) Serve(ctx context.Context, j *Job) *Result {
	began := time.Now()
	res := &Result{}
	w := &writer{j: j, res: res, last: began}
	j.chars = dialect.Size(j.Request)
	eachHint(j.Request, func(h *dialect.CacheHint) { j.hour = j.hour || h.TTL == "1h" })

	all, lacking := candidates(j)
	if len(all) == 0 {
		res.Err = nobody(j, lacking)
		return res
	}
	hold := began.Add(time.Duration(j.Model.HoldSeconds) * time.Second)
	defer e.State.leave(j)
	skip := map[string]bool{}
	var last, refusal, plan *dialect.APIError // refusal: a complaint about the request itself; plan: what a Claude plan answered
	top := j.advertised()
	whole := top > 0 // rather wait a moment than shorten the conversation
	var heir *candidate
	for tries := 0; tries < maxAttempts; {
		not := skip
		if whole {
			not = maps.Clone(skip)
			for _, c := range all {
				if e.tight(j, c, top) {
					not[c.m.ID] = true
				}
			}
		}
		c := heir
		if heir = nil; c == nil {
			e.look(ctx, j, all, not)
			c = e.State.pick(j, all, not)
		}
		if c == nil {
			at, full, ok := e.State.next(all, not)
			until := hold
			if full && j.Model.HoldSeconds > 0 && len(not) == len(skip) {
				until = later(hold, began.Add(e.Queue))
			}
			if !ok || at.After(until) || !time.Now().Before(until) {
				if len(not) > len(skip) {
					whole = false
					continue
				}
				if c = e.State.insist(all, skip); c == nil {
					if res.Err = cmp.Or(refusal, plan); res.Err == nil {
						res.Err = e.State.exhausted(j, all, last)
					}
					break
				}
			} else {
				from := time.Now()
				changed := e.State.join(j, all, not)
				alive := e.hold(ctx, w, at, changed)
				res.Waited += time.Since(from)
				if !alive {
					res.Gone = true
					break
				}
				continue
			}
		}
		tries++
		var err *dialect.APIError
		gone := false
		if !c.heir {
			if c.short = nil; e.tight(j, c, top) {
				err, gone = e.shorten(ctx, j, c, w)
			}
		}
		if err == nil && !gone {
			err, gone = e.try(ctx, j, c, w, began)
		}
		c.cut = gone || err != nil && lost(err.Class)
		e.State.release(c)
		if gone {
			res.Gone = true
			break
		}
		if err == nil {
			e.State.settle(j, c)
			break
		}
		if c.login != "" && len(err.Raw) > 0 {
			plan = err
		}
		if last = err; res.Opened && w.committed {
			skip[c.m.ID] = true
			if heir = e.heir(ctx, j, all, skip); heir != nil {
				continue
			}
			if res.Err = err; j.broke != nil {
				res.Err = j.broke // what went wrong first
			}
			break
		}
		if err.Class == dialect.Policy || res.Err != nil {
			res.Err = err
			break
		}
		again := false
		switch {
		case err.Code == noRoom:
			refusal = err
		case err.Class == dialect.TooLong:
			window, known := c.caps.Int("context_window")
			if top > 0 && known && !c.smaller(top) {
				res.Err = err // it is as long as the agent was told it may be, so the agent has to act
				break
			}
			for _, o := range all { // only a larger member can help, or a shorter conversation
				switch n, ok := o.caps.Int("context_window"); {
				case o != c && (!ok || n > window):
				case o.smaller(top) && o.cuts < maxCuts:
					o.tight = true
				default:
					skip[o.m.ID] = true
				}
			}
			c.cuts++
			refusal, whole, again = err, top > 0, !skip[c.m.ID]
		case err.Class.FailOver():
			e.State.mu.Lock()
			again = c.login == "" && e.State.resting(c) != nil // once its rest is over
			e.State.mu.Unlock()
		case err.Code == unsupported:
			if refusal == nil {
				refusal = err
			}
		case c.format == j.Format && c.short == nil:
			res.Err = err // the request is at fault, and the agent's own words were sent
		default:
			// The translation may be at fault. Only a member that gets the
			// original can tell.
			if refusal == nil {
				refusal = err
			}
			for _, o := range all {
				if o.format != j.Format {
					skip[o.m.ID] = true
				}
			}
		}
		if res.Err != nil {
			break
		}
		if !again {
			skip[c.m.ID] = true
		}
	}
	if why, ok := context.Cause(ctx).(*dialect.APIError); ok && res.Gone {
		res.Gone, res.Err = false, why // the router ended it, not the agent
	}
	if res.Err == nil && res.Reply == nil && !res.Gone {
		res.Err = e.State.exhausted(j, all, last)
	}
	if res.Err != nil && res.Opened && !w.ended {
		w.fail(res.Err)
	}
	res.Raw = res.Err != nil && len(res.Err.Raw) > 0
	res.Direct = res.Err != nil && res.Err == plan
	return res
}

func eachHint(r *dialect.Request, fn func(*dialect.CacheHint)) {
	for _, t := range r.Tools {
		if t.Cache != nil {
			fn(t.Cache)
		}
	}
	for _, t := range append([]dialect.Turn{{Blocks: r.System}}, r.Turns...) {
		for _, b := range t.Blocks {
			if b.Cache != nil {
				fn(b.Cache)
			}
		}
	}
}

func nobody(j *Job, lacking map[string]string) *dialect.APIError {
	if len(lacking) == 0 {
		return &dialect.APIError{Class: dialect.Resting, Status: 503, Type: "api_error", Code: "no_members", Message: "The model \"" + j.Model.ID + "\" has no member that is switched on."}
	}
	var what []string
	for _, v := range lacking {
		what = append(what, v)
	}
	slices.Sort(what)
	if what = slices.Compact(what); len(what) == 1 && what[0] == claudeOnly {
		return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: "claude_code_only",
			Message: "The model \"" + j.Model.ID + "\" is served by a Claude plan alone, which only Claude Code may use, with its own login. In Claude Code, put the router's key in ANTHROPIC_CUSTOM_HEADERS as \"x-derby2-key: <key>\", leave ANTHROPIC_AUTH_TOKEN and ANTHROPIC_API_KEY unset, and sign in with /login."}
	}
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: unsupported,
		Message: "No member of \"" + j.Model.ID + "\" supports what this request needs: " + strings.Join(what, ", ") + "." + instead(j)}
}

// instead names what the members do have, when a request asks for a format or
// voice that none of them has.
func instead(j *Job) string {
	if j.Media == nil {
		return ""
	}
	key, item := j.Media.Choice(func(key, item string) bool {
		return !slices.ContainsFunc(j.Model.Members, func(m store.Member) bool { return !m.Caps().Lacks(key, item) })
	})
	if item == "" {
		return ""
	}
	var have []string
	for i := range j.Model.Members {
		l, _ := j.Model.Members[i].Caps().List(key)
		have = append(have, l...)
	}
	slices.Sort(have)
	if have = slices.Compact(have); len(have) == 0 {
		return ""
	}
	return " " + caps.Lookup(key).Label + ": " + strings.Join(have, ", ") + "."
}

// hold waits until a member may be free, and keeps the agent on the line.
func (e *Engine) hold(ctx context.Context, w *writer, at time.Time, changed <-chan struct{}) bool {
	timer := time.NewTimer(max(time.Until(at), 10*time.Millisecond))
	defer timer.Stop()
	alive := time.NewTicker(max(e.KeepAlive/3, time.Millisecond))
	defer alive.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-changed:
			return true
		case <-timer.C:
			return true
		case <-alive.C:
			if w != nil && w.quiet(e.KeepAlive) && w.ping() != nil {
				return false
			}
		}
	}
}

// try sends the request to one member. It repeats the call when the member
// refuses an optional setting or old reasoning, which are left out then.
func (e *Engine) try(ctx context.Context, j *Job, c *candidate, w *writer, began time.Time) (*dialect.APIError, bool) {
	c.forget = c.forget || e.State.dislikes(j, c)
	suspect := false // it refused a request, perhaps for the reasoning that the router put back
	for again := 0; ; again++ {
		start, clock := time.Now(), e.State.now()
		p, err := e.prepare(ctx, j, c)
		if err != nil {
			if ctx.Err() != nil {
				return nil, true
			}
			var bad *dialect.APIError
			if !errors.As(err, &bad) {
				bad = &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: unsupported, Message: err.Error()}
				var un *dialect.Unsupported
				if errors.As(err, &un) {
					bad.Message = "No available member of \"" + j.Model.ID + "\" supports what this request needs: " + un.Feature + "."
				}
			}
			return bad, false
		}
		w.info = Info{Member: c.name(), Attempts: len(w.res.Attempts) + 1, Dropped: p.dropped, Recalled: p.recalled}
		size := j.chars
		if c.short != nil {
			w.info.Shortened, size = c.short.Turns, dialect.Size(c.short.Apply(j.Request))
		}
		size -= p.unused
		if long := e.overflows(j, c, size); long != nil {
			if p.recalled > 0 {
				c.forget = true
				continue
			}
			return long, false
		}
		seat, left := e.sit(ctx, j, c, w)
		if left {
			return nil, true
		}
		if seat != nil {
			if b, err := dialect.EditTop(p.body, map[string]any{"id_slot": seat.Slot}, nil); err == nil {
				p.body = b
			}
			start = time.Now() // a move has its own time in the log
		}
		x := &exchange{e: e, j: j, c: c, p: p, w: w, start: start}
		if c.heir {
			x.follow(j.half)
		}
		if c.heir || j.resumable(c) {
			p.raw = false // both halves have to be in the router's own words
		}
		fail, gone := x.run(ctx)
		switch {
		case gone:
			seat.Done(handoff.Unclear, 0)
		case fail == nil:
			seat.Done(handoff.Answered, x.col.Usage.Prompt()+x.col.Usage.Output)
		case lost(fail.Class):
			seat.Done(handoff.Crashed, 0)
		case x.first > 0:
			seat.Done(handoff.Unclear, 0)
		default:
			seat.Done(handoff.Refused, 0)
		}
		a := Attempt{Member: c.m.ID, Endpoint: c.e.ID, Name: c.name(), Model: c.m.Model, Format: c.format, Start: start.UTC(), FirstMS: x.first.Milliseconds(), MS: time.Since(start).Milliseconds(), Status: 200, Short: c.short, Resumed: c.heir}
		switch {
		case gone:
			a.Class, a.Status = "agent_left", 499
		case fail != nil:
			a.Class, a.Status, a.Message = fail.Class, fail.Status, fail.Message
		}
		if seat != nil {
			a.Cache = seat.Move
		} else if was := e.State.lived(j); fail == nil && c.short == nil && !gone && c.e.CacheGroup != "" && was != "" && was != c.m.ID && j.group(was) == c.e.CacheGroup && x.col.Usage.CacheRead > 0 {
			a.Cache = &handoff.Move{How: "shared", Tokens: x.col.Usage.CacheRead}
		}
		w.res.Attempts = append(w.res.Attempts, a)
		if gone {
			x.partial()
			return nil, true
		}
		if fail == nil {
			w.res.Reply, w.res.Info = x.col.Finish(), w.info
			used := w.res.Reply.Usage
			if c.heir {
				used, size = x.usage, 0
			} else {
				w.res.First = start.Sub(began) + x.first
			}
			if c.silent { // it may have counted only what it kept
				size = 0
			}
			if suspect {
				e.State.disliked(j, c)
			}
			w.res.Cost += cost(c.caps, used)
			w.res.Estimated = c.heir
			e.State.Succeed(c, Outcome{Started: clock, First: x.first, Total: time.Since(start), Usage: w.res.Reply.Usage, Chars: size})
			return nil, false
		}
		x.partial()
		retry := !w.committed && again <= 5
		taught := upstream.Learn(c.format, fail, j.Request.Reasoning.Effort)
		steps := slices.Contains(taught, upstream.NoReasoning) // it wants the reasoning of every step
		switch {
		case !retry:
		case c.login == "" && e.State.Learn(c.e, c.m, c.format, taught):
			continue
		case steps && e.State.Learn(c.e, c.m, c.format, []string{upstream.NoNotes}):
			continue
		case steps:
			fail.Code = unsupported // another member may have the steps that it misses
		case p.recalled > 0 && blames(fail):
			c.forget, suspect = true, true
			continue
		}
		if fail.Class.FailOver() && e.State.Fail(c, fail, clock) {
			w.res.Err = fail
		}
		if w.committed {
			if !c.heir {
				w.res.First = start.Sub(began) + x.first
			}
			x.leave(fail)
		}
		if c.format != j.Format {
			fail.Raw = nil // of no use to the agent
		}
		if retry && fail.Class == dialect.BadReasoning && !c.plain {
			c.plain = true
			continue
		}
		return fail, false
	}
}

// blames reports whether a failure may be about reasoning that the router put
// back. Servers have many words for that, and some only say that they failed.
func blames(e *dialect.APIError) bool {
	return e.Class == dialect.BadRequest || e.Class == dialect.BadReasoning || e.Class == dialect.TooLong || e.Class == dialect.Server && e.Status == 500
}

// lost reports whether a failure may mean that the server has crashed.
func lost(c dialect.Class) bool {
	return c == dialect.Unreachable || c == dialect.Stalled || c == dialect.FirstToken
}

// sit brings the conversation's KV cache to the member, if it is a server that
// shares one, and keeps the agent on the line meanwhile. gone means it hung up.
func (e *Engine) sit(ctx context.Context, j *Job, c *candidate, w *writer) (seat *handoff.Seat, gone bool) {
	if c.e.CacheGroup == "" {
		return nil, false
	}
	other := func(id string) (from *store.Endpoint, seen handoff.Seen) {
		if from = j.Config.Endpoint(id); from == nil {
			return nil, seen
		}
		for i := range j.Model.Members {
			if m := &j.Model.Members[i]; m.EndpointID == id {
				if h := e.State.free(&candidate{e: from, m: m}); h != nil && lost(h.Class) {
					return nil, seen
				}
				seen = e.State.seen(from, m)
			}
		}
		return from, seen
	}
	talk := j.conversation()
	if c.short != nil { // it has a cache of its own
		talk += " shortened"
	}
	done := make(chan *handoff.Seat, 1)
	go func() { done <- e.Cache.Sit(ctx, c.e, talk, e.State.seen(c.e, c.m), other) }()
	alive := time.NewTicker(max(e.KeepAlive/3, time.Millisecond))
	defer alive.Stop()
	for {
		select {
		case seat = <-done:
			return seat, false
		case <-ctx.Done():
			gone = true
		case <-alive.C:
			gone = w.quiet(e.KeepAlive) && w.ping() != nil
		}
		if gone {
			go func() { (<-done).Done(handoff.Refused, 0) }()
			return nil, true
		}
	}
}

func cost(s caps.Set, u dialect.Usage) float64 {
	in, _ := s.Num("price_input")
	out, _ := s.Num("price_output")
	read, ok := s.Num("price_cache_read")
	if !ok {
		read = in
	}
	write, ok := s.Num("price_cache_write")
	if !ok {
		write = in
	}
	return (float64(u.Input)*in + float64(u.CacheRead)*read + float64(u.CacheWrite)*write + float64(u.Output)*out) / 1e6
}

// writer sends a reply to the agent.
type writer struct {
	j         *Job
	res       *Result
	info      Info
	last      time.Time
	committed bool // part of a reply was sent, so no other member can take over
	ended     bool // the stream has its last event
	seq       int
	enc       dialect.StreamEncoder // of the reply that was begun, unless it was passed on as it came
}

func (w *writer) quiet(d time.Duration) bool {
	return w.j.Request.Stream && time.Since(w.last) >= d
}

func (w *writer) write(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if !w.res.Opened {
		w.res.Opened = true
		w.j.Sink.Open(w.info)
	}
	w.last = time.Now()
	return w.j.Sink.Write(b)
}

func (w *writer) ping() error {
	info := w.info
	if !w.committed {
		w.info = Info{Shortened: info.Shortened} // it is not certain yet who will answer
	}
	err := w.write(dialect.For(w.j.Format).NewEncoder(dialect.ReplyMeta{}).Encode(dialect.Event{Kind: dialect.EvPing}))
	w.info = info
	return err
}

func (w *writer) fail(err *dialect.APIError) {
	w.ended = true
	if w.enc != nil {
		_ = w.write(w.enc.Encode(dialect.Event{Kind: dialect.EvError, Err: err}))
		return
	}
	_ = w.write(dialect.For(w.j.Format).EncodeStreamError(err, dialect.ReplyMeta{ID: replyID(w.j), Model: w.j.Request.Model, Request: w.j.Request, Created: time.Now().Unix()}, w.seq))
}

func replyID(j *Job) string {
	return map[dialect.Format]string{dialect.Chat: "chatcmpl-", dialect.Messages: "msg_", dialect.Responses: "resp_"}[j.Format] + j.ID
}

// exchange is one call to a member and the reading of its reply.
type exchange struct {
	e     *Engine
	j     *Job
	c     *candidate
	p     *prepared
	w     *writer
	start time.Time

	dec     dialect.StreamDecoder
	col     dialect.Collector
	agg     dialect.Aggregator
	inline  *dialect.Inline // for servers that may leave reasoning in the text
	fixer   *dialect.Fixer
	enc     dialect.StreamEncoder
	meta    dialect.ReplyMeta
	pending []byte        // held back until the member proves it can answer
	usage   dialect.Usage // of the second half, as its member counts it
	before  *half         // the reply this one goes on with

	told     bool // the reply was remembered
	first    time.Duration
	progress time.Time // when output last arrived
	heard    bool      // anything arrived, even a keep-alive
	pinged   bool      // a keep-alive arrived since the last output
	block    dialect.BlockKind
}

type opened struct {
	s   *upstream.Stream
	err *dialect.APIError
}

type chunk struct {
	ev  dialect.SSE
	err error
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// limit is how long the member may now stay silent, counted from its last
// output, or from the start.
func (x *exchange) limit(t store.Timers) time.Duration {
	thinks, known := x.c.caps.Bool("reasoning")
	may := x.j.Request.Reasoning.Wanted() || known && thinks && !x.j.Request.Reasoning.Off
	quiet := t.Gap
	switch {
	case !x.col.Done && x.first == 0:
		quiet = t.FirstToken
		if may && (x.heard || x.c.kind.Quiet) {
			quiet = max(t.Thinking, quiet)
		}
		if x.c.slow {
			quiet = max(patient, quiet)
		}
	case x.col.Done: // only closing words are missing
		quiet = min(t.Gap, 10)
	case x.block == dialect.KindThinking, x.block == dialect.KindToolCall && x.pinged:
		// Some providers send a long tool argument in one piece, with nothing
		// but keep-alives before it.
		quiet = max(t.Thinking, t.Gap)
	case x.block == "" && may:
		quiet = max(t.Gap, t.FirstToken)
	}
	return seconds(quiet)
}

// begin sets up a new reply.
func (x *exchange) begin() {
	r := x.j.Request
	x.meta = dialect.ReplyMeta{
		ID: replyID(x.j), Model: r.Model, Created: x.start.Unix(), Request: r, Sealer: x.e.Sealer, KeepSignature: x.e.keepSignature,
		Origin: dialect.Origin{Format: x.c.format, Endpoint: x.c.e.ID, Model: x.c.m.Model},
	}
	if !x.p.raw {
		x.fixer = dialect.NewFixer(x.meta)
		if x.c.kind.Own {
			x.inline = &dialect.Inline{}
		}
		x.enc = dialect.For(x.j.Format).NewEncoder(x.meta)
	} else if !r.Stream || x.j.Keep {
		x.agg = dialect.For(x.c.format).NewAggregator()
	}
}

func (x *exchange) run(ctx context.Context) (fail *dialect.APIError, gone bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // hangs up on the member, whatever happened
	defer func() {
		if v := recover(); v != nil { // a reply this router can't cope with is the member's failure, so the next one is tried
			fail, gone = unreadable(x.c.e.Name, v), false
		}
	}()

	t := x.c.m.Timers.OrDefault()
	x.progress = x.start
	x.dec = dialect.For(x.c.format).NewDecoder()
	if x.before == nil {
		x.begin()
	}

	open := make(chan opened, 1)
	go func() {
		s, err := x.e.Client.Open(ctx, upstream.Call{Endpoint: x.c.e, Model: x.c.m.Model, Format: x.c.format, Body: x.p.body, Header: x.j.Header, Connect: seconds(t.Connect), Login: x.j.Login, Query: x.j.Query})
		open <- opened{s, err}
	}()
	chunks := make(chan chunk)
	timer := time.NewTimer(x.limit(t))
	defer timer.Stop()
	alive := time.NewTicker(max(x.e.KeepAlive/3, time.Millisecond))
	defer alive.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, true
		case o := <-open:
			if o.err != nil {
				if ctx.Err() != nil {
					return nil, true
				}
				return o.err, false
			}
			if x.c.login != "" {
				x.w.info.Header = o.s.Header
			}
			go read(ctx, o.s.Body, chunks)
		case <-timer.C:
			if x.col.Done {
				return x.finish()
			}
			if x.first == 0 {
				return &dialect.APIError{Class: dialect.FirstToken, Status: 504, Type: "api_error", Message: "The member sent no output in time."}, false
			}
			return x.broken("The member stopped sending midway through its reply."), false
		case <-alive.C:
			if x.w.quiet(x.e.KeepAlive) && x.w.ping() != nil {
				return nil, true
			}
		case k := <-chunks:
			if k.err != nil {
				if ctx.Err() != nil {
					return nil, true
				}
				if k.err == io.EOF {
					if fail, gone := x.take(x.dec.End(), nil); fail != nil || gone {
						return fail, gone
					}
				}
				if x.col.Done {
					return x.finish()
				}
				if errors.Is(k.err, dialect.ErrLineTooLong) {
					return x.broken("The member sent an event that is too large."), false
				}
				if x.first == 0 && len(x.pending) == 0 {
					return &dialect.APIError{Class: dialect.Unreachable, Status: 502, Type: "api_error", Message: "The member closed the connection without answering."}, false
				}
				return x.broken("The member's reply broke off."), false
			}
			evs, err := x.dec.Decode(k.ev)
			if err != nil {
				return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member sent something that is not a valid reply."}, false
			}
			if fail, gone := x.take(evs, &k.ev); fail != nil || gone {
				return fail, gone
			}
			timer.Reset(max(time.Until(x.progress.Add(x.limit(t))), 0))
		}
	}
}

func read(ctx context.Context, body io.ReadCloser, out chan<- chunk) {
	defer body.Close()
	r := dialect.NewSSEReader(body, maxEvent)
	for {
		ev, err := r.Next()
		select {
		case out <- chunk{ev, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func unreadable(endpoint string, v any) *dialect.APIError {
	slog.Error("a member's reply could not be handled; this is a fault in the router", "endpoint", endpoint, "panic", v, "stack", string(debug.Stack()))
	return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member sent a reply that the router could not read."}
}

// partial records a reply that ended early. Without it, an agent that keeps
// hanging up would never reach its limits.
func (x *exchange) partial() {
	r, res := x.col.Finish(), x.w.res
	if x.first > 0 {
		per := x.e.State.charsPerToken(4, x.c)
		if r.Usage.Prompt() == 0 {
			r.Usage.Input = int(float64(dialect.Size(x.j.Request))/per) + 1
		}
		r.Usage.Output = max(r.Usage.Output, int(float64(dialect.Size(&dialect.Request{System: r.Blocks}))/per)+1)
		res.Reply, res.Estimated = r, true
	} else if res.Reply == nil {
		res.Reply = r
	}
	res.Cost += cost(x.c.caps, r.Usage)
}

func (x *exchange) broken(msg string) *dialect.APIError {
	return &dialect.APIError{Class: dialect.Stalled, Status: 502, Type: "api_error", Message: msg + " Send the request again."}
}

// take handles the events of one piece of the reply. raw is nil at the end.
func (x *exchange) take(evs []dialect.Event, raw *dialect.SSE) (*dialect.APIError, bool) {
	commit := false
	var fail *dialect.APIError
	if x.inline != nil {
		evs = x.inline.Split(evs)
	}
	if i := slices.IndexFunc(evs, func(e dialect.Event) bool { return e.Kind == dialect.EvError }); i >= 0 && !x.p.raw && x.w.committed {
		fail, evs = evs[i].Err, evs[:i] // the agent hears of it only if nobody can go on
	}
	if x.before != nil {
		if evs = x.join(evs); evs == nil {
			return x.broken("The next member did not go on with the reply."), false
		}
	}
	for _, ev := range evs {
		x.heard = true
		if !ev.Progress() {
			x.pinged = x.pinged || ev.Kind == dialect.EvPing
			if ev.Kind == dialect.EvError {
				fail = ev.Err
			}
			continue
		}
		x.progress, x.pinged = time.Now(), false
		if x.first == 0 {
			x.first = max(time.Since(x.start), time.Microsecond)
		}
		switch ev.Kind {
		case dialect.EvBlockStart:
			x.block = ev.Block.Kind
			continue // some servers open a block and only then fail
		case dialect.EvBlockStop:
			x.block = ""
		}
		commit = true
	}
	if fail != nil && !x.w.committed {
		return fail, false
	}

	var out []byte
	if x.p.raw {
		for _, ev := range evs {
			x.col.Add(ev)
		}
		x.remember()
		if raw != nil {
			if x.c.format == dialect.Chat {
				ev := dialect.PlainContent(*raw)
				raw = &ev
			}
			if x.agg != nil && len(raw.Data) > 0 {
				if err := x.agg.Add(*raw); err != nil {
					return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member sent something that is not a valid reply."}, false
				}
			}
			if x.w.seq++; !x.extra(raw) {
				out = raw.Raw
				if !bytes.HasSuffix(out, []byte("\n\n")) && !bytes.HasSuffix(out, []byte("\r\n\r\n")) {
					out = append(slices.Clone(out), "\n\n"...)
				}
			}
		}
	} else {
		for _, ev := range x.fixer.Fix(evs) {
			x.col.Add(ev)
			if ev.Kind == dialect.EvError {
				if fail = ev.Err; !x.w.committed {
					return fail, false
				}
				x.w.ended = true
			}
			out = append(out, x.enc.Encode(ev)...)
		}
		x.remember()
	}
	if !x.j.Request.Stream {
		return fail, false
	}
	if !x.w.committed && !commit {
		x.pending = append(x.pending, out...)
		return fail, false
	}
	if !x.w.committed {
		out = append(x.pending, out...)
		x.pending, x.w.committed, x.w.enc = nil, true, x.enc
	}
	x.w.ended = x.w.ended || fail != nil && x.p.raw
	if err := x.w.write(out); err != nil {
		return nil, true
	}
	return fail, false
}

// remember hands on a reply as soon as it is whole, before the agent can send it
// back.
func (x *exchange) remember() {
	over := x.col.Done
	if d, ok := x.dec.(interface{ Over() bool }); ok {
		over = over || d.Over()
	}
	if x.j.Remember == nil || x.told || !over || x.col.Err != nil {
		return
	}
	x.told = true
	r := *x.col.Finish()
	if x.p.raw { // its tokens are the member's own
		r.Blocks = slices.Clone(r.Blocks)
		for i := range r.Blocks {
			if th := r.Blocks[i].Thinking; th != nil {
				own := *th
				own.Opaque = x.e.Sealer.Seal(dialect.SealedReasoning{Origin: x.meta.Origin, Text: th.Text, Token: th.Opaque, Redacted: th.Redacted})
				r.Blocks[i].Thinking = &own
			}
		}
	}
	x.j.Remember(&r)
}

// extra spots the usage report that the router asked for and the agent did not.
func (x *exchange) extra(s *dialect.SSE) bool {
	if x.c.format != dialect.Chat || x.j.Request.WantUsage || !bytes.Contains(s.Data, []byte(`"usage"`)) {
		return false
	}
	var v struct {
		Choices []jsontext.Value `json:"choices"`
		Usage   jsontext.Value   `json:"usage"`
	}
	return json.Unmarshal(s.Data, &v, jsontext.AllowInvalidUTF8(true)) == nil && len(v.Choices) == 0 && len(v.Usage) > 0 && v.Usage.Kind() == '{'
}

// finish completes a reply whose last event has arrived.
func (x *exchange) finish() (*dialect.APIError, bool) {
	if len(x.pending) > 0 { // a reply without any content
		x.w.committed = true
		if x.w.write(x.pending) != nil {
			return nil, true
		}
		x.pending = nil
	}
	x.w.ended = true
	if x.j.Request.Stream && !x.j.Keep {
		return nil, false
	}
	if x.agg == nil {
		x.w.res.Body = dialect.For(x.j.Format).EncodeResponse(x.col.Finish(), x.meta)
		return nil, false
	}
	body, err := x.agg.Result()
	if err != nil {
		if x.w.committed {
			return nil, false // the agent has its reply; only the copy is missing
		}
		return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member's reply was incomplete."}, false
	}
	x.w.res.Body = body
	return nil, false
}

// Watch tests resting members once their rest is over, until ctx ends.
func (e *Engine) Watch(ctx context.Context, config func() *store.Config, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			cfg := config()
			for _, c := range e.State.due(cfg) {
				go func() {
					defer e.State.tested(c)
					defer func() {
						if v := recover(); v != nil {
							e.State.Fail(&c, unreadable(c.e.Name, v), e.State.now())
						}
					}()
					ctx, cancel := context.WithTimeout(ctx, seconds(c.m.Timers.For(c.model.Type).FirstToken))
					defer cancel()
					start := e.State.now()
					err := e.Test(ctx, cfg, c.model, c.m)
					switch {
					case err == nil || !err.Class.FailOver(): // a complaint about the test itself still proves it is up
						e.State.Succeed(&c, Outcome{Started: start})
					case ctx.Err() == context.Canceled:
					default:
						e.State.Fail(&c, err, start)
					}
				}()
			}
		}
	}
}
