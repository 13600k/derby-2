package realtime

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
)

// take removes the oldest event of a kind that waits for an answer.
func (t *Talk) take(kind string, fits func(*sent) bool) *sent {
	i := slices.IndexFunc(t.waiting, func(s *sent) bool { return s.kind == kind && (fits == nil || fits(s)) })
	if i < 0 {
		return nil
	}
	s := t.waiting[i]
	t.waiting = slices.Delete(t.waiting, i, i+1)
	return s
}

// cause finds the event that an error is about. Some servers don't repeat its
// ID, and only name its type in the message.
func (t *Talk) cause(e obj) *sent {
	id, msg := str(e["event_id"]), str(e["message"])+" "+str(e["param"])
	i := slices.IndexFunc(t.waiting, func(s *sent) bool { return s.id == id })
	if i < 0 && id != "" {
		return nil // about another one
	}
	if i < 0 {
		i = slices.IndexFunc(t.waiting, func(s *sent) bool {
			return strings.Contains(msg, s.kind) || s.kind == "session.update" && strings.Contains(msg, "session.")
		})
	}
	if i < 0 && len(t.waiting) == 1 {
		i = 0
	}
	if i < 0 {
		return nil
	}
	s := t.waiting[i]
	t.waiting = slices.Delete(t.waiting, i, i+1)
	return s
}

// fatal recognises errors that are the member's fault or limit. Everything else
// is between it and the agent.
func fatal(e obj) *dialect.APIError {
	kind, msg := str(e["type"])+" "+str(e["code"]), str(e["message"])
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(kind, w) })
	}
	fail := func(c dialect.Class, status int) *dialect.APIError {
		if msg == "" {
			msg = "The member reported a failure without a message."
		}
		return &dialect.APIError{Class: c, Status: status, Type: str(e["type"]), Code: str(e["code"]), Message: msg}
	}
	switch {
	case has("session_expired") || strings.Contains(msg, "maximum duration"):
		return fail(dialect.Expired, 408)
	case has("quota", "credit", "billing"):
		return fail(dialect.Quota, 402)
	case has("rate_limit"):
		return fail(dialect.RateLimit, 429)
	case has("overloaded", "unavailable"):
		return fail(dialect.Overloaded, 503)
	case has("authentication", "permission", "invalid_api_key"):
		return fail(dialect.Auth, 401)
	case has("server_error", "internal"):
		return fail(dialect.Server, 500)
	}
	return nil
}

func (t *Talk) reply(ev obj) *Reply {
	id := str(ev["response_id"])
	if id == "" {
		id = str(at(ev, "response")["id"])
	}
	for _, r := range t.replies {
		if id != "" && r.id == id {
			return r
		}
	}
	return nil
}

func (r *Reply) show(s *Step) {
	s.Agent = append(s.Agent, r.held...)
	r.held, r.Shown = nil, true
}

// FromMember takes an event of the member.
func (t *Talk) FromMember(raw []byte) (s Step) {
	var ev obj
	raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	if dialect.CheckDepth(raw, maxDepth) != nil || json.Unmarshal(raw, &ev, lenient) != nil || ev == nil || str(ev["type"]) == "" {
		return s // nothing an agent could use
	}
	kind := str(ev["type"])
	it, _ := ev["item"].(obj)
	r := t.reply(ev)
	if r != nil {
		r.last = t.now()
	}
	switch kind {
	case "session.updated":
		in, _ := ev["session"].(obj)
		t.line.session = in
		if t.line.skip > 0 {
			t.line.skip--
		} else if w := t.take("session.update", nil); w != nil {
			t.asked = merge(t.asked, w.event)
			if at(w.event, "audio", "input")["turn_detection"] != nil && ignored(in) {
				s.Lacks = "turn_detection"
			}
		}
	case "error":
		e, ok := ev["error"].(obj)
		if !ok {
			break
		}
		busy := len(t.replies) > 0 || !t.owed.IsZero() || slices.ContainsFunc(t.waiting, func(w *sent) bool { return w.kind == "response.create" })
		w, fail := t.cause(e), fatal(e)
		if w != nil && !w.named {
			e["event_id"] = nil
		}
		if fail != nil && (busy || fail.Class == dialect.Expired) {
			if s.Fail = fail; w != nil {
				w.failed = true
				t.waiting = append([]*sent{w}, t.waiting...)
			}
		} else if w != nil && w.kind == "input_audio_buffer.commit" { // it is still in the buffer
			t.sound = append(w.sound, t.sound...)
			t.begins -= len(w.sound)
		} else if w != nil && w.kind == "session.update" && t.line.to.Kind == "llamacpp" {
			t.line.skip++
		}
	case "input_audio_buffer.speech_started":
		ms, _ := ev["audio_start_ms"].(float64)
		t.speech = &speech{from: int(ms)}
		if perSecond(at(t.input(), "format")) > 0 {
			t.cut(t.place(int(ms)))
		}
	case "input_audio_buffer.speech_stopped":
		if ms, ok := ev["audio_end_ms"].(float64); ok && t.speech != nil {
			t.speech.to, t.speech.over = int(ms), true
		}
	case "input_audio_buffer.committed":
		if str(ev["item_id"]) == "" {
			break
		}
		var sound []byte
		if w := t.take("input_audio_buffer.commit", nil); w != nil {
			sound = w.sound
		} else {
			sound = t.turn()
			if _, answers := t.turns(); answers {
				t.owed = t.now()
			}
		}
		id := str(ev["item_id"])
		x := t.find(id)
		if x == nil {
			x = &item{id: id, body: obj{"type": "message", "role": "user", "content": []any{obj{"type": "input_audio"}}}}
			t.insert(x, t.line.agent(ev["previous_item_id"]), false)
		}
		x.hold(sound, formatName(at(t.input(), "format")))
		t.trim()
	case "conversation.item.added", "conversation.item.created", "conversation.item.done":
		id := str(it["id"])
		if id == "" {
			break
		}
		if t.line.hidden[id] {
			return s
		}
		own := t.join(it, ev, id)
		if own != nil {
			ev["item"] = own
		}
		for _, r := range t.replies {
			if x := t.find(id); x != nil && slices.Contains(r.items, x) {
				if r.added[x] = true; !r.Shown {
					r.held = append(r.held, t.forAgent(ev, raw))
					return s
				}
			}
		}
	case "conversation.item.input_audio_transcription.completed":
		if x := t.find(t.line.agent(ev["item_id"])); x != nil {
			x.write(ev)
		}
	case "conversation.item.truncated":
		t.take("conversation.item.truncate", nil)
		if x := t.find(t.line.agent(ev["item_id"])); x != nil {
			x.truncate(ev)
		}
	case "conversation.item.deleted":
		t.take("conversation.item.delete", nil)
		t.remove(t.line.agent(ev["item_id"]))
	case "response.created":
		id := str(at(ev, "response")["id"])
		if id == "" {
			break
		}
		r = &Reply{id: id, Began: t.now(), last: t.now(), whole: map[*item]bool{}, added: map[*item]bool{}, bytes: map[string]int{}}
		if r.ask = t.take("response.create", nil); r.ask != nil {
			r.Began = r.ask.at
			r.apart = at(r.ask.event, "response")["conversation"] == "none"
		}
		t.replies, t.owed, s.Auto = append(t.replies, r), time.Time{}, r.ask == nil
	case "response.output_item.added", "response.output_item.done":
		if r != nil {
			t.output(r, it, kind == "response.output_item.done")
		}
	case "response.output_audio.delta":
		if r != nil {
			r.bytes[str(ev["item_id"])] += base64.StdEncoding.DecodedLen(len(str(ev["delta"])))
		}
	case "response.done":
		if r != nil {
			return t.finish(r, ev, raw)
		}
	}
	if s.Agent = append(s.Agent, t.forAgent(ev, raw)); r == nil || r.Shown {
		return s
	}
	if r.held = append(r.held, s.Agent...); len(r.held) > 1000 {
		r.First = max(r.First, 1) // whatever it is, the agent should see it
	}
	s.Agent = nil
	if r.First == 0 && (strings.HasSuffix(kind, ".delta") && str(ev["delta"]) != "" || kind == "response.output_item.done") {
		r.First = max(t.now().Sub(r.Began), 1)
	}
	if r.First > 0 {
		r.show(&s)
	}
	return s
}

// ignored reports whether a server says that it does not look for the end of a
// turn. One that doesn't mention it may.
func ignored(session obj) bool {
	v, said := at(session, "audio", "input")["turn_detection"]
	return said && v == nil
}

// agent returns the ID by which the agent knows an item.
func (l *line) agent(v any) string {
	id := str(v)
	if own, ok := l.toAgent[id]; ok {
		return own
	}
	return id
}

// hold keeps the recording of a turn, until it is known what was said.
func (it *item) hold(sound []byte, format string) {
	for _, p := range parts(it.body) {
		if p["type"] == "input_audio" && str(p["transcript"]) == "" && len(sound) > 0 {
			p["audio"], it.format = sound, format
			return
		}
	}
}

func (it *item) write(ev obj) {
	n, _ := ev["content_index"].(float64)
	if ps := parts(it.body); n >= 0 && int(n) < len(ps) && str(ev["transcript"]) != "" {
		ps[int(n)]["transcript"] = ev["transcript"]
		delete(ps[int(n)], "audio")
	}
}

// join notes an item that the member says is in the conversation. It returns
// what the agent should see instead, if that differs.
func (t *Talk) join(it, ev obj, id string) (own obj) {
	if x := t.find(t.line.agent(id)); x != nil {
		for i, p := range parts(it) { // it may know by now what was said
			if ps := parts(x.body); i < len(ps) && str(p["transcript"]) != "" && x.body["role"] == "user" {
				x.write(obj{"content_index": float64(i), "transcript": p["transcript"]})
			}
		}
		if x.body["type"] != it["type"] && x.body["role"] != "assistant" {
			return x.shown()
		}
		return nil
	}
	prev := t.line.agent(ev["previous_item_id"])
	w := t.take("conversation.item.create", func(s *sent) bool { return str(s.event["id"]) == id })
	if w == nil && it["role"] != "assistant" {
		w = t.take("conversation.item.create", func(s *sent) bool {
			same := s.event["type"] == it["type"] && s.event["role"] == it["role"]
			return str(s.event["id"]) == "" && (same || t.line.to.Plain && s.event["type"] == "function_call_output" && it["role"] == "user")
		})
	}
	x := &item{id: id, body: clone(it).(obj)}
	if w != nil {
		x.body, x.format = clone(w.event).(obj), formatName(at(t.input(), "format"))
		t.insert(x, prev, w.front)
		if x.body["type"] != it["type"] {
			return x.shown()
		}
		return nil
	}
	if it["role"] == "assistant" || it["type"] == "function_call" { // it may belong to a reply that has just begun
		for _, r := range t.replies {
			if !r.apart && !slices.ContainsFunc(r.items, func(o *item) bool { return o.id == id }) && r.First == 0 {
				r.items = append(r.items, x)
			}
		}
	}
	t.insert(x, prev, false)
	return nil
}

// output notes a part of a reply.
func (t *Talk) output(r *Reply, it obj, whole bool) {
	id := str(it["id"])
	if id == "" {
		return
	}
	i := slices.IndexFunc(r.items, func(x *item) bool { return x.id == id })
	if i < 0 {
		x := t.find(id)
		if x == nil {
			if x = (&item{id: id}); !r.apart {
				x.body = clone(it).(obj)
				t.insert(x, "", false)
			}
		}
		r.items, i = append(r.items, x), len(r.items)
	}
	x := r.items[i]
	x.body = clone(it).(obj)
	if per := perSecond(at(t.effective(), "audio", "output", "format")); per > 0 {
		x.length = time.Duration(r.bytes[id]) * time.Second / time.Duration(per)
	}
	if !whole {
		return
	}
	r.whole[x] = true
	if it["type"] == "function_call" && it["status"] != "incomplete" {
		r.calls++
		t.line.calls[str(it["call_id"])] = true
	}
}

func number(o obj, key string) int { n, _ := o[key].(float64); return int(n) }

// finish ends a reply.
func (t *Talk) finish(r *Reply, ev obj, raw []byte) (s Step) {
	in := at(ev, "response")
	r.Status, r.Took = str(in["status"]), t.now().Sub(r.Began)
	u := at(in, "usage")
	from, to := at(u, "input_token_details"), at(u, "output_token_details")
	r.Usage = Usage{Text: number(from, "text_tokens"), Audio: number(from, "audio_tokens"), Image: number(from, "image_tokens"), Cached: number(from, "cached_tokens"), CachedAudio: number(at(from, "cached_tokens_details"), "audio_tokens"), OutText: number(to, "text_tokens"), OutAudio: number(to, "audio_tokens")}
	if len(from) == 0 {
		r.Usage.Text = number(u, "input_tokens")
	}
	if len(to) == 0 {
		r.Usage.OutText = number(u, "output_tokens")
	}
	if l, _ := in["output"].([]any); len(l) > 0 {
		for _, v := range l {
			if o, ok := v.(obj); ok && !slices.ContainsFunc(r.items, func(x *item) bool { return x.id == str(o["id"]) && r.whole[x] }) {
				t.output(r, o, true)
			}
		}
	}
	r.held = append(r.held, t.forAgent(ev, raw))
	if e := at(in, "status_details", "error"); r.Status == "failed" {
		r.Fail = &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: str(e["type"]), Code: str(e["code"]), Message: str(e["message"])}
		if s.Fail = fatal(e); s.Fail != nil {
			r.Fail, r.failed = s.Fail, true
			s.Agent = r.held
			if r.Shown {
				r.held = nil
			}
			return s
		}
	}
	r.show(&s)
	t.replies = slices.DeleteFunc(t.replies, func(x *Reply) bool { return x == r })
	s.Done = r
	return s
}

// Stay accepts a failure, because no other member can take over. The agent has
// been told.
func (t *Talk) Stay() (done []*Reply) {
	t.replies = slices.DeleteFunc(t.replies, func(r *Reply) bool {
		if r.failed {
			done = append(done, r)
		}
		return r.failed
	})
	t.waiting = slices.DeleteFunc(t.waiting, func(s *sent) bool { return s.failed })
	t.owed = time.Time{}
	return done
}

// forAgent puts in the names and IDs that the agent knows.
func (t *Talk) forAgent(ev obj, raw []byte) []byte {
	if in, ok := ev["session"].(obj); ok {
		if t.id == "" {
			t.id = str(in["id"])
		}
		in = clone(in).(obj)
		in["model"], in["id"] = t.Model, t.id
		if t.line.history != "" {
			in["instructions"] = strings.TrimSuffix(str(in["instructions"]), t.line.history)
		}
		delete(in, "expires_at") // the router goes on after that
		ev["session"] = in
		return encode(ev)
	}
	if ev["type"] == "error" {
		return encode(ev)
	}
	it, _ := ev["item"].(obj)
	if len(t.line.toAgent) == 0 && it == nil {
		return raw
	}
	for _, k := range []string{"item_id", "previous_item_id"} {
		if v, ok := ev[k].(string); ok {
			ev[k] = t.line.agent(v)
		}
	}
	if id, ok := it["id"].(string); ok {
		it["id"] = t.line.agent(id)
	}
	return encode(ev)
}
