// Package realtime keeps what a voice conversation consists of, so that another
// member can go on with it when the one it runs on is lost. It does no network
// calls of its own.
package realtime

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/13600k/derby-2/internal/dialect"
)

type obj = map[string]any

const (
	// maxHeld is how many bytes of recordings and pictures one conversation
	// keeps for the next member.
	maxHeld = 24 << 20
	// quiet is how much sound is kept while nobody speaks. Turn detection takes
	// a moment to notice that someone does.
	quiet    = 2 * time.Second
	maxDepth = 200
	maxID    = 32 // characters, OpenAI's limit for an ID that a client gives
)

// Talk is one conversation. It must not be used by several goroutines at once.
type Talk struct {
	Model string // the name agents know
	// Allow is asked before each reply that the agent wants. An error refuses it.
	Allow func() *dialect.APIError
	// Review reads the conversation when the result of a tool call comes in. What
	// it returns is added to that result.
	Review func(*dialect.Request) string

	now     func() time.Time
	id      string // of the session, as the agent knows it
	asked   obj    // the settings that the agent asked for and got
	basic   obj    // others that it found set, once the member is gone
	items   []*item
	waiting []*sent   // events that the member has not answered yet
	replies []*Reply  // that are being made
	ended   []*Reply  // by the loss of their member
	owed    time.Time // since when the member would answer by itself
	again   bool      // it is being repeated for another member
	sound   []byte    // recorded since the last turn
	begins  int       // where that is on the member's clock, in bytes
	speech  *speech
	line    *line
}

// line is what holds for one member only.
type line struct {
	to       Target
	session  obj
	toAgent  map[string]string // IDs of items that differ
	toMember map[string]string
	absent   map[string]bool // items that only the instructions tell of
	hidden   map[string]bool // items that the agent knew before, or need not know
	calls    map[string]bool // tool calls that the member made itself
	skip     int             // answers to settings that were refused already
	history  string          // what its instructions tell of the conversation
	silent   bool            // it knows nothing but its instructions, and won't answer to those alone
	early    [][]byte        // what it said while it was being joined
}

// Target says how a member wants to be spoken to.
type Target struct {
	Kind  string
	Model string
	// Plain means it takes no earlier replies as items. They go into the
	// instructions.
	Plain bool
}

type item struct {
	id     string
	body   obj
	format string        // of its recording
	length time.Duration // of an assistant's speech
}

// sent is an event on its way to the member.
type sent struct {
	kind  string
	id    string
	named bool // the agent gave the ID
	raw   []byte
	event obj
	front bool
	sound []byte
	at    time.Time
	// failed means that the member could not do it, which is its own fault.
	failed bool
}

type speech struct {
	from, to int // milliseconds on the member's clock
	over     bool
}

// Reply is one answer of a member.
type Reply struct {
	Status string
	Usage  Usage
	Began  time.Time
	First  time.Duration // until there was something to hear or read
	Took   time.Duration
	Shown  bool // the agent has got some of it
	Fail   *dialect.APIError

	id     string
	ask    *sent
	held   [][]byte
	items  []*item // begun in it
	whole  map[*item]bool
	added  map[*item]bool // the agent saw them join the conversation
	calls  int            // complete tool calls the agent has got
	bytes  map[string]int
	last   time.Time
	apart  bool // it is no part of the conversation
	failed bool
}

// Usage is in tokens. Cached ones are also counted in Text and Audio.
type Usage struct{ Text, Audio, Image, Cached, CachedAudio, OutText, OutAudio int }

// Step is what has to happen after an event.
type Step struct {
	Agent, Member [][]byte
	// Fail means that the member can't go on. Agent then holds what the agent
	// should hear if nobody takes over.
	Fail *dialect.APIError
	Done *Reply
	// Auto means that the member has begun a reply that nobody asked for.
	Auto bool
	// Lacks names a setting that the member ignored.
	Lacks string
}

func New(model string) *Talk {
	return &Talk{Model: model, now: time.Now, asked: obj{}, basic: obj{}}
}

var lenient = jsontext.AllowInvalidUTF8(true)

func encode(v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true), lenient)
	if err != nil {
		panic("realtime: " + err.Error()) // only values that came from JSON get here
	}
	return b
}

func str(v any) string { s, _ := v.(string); return s }

// at returns an object within an object, or nil.
func at(o obj, path ...string) obj {
	for _, p := range path {
		o, _ = o[p].(obj)
	}
	return o
}

func clone(v any) any {
	switch x := v.(type) {
	case obj:
		out := make(obj, len(x))
		for k, v := range x {
			out[k] = clone(v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = clone(v)
		}
		return out
	}
	return v
}

// merge changes dst the way session.update does: objects are merged, everything
// else is replaced, and null stays as a wish for nothing.
func merge(dst, src obj) obj {
	for k, v := range src {
		in, ok := v.(obj)
		if !ok {
			dst[k] = clone(v)
			continue
		}
		if have, ok := dst[k].(obj); ok {
			merge(have, in)
		} else {
			dst[k] = clone(in)
		}
	}
	return dst
}

func newID(prefix string) string {
	b := make([]byte, 10)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func event(kind string, more obj) []byte {
	ev := obj{"type": kind, "event_id": newID("event_")}
	for k, v := range more {
		ev[k] = v
	}
	return encode(ev)
}

// Problem is an error event for the agent. about is the ID of its own event.
func Problem(e *dialect.APIError, about string) []byte {
	or := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	kind := e.Type
	if kind == "" {
		kind = "server_error"
	}
	return event("error", obj{"error": obj{"type": kind, "code": or(e.Code), "message": e.Message, "param": or(e.Param), "event_id": or(about)}})
}

// ID is the session's, as the agent knows it.
func (t *Talk) ID() string { return t.id }

func (s *Step) refuse(about, message string) Step {
	s.Agent = append(s.Agent, Problem(&dialect.APIError{Type: "invalid_request_error", Message: message}, about))
	return *s
}

// settings that count now, whether asked for or found.
func (t *Talk) effective() obj {
	base := t.basic
	if t.line != nil {
		base = basics(t.line.session)
	}
	return merge(merge(obj{}, base), t.asked)
}

// basics picks what an agent relies on, even if it never asked for it.
func basics(session obj) obj {
	out := obj{}
	keep := func(from obj, key string, path ...string) {
		v, ok := from[key]
		if !ok || v == nil && key != "turn_detection" {
			return
		}
		to := out
		for _, p := range path {
			if to[p] == nil {
				to[p] = obj{}
			}
			to = to[p].(obj)
		}
		to[key] = clone(v)
	}
	keep(session, "output_modalities")
	keep(session, "voice", "audio", "output") // where xAI has it
	in, outward := at(session, "audio", "input"), at(session, "audio", "output")
	keep(in, "format", "audio", "input")
	keep(in, "turn_detection", "audio", "input")
	keep(outward, "format", "audio", "output")
	keep(outward, "voice", "audio", "output")
	return out
}

// perSecond is how many bytes a second of sound has, or 0 if that varies.
func perSecond(format obj) int {
	switch str(format["type"]) {
	case "audio/pcm", "":
		if rate, ok := format["rate"].(float64); ok && rate > 0 {
			return 2 * int(rate)
		}
		return 48000
	case "audio/pcmu", "audio/pcma":
		return 8000
	}
	return 0
}

func formatName(format obj) string {
	if len(format) == 0 {
		return ""
	}
	return string(encode(format))
}

func (t *Talk) input() obj { return at(t.effective(), "audio", "input") }

// turns reports whether the member decides when a turn is over, and whether it
// then answers by itself.
func (t *Talk) turns() (detects, answers bool) {
	d, ok := t.input()["turn_detection"].(obj)
	return ok, ok && d["create_response"] != false
}

// Need is something a member must have to go on with the conversation. Item is
// empty for fields that are yes or no.
type Need struct{ Key, Item string }

// Needs lists what is known to be necessary.
func (t *Talk) Needs() (out []Need) {
	s := t.effective()
	if len(s) == 0 && len(t.items) == 0 {
		return nil
	}
	if d, _ := t.turns(); d {
		out = append(out, Need{"turn_detection", ""})
	}
	for _, side := range []string{"input", "output"} {
		name := strings.TrimPrefix(str(at(s, "audio", side, "format")["type"]), "audio/")
		if n := (Need{"live_audio_formats", name}); name != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if l, _ := s["tools"].([]any); len(l) > 0 {
		out = append(out, Need{"tools", ""})
	}
	if l, _ := s["output_modalities"].([]any); len(l) > 0 {
		for _, m := range l {
			out = append(out, Need{"output_modalities", str(m)})
		}
	}
	for _, it := range t.items {
		for _, p := range parts(it.body) {
			if p["type"] == "input_image" {
				return append(out, Need{"input_modalities", "image"})
			}
		}
	}
	return out
}

func parts(body obj) (out []obj) {
	l, _ := body["content"].([]any)
	for _, p := range l {
		if o, ok := p.(obj); ok {
			out = append(out, o)
		}
	}
	return out
}

func size(v any) int {
	switch x := v.(type) {
	case []byte:
		return len(x)
	case string:
		return len(x)
	}
	return 0
}

func (it *item) weight() (n int) {
	for _, p := range parts(it.body) {
		n += size(p["audio"]) + size(p["image_url"])
	}
	return n
}

// held is how many bytes of recordings and pictures are kept.
func (t *Talk) held() int {
	n := len(t.sound)
	for _, it := range t.items {
		n += it.weight()
	}
	return n
}

const (
	noRecording = "[Something was said here, but the recording is gone.]"
	noPicture   = "[There was a picture here.]"
	spoken      = "[spoken]"
	unwritten   = "[A spoken reply that was not written down.]"
)

// trim gives up the oldest recordings when there are too many.
func (t *Talk) trim() {
	over := t.held() - maxHeld
	for _, it := range t.items {
		if over <= 0 {
			return
		}
		if n := it.weight(); n > 0 {
			over -= n
			it.lighten()
		}
	}
	if over > 0 {
		t.sound = t.sound[over:]
		t.begins += over
	}
}

func (it *item) lighten() {
	l, _ := it.body["content"].([]any)
	for i, p := range l {
		o, _ := p.(obj)
		switch {
		case size(o["audio"]) > 0:
			l[i] = obj{"type": "input_text", "text": noRecording}
		case size(o["image_url"]) > 0:
			l[i] = obj{"type": "input_text", "text": noPicture}
		}
	}
}

func (t *Talk) find(id string) *item {
	if i := slices.IndexFunc(t.items, func(it *item) bool { return it.id == id }); i >= 0 && id != "" {
		return t.items[i]
	}
	return nil
}

func (t *Talk) insert(it *item, after string, front bool) {
	i := slices.IndexFunc(t.items, func(x *item) bool { return x.id == after && after != "" })
	switch {
	case front:
		t.items = slices.Insert(t.items, 0, it)
	case i >= 0:
		t.items = slices.Insert(t.items, i+1, it)
	default: // llama.cpp never says which one came before
		t.items = append(t.items, it)
	}
	t.trim()
}

func (t *Talk) remove(id string) {
	t.items = slices.DeleteFunc(t.items, func(it *item) bool { return it.id == id })
}

// expect remembers an event that the member has to answer, and gives it an ID so
// that a complaint can be told apart.
func (t *Talk) expect(ev obj, raw []byte) *sent {
	s := &sent{kind: str(ev["type"]), id: str(ev["event_id"]), raw: raw, event: ev, at: t.now()}
	if s.named = s.id != ""; !s.named {
		s.id = newID("d2_")
		ev["event_id"] = s.id
	}
	t.waiting = append(t.waiting, s)
	return s
}

func (t *Talk) member(id string) string {
	if to, ok := t.line.toMember[id]; ok {
		return to
	}
	return id
}

// FromAgent takes an event of the agent. There has to be a member.
func (t *Talk) FromAgent(raw []byte) (s Step) {
	var ev obj
	if !utf8.Valid(raw) || dialect.CheckDepth(raw, maxDepth) != nil || json.Unmarshal(raw, &ev, lenient) != nil || ev == nil {
		return s.refuse("", "The event is not a valid JSON object.")
	}
	about := str(ev["event_id"])
	pass := func() Step {
		s.Member = append(s.Member, encode(ev))
		return s
	}
	switch str(ev["type"]) {
	case "":
		return s.refuse(about, "The event has no type.")
	case "input_audio_buffer.append":
		if b, err := base64.StdEncoding.DecodeString(str(ev["audio"])); err == nil {
			t.record(b)
		}
		s.Member = append(s.Member, raw)
		return s
	case "input_audio_buffer.clear":
		t.begins += len(t.sound)
		t.sound, t.speech = nil, nil
	case "input_audio_buffer.commit":
		t.line.silent = false
		w := t.expect(ev, raw)
		w.sound = t.sound
		t.begins += len(t.sound)
		t.sound, t.speech = nil, nil
	case "session.update":
		in, ok := ev["session"].(obj)
		if !ok {
			break
		}
		if in["type"] == "transcription" {
			return s.refuse(about, "This server has no realtime transcription sessions. Use a conversation, or send recordings to /v1/audio/transcriptions.")
		}
		delete(in, "model") // it is the router's own name
		w := t.expect(ev, raw)
		own, session := merge(obj{}, ev), t.line.to.dress(in)
		if text, ok := session["instructions"].(string); ok {
			session["instructions"] = text + t.line.history
		}
		own["session"], w.event = session, in
		ev = own
	case "conversation.item.create":
		it, ok := ev["item"].(obj)
		if !ok {
			break
		}
		if it["type"] == "function_call_output" && t.Review != nil && !t.again {
			r := t.Request()
			add(r, it)
			if note := t.Review(r); note != "" {
				it["output"] = str(it["output"]) + "\n\n" + note
				raw = encode(ev)
			}
		}
		w := t.expect(ev, raw)
		own := merge(obj{}, ev)
		if prev := str(ev["previous_item_id"]); prev == "root" {
			w.front = true
		} else if t.line.absent[prev] {
			delete(own, "previous_item_id")
		} else if prev != "" {
			own["previous_item_id"] = t.member(prev)
		}
		if call := str(it["call_id"]); it["type"] == "function_call_output" && t.line.to.Plain && !t.line.calls[call] {
			message := t.resultMessage(it)
			if it["id"] != nil {
				message["id"] = it["id"]
			}
			own["item"] = message
		}
		w.event, ev, t.line.silent = it, own, false
	case "conversation.item.delete", "conversation.item.truncate", "conversation.item.retrieve":
		id, kind := str(ev["item_id"]), str(ev["type"])
		// Replies are restored as text, and there is no sound to cut off.
		if t.line.absent[id] || kind == "conversation.item.truncate" && t.line.hidden[t.member(id)] {
			return t.instead(ev, id)
		}
		if kind != "conversation.item.retrieve" {
			t.expect(ev, raw)
		}
		if _, ok := t.line.toMember[id]; ok {
			ev["item_id"] = t.member(id)
		}
	case "response.create":
		if t.Allow != nil && !t.again {
			if fail := t.Allow(); fail != nil {
				s.Agent = append(s.Agent, Problem(fail, about))
				return s
			}
		}
		if t.line.silent {
			t.line.silent = false
			id := newID("item_")
			t.line.hidden[id] = true
			s.Member = append(s.Member, event("conversation.item.create", obj{"item": obj{"id": id, "type": "message", "role": "user", "content": []any{obj{"type": "input_text", "text": "Go on."}}}}))
		}
		t.expect(ev, raw)
		if in, _ := at(ev, "response")["input"].([]any); len(t.line.toMember) > 0 {
			own := clone(ev).(obj)
			in, _ = at(own, "response")["input"].([]any)
			for _, x := range in {
				if o, ok := x.(obj); ok && o["type"] == "item_reference" {
					o["id"] = t.member(str(o["id"]))
				}
			}
			ev = own
		}
	default:
		s.Member = append(s.Member, raw)
		return s
	}
	return pass()
}

// instead answers for a member that knows an item only from its instructions.
func (t *Talk) instead(ev obj, id string) (s Step) {
	it := t.find(id)
	if it == nil {
		return s.refuse(str(ev["event_id"]), "There is no item with the ID \""+id[:min(len(id), 100)]+"\".")
	}
	switch str(ev["type"]) {
	case "conversation.item.delete":
		t.remove(id)
		s.Agent = append(s.Agent, event("conversation.item.deleted", obj{"item_id": id}))
	case "conversation.item.truncate":
		it.truncate(ev)
		s.Agent = append(s.Agent, event("conversation.item.truncated", obj{"item_id": id, "content_index": ev["content_index"], "audio_end_ms": ev["audio_end_ms"]}))
	default:
		s.Agent = append(s.Agent, event("conversation.item.retrieved", obj{"item": it.shown()}))
	}
	return s
}

// shown is the item as agents see it.
func (it *item) shown() obj {
	out := clone(it.body).(obj)
	out["id"], out["object"], out["status"] = it.id, "realtime.item", "completed"
	return out
}

// truncate drops the words of a reply that were never heard, by their share of
// the time.
func (it *item) truncate(ev obj) {
	n, _ := ev["content_index"].(float64)
	end, ok := ev["audio_end_ms"].(float64)
	ps := parts(it.body)
	if !ok || n < 0 || int(n) >= len(ps) {
		return
	}
	text := str(ps[int(n)]["transcript"])
	if heard := time.Duration(end) * time.Millisecond; it.length > 0 && heard < it.length {
		text = text[:int(float64(len(text))*float64(heard)/float64(it.length))]
		text = text[:strings.LastIndexByte(text, ' ')+1]
		ps[int(n)]["transcript"] = strings.ToValidUTF8(strings.TrimSpace(text), "") + " …"
		it.length = heard
	}
}

// record keeps sound until the member has made a turn of it.
func (t *Talk) record(b []byte) {
	t.sound = append(t.sound, b...)
	if detects, _ := t.turns(); detects && t.speech == nil {
		if most := perSecond(at(t.input(), "format")) * int(quiet/time.Second); most > 0 && len(t.sound) > most {
			t.cut(len(t.sound) - most)
		}
	}
	if t.held() > maxHeld {
		t.trim()
	}
}

func (t *Talk) cut(n int) {
	n = min(max(n, 0), len(t.sound))
	t.sound = append([]byte(nil), t.sound[n:]...)
	t.begins += n
}

// place turns a time on the member's clock into a place in the sound.
func (t *Talk) place(ms int) int {
	n := perSecond(at(t.input(), "format")) * ms / 1000
	return min(max(n&^1-t.begins, 0), len(t.sound))
}

// turn cuts the recording of the turn that has just ended out of the sound.
func (t *Talk) turn() (b []byte) {
	if sp := t.speech; sp != nil && sp.over && perSecond(at(t.input(), "format")) > 0 {
		from, to := t.place(sp.from), t.place(sp.to)
		b = append(b, t.sound[from:max(from, to)]...)
		t.cut(max(from, to))
	} else {
		b = t.sound
		t.begins += len(t.sound)
		t.sound = nil
	}
	t.speech = nil
	return b
}

// result words the outcome of a tool call for a member that did not make it.
func (t *Talk) result(out obj) string {
	call := str(out["call_id"])
	for _, it := range t.items {
		if it.body["type"] == "function_call" && it.body["call_id"] == call {
			return "[The result of your call " + str(it.body["name"]) + "(" + str(it.body["arguments"]) + ")] " + str(out["output"])
		}
	}
	return "[The result of a tool call] " + str(out["output"])
}

func (t *Talk) resultMessage(out obj) obj {
	return obj{"type": "message", "role": "user", "content": []any{obj{"type": "input_text", "text": t.result(out)}}}
}

// Request is the conversation in the form the loop guard reads.
func (t *Talk) Request() *dialect.Request {
	r := &dialect.Request{}
	for _, it := range t.items {
		add(r, it.body)
	}
	for _, s := range t.waiting {
		if s.kind == "conversation.item.create" {
			add(r, s.event)
		}
	}
	return r
}

func add(r *dialect.Request, b obj) {
	turn := func(role dialect.Role, b dialect.Block) {
		r.Turns = append(r.Turns, dialect.Turn{Role: role, Blocks: []dialect.Block{b}})
	}
	switch str(b["type"]) {
	case "function_call":
		turn(dialect.Assistant, dialect.Block{Kind: dialect.KindToolCall, Call: &dialect.ToolCall{ID: str(b["call_id"]), Name: str(b["name"]), Args: str(b["arguments"])}})
	case "function_call_output":
		turn(dialect.User, dialect.Block{Kind: dialect.KindToolResult, Result: &dialect.ToolResult{ID: str(b["call_id"]), Blocks: []dialect.Block{{Kind: dialect.KindText, Text: str(b["output"])}}}})
	case "message":
		role := dialect.User
		if b["role"] == "assistant" {
			role = dialect.Assistant
		}
		turn(role, dialect.Block{Kind: dialect.KindText, Text: (&item{body: b}).text()})
	}
}

// text is what was said or written in an item, as far as it is known.
func (it *item) text() string {
	var out []string
	for _, p := range parts(it.body) {
		switch {
		case str(p["text"]) != "":
			out = append(out, str(p["text"]))
		case str(p["transcript"]) != "":
			out = append(out, str(p["transcript"]))
		case p["type"] == "input_audio":
			out = append(out, spoken)
		case p["type"] == "input_image":
			out = append(out, noPicture)
		case p["type"] == "output_audio":
			out = append(out, unwritten)
		}
	}
	return strings.Join(out, " ")
}

// Log is the conversation for the request log, without sound or pictures.
func (t *Talk) Log() []byte {
	list := []obj{}
	for _, it := range t.items {
		x := obj{"type": it.body["type"]}
		for _, k := range []string{"role", "name", "call_id", "arguments", "output"} {
			if v := it.body[k]; v != nil {
				x[k] = v
			}
		}
		if text := it.text(); text != "" {
			x["text"] = text
		}
		list = append(list, x)
	}
	return encode(obj{"instructions": t.effective()["instructions"], "items": list})
}

// Wait says what the agent is waiting for.
type Wait struct {
	Since  time.Time
	Output bool // some of it has come already
}

// Waiting reports whether the member owes the agent an answer.
func (t *Talk) Waiting() (w Wait, busy bool) {
	for _, r := range t.replies {
		if !r.failed {
			return Wait{Since: r.last, Output: r.First > 0}, true
		}
	}
	for _, s := range t.waiting {
		if s.kind == "response.create" {
			return Wait{Since: s.at}, true
		}
	}
	return w, false
}
