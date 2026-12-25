package dialect

import "strconv"

// Fixer turns a member's events into a sequence every encoder can rely on:
// one start, blocks that open and close in order, valid tool calls with unique
// IDs and the agent's own tool names, sealed reasoning, and one stop or error.
type Fixer struct {
	meta    ReplyMeta
	names   toolNames
	used    map[string]bool
	open    *fixBlock
	next    int
	started bool
	ended   bool
	resumed bool
}

// Midway reports whether the reply stopped in the middle of plain text.
func (f *Fixer) Midway() bool { return !f.ended && f.open != nil && f.open.kind == KindText }

// Resume makes the next stream go on with the text that is open.
func (f *Fixer) Resume() { f.resumed = true }

type fixBlock struct {
	in, out  int
	kind     BlockKind
	callID   string
	args     string // everything seen so far, for freeform tools
	any      bool   // some argument text was seen
	freeform bool
	text     string
	token    string
	redacted bool
}

func NewFixer(m ReplyMeta) *Fixer {
	f := &Fixer{meta: m, used: map[string]bool{}}
	if m.Request != nil {
		f.names = newToolNames(m.Request.Tools)
		for _, t := range m.Request.Turns {
			for _, b := range t.Blocks {
				if b.Kind == KindToolCall {
					f.used[b.Call.ID] = true
				}
			}
		}
	}
	return f
}

func (f *Fixer) Fix(in []Event) []Event {
	var out []Event
	for _, e := range in {
		if f.ended {
			return out
		}
		if !f.started && e.Kind != EvError && e.Kind != EvPing {
			f.started = true
			out = append(out, Event{Kind: EvStart, ID: f.meta.ID, Model: f.meta.Model})
		}
		switch e.Kind {
		case EvStart:
		case EvBlockStart:
			if f.resumed && f.Midway() && e.Block.Kind == KindText {
				f.resumed, f.open.in = false, e.Index
				continue
			}
			f.resumed = false
			out = f.close(out)
			out = append(out, f.start(e))
		case EvDelta:
			b := f.open
			if b == nil || b.in != e.Index || e.Delta == "" {
				continue
			}
			switch {
			case b.kind == KindToolCall && b.freeform:
				b.args += e.Delta
				continue
			case b.kind == KindToolCall:
				b.any = true
			case b.kind == KindThinking:
				b.text += e.Delta
			}
			out = append(out, Event{Kind: EvDelta, Index: b.out, Delta: e.Delta})
		case EvSignature:
			if b := f.open; b != nil && b.in == e.Index {
				b.token += e.Delta
			}
		case EvBlockStop:
			if f.open != nil && f.open.in == e.Index {
				out = f.close(out)
			}
		case EvStop:
			out = f.close(out)
			f.ended = true
			if e.Stop.Reason == StopSchema {
				out = append(out, Event{Kind: EvError, Err: &APIError{
					Class: Server, Status: 502, Type: "api_error", Code: "schema_enforcement_failed",
					Message: "The model's reply did not match the required schema. Discard it, do not run its tool calls, and try again.",
				}})
				continue
			}
			out = append(out, e)
		case EvError:
			f.ended = true
			out = append(out, e)
		default:
			out = append(out, e)
		}
	}
	return out
}

func (f *Fixer) start(e Event) Event {
	b := &fixBlock{in: e.Index, out: f.next, kind: e.Block.Kind}
	f.next++
	f.open = b
	block := *e.Block
	switch b.kind {
	case KindToolCall:
		call := *block.Call
		if t := f.names[call.Name]; t != nil {
			call.Name, call.Namespace, call.Freeform = t.Name, t.Namespace, t.Freeform
		}
		b.freeform = call.Freeform && !block.Call.Freeform
		if call.ID == "" {
			call.ID = "call_" + shortHash(f.meta.ID, strconv.Itoa(b.out), call.Name)
		}
		call.ID = wireID(call.ID) // it comes back in requests to other members
		for base, k := call.ID, 2; f.used[call.ID]; k++ {
			call.ID = base + "_" + strconv.Itoa(k)
		}
		f.used[call.ID] = true
		b.callID = call.ID
		block.Call = &call
	case KindThinking:
		th := *block.Thinking
		b.token, b.redacted = th.Opaque, th.Redacted
		th.Opaque = ""
		block.Thinking = &th
	}
	return Event{Kind: EvBlockStart, Index: b.out, Block: &block}
}

func (f *Fixer) close(out []Event) []Event {
	b := f.open
	if b == nil {
		return out
	}
	f.open = nil
	if b.kind == KindToolCall && b.token != "" && f.meta.KeepSignature != nil {
		f.meta.KeepSignature(b.callID, b.token)
	}
	switch {
	case b.kind == KindToolCall && b.freeform:
		out = append(out, Event{Kind: EvDelta, Index: b.out, Delta: freeformText(b.args)})
	case b.kind == KindToolCall && !b.any:
		out = append(out, Event{Kind: EvDelta, Index: b.out, Delta: "{}"})
	case b.kind == KindThinking && f.meta.Sealer != nil:
		token := f.meta.Sealer.Seal(SealedReasoning{Origin: f.meta.Origin, Text: b.text, Token: b.token, Redacted: b.redacted})
		out = append(out, Event{Kind: EvSignature, Index: b.out, Delta: token})
	}
	return append(out, Event{Kind: EvBlockStop, Index: b.out})
}
