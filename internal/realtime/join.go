package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/13600k/derby-2/internal/dialect"
)

// Conn is an open session of a member.
type Conn interface {
	Recv(context.Context) ([]byte, error)
	Send(context.Context, []byte) error
}

// Codes of failures that say something about what the member can do.
const (
	// NeedsText means that it takes no earlier replies as items. Join it again
	// with Target.Plain.
	NeedsText = "needs_text"
	// NoTurns means that it does not notice when someone stops speaking.
	NoTurns = "no_turn_detection"
	// NoSessions means that it offers no realtime sessions at all.
	NoSessions = "no_realtime"
)

const (
	ahead    = 8       // items that are sent before the first is confirmed
	piece    = 1 << 20 // bytes of sound in one event
	maxEarly = 1000    // events
)

// Settings that a conversation can do without if a member refuses them, and
// those it can't.
var (
	optional  = []string{"voice", "speed", "transcription", "noise_reduction", "tracing", "truncation", "reasoning", "include", "prompt", "max_output_tokens"}
	essential = []string{"instructions", "tools", "tool_choice", "output_modalities", "turn_detection", "format"}
	word      = regexp.MustCompile(`[a-z_]+`)
)

// Lost ends what the member was doing. It returns what the agent has to know,
// which is nothing as long as it has seen no part of a reply.
func (t *Talk) Lost() (agent [][]byte) {
	if t.line == nil {
		return nil
	}
	var again []*sent
	plain := func() *sent { return &sent{kind: "response.create", raw: []byte(`{"type":"response.create"}`)} }
	for _, r := range t.replies {
		// The agent may have run a tool already, and must not do it twice.
		keep := r.Shown && r.calls > 0
		if !keep {
			if r.ask == nil {
				r.ask = plain()
			}
			again = append(again, r.ask)
		}
		var output []obj
		var gone [][]byte
		for _, x := range r.items {
			if keep && r.whole[x] {
				output = append(output, x.shown())
				continue
			}
			t.remove(x.id)
			if r.Shown && r.added[x] {
				gone = append(gone, event("conversation.item.deleted", obj{"item_id": x.id}))
			}
		}
		if !r.Shown {
			continue
		}
		end := obj{"id": r.id, "object": "realtime.response", "status": "completed", "status_details": nil, "output": output, "usage": nil}
		if !keep {
			end["status"], end["output"] = "failed", []any{}
			end["status_details"] = obj{"type": "failed", "error": obj{"type": "server_error", "code": "member_lost", "message": "The server that was answering is gone. Another one starts the reply again."}}
		}
		r.Status, r.Took = str(end["status"]), t.now().Sub(r.Began)
		t.ended = append(t.ended, r)
		agent = append(append(agent, event("response.done", obj{"response": end})), gone...)
	}
	t.replies = nil
	t.waiting = append(again, t.waiting...)
	t.waiting = slices.DeleteFunc(t.waiting, func(s *sent) bool {
		s.failed = false
		id := str(s.event["item_id"])
		if s.kind != "conversation.item.delete" && s.kind != "conversation.item.truncate" || t.find(t.line.agent(id)) == nil {
			return false
		}
		done := t.instead(merge(obj{}, s.event), t.line.agent(id))
		agent = append(agent, done.Agent...)
		return true
	})
	// Some servers say that they answer by themselves, but don't.
	if !t.owed.IsZero() && t.now().Sub(t.owed) < 30*time.Second && !slices.ContainsFunc(t.waiting, func(s *sent) bool { return s.kind == "response.create" }) {
		t.waiting = append(t.waiting, plain())
	}
	t.basic, t.line, t.speech, t.owed = basics(t.line.session), nil, nil, time.Time{}
	return agent
}

// Ended returns the replies that were cut off by the loss of a member.
func (t *Talk) Ended() []*Reply {
	out := t.ended
	t.ended = nil
	return out
}

// Early returns what the member said while it was being joined. It has to go
// through FromMember.
func (t *Talk) Early() [][]byte {
	out := t.line.early
	t.line.early = nil
	return out
}

func broken(err error) *dialect.APIError {
	var e *dialect.APIError
	if errors.As(err, &e) {
		return e
	}
	return &dialect.APIError{Class: dialect.Unreachable, Message: "The connection broke while the conversation was being set up: " + err.Error()}
}

type joining struct {
	ctx    context.Context
	c      Conn
	l      *line
	played int      // bytes of sound
	open   []string // items that the member has not confirmed, by its IDs
}

func (j *joining) send(raw []byte) *dialect.APIError {
	if err := j.c.Send(j.ctx, raw); err != nil {
		return broken(err)
	}
	return nil
}

// next reads up to the next event of one of these kinds. Errors that concern
// the member itself end the attempt.
func (j *joining) next(kinds ...string) (obj, *dialect.APIError) {
	for {
		raw, err := j.c.Recv(j.ctx)
		if err != nil {
			return nil, broken(err)
		}
		var ev obj
		if json.Unmarshal(raw, &ev, lenient) != nil || ev == nil {
			continue
		}
		kind := str(ev["type"])
		if kind == "error" {
			if fail := fatal(at(ev, "error")); fail != nil {
				return nil, fail
			}
		}
		if kind == "error" || slices.Contains(kinds, kind) {
			return ev, nil
		}
		if j.l.early = append(j.l.early, raw); len(j.l.early) > maxEarly {
			return nil, &dialect.APIError{Class: dialect.Server, Message: "The member did not get to the point while the conversation was being set up."}
		}
	}
}

// settings sends them and returns either what came of it or the complaint.
func (j *joining) settings(want obj) (session, refused obj, fail *dialect.APIError) {
	in := j.l.to.dress(want)
	in["type"] = "realtime"
	if j.l.history != "" {
		in["instructions"] = str(in["instructions"]) + j.l.history
	}
	if fail = j.send(event("session.update", obj{"session": in})); fail != nil {
		return nil, nil, fail
	}
	ev, fail := j.next("session.updated")
	if fail != nil {
		return nil, nil, fail
	}
	if ev["type"] != "error" {
		return at(ev, "session"), nil, nil
	}
	if j.l.to.Kind == "llamacpp" { // it goes on to say what the settings are
		if _, fail = j.next("session.updated"); fail != nil {
			return nil, nil, fail
		}
	}
	return nil, at(ev, "error"), nil
}

func complaint(e obj) *dialect.APIError {
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: str(e["code"]), Message: str(e["message"]), Param: str(e["param"])}
}

// culprits finds the optional settings that a complaint is about. If it names
// none at all, it may be any of them.
func culprits(e, want obj) (out []string) {
	said := word.FindAllString(strings.ToLower(str(e["message"])+" "+str(e["param"])), -1)
	var all []string
	for _, k := range optional {
		if has(want, k) {
			if all = append(all, k); slices.Contains(said, k) {
				out = append(out, k)
			}
		}
	}
	if len(out) > 0 || slices.ContainsFunc(essential, func(k string) bool { return slices.Contains(said, k) }) {
		return out
	}
	return all
}

// The places where settings can be.
func levels(o obj) []obj { return []obj{o, at(o, "audio", "input"), at(o, "audio", "output")} }

func has(o obj, key string) bool {
	return slices.ContainsFunc(levels(o), func(l obj) bool { return l[key] != nil })
}

func without(o obj, key string) {
	for _, l := range levels(o) {
		delete(l, key)
	}
}

// dress puts settings where the member looks for them.
func (to Target) dress(in obj) obj {
	out := merge(obj{}, in)
	if v := at(out, "audio", "output")["voice"]; to.Kind == "xai" && v != nil {
		out["voice"] = v
		delete(at(out, "audio", "output"), "voice")
	}
	return out
}

// Join goes on with the conversation on another member, or begins it on the
// first one. It returns what the agent has to hear. If it fails, the
// conversation is as it was before.
func (t *Talk) Join(ctx context.Context, c Conn, to Target) (agent [][]byte, fail *dialect.APIError) {
	want := t.effective()
	j := &joining{ctx: ctx, c: c, l: &line{to: to, toAgent: map[string]string{}, toMember: map[string]string{}, absent: map[string]bool{}, hidden: map[string]bool{}, calls: map[string]bool{}}}
	ev, fail := j.next("session.created")
	if fail != nil {
		return nil, fail
	}
	if ev["type"] == "error" {
		return nil, &dialect.APIError{Class: dialect.NotFound, Status: 404, Code: NoSessions, Message: "The member offers no realtime sessions with this model: " + str(at(ev, "error")["message"])}
	}
	j.l.session = at(ev, "session")
	if t.id == "" {
		return t.start(j, ev)
	}

	waiting, sound, asked := t.waiting, t.sound, t.asked
	t.line = j.l
	defer func() {
		if fail != nil {
			t.line, t.waiting, t.sound, t.asked = nil, waiting, sound, asked
		}
	}()
	if v, ok := want["voice"]; ok {
		delete(want, "voice")
		want = merge(obj{"audio": obj{"output": obj{"voice": v}}}, want)
	}
	again := t.retell(j.l, want)
	told, fail := t.restore(j, want)
	if fail != nil {
		return nil, fail
	}
	if to.Plain {
		fail = t.replay(j, again)
	} else {
		fail = t.recreate(j)
	}
	if fail != nil {
		return nil, fail
	}
	rest, fail := t.repeat(j, waiting, sound)
	if fail != nil {
		return nil, fail
	}
	return append(told, rest...), nil
}

// start begins a conversation. Agents that say nothing about it send sound at
// OpenAI's rate, which is not every server's own.
func (t *Talk) start(j *joining, ev obj) (agent [][]byte, fail *dialect.APIError) {
	if f := at(j.l.session, "audio", "input", "format"); f["type"] == "audio/pcm" && f["rate"] != 24000.0 {
		session, _, fail := j.settings(obj{"audio": obj{"input": obj{"format": obj{"type": "audio/pcm", "rate": 24000}}}})
		if fail != nil {
			return nil, fail
		}
		if session != nil {
			j.l.session = session
		}
	}
	t.line = j.l
	ev["session"] = j.l.session
	return [][]byte{t.forAgent(ev, nil)}, nil
}

// restore brings the settings over, along with changes that the lost member
// never confirmed.
func (t *Talk) restore(j *joining, want obj) (agent [][]byte, fail *dialect.APIError) {
	var changes []*sent
	for _, s := range t.waiting {
		if s.kind == "session.update" {
			changes = append(changes, s)
		}
	}
	asked, all := merge(obj{}, t.asked), merge(obj{}, want)
	for _, s := range changes {
		merge(all, s.event)
	}
	session, refused, fail := j.settings(all)
	if fail == nil && refused != nil && len(changes) > 0 {
		for _, s := range changes {
			about := ""
			if s.named {
				about = s.id
			}
			agent = append(agent, Problem(complaint(refused), about))
		}
		changes, all = nil, merge(obj{}, want)
		session, refused, fail = j.settings(all)
	}
	for _, s := range changes {
		merge(asked, s.event)
	}
	updates := len(changes)
	for fail == nil && refused != nil {
		names := culprits(refused, all)
		if len(names) == 0 {
			return nil, complaint(refused)
		}
		for _, k := range names {
			without(all, k)
			without(asked, k)
		}
		updates = max(updates, 1)
		session, refused, fail = j.settings(all)
	}
	if fail != nil {
		return nil, fail
	}
	if at(all, "audio", "input")["turn_detection"] != nil && ignored(session) {
		return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Code: NoTurns, Message: "The member has no turn detection, which this conversation uses."}
	}
	t.asked, j.l.session = asked, session
	for range updates {
		agent = append(agent, t.forAgent(obj{"type": "session.updated", "event_id": newID("event_"), "session": session}, nil))
	}
	return agent, nil
}

// form is an item the way another member takes it: earlier replies as text, and
// what the user said as text if it is known.
func (it *item) form(format string) obj {
	b := it.body
	switch str(b["type"]) {
	case "function_call":
		return obj{"type": "function_call", "name": b["name"], "call_id": b["call_id"], "arguments": b["arguments"]}
	case "function_call_output":
		return obj{"type": "function_call_output", "call_id": b["call_id"], "output": b["output"]}
	case "mcp_call":
		text := fmt.Sprintf("[Called %s(%s), which returned: %s]", str(b["name"]), str(b["arguments"]), str(b["output"]))
		return obj{"type": "message", "role": "assistant", "content": []any{obj{"type": "output_text", "text": text}}}
	case "message":
	default:
		return nil
	}
	var content []any
	for _, p := range parts(b) {
		if b["role"] == "assistant" {
			text := str(p["text"])
			if text == "" {
				text = str(p["transcript"])
			}
			if text == "" {
				text = unwritten
			}
			content = append(content, obj{"type": "output_text", "text": text})
			continue
		}
		if p["type"] != "input_audio" {
			content = append(content, clone(p))
			continue
		}
		sound := it.sound(p, format)
		switch {
		case str(p["transcript"]) != "":
			content = append(content, obj{"type": "input_text", "text": p["transcript"]})
		case sound != nil:
			content = append(content, obj{"type": "input_audio", "audio": base64.StdEncoding.EncodeToString(sound)})
		default:
			content = append(content, obj{"type": "input_text", "text": noRecording})
		}
	}
	if len(content) == 0 {
		return nil
	}
	return obj{"type": "message", "role": b["role"], "content": content}
}

// sound returns the recording in a part, if there is one in this format.
func (it *item) sound(p obj, format string) []byte {
	if it.format != format {
		return nil
	}
	if b, ok := p["audio"].([]byte); ok && len(b) > 0 {
		return b
	}
	if b, err := base64.StdEncoding.DecodeString(str(p["audio"])); err == nil && len(b) > 0 {
		return b
	}
	return nil
}

// recreate makes the items anew. The member confirms each of them.
func (t *Talk) recreate(j *joining) *dialect.APIError {
	format := formatName(at(t.input(), "format"))
	for _, it := range t.items {
		body := it.form(format)
		if body == nil {
			j.l.absent[it.id] = true
			continue
		}
		if fail := j.create(it.id, body); fail != nil {
			return fail
		}
		if fail := j.confirm(ahead); fail != nil {
			return fail
		}
	}
	return j.confirm(0)
}

// create makes an item that the agent knows already.
func (j *joining) create(id string, body obj) *dialect.APIError {
	own := id
	if utf8.RuneCountInString(id) > maxID {
		own = newID("item_")
		j.l.toAgent[own], j.l.toMember[id] = id, own
	}
	body["id"], j.l.hidden[own] = own, true
	j.open = append(j.open, own)
	return j.send(event("conversation.item.create", obj{"item": body}))
}

// confirm waits until the member has taken all new items but the last few.
func (j *joining) confirm(most int) *dialect.APIError {
	l := j.l
	for len(j.open) > most {
		ev, fail := j.next("conversation.item.added", "conversation.item.created")
		if fail != nil {
			return fail
		}
		if ev["type"] == "error" {
			return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Code: NeedsText, Message: "The member did not take an earlier part of the conversation: " + str(at(ev, "error")["message"])}
		}
		id := str(at(ev, "item")["id"])
		if i := slices.Index(j.open, id); i >= 0 {
			j.open = slices.Delete(j.open, i, i+1)
		} else if id != "" && !l.hidden[id] { // it gave an ID of its own
			own := l.agent(j.open[0])
			l.toAgent[id], l.toMember[own], l.hidden[id] = own, id, true
			j.open = j.open[1:]
		}
	}
	return nil
}

// told is a part of the conversation that a member without items gets to hear
// after its instructions: a recording, or a message in text.
type told struct {
	id    string
	sound []byte
	body  obj
}

func written(body obj) bool {
	return body != nil && body["role"] == "user" && !slices.ContainsFunc(parts(body), func(p obj) bool { return p["type"] != "input_text" })
}

// retell puts the conversation into the instructions, for a member that takes
// no items. Recordings are played to it again, unless it would answer each.
// What nobody has replied to yet is said again, because such a member doesn't
// answer before it has heard something.
func (t *Talk) retell(l *line, want obj) (out []told) {
	if !l.to.Plain || len(t.items) == 0 {
		return nil
	}
	in := at(want, "audio", "input")
	open, played := 0, 0 // where the last reply ends, and recordings so far
	for i, it := range t.items {
		if it.body["role"] == "assistant" || it.body["type"] == "function_call" || it.body["type"] == "mcp_call" {
			open = i + 1
		}
	}
	var b strings.Builder
	b.WriteString("\n\nThis conversation is already under way. So far:\n")
	for i, it := range t.items {
		if i >= open {
			body := it.form(formatName(at(in, "format")))
			if it.body["type"] == "function_call_output" {
				body = t.resultMessage(it.body)
			}
			if written(body) {
				out = append(out, told{id: it.id, body: body})
				continue
			}
		}
		l.absent[it.id] = true
		who := map[any]string{"assistant": "You", "user": "User", "system": "System"}[it.body["role"]]
		switch str(it.body["type"]) {
		case "message":
			text := it.text()
			for _, p := range parts(it.body) {
				if p["type"] != "input_audio" || str(p["transcript"]) != "" {
					continue
				}
				if sound := it.sound(p, formatName(at(in, "format"))); sound != nil && in["turn_detection"] == nil && l.absent[it.id] {
					out = append(out, told{id: it.id, sound: sound})
					delete(l.absent, it.id)
					played++
					text = strings.Replace(text, spoken, fmt.Sprintf("[spoken, number %d of the recordings that follow]", played), 1)
				} else {
					text = strings.Replace(text, spoken, noRecording, 1)
				}
			}
			if text != "" {
				fmt.Fprintf(&b, "%s: %s\n", who, text)
			}
		case "function_call", "mcp_call":
			fmt.Fprintf(&b, "You called %s(%s)\n", str(it.body["name"]), str(it.body["arguments"]))
			if it.body["type"] == "mcp_call" {
				fmt.Fprintf(&b, "It returned: %s\n", str(it.body["output"]))
			}
		case "function_call_output":
			fmt.Fprintf(&b, "Its result: %s\n", str(it.body["output"]))
		}
	}
	if l.silent = len(out) == 0; len(l.absent) > 0 || played > 0 {
		b.WriteString("Go on from there.")
		l.history = b.String()
	}
	return out
}

func (j *joining) play(sound []byte) *dialect.APIError {
	for b := range slices.Chunk(sound, piece) {
		if fail := j.send(event("input_audio_buffer.append", obj{"audio": base64.StdEncoding.EncodeToString(b)})); fail != nil {
			return fail
		}
		j.played += len(b)
	}
	return nil
}

func (t *Talk) replay(j *joining, again []told) *dialect.APIError {
	for _, r := range again {
		if r.body != nil {
			if fail := j.create(r.id, r.body); fail != nil {
				return fail
			}
			if fail := j.confirm(0); fail != nil {
				return fail
			}
			continue
		}
		if fail := j.play(r.sound); fail != nil {
			return fail
		}
		if fail := j.send(event("input_audio_buffer.commit", nil)); fail != nil {
			return fail
		}
		ev, fail := j.next("input_audio_buffer.committed")
		if fail != nil {
			return fail
		}
		if ev["type"] == "error" {
			return complaint(at(ev, "error"))
		}
		id := str(ev["item_id"])
		j.l.toAgent[id], j.l.toMember[r.id], j.l.hidden[id] = r.id, id, true
	}
	return nil
}

// repeat sends the events that the lost member never answered, and what has
// been recorded since the last turn.
func (t *Talk) repeat(j *joining, waiting []*sent, sound []byte) (agent [][]byte, fail *dialect.APIError) {
	t.waiting, t.sound, t.begins, t.speech, t.again = nil, nil, j.played, nil, true
	defer func() { t.again = false }()
	rest := slices.DeleteFunc(slices.Clone(waiting), func(s *sent) bool { return s.kind == "session.update" })
	last := -1
	for i, s := range rest {
		if s.kind == "input_audio_buffer.commit" {
			last = i
		}
	}
	for i := -1; i < len(rest); i++ {
		if i >= 0 {
			s := rest[i]
			if s.kind == "input_audio_buffer.commit" {
				if fail = j.play(s.sound); fail != nil {
					return nil, fail
				}
				t.sound = slices.Clip(s.sound)
			}
			step := t.FromAgent(s.raw)
			agent = append(agent, step.Agent...)
			for _, raw := range step.Member {
				if fail = j.send(raw); fail != nil {
					return nil, fail
				}
			}
		}
		if i == last {
			if fail = j.play(sound); fail != nil {
				return nil, fail
			}
			t.sound = slices.Clip(sound)
		}
	}
	return agent, nil
}
