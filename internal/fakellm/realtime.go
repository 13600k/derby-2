package fakellm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Voice says how the server behaves in realtime sessions.
type Voice struct {
	// Plain makes it act like llama.cpp: no turn detection, no transcripts, and
	// it takes nothing but what the user says.
	Plain bool
	Limit time.Duration // sessions end after this
}

// Heard is one event that the server got in a session.
type Heard struct {
	Session int // counted from 1
	Type    string
	Event   map[string]any
}

type live struct {
	s       *Server
	n       int
	conn    *websocket.Conn
	model   string
	mu      sync.Mutex // guards what follows
	session obj
	items   []obj
	sound   []byte
	clock   int // bytes of sound before the buffer
	speaks  bool
	from    int
	ids     int
	reply   context.CancelFunc
}

// Hangup breaks every open realtime session, or closes it if code is not 0.
func (s *Server) Hangup(code int) {
	s.mu.Lock()
	open := s.lives
	s.lives = nil
	s.mu.Unlock()
	for _, l := range open {
		if code == 0 {
			_ = l.conn.CloseNow()
		} else {
			_ = l.conn.Close(websocket.StatusCode(code), "")
		}
	}
}

// Talking counts the realtime sessions that are open.
func (s *Server) Talking() int { s.mu.Lock(); defer s.mu.Unlock(); return s.talking }

// Heard returns the realtime events received so far.
func (s *Server) Heard() []Heard {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Heard(nil), s.heard...)
}

func (s *Server) realtime(w http.ResponseWriter, r *http.Request) {
	model := r.URL.Query().Get("model")
	mode := s.mode(model)
	s.mu.Lock()
	retry, release := s.retry, s.release
	s.mu.Unlock()
	if s.fail(w, chat, mode, retry, obj{}, "") {
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 20)
	rate, turns := 24000, any(obj{"type": "server_vad", "create_response": true})
	if s.Voice.Plain {
		rate, turns = 16000, nil
	}
	l := &live{s: s, conn: conn, model: model}
	s.mu.Lock()
	s.sessions++
	s.talking++
	l.n = s.sessions
	s.lives = append(s.lives, l)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.talking--; s.mu.Unlock() }()
	l.session = obj{"id": fmt.Sprintf("sess_%s%d", s.Name, l.n), "object": "realtime.session", "type": "realtime", "model": model, "instructions": "", "tools": []any{}, "output_modalities": []any{"audio"}, "expires_at": 1,
		"audio": obj{"input": obj{"format": obj{"type": "audio/pcm", "rate": rate}, "turn_detection": turns}, "output": obj{"format": obj{"type": "audio/pcm", "rate": 24000}, "voice": "alloy"}}}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	if mode == SlowFirst {
		select {
		case <-release:
		case <-time.After(20 * time.Second):
			return
		}
	}
	if s.Voice.Limit > 0 {
		time.AfterFunc(s.Voice.Limit, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.say(obj{"type": "error", "error": obj{"type": "invalid_request_error", "code": "session_expired", "message": "Your session hit the maximum duration of 60 minutes."}})
			_ = conn.Close(websocket.StatusNormalClosure, "")
		})
	}
	l.mu.Lock()
	l.say(obj{"type": "session.created", "session": l.session})
	l.mu.Unlock()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var ev obj
		if json.Unmarshal(raw, &ev) != nil {
			_ = conn.Close(websocket.StatusInvalidFramePayloadData, "not JSON")
			return
		}
		s.mu.Lock()
		s.heard = append(s.heard, Heard{l.n, str(ev["type"]), ev})
		s.mu.Unlock()
		l.take(ctx, ev)
	}
}

func (l *live) say(ev obj) {
	l.ids++
	ev["event_id"] = fmt.Sprintf("event_%s%d_%d", l.s.Name, l.n, l.ids)
	_ = l.conn.Write(context.Background(), websocket.MessageText, js(ev))
}

func (l *live) complain(ev obj, msg string) {
	e := obj{"type": "invalid_request_error", "code": nil, "message": str(ev["type"]) + ": " + msg, "param": nil}
	if !l.s.Voice.Plain {
		e["event_id"] = ev["event_id"]
	}
	l.say(obj{"type": "error", "error": e})
}

func (l *live) id(kind string) string {
	l.ids++
	return fmt.Sprintf("%s_%s%d_%d", kind, l.s.Name, l.n, l.ids)
}

func change(dst, src obj) obj {
	out := obj{}
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		in, ok := v.(obj)
		have, had := out[k].(obj)
		if ok && had {
			v = change(have, in)
		}
		out[k] = v
	}
	return out
}

func (l *live) add(it obj) {
	if str(it["id"]) == "" {
		it["id"] = l.id("item")
	}
	l.items = append(l.items, it)
	shown := change(it, nil)
	if parts, ok := it["content"].([]any); ok { // recordings are not sent back
		var less []any
		for _, p := range parts {
			q := change(p.(obj), nil)
			delete(q, "audio")
			less = append(less, q)
		}
		shown["content"] = less
	}
	l.say(obj{"type": "conversation.item.added", "previous_item_id": nil, "item": shown})
	l.say(obj{"type": "conversation.item.done", "previous_item_id": nil, "item": shown})
}

func (l *live) commit() {
	id := l.id("item")
	text := fmt.Sprintf("sound %d", l.sound[len(l.sound)/2])
	l.say(obj{"type": "input_audio_buffer.committed", "previous_item_id": nil, "item_id": id})
	l.add(obj{"id": id, "type": "message", "role": "user", "content": []any{obj{"type": "input_audio", "audio": base64.StdEncoding.EncodeToString(l.sound), "transcript": nil}}})
	l.clock += len(l.sound)
	l.sound = nil
	if !l.s.Voice.Plain {
		l.items[len(l.items)-1]["content"].([]any)[0].(obj)["transcript"] = text
		l.say(obj{"type": "conversation.item.input_audio_transcription.completed", "item_id": id, "content_index": 0, "transcript": text})
	}
}

func (l *live) input() obj { return l.session["audio"].(obj)["input"].(obj) }

func (l *live) take(ctx context.Context, ev obj) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch str(ev["type"]) {
	case "session.update":
		in, _ := ev["session"].(obj)
		if v := str(in["voice"]); v != "" || in["model"] != nil {
			l.complain(ev, "Unknown parameter: 'session.voice'.")
			return
		}
		l.session = change(l.session, in)
		if l.s.Voice.Plain {
			l.input()["turn_detection"] = nil
		}
		l.say(obj{"type": "session.updated", "session": l.session})
	case "conversation.item.create":
		it, _ := ev["item"].(obj)
		if it == nil {
			l.complain(ev, "Missing required parameter: 'item'.")
			return
		}
		if l.s.Voice.Plain && it["role"] != "user" && it["type"] != "function_call_output" {
			l.complain(ev, "only user messages and function call outputs are supported")
			return
		}
		l.add(change(it, nil))
	case "conversation.item.delete":
		for i, it := range l.items {
			if it["id"] == ev["item_id"] {
				l.items = append(l.items[:i:i], l.items[i+1:]...)
				l.say(obj{"type": "conversation.item.deleted", "item_id": ev["item_id"]})
				return
			}
		}
		l.complain(ev, "no such item")
	case "input_audio_buffer.append":
		b, err := base64.StdEncoding.DecodeString(str(ev["audio"]))
		if err != nil {
			l.complain(ev, "bad audio")
			return
		}
		if l.sound = append(l.sound, b...); l.input()["turn_detection"] == nil {
			return
		}
		const ms = 48 // bytes at 24 kHz
		loud := bytes.IndexFunc(b, func(r rune) bool { return r != 0 }) >= 0
		switch {
		case loud && !l.speaks:
			l.speaks, l.from = true, l.clock+len(l.sound)-len(b)
			l.say(obj{"type": "input_audio_buffer.speech_started", "audio_start_ms": l.from / ms, "item_id": "item_soon"})
			if l.reply != nil {
				l.reply()
			}
		case !loud && l.speaks:
			l.speaks = false
			end := l.clock + len(l.sound) - len(b)
			l.say(obj{"type": "input_audio_buffer.speech_stopped", "audio_end_ms": end / ms, "item_id": "item_soon"})
			l.sound = l.sound[l.from-l.clock : end-l.clock]
			l.clock = l.from
			l.commit()
			l.clock += len(b)
			l.answer(ctx, nil)
		case !l.speaks:
			l.clock += len(l.sound)
			l.sound = nil
		}
	case "input_audio_buffer.commit":
		if len(l.sound) == 0 {
			l.complain(ev, "buffer too small")
			return
		}
		l.commit()
	case "response.create":
		if l.s.Voice.Plain && len(l.items) == 0 {
			l.complain(ev, "response.create: commit audio or create a message first")
			return
		}
		in, _ := ev["response"].(obj)
		l.answer(ctx, in)
	case "response.cancel":
		if l.reply != nil {
			l.reply()
		}
	}
}

// Knows is everything that a session knows, in its replies.
func (l *live) knows() string {
	var out []string
	if text := str(l.session["instructions"]); text != "" {
		out = append(out, text)
	}
	for _, it := range l.items {
		parts, _ := it["content"].([]any)
		for _, p := range parts {
			q := p.(obj)
			text := str(q["text"]) + str(q["transcript"])
			if b, _ := base64.StdEncoding.DecodeString(str(q["audio"])); text == "" && len(b) > 0 {
				text = fmt.Sprintf("sound %d", b[len(b)/2])
			}
			out = append(out, text)
		}
		if it["type"] == "function_call" {
			out = append(out, fmt.Sprintf("call %s(%s)", it["name"], it["arguments"]))
		}
		if it["type"] == "function_call_output" {
			out = append(out, "result "+str(it["output"]))
		}
	}
	return strings.Join(out, "; ")
}

// answer begins a reply. The pieces come from another goroutine, so that events
// are still taken meanwhile.
func (l *live) answer(ctx context.Context, in obj) {
	mode := l.s.mode(l.model)
	mods, _ := change(l.session, in)["output_modalities"].([]any)
	writes := len(mods) == 1 && mods[0] == "text"
	ctx, l.reply = context.WithCancel(ctx)
	resp, item := l.id("resp"), l.id("item")
	text := l.s.Name + " knows: " + l.knows()
	if v := str(in["instructions"]); v != "" {
		text += "; now " + v
	}
	tools, _ := l.session["tools"].([]any)
	call := mode == Tool && len(tools) > 0 && (len(l.items) == 0 || l.items[len(l.items)-1]["type"] != "function_call_output")
	delay := l.s.Delay
	go l.speak(ctx, mode, resp, item, text, call, writes, tools, delay)
}

func (l *live) speak(ctx context.Context, mode, resp, item, text string, call, writes bool, tools []any, delay time.Duration) {
	say := func(ev obj) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.say(ev)
	}
	whole := obj{"id": resp, "object": "realtime.response", "status": "in_progress", "output": []any{}}
	end := func(status string, err obj, out ...any) {
		r := change(whole, obj{"status": status, "output": out, "usage": obj{"total_tokens": 100, "input_tokens": 70, "output_tokens": 30,
			"input_token_details": obj{"text_tokens": 20, "audio_tokens": 50, "cached_tokens": 10, "cached_tokens_details": obj{"text_tokens": 4, "audio_tokens": 6}}, "output_token_details": obj{"text_tokens": 5, "audio_tokens": 25}}})
		if err != nil {
			r["status_details"], r["usage"] = obj{"type": "failed", "error": err}, nil
		}
		say(obj{"type": "response.done", "response": r})
	}
	broken := obj{"type": "server_error", "code": "server_error", "message": "The server had an error, key " + l.s.Key}
	if mode == Pings { // it never even begins
		return
	}
	say(obj{"type": "response.created", "response": whole})
	switch mode {
	case CutEarly:
		_ = l.conn.CloseNow()
		return
	case ErrorFirst:
		end("failed", broken)
		return
	}
	if call {
		first, _ := tools[0].(obj)
		it := obj{"id": item, "type": "function_call", "name": first["name"], "call_id": "call_" + item, "arguments": `{"x":1}`, "status": "completed"}
		say(obj{"type": "response.output_item.added", "response_id": resp, "output_index": 0, "item": change(it, obj{"arguments": "", "status": "in_progress"})})
		say(obj{"type": "response.function_call_arguments.delta", "response_id": resp, "item_id": item, "output_index": 0, "call_id": it["call_id"], "delta": `{"x":1}`})
		say(obj{"type": "response.function_call_arguments.done", "response_id": resp, "item_id": item, "output_index": 0, "call_id": it["call_id"], "arguments": `{"x":1}`})
		say(obj{"type": "response.output_item.done", "response_id": resp, "output_index": 0, "item": it})
		l.mu.Lock()
		l.add(it)
		l.mu.Unlock()
		end("completed", nil, it)
		return
	}
	empty := obj{"id": item, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}
	say(obj{"type": "response.output_item.added", "response_id": resp, "output_index": 0, "item": empty})
	say(obj{"type": "conversation.item.added", "previous_item_id": nil, "item": empty})
	at := obj{"response_id": resp, "item_id": item, "output_index": 0, "content_index": 0}
	say(change(at, obj{"type": "response.content_part.added", "part": map[bool]obj{false: {"type": "output_audio", "transcript": ""}, true: {"type": "output_text", "text": ""}}[writes]}))
	said := ""
	for i := range 4 {
		if i == 2 {
			switch mode {
			case Cut:
				_ = l.conn.CloseNow()
				return
			case Stall:
				return
			case ErrorMid:
				end("failed", broken)
				return
			}
		}
		select {
		case <-ctx.Done():
			end("cancelled", nil)
			return
		case <-time.After(delay):
		}
		piece := text[len(text)*i/4 : len(text)*(i+1)/4]
		said += piece
		if writes {
			say(change(at, obj{"type": "response.output_text.delta", "delta": piece}))
			continue
		}
		if !l.s.Voice.Plain {
			say(change(at, obj{"type": "response.output_audio_transcript.delta", "delta": piece}))
		}
		say(change(at, obj{"type": "response.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 4800))}))
	}
	part := obj{"type": "output_audio", "transcript": said}
	if l.s.Voice.Plain {
		part["transcript"] = ""
	}
	done := "response.output_audio.done"
	if writes {
		part, done = obj{"type": "output_text", "text": said}, "response.output_text.done"
	}
	it := change(empty, obj{"status": "completed", "content": []any{part}})
	l.mu.Lock()
	l.items = append(l.items, it)
	l.mu.Unlock()
	say(change(at, obj{"type": done}))
	say(obj{"type": "response.output_item.done", "response_id": resp, "output_index": 0, "item": it})
	say(obj{"type": "conversation.item.done", "previous_item_id": nil, "item": it})
	end("completed", nil, it)
}
