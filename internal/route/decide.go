package route

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/media"
	"github.com/13600k/derby-2/internal/realtime"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
)

// Choice says what would happen with a request now.
type Choice struct {
	// Order lists those that would be asked, one after the other, and then the
	// rest of the members.
	Order []Place    `json:"order"`
	Until *time.Time `json:"until"` // nobody is free, so it would wait, and look again then
	Error string     `json:"error"` // nobody can take it, and the agent would hear this
}

// Place says how a member stands with a request.
type Place struct {
	Member string `json:"member"`
	Name   string `json:"name"`
	Model  string `json:"model"`
	// State is "first" for the member that would get the request, and "next" for
	// those that would get it if the ones before fail. The rest are full,
	// resting, lacking, different, off, or too small while a larger one is
	// awaited.
	State   string         `json:"state"`
	Why     string         `json:"why"` // the rule that gives it its place, or what it lacks
	API     dialect.Format `json:"api"`
	Changes []string       `json:"changes"` // what the router would leave out or adjust
	Short   bool           `json:"short"`   // the earlier turns would be summarised first
	Status  Status         `json:"status"`
}

// Decide goes the way of a real request, but sends nothing to a model and leaves
// everything as it is. The user's own servers are asked how busy they are.
// tokens stands for the size of the conversation, unless it is 0.
func (e *Engine) Decide(ctx context.Context, j *Job, tokens int) *Choice {
	out, began, talks := &Choice{Order: []Place{}}, time.Now(), j.Request != nil
	if talks {
		if j.chars = dialect.Size(j.Request); tokens > 0 {
			j.chars = int(float64(tokens) * e.State.perToken(j))
		}
	}
	all, apart, lacking := e.able(j)
	if j.Login == anyone {
		e.State.known(all)
	}
	top := 0
	if talks {
		e.survey(ctx, all)
		top = j.advertised()
	}

	skip, whole, small := map[string]bool{}, top > 0, map[string]bool{}
	add := func(c *candidate, why string) {
		p := Place{Member: c.m.ID, State: "next", Why: why, API: c.format, Changes: []string{}, Short: e.tight(j, c, top)}
		if len(out.Order) == 0 {
			p.State = "first"
		}
		if talks {
			if r, err := e.prepare(ctx, j, c); err == nil {
				p.Changes = append(p.Changes, r.dropped...)
			}
		}
		out.Order = append(out.Order, p)
		skip[c.m.ID] = true
	}
	for {
		not := skip
		if whole {
			not = e.without(j, all, skip, top)
		}
		e.State.mu.Lock()
		free := e.State.rank(j, all, not)
		e.State.mu.Unlock()
		if len(free) > 0 {
			add(free[0], free[0].by)
			continue
		}
		at, wait := e.wait(j, all, not, began, len(not) > len(skip))
		if len(not) > len(skip) && (!wait || len(out.Order) > 0) {
			whole = false
			continue
		}
		if len(out.Order) > 0 {
			break
		}
		if wait {
			out.Until, small = when(at), not
		} else if c := e.State.insist(all, skip); c != nil {
			add(c, "plan")
		} else if len(all) == 0 && (len(apart) == 0 || j.Media == nil) {
			out.Error = nobody(j, lacking).Message
		} else {
			out.Error = e.State.exhausted(j, append(all, apart...), nil).Message
		}
		break
	}

	states := e.State.Statuses(j.Config)
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		if skip[m.ID] {
			continue
		}
		p := Place{Member: m.ID, State: "full", Why: lacking[m.ID], Changes: []string{}}
		switch st := states[m.ID].State; {
		case st == "off" || st == "different":
			p.State = st
		case p.Why != "":
			p.State = "lacking"
		case st != "ready":
			p.State = "resting"
		case small[m.ID]:
			p.State = "small"
		}
		out.Order = append(out.Order, p)
	}
	for i := range out.Order {
		p := &out.Order[i]
		m := &j.Model.Members[slices.IndexFunc(j.Model.Members, func(m store.Member) bool { return m.ID == p.Member })]
		p.Model, p.Status = m.Model, states[m.ID]
		if ep := j.Config.Endpoint(m.EndpointID); ep != nil {
			p.Name = ep.Name
		}
	}
	return out
}

// able lists the members that can serve a request at all, whatever its type.
func (e *Engine) able(j *Job) (all, apart []*candidate, lacking map[string]string) {
	switch {
	case j.Media != nil:
		return (&relay{e: e, j: j}).serving()
	case j.Model.Type == caps.RealtimeVoice:
		return (&Call{e: e, j: j, Talk: realtime.New(j.Model.ID)}).fit()
	}
	all, lacking = candidates(j)
	return all, nil, lacking
}

// survey asks all of the user's own servers at once how busy they are.
func (e *Engine) survey(ctx context.Context, all []*candidate) {
	var answers []<-chan struct{}
	e.State.mu.Lock()
	for _, c := range all {
		if a := e.ask(c); a != nil {
			answers = append(answers, a)
		}
	}
	e.State.mu.Unlock()
	limit := time.NewTimer(askLimit)
	defer limit.Stop()
	for _, a := range answers {
		select {
		case <-a:
		case <-limit.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// perToken is how many characters a token of this conversation has, as counted by
// the member that served it last, or else by the first that has counted any.
func (s *State) perToken(j *Job) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	per, home := 0.0, s.places[j.conversation()].Member
	for i := range j.Model.Members {
		m := &j.Model.Members[i]
		if h := s.health[target(&store.Endpoint{ID: m.EndpointID}, m)]; h != nil && h.Chars > 0 && (per == 0 || m.ID == home) {
			per = h.Chars
		}
	}
	return cmp.Or(per, 4)
}

// anyone stands for the login that was used last on a Claude plan. The router
// keeps no logins, only their fingerprints.
const anyone = "anyone"

func (s *State) known(plans []*candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range plans {
		if c.login != "" {
			c.login = cmp.Or(s.recent[target(c.e, c.m)], c.login)
		}
	}
}

// Question describes a request that nobody sent.
type Question struct {
	API     dialect.Format `json:"api"`
	Session string         `json:"session"` // the conversation it belongs to, empty for a new one
	Tokens  int            `json:"tokens"`  // how long that is
	Tools   bool           `json:"tools"`
	Images  bool           `json:"images"`
	JSON    bool           `json:"json"` // a reply in a fixed format
	Effort  string         `json:"effort"`
	Login   bool           `json:"login"` // Claude Code sends it, with its own login
}

// Preview says who would get a request like the one described. For models that
// are not language models, only their type counts.
func (e *Engine) Preview(ctx context.Context, cfg *store.Config, m *store.LogicalModel, q Question) (*Choice, *dialect.APIError) {
	no := func(why string) (*Choice, *dialect.APIError) {
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 422, Message: why}
	}
	j := &Job{Config: cfg, Model: m, Format: q.API, Header: http.Header{}, Identity: session.Identity{Session: q.Session}}
	switch m.Type {
	case caps.Language:
	case caps.RealtimeVoice:
		return e.Decide(ctx, j, 0), nil
	default:
		j.Media = media.Sample(m.Type, nil)
		return e.Decide(ctx, j, 0), nil
	}
	switch {
	case !slices.Contains([]dialect.Format{dialect.Chat, dialect.Responses, dialect.Messages}, q.API):
		return no("Choose the API that the agent uses.")
	case q.Tokens < 0 || q.Tokens > 100_000_000:
		return no("Give the size as a number of tokens.")
	case q.Effort != "" && !slices.Contains(caps.Efforts, q.Effort):
		return no("Reasoning can be " + strings.Join(caps.Efforts, ", ") + ".")
	}
	r := &dialect.Request{Model: m.ID, Stream: true, MaxTokens: 4096, Turns: []dialect.Turn{{Role: dialect.User, Blocks: []dialect.Block{{Kind: dialect.KindText, Text: "Hello"}}}}}
	r.Reasoning.Effort = q.Effort
	if q.Tools {
		r.Tools = []dialect.Tool{{Name: "read_file", Description: "Read a file.", Schema: jsontext.Value(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}
	}
	if q.Images {
		r.Turns[0].Blocks = append(r.Turns[0].Blocks, dialect.Block{Kind: dialect.KindImage, Media: &dialect.Media{MIME: "image/png", Data: "iVBORw0KGgo="}})
	}
	if q.JSON {
		r.Output = &dialect.OutputSpec{Name: "answer", Schema: jsontext.Value(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)}
	}
	codec := dialect.For(q.API)
	body, _, err := codec.EncodeRequest(r, dialect.EncodeOptions{Model: m.ID})
	if err != nil {
		return no(err.Error())
	}
	if j.Request, err = codec.DecodeRequest(body); err != nil {
		return no(err.Error())
	}
	if j.Body = body; q.Login {
		j.Login = anyone
	}
	return e.Decide(ctx, j, q.Tokens), nil
}
