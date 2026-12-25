package route

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

const (
	maxReply   = 256 << 20
	maxPicture = 50 << 20
	events     = "text/event-stream"
)

// relay is one request to a model that is not a language model.
type relay struct {
	e     *Engine
	j     *Job
	res   *Result
	began time.Time
	audio string // the format to name when the agent did not
	ref   *store.Reference
	// done holds the vectors so far. They stay when another member takes over,
	// because the vectors of all members match.
	done  []media.Vector
	first time.Duration // from the start of the attempt to its first output
}

// Relay carries a request of the other APIs to a member and its reply back.
// Audio and events go to the sink as they come. Everything else is returned
// whole.
func (e *Engine) Relay(ctx context.Context, j *Job) *Result {
	res := &Result{}
	x := &relay{e: e, j: j, res: res, began: time.Now(), ref: j.Model.Reference}
	if res.Err = x.fetch(ctx); res.Err == nil {
		x.run(ctx)
	}
	if why, ok := context.Cause(ctx).(*dialect.APIError); ok && (res.Gone || res.Err != nil) {
		res.Gone, res.Err = false, why // the router ended it, not the agent
	} else if ctx.Err() != nil && res.Err != nil {
		res.Gone, res.Err = true, nil
	}
	if res.Err != nil && res.Opened && res.Info.Type == events {
		var said map[string]jsontext.Value
		_ = json.Unmarshal(dialect.For(dialect.Chat).EncodeError(res.Err), &said)
		b, _ := json.Marshal(map[string]any{"type": "error", "error": said["error"]}, json.Deterministic(true))
		x.write(dialect.AppendSSE(nil, "error", b))
	}
	return res
}

// fetch downloads pictures that the agent sent as links. Members never get to
// open them.
func (x *relay) fetch(ctx context.Context) *dialect.APIError {
	var files []media.File
	most, what := int64(maxPicture), "An image"
	if s := x.j.Media.Service; s == caps.VideoEdits || s == caps.VideoExtensions {
		most, what = upstream.MaxFilm, "A"
	}
	for _, link := range x.j.Media.Links() {
		kind, data, err := x.e.Fetcher.Fetch(ctx, link, most)
		if err != nil {
			return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: what + " link could not be opened: " + err.Error() + "."}
		}
		files = append(files, media.File{Type: kind, Data: data})
	}
	x.j.Media.Fetched(files)
	return nil
}

// serving lists the members that can take a request. apart holds those whose
// vectors differ.
func (x *relay) serving() (all, apart []*candidate, lacking map[string]string) {
	j, s := x.j, x.e.State
	s.mu.Lock()
	defer s.mu.Unlock()
	lacking = map[string]string{}
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		e := j.Config.Endpoint(m.EndpointID)
		if e == nil || !e.Enabled || !m.Enabled {
			continue
		}
		c := &candidate{e: e, m: m, kind: upstream.KindOf(e.Kind), caps: m.Caps(), index: i, model: j.Model}
		if e.Services != nil && !slices.Contains(e.Services, j.Media.Service) {
			lacking[e.Name] = string(j.Media.Service)
			continue
		}
		if what := j.Media.Missing(c.caps); what != "" {
			lacking[e.Name] = what
			continue
		}
		if l, ok := s.alike(j.Model, e, m); ok && l.Value < store.SameVectors {
			c.why = "its vectors are different"
			apart = append(apart, c)
			continue
		}
		all = append(all, c)
	}
	return all, apart, lacking
}

func (x *relay) run(ctx context.Context) {
	j, res := x.j, x.res
	if r := j.Media; r.Service == caps.Embeddings {
		x.done = make([]media.Vector, len(r.Texts))
		if x.ref != nil {
			r.Usual = x.ref.Size
		}
	}
	all, apart, lacking := x.serving()
	if len(all) == 0 {
		if res.Err = nobody(j, lacking); len(apart) > 0 {
			res.Err = x.e.State.exhausted(j, apart, nil)
		}
		return
	}
	var sets []caps.Set
	for _, c := range all {
		sets = append(sets, c.caps)
	}
	x.audio, j.chars = media.CommonAudio(sets), j.Media.Longest()

	defer x.e.State.leave(j)
	skip := map[string]bool{}
	var last, refusal *dialect.APIError // refusal: the first complaint about the request itself
	for range maxAttempts {
		c, gone := x.seat(ctx, all, skip)
		if gone {
			res.Gone = true
			return
		}
		if c == nil {
			break
		}
		clock := x.e.State.now()
		fail, gone := x.try(ctx, c)
		if res.Take == nil {
			x.e.State.release(c)
		}
		if gone {
			res.Gone = true
			return
		}
		if fail == nil {
			x.e.State.Succeed(c, Outcome{Started: clock, First: x.first})
			return
		}
		if fail.Class.FailOver() {
			x.e.State.Fail(c, fail, clock)
		}
		if last = fail; res.Opened || res.Unclear || fail.Class == dialect.Policy {
			res.Err = fail
			return
		}
		switch window, known := c.caps.Int("context_window"); {
		case fail.Class.FailOver():
			x.e.State.mu.Lock()
			skip[c.m.ID] = x.e.State.resting(c) == nil // otherwise it may try again after its rest
			x.e.State.mu.Unlock()
			continue
		case fail.Class == dialect.Different:
			c.why = "its vectors are different"
			skip[c.m.ID] = true
			continue
		case fail.Class == dialect.TooLong:
			for _, o := range all {
				if n, ok := o.caps.Int("context_window"); o == c || known && ok && n <= window {
					skip[o.m.ID] = true
				}
			}
		case fail.Code == media.Ignored, fail.Code == unsupported, fail.Type == "not_supported_error":
			skip[c.m.ID] = true
		default: // the same program would say the same again
			for _, o := range all {
				if o.e.Kind == c.e.Kind {
					skip[o.m.ID] = true
				}
			}
		}
		refusal = cmp.Or(refusal, fail)
	}
	if res.Err = refusal; res.Err == nil {
		res.Err = x.e.State.exhausted(j, append(all, apart...), last)
	}
}

// seat reserves a member, and waits for one if need be. It returns nil when
// waiting is no use.
func (x *relay) seat(ctx context.Context, all []*candidate, skip map[string]bool) (c *candidate, gone bool) {
	j, s := x.j, x.e.State
	hold := x.began.Add(time.Duration(j.Model.HoldSeconds) * time.Second)
	for {
		if c := s.pick(j, all, skip); c != nil {
			return c, false
		}
		at, full, ok := s.next(all, skip)
		until := hold
		if full && j.Model.HoldSeconds > 0 {
			until = later(hold, x.began.Add(x.e.Queue))
		}
		if !ok || at.After(until) || !time.Now().Before(until) {
			return nil, false
		}
		from := time.Now()
		alive := x.e.hold(ctx, nil, at, s.join(j, all, skip))
		if x.res.Waited += time.Since(from); !alive {
			return nil, true
		}
	}
}

// try sends the request to one member. It repeats the call when the member
// refuses a setting that it can do without.
func (x *relay) try(ctx context.Context, c *candidate) (fail *dialect.APIError, gone bool) {
	r := x.j.Media
	for again := 0; ; again++ {
		start := time.Now()
		x.first = 0
		x.res.Info = Info{Member: c.name(), Attempts: len(x.res.Attempts) + 1}
		switch {
		case r.Service == caps.Embeddings:
			fail = x.embed(ctx, c)
		case x.j.Model.Type == caps.Video:
			fail = x.film(ctx, c)
		default:
			fail = x.once(ctx, c)
		}
		if fail != nil && fail.Code == unsupported {
			return fail, false // it was not even asked
		}
		a := Attempt{Member: c.m.ID, Endpoint: c.e.ID, Name: c.name(), Model: c.m.Model, Format: dialect.Format(r.Service), Start: start.UTC(), FirstMS: x.first.Milliseconds(), MS: time.Since(start).Milliseconds(), Status: 200}
		if gone = fail != nil && (ctx.Err() != nil || fail.Class == hungUp); gone {
			a.Class, a.Status = hungUp, 499
		} else if fail != nil {
			a.Class, a.Status, a.Message = fail.Class, fail.Status, fail.Message
		}
		x.res.Attempts = append(x.res.Attempts, a)
		if x.first > 0 {
			x.res.First = start.Sub(x.began) + x.first
		}
		if gone || fail == nil || x.res.Opened || x.res.Unclear || again > 5 || !x.learn(c, fail) {
			return fail, gone
		}
	}
}

// learn notes what a member refused or ignored. It reports whether asking the
// same member again makes sense.
func (x *relay) learn(c *candidate, fail *dialect.APIError) bool {
	r := x.j.Media
	name := upstream.Refused(fail)
	switch optional := slices.Contains(media.Optional(r.Service), name); {
	case fail.Code == media.Ignored:
		x.e.State.Learn(c.e, c.m, dialect.Format(r.Service), []string{fail.Param})
		return false
	case optional:
	case name == "response_format" || name == "output_format": // the value, which decides what the agent gets
		name += "." + x.ask(c)
	case name == "dimensions" || name == "stream_format":
	default:
		return false
	}
	return x.e.State.Learn(c.e, c.m, dialect.Format(r.Service), []string{name})
}

func (x *relay) target(c *candidate) media.Target {
	source := ""
	if s := x.j.Source; s != nil && s.Endpoint == c.e.ID && s.Native == c.m.Model && media.TakesOwn(c.e.Kind) {
		source = s.Remote
	}
	return media.Target{Kind: c.e.Kind, Model: c.m.Model, NoLinks: c.kind.FetchMedia, Audio: x.audio, Source: source,
		Learned: append(slices.Clone(c.m.Rejects), x.e.State.learned(c.e, c.m, dialect.Format(x.j.Media.Service))...)}
}

func (x *relay) ask(c *candidate) string {
	if p, _ := x.j.Media.Write(x.target(c)); p != nil {
		return p.Asked()
	}
	return ""
}

func (x *relay) plan(c *candidate, texts []jsontext.Value) (*media.Plan, *dialect.APIError) {
	t := x.target(c)
	t.Texts = texts
	p, lacks := x.j.Media.Write(t)
	if lacks != "" {
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: unsupported,
			Message: "No available member of \"" + x.j.Model.ID + "\" supports what this request needs: " + lacks + "."}
	}
	return p, nil
}

var (
	errQuiet = errors.New("the member went quiet")
	errBroke = errors.New("the reply broke off")
)

// feed is a member's reply. Reading it gives up when nothing comes for too long.
// The time an agent takes to read doesn't count.
type feed struct {
	kind  string
	body  io.ReadCloser
	timer *time.Timer
	wait  time.Duration
	gap   time.Duration
	begun func() // called at the first byte
	ctx   context.Context
	stop  context.CancelCauseFunc
}

func (l *feed) Read(b []byte) (int, error) {
	l.timer.Reset(l.wait)
	n, err := l.body.Read(b)
	l.timer.Stop()
	if n > 0 && l.begun != nil {
		l.begun()
		l.begun, l.wait = nil, l.gap
	}
	if err != nil && err != io.EOF {
		err = errBroke // so that it is never taken for the end
	}
	return n, err
}

func (l *feed) close() {
	l.timer.Stop()
	l.stop(nil)
	_ = l.body.Close()
}

// broken words a read error.
func (l *feed) broken() *dialect.APIError {
	quiet := context.Cause(l.ctx) == errQuiet
	switch {
	case l.begun != nil && quiet:
		return noAnswer()
	case l.begun != nil:
		return &dialect.APIError{Class: dialect.Unreachable, Status: 502, Type: "api_error", Message: "The member closed the connection without answering."}
	case quiet:
		return &dialect.APIError{Class: dialect.Stalled, Status: 502, Type: "api_error", Message: "The member stopped sending midway through its reply. Send the request again."}
	}
	return &dialect.APIError{Class: dialect.Stalled, Status: 502, Type: "api_error", Message: "The member's reply broke off. Send the request again."}
}

func noAnswer() *dialect.APIError {
	return &dialect.APIError{Class: dialect.FirstToken, Status: 504, Type: "api_error", Message: "The member did not answer in time."}
}

// call sends a plan to a member and returns once its reply starts.
func (x *relay) call(ctx context.Context, c *candidate, p *media.Plan) (*feed, *dialect.APIError) {
	t, start := c.m.Timers.For(x.j.Model.Type), time.Now()
	ctx, stop := context.WithCancelCause(ctx)
	l := &feed{wait: seconds(t.FirstToken), gap: seconds(t.Gap), ctx: ctx, stop: stop}
	l.timer = time.AfterFunc(l.wait, func() { stop(errQuiet) })
	l.begun = func() { x.first = cmp.Or(x.first, max(time.Since(start), time.Microsecond)) }
	s, fail := x.e.Client.Post(ctx, upstream.Call{Endpoint: c.e, Model: c.m.Model, Parts: p.Parts, Type: p.Type, Bearer: p.Bearer, Header: x.j.Header, Connect: seconds(t.Connect)}, p.Path)
	l.timer.Stop()
	if fail != nil {
		if context.Cause(ctx) == errQuiet {
			fail = noAnswer()
		}
		stop(nil)
		return nil, fail
	}
	l.kind, l.body = s.Header.Get("Content-Type"), s.Body
	return l, nil
}

func (l *feed) whole() ([]byte, *dialect.APIError) {
	b, err := io.ReadAll(io.LimitReader(l, maxReply+1))
	if err != nil {
		return nil, l.broken()
	}
	if len(b) > maxReply {
		return nil, &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member's reply is too large."}
	}
	return b, nil
}

// once makes a request that takes a single call.
func (x *relay) once(ctx context.Context, c *candidate) *dialect.APIError {
	r := x.j.Media
	p, fail := x.plan(c, nil)
	if fail != nil {
		return fail
	}
	x.res.Info.Dropped = p.Dropped
	l, fail := x.call(ctx, c, p)
	if fail != nil {
		return fail
	}
	defer l.close()
	kind, _, _ := mime.ParseMediaType(l.kind)
	switch {
	case r.Stream && kind == events:
		return x.follow(c, l)
	case r.Service == caps.Speaking && r.Stream:
		return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: media.Ignored, Param: "stream_format", Message: "The member can't send speech as events."}
	case r.Service == caps.Speaking:
		return x.sound(c, l, p)
	}
	body, fail := l.whole()
	if fail != nil {
		return fail
	}
	a, fail := p.Check(l.kind, body)
	if fail != nil {
		return fail
	}
	if len(a.Links) > 0 {
		var files [][]byte
		for _, link := range a.Links {
			_, data, err := x.e.Fetcher.Fetch(ctx, link, maxPicture)
			if err != nil {
				return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member's picture could not be fetched: " + err.Error() + "."}
			}
			files = append(files, data)
		}
		if fail := a.Fill(files); fail != nil {
			return fail
		}
	}
	x.used(c, a.Used)
	if x.res.Info.Type = a.Type; !r.Stream {
		x.res.Body = a.Body
		return nil
	}
	x.write(a.Body)
	return nil
}

func (x *relay) used(c *candidate, u media.Used) {
	x.res.Used.Add(u)
	x.res.Cost += u.Cost(c.caps)
}

// write sends a piece to the agent. It reports whether the agent is still there.
func (x *relay) write(b []byte) bool {
	if !x.res.Opened {
		x.res.Opened = true
		x.j.Sink.Open(x.res.Info)
	}
	return x.j.Sink.Write(b) == nil
}

const hungUp dialect.Class = "agent_left"

// left is returned when the agent stopped reading.
func left() *dialect.APIError {
	return &dialect.APIError{Class: hungUp, Status: 499, Type: "api_error", Message: "The agent hung up."}
}

func (x *relay) sound(c *candidate, l *feed, p *media.Plan) *dialect.APIError {
	buf := make([]byte, 32<<10)
	n, err := io.ReadAtLeast(l, buf, 12)
	if err == io.ErrUnexpectedEOF { // that is all there is
		err = io.EOF
	}
	if err != nil && err != io.EOF {
		return l.broken()
	}
	kind, fail := p.Sound(l.kind, buf[:n])
	if fail != nil {
		return fail
	}
	x.res.Info.Type = kind
	x.used(c, media.Used{Characters: x.j.Media.Characters()})
	for {
		if n > 0 && !x.write(buf[:n]) {
			return left()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return l.broken()
		}
		n, err = l.Read(buf)
	}
}

// follow passes on a stream of events, once the first one shows that the member
// is at work.
func (x *relay) follow(c *candidate, l *feed) *dialect.APIError {
	rd, w := dialect.NewSSEReader(l, maxEvent), media.Watcher{}
	x.res.Info.Type = events
	for {
		ev, err := rd.Next()
		var fail *dialect.APIError
		switch {
		case err == io.EOF && w.Done:
			x.used(c, w.Used)
			return nil
		case err != nil:
			fail = l.broken()
		default:
			fail = w.Add(ev)
		}
		if fail != nil {
			return fail
		}
		if ev.Comment() && !x.res.Opened {
			continue
		}
		if !x.write(append(slices.Clip(ev.Raw), ending(ev.Raw)...)) {
			return left()
		}
	}
}

// ending is what an event at the end of a stream may lack.
func ending(raw []byte) string {
	if n := len(raw); n > 1 && raw[n-1] == '\n' && (raw[n-2] == '\n' || n > 3 && string(raw[n-4:]) == "\r\n\r\n") {
		return ""
	}
	return "\n\n"
}

// vectors asks a member for the vectors of some texts.
func (x *relay) vectors(ctx context.Context, c *candidate, texts []jsontext.Value) ([]media.Vector, media.Used, *dialect.APIError) {
	p, fail := x.plan(c, texts)
	if fail != nil {
		return nil, media.Used{}, fail
	}
	x.res.Info.Dropped = p.Dropped
	l, fail := x.call(ctx, c, p)
	if fail != nil {
		return nil, media.Used{}, fail
	}
	defer l.close()
	body, fail := l.whole()
	if fail != nil {
		return nil, media.Used{}, fail
	}
	return p.Vectors(body)
}

func different(alike float64) *dialect.APIError {
	return &dialect.APIError{Class: dialect.Different, Status: 502, Type: "api_error",
		Message: fmt.Sprintf("Its vectors are not those of the other members (%.2f alike, %.2f are needed), so it is not used. It probably runs another model.", max(0, alike), store.SameVectors)}
}

// embed gets the vectors that are still missing from one member. Its own
// vectors have to match the model's.
func (x *relay) embed(ctx context.Context, c *candidate) *dialect.APIError {
	s, r := x.e.State, x.j.Media
	var known likeness
	if x.ref != nil {
		s.mu.Lock()
		known = s.at(target(c.e, c.m)).Alike[x.ref.ID]
		s.mu.Unlock()
	}
	if known.At.IsZero() {
		var fail *dialect.APIError
		if known, fail = x.compare(ctx, c); fail != nil {
			return fail
		}
	}
	most, ok := c.caps.Int("max_batch")
	if !ok {
		most = math.MaxInt
	}
	own := c.kind.Own
	if own && most > 1 {
		most-- // for the text that goes along
	}
	for {
		var texts []jsontext.Value
		var at []int
		for i, v := range x.done {
			if v == nil && len(at) < most {
				texts, at = append(texts, r.Texts[i]), append(at, i)
			}
		}
		if len(at) == 0 {
			break
		}
		if own && !r.Tokens {
			texts = append(texts, media.Strings(media.TestTexts[0])...)
		}
		vs, used, fail := x.vectors(ctx, c, texts)
		if fail != nil {
			return fail
		}
		if len(vs[0]) != cmp.Or(r.Dimensions, x.ref.Size) {
			s.compared(c, x.ref.ID, likeness{})
			return different(0)
		}
		if len(vs) > len(at) {
			ref := media.Unpack(x.ref.Vectors, len(media.TestTexts))[0]
			if n := media.AlikeStart(ref, vs[len(at)]); n < store.SameVectors {
				s.compared(c, x.ref.ID, likeness{Value: n})
				return different(n)
			}
			used.Input = max(used.Input-known.Tokens, 0)
		}
		for i, to := range at {
			x.done[to] = vs[i]
		}
		used.Texts = len(at)
		x.used(c, used)
	}
	x.res.Info.Type, x.res.Body = "application/json", r.Embeddings(x.done, x.res.Used)
	return nil
}

func (s *State) compared(c *candidate, ref string, l likeness) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.at(target(c.e, c.m))
	alike := map[string]likeness{ref: l} // a new one each time: the old one may be on its way to disk
	for k, v := range h.Alike {
		if k != ref && len(alike) < 20 {
			alike[k] = v
		}
	}
	l.At = s.now()
	alike[ref] = l
	h.Alike, h.looked = alike, l.At
}

// compare finds out whether a member's vectors match the model's reference. If
// there is none yet, this member's become the reference.
func (x *relay) compare(ctx context.Context, c *candidate) (l likeness, fail *dialect.APIError) {
	s := x.e.State
	s.mu.Lock()
	s.at(target(c.e, c.m)).looked = s.now()
	s.mu.Unlock()
	sub := &relay{e: x.e, j: &Job{Config: x.j.Config, Model: x.j.Model, Media: media.Sample(caps.Embedding, nil), Header: http.Header{}}, res: &Result{}, began: time.Now()}
	texts := media.Strings(media.TestTexts...)
	// The first one alone shows how many tokens it has.
	got, used, fail := sub.vectors(ctx, c, texts[:1])
	if fail != nil {
		return l, fail
	}
	l.Tokens = used.Input
	for i := 1; i < len(texts); i++ { // one at a time, since the most it takes may not be known
		more, _, fail := sub.vectors(ctx, c, texts[i:i+1])
		if fail != nil {
			return l, fail
		}
		got = append(got, more...)
	}
	if x.ref == nil {
		var err error
		x.ref, err = x.e.Settle(x.j.Model.ID, &store.Reference{ID: rand.Text(), From: c.m.Model + " on " + c.e.Name, At: time.Now().UTC(), Size: len(got[0]), Vectors: media.Pack(got)})
		if err != nil || x.ref == nil {
			return l, &dialect.APIError{Class: dialect.Server, Status: 500, Type: "api_error", Message: "The router could not store what the model's vectors look like."}
		}
		x.j.Media.Usual = x.ref.Size
	}
	l.Value = 1
	ref := media.Unpack(x.ref.Vectors, len(media.TestTexts))
	for i, v := range got {
		if ref == nil || len(v) != x.ref.Size {
			l.Value = 0
			break
		}
		l.Value = min(l.Value, media.Alike(ref[i], v))
	}
	s.compared(c, x.ref.ID, l)
	if l.At = s.now(); l.Value < store.SameVectors {
		return l, different(l.Value)
	}
	return l, nil
}

// void throws away the reply to a test.
type void struct{}

func (void) Open(Info)          {}
func (void) Write([]byte) error { return nil }

// Test sends a member the smallest useful request for its type of model.
func (e *Engine) Test(ctx context.Context, cfg *store.Config, m *store.LogicalModel, mem *store.Member) *dialect.APIError {
	ep := cfg.Endpoint(mem.EndpointID)
	if ep == nil {
		return &dialect.APIError{Class: dialect.NotFound, Status: 404, Message: "Its endpoint is gone."}
	}
	if m.Type == caps.Language {
		defer e.State.trial(ctx, ep, mem, 1)()
		return e.Client.Check(ctx, ep, mem)
	}
	set := mem.Caps()
	c := &candidate{e: ep, m: mem, kind: upstream.KindOf(ep.Kind), caps: set, model: m}
	switch m.Type {
	case caps.RealtimeVoice:
		_, fail := e.greet(ctx, c)
		return fail
	case caps.Video:
		return e.knock(ctx, cfg, c)
	}
	x := &relay{e: e, j: &Job{Config: cfg, Model: m, Media: media.Sample(m.Type, set), Header: http.Header{}, Sink: void{}}, res: &Result{}, began: time.Now(), ref: m.Reference, audio: media.CommonAudio([]caps.Set{set})}
	if m.Type == caps.Embedding {
		for range 6 {
			_, fail := x.compare(ctx, c)
			if fail == nil || !x.learn(c, fail) {
				return fail
			}
		}
	}
	fail, _ := x.try(ctx, c)
	return fail
}
