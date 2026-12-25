package realtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
)

// member is a server of realtime sessions without a network. It answers the way
// OpenAI does, unless it is told to act like llama.cpp.
type member struct {
	t       *testing.T
	llama   bool
	easy    bool   // never refuses anything
	refuse  string // a setting it does not take
	first   string // instead of session.created
	session obj
	got     []obj // what it was sent
	out     [][]byte
	n       int
}

func (m *member) say(ev obj) {
	m.n++
	ev["event_id"] = fmt.Sprintf("event_%d", m.n)
	m.out = append(m.out, encode(ev))
}

func newMember(t *testing.T, llama bool) *member {
	m := &member{t: t, llama: llama}
	rate := 24000
	var turns any = obj{"type": "server_vad", "create_response": true}
	if llama {
		rate, turns = 16000, nil
	}
	m.session = obj{"id": "sess_x", "type": "realtime", "model": "own-name", "expires_at": 99, "instructions": "", "tools": []any{}, "output_modalities": []any{"audio"},
		"audio": obj{"input": obj{"format": obj{"type": "audio/pcm", "rate": rate}, "turn_detection": turns}, "output": obj{"format": obj{"type": "audio/pcm", "rate": 24000}, "voice": "alloy"}}}
	return m
}

func (m *member) Recv(ctx context.Context) ([]byte, error) {
	if m.n == 0 {
		if m.first != "" {
			m.n++
			return []byte(m.first), nil
		}
		m.say(obj{"type": "session.created", "session": m.session})
	}
	if len(m.out) == 0 {
		return nil, errors.New("the member has nothing more to say")
	}
	b := m.out[0]
	m.out = m.out[1:]
	return b, nil
}

func (m *member) Send(_ context.Context, raw []byte) error {
	var ev obj
	if err := json.Unmarshal(raw, &ev); err != nil {
		m.t.Fatalf("the member got %s", raw)
	}
	m.got = append(m.got, ev)
	bad := func(msg, param string) {
		e := obj{"type": "invalid_request_error", "code": nil, "message": msg, "param": nil}
		if !m.llama {
			e["event_id"], e["param"] = ev["event_id"], param
		}
		m.say(obj{"type": "error", "error": e})
	}
	switch typ := ev["type"].(string); typ {
	case "session.update":
		in, _ := ev["session"].(obj)
		if m.refuse != "" && strings.Contains(string(raw), m.refuse) {
			bad("session.update: "+m.refuse+" is not supported", "session."+m.refuse)
			if m.llama {
				m.say(obj{"type": "session.updated", "session": m.session})
			}
			return nil
		}
		m.session = merge(merge(obj{}, m.session), in)
		if in := at(m.session, "audio", "input"); m.llama && in != nil {
			in["turn_detection"] = nil
		}
		m.say(obj{"type": "session.updated", "session": m.session})
	case "conversation.item.create":
		it, _ := ev["item"].(obj)
		it = merge(obj{}, it)
		if m.llama && it["role"] != "user" && it["type"] != "function_call_output" {
			bad("conversation.item.create: only user messages and function call outputs are supported", "")
			return nil
		}
		if id, _ := it["id"].(string); len(id) > 32 && !m.llama && !m.easy {
			bad("Invalid 'item.id': string too long.", "item.id")
			return nil
		} else if id == "" {
			it["id"] = fmt.Sprintf("item_m%d", m.n)
		}
		m.say(obj{"type": "conversation.item.added", "previous_item_id": nil, "item": it})
		m.say(obj{"type": "conversation.item.done", "previous_item_id": nil, "item": it})
	case "response.create":
		if m.llama && !slices.Contains(m.kinds(), "conversation.item.create") && !slices.Contains(m.kinds(), "input_audio_buffer.commit") {
			bad("response.create: commit audio or create a message first", "")
		}
	case "input_audio_buffer.commit":
		id := fmt.Sprintf("item_m%d", m.n)
		m.say(obj{"type": "input_audio_buffer.committed", "previous_item_id": nil, "item_id": id})
		it := obj{"id": id, "type": "message", "role": "user", "status": "completed", "content": []any{obj{"type": "input_audio"}}}
		m.say(obj{"type": "conversation.item.added", "previous_item_id": nil, "item": it})
		m.say(obj{"type": "conversation.item.done", "previous_item_id": nil, "item": it})
	}
	return nil
}

// kinds lists the types of events the member was sent.
func (m *member) kinds() (out []string) {
	for _, e := range m.got {
		out = append(out, e["type"].(string))
	}
	return out
}

// call is a conversation in a test.
type call struct {
	t    *testing.T
	talk *Talk
	m    *member
	seen []obj // by the agent
	fail *dialect.APIError
	done []*Reply
}

func begin(t *testing.T, llama bool) *call {
	c := &call{t: t, talk: New("voice")}
	c.join(newMember(t, llama))
	return c
}

func target(m *member) Target {
	return Target{Kind: map[bool]string{true: "llamacpp", false: "openai"}[m.llama], Model: "own-name", Plain: m.llama}
}

func (c *call) join(m *member) {
	c.t.Helper()
	out, fail := c.talk.Join(c.t.Context(), m, target(m))
	if fail != nil {
		c.t.Fatal(fail)
	}
	c.m = m
	c.hear(out)
	c.pump()
}

func (c *call) hear(raw [][]byte) {
	for _, b := range raw {
		var ev obj
		if err := json.Unmarshal(b, &ev); err != nil {
			c.t.Fatalf("the agent got %s", b)
		}
		c.seen = append(c.seen, ev)
	}
}

// pump carries what the member says to the agent.
func (c *call) pump() {
	for _, b := range c.talk.Early() {
		c.take(b)
	}
	for len(c.m.out) > 0 {
		b, _ := c.m.Recv(c.t.Context())
		c.take(b)
	}
}

func (c *call) take(b []byte) {
	s := c.talk.FromMember(b)
	c.hear(s.Agent)
	if s.Fail != nil {
		c.fail = s.Fail
	}
	if s.Done != nil {
		c.done = append(c.done, s.Done)
	}
	for _, b := range s.Member {
		_ = c.m.Send(c.t.Context(), b)
	}
}

func (c *call) send(ev string) {
	c.t.Helper()
	s := c.talk.FromAgent([]byte(ev))
	c.hear(s.Agent)
	for _, b := range s.Member {
		if err := c.m.Send(c.t.Context(), b); err != nil {
			c.t.Fatal(err)
		}
	}
	c.pump()
}

func (c *call) says(evs ...string) {
	for _, e := range evs {
		c.take([]byte(e))
	}
}

// types lists the events the agent got since the last call.
func (c *call) types() (out []string) {
	for _, e := range c.seen {
		out = append(out, e["type"].(string))
	}
	c.seen = nil
	return out
}

func (c *call) lost(to *member) {
	c.t.Helper()
	c.hear(c.talk.Lost())
	c.join(to)
}

func audio(ms int, fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, ms*48))
}

func (c *call) speak(ms int, fill byte) {
	c.t.Helper()
	c.send(`{"type":"input_audio_buffer.append","audio":"` + audio(ms, fill) + `"}`)
}

// answer is a complete reply in speech, with a transcript.
func answer(id, text string) []string {
	it := `{"id":"item_` + id + `","type":"message","role":"assistant","status":"%s","content":[%s]}`
	part := `{"type":"output_audio","transcript":"` + text + `"}`
	done := fmt.Sprintf(it, "completed", part)
	ref := `"response_id":"resp_` + id + `","item_id":"item_` + id + `","output_index":0,"content_index":0`
	return []string{
		`{"type":"response.created","response":{"id":"resp_` + id + `","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","response_id":"resp_` + id + `","output_index":0,"item":` + fmt.Sprintf(it, "in_progress", "") + `}`,
		`{"type":"conversation.item.added","previous_item_id":null,"item":` + fmt.Sprintf(it, "in_progress", "") + `}`,
		`{"type":"response.content_part.added",` + ref + `,"part":{"type":"output_audio","transcript":""}}`,
		`{"type":"response.output_audio.delta",` + ref + `,"delta":"` + audio(500, 1) + `"}`,
		`{"type":"response.output_audio.delta",` + ref + `,"delta":"` + audio(500, 1) + `"}`,
		`{"type":"response.output_audio.done",` + ref + `}`,
		`{"type":"response.output_item.done","response_id":"resp_` + id + `","output_index":0,"item":` + done + `}`,
		`{"type":"conversation.item.done","previous_item_id":null,"item":` + done + `}`,
		`{"type":"response.done","response":{"id":"resp_` + id + `","status":"completed","output":[` + done + `],"usage":{"input_tokens":50,"output_tokens":30,"input_token_details":{"text_tokens":20,"audio_tokens":30,"cached_tokens":10},"output_token_details":{"text_tokens":5,"audio_tokens":25}}}}`,
	}
}

const (
	upToOutput = 4 // events of an answer before there is anything to hear
	midway     = 5
)

func contents(items []obj) (out []string) {
	for _, it := range items {
		s := fmt.Sprint(it["role"], ":")
		if it["type"] != "message" {
			s = fmt.Sprint(it["type"], ":", it["name"], it["output"])
		}
		parts, _ := it["content"].([]any)
		for _, p := range parts {
			q := p.(obj)
			s += fmt.Sprint(q["type"], "=")
			for _, k := range []string{"text", "transcript", "audio"} {
				if v, ok := q[k].(string); ok && v != "" {
					s += v[:min(len(v), 60)]
				}
			}
		}
		out = append(out, s)
	}
	return out
}

func (m *member) restored() (items []obj) {
	for _, e := range m.got {
		if e["type"] == "conversation.item.create" {
			items = append(items, e["item"].(obj))
		}
	}
	return items
}

func TestTheAgentSeesItsOwnModel(t *testing.T) {
	c := begin(t, false)
	first := c.seen[0]
	s := first["session"].(obj)
	if first["type"] != "session.created" || s["model"] != "voice" || s["id"] != "sess_x" || s["expires_at"] != nil || len(c.seen) != 1 || len(c.m.got) != 0 {
		t.Fatalf("got %v, the member %v", c.seen, c.m.got)
	}
	c.send(`{"type":"session.update","session":{"type":"realtime","model":"voice","instructions":"Be kind."}}`)
	if in := c.m.got[0]["session"].(obj); in["model"] != nil || in["instructions"] != "Be kind." {
		t.Errorf("the member got %v", in)
	}
	if s := c.seen[1]["session"].(obj); s["model"] != "voice" {
		t.Errorf("the agent got %v", s)
	}
}

func TestSpeechComesInAtTheUsualRate(t *testing.T) {
	c := begin(t, true)
	s := c.seen[0]["session"].(obj)
	if c.seen[0]["type"] != "session.created" || at(s, "audio", "input", "format")["rate"] != 24000.0 || len(c.seen) != 1 {
		t.Fatalf("got %v", c.seen)
	}
}

func TestAReplyIsShownOnceThereIsOutput(t *testing.T) {
	c := begin(t, false)
	c.types()
	ev := answer("1", "Hello.")
	c.send(`{"type":"response.create"}`)
	c.says(ev[:upToOutput]...)
	if got := c.types(); len(got) != 0 {
		t.Fatalf("the agent already sees %v", got)
	}
	c.says(ev[upToOutput])
	if got := c.types(); len(got) != upToOutput+1 || got[0] != "response.created" {
		t.Fatalf("got %v", got)
	}
	c.says(ev[upToOutput+1:]...)
	if len(c.done) != 1 || c.done[0].Status != "completed" || c.done[0].Usage != (Usage{Text: 20, Audio: 30, Cached: 10, OutText: 5, OutAudio: 25}) {
		t.Fatalf("got %+v", c.done)
	}
}

func TestRestoreWithItems(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"Be kind.","tools":[{"type":"function","name":"look"}],"audio":{"output":{"voice":"marin"}}}}`)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"system","content":[{"type":"input_text","text":"It is noon."}]}}`)
	c.send(`{"type":"conversation.item.create","item":{"id":"mine","type":"message","role":"user","content":[{"type":"input_text","text":"Hi."}]}}`)
	c.says(answer("1", "Hello, how are you?")...)
	c.send(`{"type":"conversation.item.create","item":{"type":"function_call","name":"look","call_id":"c1","arguments":"{}"}}`)
	c.send(`{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c1","output":"a horse"}}`)
	c.types()
	b := newMember(t, false)
	c.lost(b)
	if got := c.types(); len(got) != 0 {
		t.Errorf("the agent noticed: %v", got)
	}
	if in := b.got[0]["session"].(obj); b.got[0]["type"] != "session.update" || in["instructions"] != "Be kind." || at(in, "audio", "output")["voice"] != "marin" || len(in["tools"].([]any)) != 1 || in["type"] != "realtime" {
		t.Errorf("the settings came as %v", b.got[0])
	}
	want := []string{"system:input_text=It is noon.", "user:input_text=Hi.", "assistant:output_text=Hello, how are you?", "function_call:look<nil>", "function_call_output:<nil>a horse"}
	if got := contents(b.restored()); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if b.restored()[1]["id"] != "mine" || slices.Contains(b.kinds(), "response.create") {
		t.Errorf("got %v", b.got)
	}
}

func TestLongIDsAreReplacedAndBack(t *testing.T) {
	c := begin(t, true)
	long := "item_" + strings.Repeat("x", 40)
	c.send(`{"type":"conversation.item.create","item":{"id":"` + long + `","type":"message","role":"user","content":[{"type":"input_text","text":"Hi."}]}}`)
	c.types()
	b := newMember(t, false)
	c.lost(b)
	id := b.restored()[0]["id"].(string)
	if len(id) > 32 {
		t.Fatalf("restored as %s", id)
	}
	c.send(`{"type":"conversation.item.delete","item_id":"` + long + `"}`)
	if last := b.got[len(b.got)-1]; last["item_id"] != id {
		t.Errorf("the member got %v", last)
	}
	c.says(`{"type":"conversation.item.deleted","item_id":"` + id + `"}`)
	if last := c.seen[len(c.seen)-1]; last["item_id"] != long {
		t.Errorf("the agent got %v", last)
	}
	again := newMember(t, false)
	c.lost(again)
	if len(again.restored()) != 0 {
		t.Error("a deleted item came back")
	}
}

func TestRecordingsUntilThereIsATranscript(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","audio":{"input":{"turn_detection":null}}}}`)
	c.speak(100, 7)
	c.send(`{"type":"input_audio_buffer.commit"}`)
	b := newMember(t, false)
	c.lost(b)
	if got := b.restored(); len(got) != 1 || got[0]["content"].([]any)[0].(obj)["audio"] != audio(100, 7) {
		t.Fatalf("got %.300v", got)
	}
	id := ""
	for _, e := range c.seen {
		if e["type"] == "input_audio_buffer.committed" {
			id = e["item_id"].(string)
		}
	}
	c.says(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"` + id + `","content_index":0,"transcript":"What time is it?"}`)
	d := newMember(t, false)
	c.lost(d)
	if got := contents(d.restored()); !slices.Equal(got, []string{"user:input_text=What time is it?"}) || c.talk.held() != 0 {
		t.Errorf("got %q, %d bytes kept", got, c.talk.held())
	}
}

func TestTurnDetectionCutsTheRecording(t *testing.T) {
	c := begin(t, false)
	c.speak(1000, 0)
	c.speak(1000, 5)
	c.says(`{"type":"input_audio_buffer.speech_started","audio_start_ms":1000,"item_id":"item_u"}`)
	c.speak(1000, 5)
	c.speak(1000, 0)
	c.says(`{"type":"input_audio_buffer.speech_stopped","audio_end_ms":3000,"item_id":"item_u"}`, `{"type":"input_audio_buffer.committed","previous_item_id":null,"item_id":"item_u"}`,
		`{"type":"conversation.item.added","previous_item_id":null,"item":{"id":"item_u","type":"message","role":"user","content":[{"type":"input_audio","transcript":null}]}}`)
	b := newMember(t, false)
	c.lost(b)
	if got := b.restored(); len(got) != 1 || got[0]["content"].([]any)[0].(obj)["audio"] != audio(2000, 5) {
		t.Fatalf("got %d items", len(got))
	}
	// The member would have answered by itself, so the next one has to be asked.
	if k := b.kinds(); k[len(k)-1] != "response.create" {
		t.Errorf("got %v", k)
	}
	// Silence does not pile up.
	for range 100 {
		c.speak(1000, 0)
	}
	if n := c.talk.held(); n > 2000*48+3000*48 {
		t.Errorf("%d bytes are kept", n)
	}
}

func TestLostInTheMiddleOfASentence(t *testing.T) {
	c := begin(t, false)
	c.speak(3000, 0)
	c.speak(500, 5)
	c.says(`{"type":"input_audio_buffer.speech_started","audio_start_ms":3000,"item_id":"item_u"}`)
	c.speak(500, 6)
	b := newMember(t, false)
	c.lost(b)
	var sent []byte
	for _, e := range b.got {
		if e["type"] == "input_audio_buffer.append" {
			x, _ := base64.StdEncoding.DecodeString(e["audio"].(string))
			sent = append(sent, x...)
		}
	}
	if len(sent) != 1000*48 || sent[0] != 5 || sent[len(sent)-1] != 6 {
		t.Errorf("%d bytes were sent again", len(sent))
	}
	// The clock of the new member starts at zero.
	c.says(`{"type":"input_audio_buffer.speech_started","audio_start_ms":0,"item_id":"item_v"}`, `{"type":"input_audio_buffer.speech_stopped","audio_end_ms":1000,"item_id":"item_v"}`, `{"type":"input_audio_buffer.committed","previous_item_id":null,"item_id":"item_v"}`)
	d := newMember(t, false)
	c.lost(d)
	if got := d.restored(); len(got) != 1 || len(got[0]["content"].([]any)[0].(obj)["audio"].(string)) != len(audio(1000, 0)) {
		t.Errorf("got %d items", len(got))
	}
}

func TestLostBeforeOutput(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"response.create","response":{"instructions":"Sing."}}`)
	c.types()
	c.says(answer("1", "La.")[:upToOutput]...)
	b := newMember(t, false)
	c.lost(b)
	if got := c.types(); len(got) != 0 {
		t.Errorf("the agent noticed: %v", got)
	}
	last := b.got[len(b.got)-1]
	if last["type"] != "response.create" || last["response"].(obj)["instructions"] != "Sing." {
		t.Errorf("got %v", b.kinds())
	}
	c.says(answer("2", "La la.")...)
	if got := c.types(); got[0] != "response.created" || len(c.done) != 1 {
		t.Errorf("got %v", got)
	}
}

func TestLostMidwayThroughAReply(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi."}]}}`)
	c.send(`{"type":"response.create"}`)
	c.says(answer("1", "Hello.")[:midway]...)
	c.types()
	b := newMember(t, false)
	c.lost(b)
	end := c.seen
	if got := c.types(); !slices.Equal(got, []string{"response.done", "conversation.item.deleted"}) {
		t.Fatalf("got %v", got)
	}
	if r := end[0]["response"].(obj); r["status"] != "failed" || r["id"] != "resp_1" || end[1]["item_id"] != "item_1" {
		t.Errorf("got %v", end)
	}
	if got := contents(b.restored()); len(got) != 1 || !slices.Contains(b.kinds(), "response.create") {
		t.Errorf("got %v, %v", got, b.kinds())
	}
}

func call1(done bool) []string {
	it := `{"id":"item_f","type":"function_call","status":"completed","name":"pay","call_id":"c9","arguments":"{\"sum\":5}"}`
	out := []string{`{"type":"response.created","response":{"id":"resp_f","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","response_id":"resp_f","output_index":0,"item":{"id":"item_f","type":"function_call","name":"pay","call_id":"c9","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","response_id":"resp_f","item_id":"item_f","output_index":0,"call_id":"c9","delta":"{\"sum\":5}"}`,
		`{"type":"response.function_call_arguments.done","response_id":"resp_f","item_id":"item_f","output_index":0,"call_id":"c9","name":"pay","arguments":"{\"sum\":5}"}`,
		`{"type":"response.output_item.done","response_id":"resp_f","output_index":0,"item":` + it + `}`}
	if done {
		out = append(out, `{"type":"response.done","response":{"id":"resp_f","status":"completed","output":[`+it+`]}}`)
	}
	return out
}

func TestAToolCallIsNotRepeated(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"response.create"}`)
	c.says(call1(false)...)
	c.types()
	b := newMember(t, false)
	c.lost(b)
	end := c.seen
	if got := c.types(); !slices.Equal(got, []string{"response.done"}) || end[0]["response"].(obj)["status"] != "completed" || len(end[0]["response"].(obj)["output"].([]any)) != 1 {
		t.Fatalf("got %v", end)
	}
	if slices.Contains(b.kinds(), "response.create") {
		t.Error("the reply was asked for again")
	}
	if got := contents(b.restored()); !slices.Equal(got, []string{"function_call:pay<nil>"}) {
		t.Errorf("got %q", got)
	}
}

func TestRestoreIntoInstructions(t *testing.T) {
	c := begin(t, true)
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"Be kind."}}`)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"I live in Lisbon."}]}}`)
	c.says(answer("1", "Lovely city.")...)
	c.says(call1(true)...)
	c.speak(200, 9)
	c.send(`{"type":"input_audio_buffer.commit"}`)
	c.types()
	b := newMember(t, true)
	c.lost(b)
	in := b.got[0]["session"].(obj)
	text, _ := in["instructions"].(string)
	for _, want := range []string{"Be kind.", "I live in Lisbon.", "Lovely city.", `pay({"sum":5})`} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in %q", want, text)
		}
	}
	if at(in, "audio", "input", "format")["rate"] != 24000.0 {
		t.Errorf("got %v", in)
	}
	if k := b.kinds(); !slices.Equal(k, []string{"session.update", "input_audio_buffer.append", "input_audio_buffer.commit"}) || b.got[1]["audio"] != audio(200, 9) {
		t.Errorf("got %v", k)
	}
	if got := c.types(); len(got) != 0 {
		t.Errorf("the agent noticed: %v", got)
	}
	// The result of a call that the new member knows only from the text.
	c.send(`{"type":"conversation.item.create","item":{"id":"r1","type":"function_call_output","call_id":"c9","output":"paid"}}`)
	last := b.got[len(b.got)-1]["item"].(obj)
	if last["type"] != "message" || last["role"] != "user" || !strings.Contains(contents([]obj{last})[0], "pay") {
		t.Errorf("the member got %v", last)
	}
	if ev := c.seen[0]; ev["type"] != "conversation.item.added" || ev["item"].(obj)["type"] != "function_call_output" || ev["item"].(obj)["output"] != "paid" {
		t.Errorf("the agent got %v", ev)
	}
	// Items that only the text holds are deleted by the router itself.
	c.types()
	c.send(`{"type":"conversation.item.delete","item_id":"item_1"}`)
	if got := c.types(); !slices.Equal(got, []string{"conversation.item.deleted"}) {
		t.Errorf("got %v", got)
	}
	d := newMember(t, true)
	c.lost(d)
	if text := d.got[0]["session"].(obj)["instructions"].(string); strings.Contains(text, "Lovely") || strings.Count(text, "Be kind.") != 1 || !strings.Contains(fmt.Sprint(d.texts()), "paid") {
		t.Errorf("got %q and %v", text, d.texts())
	}
}

// texts are the messages a member was sent as items.
func (m *member) texts() []string { return contents(m.restored()) }

// Such a server refuses to answer before it has a message.
func TestTheOpenQuestionIsSentAsAMessage(t *testing.T) {
	c := begin(t, true)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"I live in Lisbon."}]}}`)
	c.says(answer("1", "Lovely city.")...)
	c.send(`{"type":"conversation.item.create","item":{"id":"q1","type":"message","role":"user","content":[{"type":"input_text","text":"Tell me about it."}]}}`)
	c.speak(200, 9)
	c.send(`{"type":"input_audio_buffer.commit"}`)
	c.send(`{"type":"conversation.item.create","item":{"id":"q2","type":"message","role":"user","content":[{"type":"input_text","text":"In detail."}]}}`)
	c.send(`{"type":"response.create"}`)
	c.says(answer("2", "It has")[:midway]...)
	c.types()
	b := newMember(t, true)
	c.lost(b)
	if got := c.types(); !slices.Equal(got, []string{"response.done", "conversation.item.deleted"}) {
		t.Errorf("the agent got %v", got)
	}
	if k := b.kinds(); !slices.Equal(k, []string{"session.update", "conversation.item.create", "input_audio_buffer.append", "input_audio_buffer.commit", "conversation.item.create", "response.create"}) {
		t.Errorf("got %v", k)
	}
	if got := fmt.Sprint(b.texts()); !strings.Contains(got, "Tell me about it.") || !strings.Contains(got, "In detail.") || b.restored()[0]["id"] != "q1" {
		t.Errorf("got %v", got)
	}
	text := b.got[0]["session"].(obj)["instructions"].(string)
	if !strings.Contains(text, "Lovely city.") || strings.Contains(text, "Tell me") || strings.Contains(text, "detail") {
		t.Errorf("got %q", text)
	}
	// And once more, to one that has to hear it all again.
	d := newMember(t, true)
	c.lost(d)
	if got, want := fmt.Sprint(d.texts()), fmt.Sprint(b.texts()); got != want {
		t.Errorf("got %v, not %v", got, want)
	}
}

func TestTheResultOfACallIsSentAsAMessage(t *testing.T) {
	c := begin(t, true)
	c.says(call1(true)...)
	c.send(`{"type":"conversation.item.create","item":{"id":"r1","type":"function_call_output","call_id":"c9","output":"paid"}}`)
	c.send(`{"type":"response.create"}`)
	c.types()
	b := newMember(t, true)
	c.lost(b)
	if got := b.texts(); len(got) != 1 || !strings.Contains(got[0], "pay") || !strings.Contains(got[0], "paid") || !slices.Contains(b.kinds(), "response.create") {
		t.Errorf("got %v, %v", got, b.kinds())
	}
	if got := c.types(); len(got) != 0 {
		t.Errorf("the agent noticed: %v", got)
	}
}

func TestAReplyWithoutAnOpenQuestion(t *testing.T) {
	c := begin(t, true)
	c.says(answer("1", "Hello.")...)
	c.types()
	b := newMember(t, true)
	c.lost(b)
	for range 2 {
		c.send(`{"type":"response.create"}`)
	}
	if k := b.kinds(); !slices.Equal(k, []string{"session.update", "conversation.item.create", "response.create", "response.create"}) {
		t.Errorf("got %v", k)
	}
	if got := c.types(); len(got) != 0 {
		t.Errorf("the agent noticed: %v", got)
	}
	d := newMember(t, true)
	c.lost(d)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Who are you?"}]}}`)
	c.send(`{"type":"response.create"}`)
	if got := d.texts(); len(got) != 2 || !strings.Contains(got[1], "Who are you?") { // the first is for the replies still asked for
		t.Errorf("got %v", got)
	}
	// A new conversation has nothing to go on with. That is for the agent to hear.
	n := begin(t, true)
	n.send(`{"type":"response.create"}`)
	if got := n.types(); got[len(got)-1] != "error" {
		t.Errorf("got %v", got)
	}
}

func TestAMemberThatTurnsOutToTakeNoItems(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","audio":{"input":{"turn_detection":null}}}}`)
	c.says(answer("1", "Hello.")...)
	c.talk.Lost()
	b := newMember(t, true)
	_, fail := c.talk.Join(t.Context(), b, Target{Kind: "custom", Model: "x"})
	if fail == nil || fail.Code != NeedsText {
		t.Fatalf("got %v", fail)
	}
	d := newMember(t, true)
	if _, fail := c.talk.Join(t.Context(), d, Target{Kind: "custom", Model: "x", Plain: true}); fail != nil {
		t.Fatal(fail)
	}
}

func TestRefusedSettingsAreForgotten(t *testing.T) {
	for _, llama := range []bool{false, true} {
		c := begin(t, llama)
		c.m.refuse = "speed"
		c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"One."}}`)
		c.send(`{"type":"session.update","session":{"type":"realtime","speed":3}}`)
		c.send(`{"type":"session.update","event_id":"e7","session":{"type":"realtime","output_modalities":["text"]}}`)
		if i := slices.IndexFunc(c.seen, func(e obj) bool { return e["type"] == "error" }); i < 0 {
			t.Fatal("the agent did not hear of it")
		} else if e := c.seen[i]["error"].(obj); e["event_id"] != nil {
			t.Errorf("the agent sees an ID it never gave: %v", e)
		}
		b := newMember(t, llama)
		c.lost(b)
		in := b.got[0]["session"].(obj)
		if in["speed"] != nil || in["instructions"] != "One." || fmt.Sprint(in["output_modalities"]) != "[text]" {
			t.Errorf("llama %v: got %v", llama, in)
		}
	}
}

func TestOptionalSettingsMayGetLost(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"One.","audio":{"output":{"voice":"marin"}}}}`)
	c.types()
	b := newMember(t, false)
	b.refuse = "voice"
	c.lost(b)
	if got := c.types(); !slices.Equal(got, []string{"session.updated"}) || b.session["instructions"] != "One." {
		t.Errorf("got %v, %v", got, b.session)
	}
	// It has to follow the instructions, though.
	d := newMember(t, false)
	d.refuse = "instructions"
	c.talk.Lost()
	if _, fail := c.talk.Join(t.Context(), d, target(d)); fail == nil || fail.Class != dialect.BadRequest {
		t.Errorf("got %v", fail)
	}
}

func TestTurnDetectionIsNeverLost(t *testing.T) {
	c := begin(t, false)
	c.talk.Lost()
	b := newMember(t, true)
	_, fail := c.talk.Join(t.Context(), b, target(b))
	if fail == nil || !strings.Contains(fail.Message, "turn detection") {
		t.Errorf("got %v", fail)
	}
	if needs := c.talk.Needs(); !slices.Contains(needs, Need{"turn_detection", ""}) || !slices.Contains(needs, Need{"live_audio_formats", "pcm"}) {
		t.Errorf("got %v", needs)
	}
}

func TestTruncationShortensTheTranscript(t *testing.T) {
	c := begin(t, false)
	c.says(answer("1", "one two three four five six seven eight nine ten")...)
	c.says(`{"type":"conversation.item.truncated","item_id":"item_1","content_index":0,"audio_end_ms":500}`)
	b := newMember(t, false)
	c.lost(b)
	got := contents(b.restored())
	if len(got) != 1 || !strings.Contains(got[0], "one two three") || strings.Contains(got[0], "seven") {
		t.Errorf("got %q", got)
	}
}

func TestDeletionsAndTruncationsAreNotLost(t *testing.T) {
	c := begin(t, false)
	c.says(answer("1", "Gone.")...)
	c.says(answer("2", "one two three four five six seven eight nine ten")...)
	c.types()
	c.talk.FromAgent([]byte(`{"type":"conversation.item.delete","item_id":"item_1"}`)) // the member is already gone
	c.talk.FromAgent([]byte(`{"type":"conversation.item.truncate","item_id":"item_2","content_index":0,"audio_end_ms":500}`))
	b := newMember(t, false)
	c.lost(b)
	if got := c.types(); !slices.Equal(got, []string{"conversation.item.deleted", "conversation.item.truncated"}) {
		t.Errorf("the agent got %v", got)
	}
	if got := contents(b.restored()); len(got) != 1 || !strings.Contains(got[0], "one two three") || strings.Contains(got[0], "seven") {
		t.Errorf("restored %q", got)
	}
	// The new member has it as text, which it can't truncate.
	n := len(b.got)
	c.send(`{"type":"conversation.item.truncate","item_id":"item_2","content_index":0,"audio_end_ms":200}`)
	if got := c.types(); !slices.Equal(got, []string{"conversation.item.truncated"}) || len(b.got) != n {
		t.Errorf("the agent got %v, the member %v", got, b.kinds()[n:])
	}
}

func TestARefusedChangeOnItsWayIsReported(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"One."}}`)
	c.types()
	c.talk.FromAgent([]byte(`{"type":"session.update","event_id":"e1","session":{"type":"realtime","tool_choice":"nonsense"}}`))
	b := newMember(t, false)
	b.refuse = "nonsense"
	c.lost(b)
	if len(c.seen) != 1 || c.seen[0]["type"] != "error" || c.seen[0]["error"].(obj)["event_id"] != "e1" || b.session["instructions"] != "One." {
		t.Errorf("the agent got %v, the member has %v", c.seen, b.session)
	}
}

func TestHistoryIsNotShownAsInstructions(t *testing.T) {
	c := begin(t, true)
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"Be kind."}}`)
	c.says(answer("1", "Lovely city.")...)
	b := newMember(t, true)
	c.lost(b)
	c.types()
	c.send(`{"type":"session.update","session":{"type":"realtime","instructions":"Be brief."}}`)
	if s := c.seen[0]["session"].(obj); s["instructions"] != "Be brief." {
		t.Errorf("the agent got %v", s["instructions"])
	}
	if text := str(b.session["instructions"]); !strings.Contains(text, "Be brief.") || !strings.Contains(text, "Lovely city.") {
		t.Errorf("the member has %q", text)
	}
}

func TestAFailedJoinChangesNothing(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"conversation.item.create","item":{"id":"mine","type":"message","role":"user","content":[{"type":"input_text","text":"Hi."}]}}`)
	c.types()
	c.talk.FromAgent([]byte(`{"type":"input_audio_buffer.append","audio":"` + audio(100, 4) + `"}`))
	c.talk.FromAgent([]byte(`{"type":"input_audio_buffer.commit"}`))
	c.talk.FromAgent([]byte(`{"type":"response.create"}`))
	c.talk.Lost()
	for n := range 5 { // the next member breaks off after n events
		b := newMember(t, false)
		if _, fail := c.talk.Join(t.Context(), &breaks{b, n}, target(b)); fail == nil || fail.Class != dialect.Unreachable {
			t.Fatalf("after %d events: %v", n, fail)
		}
	}
	d := newMember(t, false)
	c.join(d)
	if k := d.kinds(); !slices.Equal(k, []string{"session.update", "conversation.item.create", "input_audio_buffer.append", "input_audio_buffer.commit", "response.create"}) || d.got[2]["audio"] != audio(100, 4) {
		t.Errorf("the member got %v", k)
	}
}

// breaks is a member whose connection carries only so many events.
type breaks struct {
	*member
	left int
}

func (b *breaks) Send(ctx context.Context, raw []byte) error {
	if b.left--; b.left < 0 {
		return errors.New("broken pipe")
	}
	return b.member.Send(ctx, raw)
}

func (b *breaks) Recv(ctx context.Context) ([]byte, error) {
	if b.left < 1 {
		return nil, errors.New("closed")
	}
	return b.member.Recv(ctx)
}

func TestFailuresOfTheMember(t *testing.T) {
	failed := func(kind string) []string {
		ev := answer("1", "x")[:1]
		return append(ev, `{"type":"response.done","response":{"id":"resp_1","status":"failed","status_details":{"type":"failed","error":{"type":"`+kind+`","code":"`+kind+`","message":"no"}},"output":[]}}`)
	}
	for name, x := range map[string]struct {
		events []string
		class  dialect.Class
	}{
		"overload":        {failed("server_error"), dialect.Server},
		"quota":           {failed("insufficient_quota"), dialect.Quota},
		"rate limit":      {failed("rate_limit_exceeded"), dialect.RateLimit},
		"the request":     {failed("invalid_request_error"), ""},
		"an error":        {[]string{`{"type":"error","error":{"type":"server_error","message":"oops"}}`}, dialect.Server},
		"session expired": {[]string{`{"type":"error","error":{"type":"invalid_request_error","code":"session_expired","message":"Your session hit the maximum duration of 60 minutes."}}`}, dialect.Expired},
		"a wrong event":   {[]string{`{"type":"error","error":{"type":"invalid_request_error","message":"unknown event type"}}`}, ""},
	} {
		c := begin(t, false)
		c.send(`{"type":"response.create"}`)
		c.types()
		c.says(x.events...)
		if x.class == "" {
			if c.fail != nil || len(c.types()) == 0 {
				t.Errorf("%s: %v", name, c.fail)
			}
			continue
		}
		if c.fail == nil || c.fail.Class != x.class {
			t.Errorf("%s: %v", name, c.fail)
			continue
		}
		c.types()
		b := newMember(t, false)
		c.lost(b)
		if !slices.Contains(b.kinds(), "response.create") || len(c.types()) != 0 {
			t.Errorf("%s: the next member got %v", name, b.kinds())
		}
	}
}

func TestNobodyElseThere(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"response.create"}`)
	c.types()
	c.says(answer("1", "x")[0], `{"type":"response.done","response":{"id":"resp_1","status":"failed","status_details":{"type":"failed","error":{"type":"server_error"}},"output":[]}}`)
	if got := c.types(); !slices.Equal(got, []string{"response.created", "response.done"}) {
		t.Fatalf("got %v", got) // for the agent, if the conversation has to stay here
	}
	c.talk.Stay()
	b := newMember(t, false)
	c.lost(b)
	if slices.Contains(b.kinds(), "response.create") {
		t.Error("a failure that the agent saw was asked for again")
	}
}

func TestUnansweredEventsAreDoneByTheNextMember(t *testing.T) {
	c := begin(t, false)
	c.types()
	for _, ev := range []string{
		`{"type":"session.update","session":{"type":"realtime","instructions":"New."}}`,
		`{"type":"conversation.item.create","item":{"id":"mine","type":"message","role":"user","content":[{"type":"input_text","text":"Hi."}]}}`,
		`{"type":"response.create"}`,
	} {
		c.talk.FromAgent([]byte(ev)) // the member is already gone
	}
	b := newMember(t, false)
	c.lost(b)
	if got := c.types(); !slices.Equal(got, []string{"session.updated", "conversation.item.added", "conversation.item.done"}) {
		t.Errorf("the agent got %v", got)
	}
	if k := b.kinds(); !slices.Equal(k, []string{"session.update", "conversation.item.create", "response.create"}) {
		t.Errorf("the member got %v", k)
	}
}

func TestXAITakesTheVoiceElsewhere(t *testing.T) {
	c := &call{t: t, talk: New("voice")}
	m := newMember(t, false)
	if _, fail := c.talk.Join(t.Context(), m, Target{Kind: "xai", Model: "grok-voice-latest"}); fail != nil {
		t.Fatal(fail)
	}
	c.m = m
	c.send(`{"type":"session.update","session":{"type":"realtime","audio":{"output":{"voice":"eve"}}}}`)
	if in := m.got[0]["session"].(obj); in["voice"] != "eve" || at(in, "audio", "output")["voice"] != nil {
		t.Errorf("got %v", in)
	}
}

func TestNotForThisServer(t *testing.T) {
	c := begin(t, false)
	c.types()
	c.send(`{"type":"session.update","event_id":"e1","session":{"type":"transcription"}}`)
	c.send(`[1,2]`)
	c.send(`{"type":`)
	c.send(`{"no":"type"}`)
	c.send("{\"type\":\"response.create\",\"x\":\"\xff\"}") // a server would hang up
	if len(c.m.got) != 0 || len(c.seen) != 5 {
		t.Fatalf("the member got %v, the agent %v", c.m.got, c.seen)
	}
	if e := c.seen[0]["error"].(obj); e["event_id"] != "e1" || !strings.Contains(e["message"].(string), "/v1/audio/transcriptions") {
		t.Errorf("got %v", e)
	}
	m := newMember(t, true)
	m.first = `{"type":"error","error":{"type":"invalid_request_error","message":"The current model does not support realtime transcription."}}`
	if _, fail := New("voice").Join(t.Context(), m, target(m)); fail == nil || fail.Class != dialect.NotFound {
		t.Errorf("got %v", fail)
	}
}

func TestOddEventsDoNoHarm(t *testing.T) {
	c := begin(t, false)
	c.types()
	c.says(`null`, `3`, `{"type":7}`, `{}`, `{"type":"conversation.item.added"}`, `{"type":"conversation.item.added","item":5}`, `{"type":"conversation.item.added","item":{"role":"user"}}`, `{"type":"response.done"}`,
		`{"type":"response.output_audio.delta","delta":"!!"}`, `{"type":"error"}`, `{"type":"something.new","x":1}`, `{"type":"input_audio_buffer.committed"}`)
	if got := c.types(); !slices.Contains(got, "something.new") || c.fail != nil {
		t.Errorf("got %v, %v", got, c.fail)
	}
	c.says("{\"type\":\"something.new\",\"x\":\"\xff\"}")
	if x := c.seen[len(c.seen)-1]["x"]; x != "\uFFFD" {
		t.Errorf("got %q", x)
	}
	c.lost(newMember(t, false))
}

func TestRecordingsAreBounded(t *testing.T) {
	c := begin(t, false)
	c.send(`{"type":"session.update","session":{"type":"realtime","audio":{"input":{"turn_detection":null}}}}`)
	for range 8 {
		for range 10 {
			c.speak(10_000, 1)
		}
		c.send(`{"type":"input_audio_buffer.commit"}`)
	}
	if n := c.talk.held(); n > maxHeld {
		t.Errorf("%d bytes are kept", n)
	}
	b := newMember(t, false)
	c.lost(b)
	got := contents(b.restored())
	if len(got) != 8 || !strings.Contains(got[0], "input_text=[") || !strings.Contains(got[7], "input_audio=") {
		t.Errorf("got %.200q", got)
	}
}

func TestWhatTheLogAndTheLoopGuardSee(t *testing.T) {
	c := begin(t, false)
	c.speak(100, 7)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Pay."}]}}`)
	c.says(call1(true)...)
	c.send(`{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c9","output":"no money"}}`)
	r := c.talk.Request()
	if len(r.Turns) != 3 || r.Turns[1].Blocks[0].Call.Name != "pay" || dialect.PlainText(r.Turns[2].Blocks[0].Result.Blocks) != "no money" {
		t.Fatalf("got %+v", r.Turns)
	}
	if log := string(c.talk.Log()); !strings.Contains(log, "no money") || strings.Contains(log, audio(100, 7)[:50]) {
		t.Errorf("got %s", log)
	}
}

func TestTimers(t *testing.T) {
	c := begin(t, false)
	now := time.Unix(1000, 0)
	c.talk.now = func() time.Time { return now }
	if _, busy := c.talk.Waiting(); busy {
		t.Error("nothing was asked yet")
	}
	c.send(`{"type":"response.create"}`)
	now = now.Add(3 * time.Second)
	if w, busy := c.talk.Waiting(); !busy || w.Output || !w.Since.Equal(time.Unix(1000, 0)) {
		t.Errorf("got %+v", w)
	}
	ev := answer("1", "x")
	c.says(ev[:midway]...)
	if w, _ := c.talk.Waiting(); !w.Output || !w.Since.Equal(now) {
		t.Errorf("got %+v", w)
	}
	now = now.Add(time.Second)
	c.says(ev[midway:]...)
	if _, busy := c.talk.Waiting(); busy || c.done[0].First != 3*time.Second || c.done[0].Took != 4*time.Second {
		t.Errorf("got %+v", c.done[0])
	}
}

func TestTextNextToARecordingStays(t *testing.T) {
	c := begin(t, true)
	c.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Listen:"},{"type":"input_audio","audio":"` + audio(100, 3) + `"}]}}`)
	b := newMember(t, true)
	c.lost(b)
	if text := str(b.got[0]["session"].(obj)["instructions"]); !strings.Contains(text, "User: Listen: [spoken, number 1 of") {
		t.Errorf("got %q", text)
	}
}

func TestTheClockCountsReplayedRecordings(t *testing.T) {
	c := begin(t, true)
	c.speak(1000, 3)
	c.send(`{"type":"input_audio_buffer.commit"}`)
	c.speak(1000, 4)
	c.lost(newMember(t, true))
	c.says(`{"type":"input_audio_buffer.speech_started","audio_start_ms":1500,"item_id":"item_v"}`, `{"type":"input_audio_buffer.speech_stopped","audio_end_ms":2000,"item_id":"item_v"}`, `{"type":"input_audio_buffer.committed","previous_item_id":null,"item_id":"item_v"}`)
	if it := c.talk.find("item_v"); it.weight() != 500*48 {
		t.Errorf("%d bytes were kept", it.weight())
	}
}

// FuzzTalk plays any events of the agent (a) and the member (m), and loses the
// member to one with items (l) or without (p).
func FuzzTalk(f *testing.F) {
	say := func(lines ...string) string { return "m" + strings.Join(lines, "\nm") + "\n" }
	f.Add([]byte(say(answer("1", "Hello there.")...) + "l\n" + say(answer("2", "x")[:midway]...) + "p\nl"))
	f.Add([]byte(say(call1(false)...) + "l\na" + `{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c9","output":"no"}}` + "\np\ns"))
	f.Add([]byte("a" + `{"type":"input_audio_buffer.append","audio":"` + audio(2, 1) + `"}` + "\na" + `{"type":"input_audio_buffer.commit"}` + "\np\na" + `{"type":"response.create"}` + "\nl"))
	f.Add([]byte(say(`{"type":"input_audio_buffer.speech_started","audio_start_ms":-5}`, `{"type":"input_audio_buffer.speech_stopped","audio_end_ms":1e300}`, `{"type":"input_audio_buffer.committed","item_id":"x"}`) + "l"))
	f.Add([]byte("a" + `{"type":"session.update","session":{"type":"realtime","voice":"x","audio":{"input":{"format":{"type":"audio/pcm","rate":-1},"turn_detection":null}}}}` + "\np\na" + `{"type":"conversation.item.truncate","item_id":"item_1","content_index":0,"audio_end_ms":-1}` + "\nl"))
	f.Fuzz(func(t *testing.T, data []byte) {
		c := begin(t, false)
		for i, l := range bytes.Split(data, []byte("\n")) {
			if len(l) == 0 || i > 60 {
				continue
			}
			switch l[0] {
			case 'a':
				c.send(string(l[1:]))
			case 'm':
				c.take(l[1:])
			case 's':
				c.talk.Stay()
			case 'l', 'p':
				c.hear(c.talk.Lost())
				m := newMember(t, l[0] == 'p')
				out, fail := c.talk.Join(t.Context(), m, target(m))
				if fail != nil { // it goes on with one that takes everything
					m = newMember(t, false)
					m.easy = true
					if out, fail = c.talk.Join(t.Context(), m, target(m)); fail != nil {
						t.Fatal(fail)
					}
				}
				c.m = m
				c.hear(out)
				c.pump()
				ids := map[any]bool{}
				for _, it := range m.restored() {
					if id := it["id"]; ids[id] && id != nil {
						t.Fatalf("%v was restored twice", id)
					} else {
						ids[id] = true
					}
				}
			}
			if n := c.talk.held(); n > maxHeld {
				t.Fatalf("%d bytes are held", n)
			}
			c.talk.Request()
			c.talk.Log()
			c.talk.Needs()
			c.talk.Waiting()
		}
	})
}
