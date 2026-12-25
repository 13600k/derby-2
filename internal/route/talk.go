package route

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/realtime"
	"github.com/13600k/derby-2/internal/upstream"
)

const (
	handover  = 20 * time.Second // for one member to take a conversation over
	sending   = 30 * time.Second // for one event
	pingEvery = 20 * time.Second
	pongMost  = time.Minute
	maxInbox  = 64 << 20
	// maxClosed is how often in a row members may end sessions without having
	// said anything.
	maxClosed = 5
)

// Restarting is the code of the error with which a stopping router ends
// conversations.
const Restarting = "router_restarting"

// Inbox holds what an agent has said until a member has it, so that nothing is
// lost while the conversation moves.
type Inbox struct {
	c    chan []byte
	size atomic.Int64
}

func NewInbox() *Inbox { return &Inbox{c: make(chan []byte, 4096)} }

// Put adds an event. It waits while there is too much in the inbox.
func (b *Inbox) Put(ctx context.Context, raw []byte) error {
	for b.size.Load() > maxInbox {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	b.size.Add(int64(len(raw)))
	select {
	case b.c <- raw:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Caller is the agent's end of a conversation.
type Caller struct {
	Inbox *Inbox
	// Send brings an event to the agent. An error means that it has left.
	Send func([]byte) error
	// Allow is asked before each reply. An error keeps it from being made.
	Allow func() *dialect.APIError
	// Review reads the conversation after each tool call. What it returns is
	// added to the result.
	Review func(*dialect.Request) string
	// Replied is told of each reply, and of what else is left at the end.
	Replied func(*Turn)
	// Latest brings a job up to date with the settings, before another member is
	// looked for.
	Latest func(*Job)
	// Leaving is closed when the conversation has to end after the current reply.
	Leaving <-chan struct{}
}

// Turn is one reply of a conversation.
type Turn struct {
	Reply    *realtime.Reply // nil at the end of the conversation
	Attempts []Attempt
	Cost     float64
	Waited   time.Duration
}

// Call is a conversation. It runs on one member at a time.
type Call struct {
	Talk *realtime.Talk

	e  *Engine
	j  *Job
	to *Caller

	c      *candidate
	conn   *upstream.Session
	in     chan heard
	stop   context.CancelFunc // ends the listening
	joined time.Time          // on the state's clock
	greet  [][]byte

	tries  []Attempt // since the last reply
	waited time.Duration
	failed map[string]bool // members that failed since the last complete reply
	closed int             // sessions that ended since then
	paid   time.Time       // up to when minutes are counted
	cost   float64         // of minutes on earlier members
}

type heard struct {
	raw  []byte
	fail *dialect.APIError
}

// Call opens a conversation with the first member that is ready for one.
func (e *Engine) Call(ctx context.Context, j *Job, to *Caller) (*Call, *dialect.APIError) {
	x := &Call{e: e, j: j, to: to, Talk: realtime.New(j.Model.ID), failed: map[string]bool{}}
	x.Talk.Allow, x.Talk.Review = to.Allow, to.Review
	greet, fail := x.find(ctx, e.Opening, e.Opening/2)
	x.greet = greet
	return x, fail
}

// Info names the member that the conversation is on.
func (x *Call) Info() Info { return Info{Member: x.c.name(), Attempts: len(x.tries) + 1} }

// Rest returns what was tried and spent after the last reply.
func (x *Call) Rest() *Turn {
	t := &Turn{Attempts: x.tries, Cost: x.cost, Waited: x.waited}
	x.tries, x.cost, x.waited = nil, 0, 0
	return t
}

// fit lists the members that can take the conversation, and those that lack
// something it needs.
func (x *Call) fit() (all, apart []*candidate, lacking map[string]string) {
	j := x.j
	lacking = map[string]string{}
	needs := x.Talk.Needs()
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		e := j.Config.Endpoint(m.EndpointID)
		if e == nil || !e.Enabled || !m.Enabled {
			continue
		}
		c := &candidate{e: e, m: m, kind: upstream.KindOf(e.Kind), caps: m.Caps(), index: i, model: j.Model}
		what, known := "", x.e.State.learned(e, m, dialect.Format(caps.Realtime))
		if e.Services != nil && !slices.Contains(e.Services, caps.Realtime) {
			what = "realtime sessions"
		}
		for _, n := range needs {
			if what == "" && (c.caps.Lacks(n.Key, n.Item) || n.Item == "" && slices.Contains(known, n.Key)) {
				what = named(n)
			}
		}
		if what != "" {
			c.why, lacking[e.Name] = "it has no "+what, what
			apart = append(apart, c)
			continue
		}
		all = append(all, c)
	}
	return all, apart, lacking
}

// named words what a conversation needs.
func named(n realtime.Need) string {
	switch n.Key {
	case "live_audio_formats":
		return n.Item + " sound"
	case "input_modalities":
		return n.Item + " input"
	case "output_modalities":
		return n.Item + " output"
	case "tools":
		return "tool calls"
	}
	return strings.ReplaceAll(n.Key, "_", " ")
}

// find puts the conversation on a member. It waits for one for at most the
// given time, and gives each member at most each.
func (x *Call) find(ctx context.Context, most, each time.Duration) (agent [][]byte, fail *dialect.APIError) {
	defer x.e.State.leave(x.j)
	began := time.Now()
	short, cancel := context.WithDeadline(ctx, began.Add(most))
	defer cancel()
	r := &relay{e: x.e, j: x.j, res: &Result{}, began: began}
	defer func() { x.waited += r.res.Waited }()
	var last *dialect.APIError
	for range maxAttempts {
		all, apart, lacking := x.fit()
		if len(all) == 0 {
			return nil, nobody(x.j, lacking)
		}
		if len(all) == 1 {
			each = max(each, most)
		}
		var c *candidate
		if len(x.tries) == 0 || time.Since(began) < most-each/2 { // little time is no fair chance
			c, _ = r.seat(short, all, x.failed)
		}
		if c == nil {
			if ctx.Err() != nil {
				return nil, gone(ctx)
			}
			return nil, x.e.State.exhausted(x.j, append(all, apart...), last)
		}
		if agent, last = x.join(short, ctx, c, each); last == nil {
			return agent, nil
		}
		x.e.State.release(c)
		if ctx.Err() != nil {
			return nil, gone(ctx)
		}
	}
	return nil, last
}

// gone says why a conversation ends whose context is over: nil if the agent has
// left.
func gone(ctx context.Context) *dialect.APIError {
	if why, ok := context.Cause(ctx).(*dialect.APIError); ok {
		return why
	}
	return left()
}

// join puts the conversation on one member. ctx may end before the agent's own.
func (x *Call) join(ctx, agent context.Context, c *candidate, each time.Duration) ([][]byte, *dialect.APIError) {
	ctx, cancel := context.WithTimeout(ctx, each)
	defer cancel()
	api := dialect.Format(caps.Realtime)
	for {
		start, clock := time.Now(), x.e.State.now()
		to := realtime.Target{Kind: c.e.Kind, Model: c.m.Model, Plain: c.e.Kind == "llamacpp" || slices.Contains(x.e.State.learned(c.e, c.m, api), "items")}
		conn, fail := x.e.Client.Live(ctx, upstream.Call{Endpoint: c.e, Model: c.m.Model, Connect: seconds(c.m.Timers.For(caps.RealtimeVoice).Connect)})
		if fail == nil {
			var out [][]byte
			if out, fail = x.Talk.Join(ctx, conn, to); fail == nil {
				x.c, x.conn, x.joined, x.paid = c, conn, clock, time.Now()
				x.listen()
				return out, nil
			}
			go conn.Close()
		}
		if agent.Err() != nil {
			return nil, fail
		}
		if fail.Class == dialect.Unreachable && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail = &dialect.APIError{Class: dialect.FirstToken, Status: 504, Type: "api_error", Message: "The member did not begin a session in time."}
		}
		switch {
		case fail.Code == realtime.NeedsText && x.e.State.Learn(c.e, c.m, api, []string{"items"}):
			continue
		case fail.Code == realtime.NoTurns:
			x.e.State.Learn(c.e, c.m, api, []string{"turn_detection"})
		}
		if fail.Class == dialect.Expired {
			fail.Class = dialect.Server
		}
		x.tries = append(x.tries, attempt(c, start, fail))
		x.fault(c, fail, clock, false)
		return nil, fail
	}
}

func attempt(c *candidate, start time.Time, fail *dialect.APIError) Attempt {
	a := Attempt{Member: c.m.ID, Endpoint: c.e.ID, Name: c.name(), Model: c.m.Model, Format: dialect.Format(caps.Realtime), Start: start.UTC(), MS: time.Since(start).Milliseconds(), Status: 200}
	if fail != nil {
		a.Class, a.Status, a.Message = fail.Class, fail.Status, fail.Message
	}
	return a
}

// fault notes a failure, and that the member is not to be tried again soon,
// unless it only needs a rest.
func (x *Call) fault(c *candidate, fail *dialect.APIError, clock time.Time, up bool) {
	s := x.e.State
	if fail.Class.FailOver() {
		s.Fail(c, fail, clock)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x.failed[c.m.ID] = up || s.resting(c) == nil
}

// listen takes in what the member says.
func (x *Call) listen() {
	ctx, stop := context.WithCancel(context.Background())
	in, conn := make(chan heard, 64), x.conn
	x.in, x.stop = in, stop
	put := func(h heard) {
		select {
		case in <- h:
		case <-ctx.Done():
		}
	}
	go func() {
		for {
			raw, err := conn.Recv(ctx)
			if err != nil {
				put(heard{fail: failure(err)})
				return
			}
			put(heard{raw: raw})
		}
	}()
	go func() {
		if Pinging(ctx, conn.Ping) {
			put(heard{fail: &dialect.APIError{Class: dialect.Unreachable, Status: 502, Type: "api_error", Message: "The member no longer answers."}})
		}
	}()
}

// Pinging pings the other end now and then, until ctx is over. It returns true
// if that no longer answers. One that never did may not know pings.
func Pinging(ctx context.Context, ping func(context.Context) error) (dead bool) {
	return pinging(ctx, ping, pingEvery, pongMost)
}

func pinging(ctx context.Context, ping func(context.Context) error, every, wait time.Duration) (dead bool) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	answered := false
	for {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
			most, cancel := context.WithTimeout(ctx, wait)
			err := ping(most)
			cancel()
			if err == nil {
				answered = true
			} else if ctx.Err() != nil {
				return false
			} else if answered {
				return true
			}
		}
	}
}

func failure(err error) *dialect.APIError {
	var e *dialect.APIError
	if errors.As(err, &e) {
		return e
	}
	return &dialect.APIError{Class: dialect.Unreachable, Status: 502, Type: "api_error", Message: "The connection to the member broke."}
}

// Close ends the session at the member and frees its seat.
func (x *Call) Close() {
	if x.c == nil {
		return
	}
	x.cost += x.minutes()
	x.stop()
	go x.conn.Close()
	x.e.State.release(x.c)
	x.c, x.conn = nil, nil
}

// minutes is what the time since the last call costs.
func (x *Call) minutes() float64 {
	per, _ := x.c.caps.Num("price_minute")
	from := x.paid
	x.paid = time.Now()
	return per * x.paid.Sub(from).Minutes()
}

// Run carries the conversation until it ends, and returns why. Nil means that
// the agent has left.
func (x *Call) Run(ctx context.Context) (why *dialect.APIError) {
	defer x.Close()
	defer func() {
		if v := recover(); v != nil {
			slog.Error("a conversation failed inside the router", "panic", v, "at", string(debug.Stack()))
			why = &dialect.APIError{Class: dialect.Server, Status: 500, Type: "api_error", Message: "The router failed in this conversation."}
		}
		if why != nil && why.Class == hungUp {
			why = nil
		}
	}()
	if fail := x.settle(ctx, x.greet); fail != nil {
		return fail
	}
	last := time.Now() // that the agent said something
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		leaving, until := x.to.Leaving, last.Add(x.e.Silence)
		wait, busy := x.Talk.Waiting()
		if t := x.c.m.Timers.For(caps.RealtimeVoice); busy {
			most := seconds(t.FirstToken)
			if wait.Output {
				most = seconds(t.Gap)
			}
			leaving, until = nil, wait.Since.Add(most)
		}
		timer.Reset(max(time.Until(until), 0))
		var fail *dialect.APIError
		select {
		case <-ctx.Done():
			return gone(ctx)
		case <-leaving:
			return &dialect.APIError{Class: dialect.Overloaded, Status: 503, Type: "overloaded_error", Code: Restarting, Message: "The router is restarting. Connect again."}
		case raw := <-x.to.Inbox.c:
			last = time.Now()
			x.to.Inbox.size.Add(-int64(len(raw)))
			fail = x.step(ctx, x.Talk.FromAgent(raw))
		case h := <-x.in:
			if h.fail != nil {
				fail = x.move(ctx, h.fail, nil)
			} else {
				fail = x.step(ctx, x.Talk.FromMember(h.raw))
			}
		case <-timer.C:
			switch {
			case !busy:
				return &dialect.APIError{Class: dialect.Expired, Type: "invalid_request_error", Code: "session_expired", Message: "The conversation was closed because the agent said nothing for too long."}
			case wait.Output:
				fail = x.move(ctx, &dialect.APIError{Class: dialect.Stalled, Status: 502, Type: "api_error", Message: "The member stopped midway through its reply."}, nil)
			default:
				fail = x.move(ctx, noAnswer(), nil)
			}
		}
		if fail != nil {
			return fail
		}
	}
}

func (x *Call) tell(evs [][]byte) *dialect.APIError {
	for _, raw := range evs {
		if x.to.Send(raw) != nil {
			return left()
		}
	}
	return nil
}

// settle finishes a move: the agent hears what it has to, and what the member
// said meanwhile is dealt with.
func (x *Call) settle(ctx context.Context, agent [][]byte) *dialect.APIError {
	if fail := x.tell(agent); fail != nil {
		return fail
	}
	for _, raw := range x.Talk.Early() {
		conn := x.conn
		if fail := x.step(ctx, x.Talk.FromMember(raw)); fail != nil || x.conn != conn {
			return fail // another one has taken over already
		}
	}
	return nil
}

// step does what an event calls for.
func (x *Call) step(ctx context.Context, s realtime.Step) *dialect.APIError {
	if s.Fail != nil {
		return x.move(ctx, s.Fail, &s)
	}
	if fail := x.tell(s.Agent); fail != nil {
		return fail
	}
	for _, raw := range s.Member {
		most, cancel := context.WithTimeout(ctx, sending)
		err := x.conn.Send(most, raw)
		if cancel(); err != nil {
			if ctx.Err() != nil {
				return gone(ctx)
			}
			return x.move(ctx, failure(err), nil)
		}
	}
	if s.Done != nil {
		x.record(s.Done, nil)
	}
	if s.Auto && x.to.Allow != nil {
		if fail := x.to.Allow(); fail != nil {
			return fail
		}
	}
	if s.Lacks != "" {
		x.e.State.Learn(x.c.e, x.c.m, dialect.Format(caps.Realtime), []string{s.Lacks})
		if x.others() {
			return x.move(ctx, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Message: "The member has no " + named(realtime.Need{Key: s.Lacks}) + "."}, &s)
		}
	}
	return nil
}

// others reports whether another member could take over at once.
func (x *Call) others() bool {
	all, _, _ := x.fit()
	c := x.e.State.pick(x.j, all, map[string]bool{x.c.m.ID: true})
	if c != nil {
		x.e.State.release(c)
	}
	return c != nil && !x.failed[c.m.ID]
}

// move goes on with another member after a failure. alive is set if the session
// itself still works, and then holds what the agent hears if nobody takes over.
func (x *Call) move(ctx context.Context, fail *dialect.APIError, alive *realtime.Step) *dialect.APIError {
	x.tries = append(x.tries, attempt(x.c, time.Now(), fail))
	if x.closed++; fail.Class != dialect.Expired || x.closed > maxClosed {
		x.fault(x.c, fail, x.joined, alive != nil)
	}
	if x.to.Latest != nil {
		x.to.Latest(x.j)
	}
	if alive != nil && fail.Class != dialect.Expired && !x.others() {
		if gone := x.tell(alive.Agent); gone != nil {
			return gone
		}
		for _, r := range x.Talk.Stay() {
			x.record(r, fail)
		}
		return nil
	}
	x.Close()
	if gone := x.tell(x.Talk.Lost()); gone != nil {
		return gone
	}
	for _, r := range x.Talk.Ended() {
		x.record(r, fail)
	}
	agent, none := x.find(ctx, max(seconds(float64(x.j.Model.HoldSeconds)), handover), handover)
	if none != nil {
		return none
	}
	return x.settle(ctx, agent)
}

// record sums up a reply. fail is what ended it, if its member did.
func (x *Call) record(r *realtime.Reply, fail *dialect.APIError) {
	if fail == nil {
		a := attempt(x.c, r.Began, r.Fail)
		a.FirstMS, a.MS, a.Status = r.First.Milliseconds(), r.Took.Milliseconds(), 200
		x.tries = append(x.tries, a)
		if r.Fail == nil {
			x.e.State.Succeed(x.c, Outcome{Started: x.joined, First: r.First})
			x.failed, x.closed = map[string]bool{}, 0
		}
	}
	if r.Fail == nil {
		r.Fail = fail
	}
	if x.c != nil {
		x.cost += talked(x.c.caps, r.Usage) + x.minutes()
	}
	t := x.Rest()
	t.Reply = r
	x.to.Replied(t)
}

// talked is what a reply costs.
func talked(s caps.Set, u realtime.Usage) float64 {
	price := func(key string, or float64) float64 {
		if v, ok := s.Num(key); ok {
			return v
		}
		return or
	}
	in, out := price("price_input", 0), price("price_output", 0)
	heard, spoken := price("price_audio_input", in), price("price_audio_output", out)
	written := u.Cached - u.CachedAudio
	return (float64(u.Text-written+u.Image)*in + float64(u.Audio-u.CachedAudio)*heard + float64(written)*price("price_cache_read", in) + float64(u.CachedAudio)*price("price_cache_read", heard) +
		float64(u.OutText)*out + float64(u.OutAudio)*spoken) / 1e6
}
