package dialect

import (
	"encoding/json/jsontext"
	"regexp"
	"slices"
	"strings"
)

// Where a member put reasoning, for reasoning without a token of its own. The
// member gets it back in the same place.
const (
	inContent = "content" // in a list that takes the place of the text, as Mistral does it
	inText    = "inline"  // in a <think> section at the start of the text
)

// Place returns the token if it only says where the reasoning was.
func Place(token string) string {
	if slices.Contains([]string{inContent, inText, "reasoning", "reasoning_content"}, token) {
		return token
	}
	return ""
}

type contentPart struct {
	Type     string         `json:"type"`
	Text     string         `json:"text"`
	Thinking jsontext.Value `json:"thinking"` // text, or a list of texts
}

func (p contentPart) thought() string {
	var one string
	if p.Thinking.Kind() == '"' {
		_ = unmarshal(p.Thinking, &one)
		return one
	}
	var all []contentPart
	if p.Thinking.Kind() == '[' {
		_ = unmarshal(p.Thinking, &all)
	}
	for _, t := range all {
		one += t.Text
	}
	return one
}

func thoughtPart(text string) obj {
	return obj{"type": "thinking", "thinking": []obj{{"type": "text", "text": text}}}
}

var listContent = regexp.MustCompile(`"content"\s*:\s*\[`)

// PlainContent rewrites a piece of a Chat reply whose text is a list. Mistral
// does that for reasoning, and agents that aren't made for Mistral expect text.
// They get it, and the reasoning in the field that most servers use.
func PlainContent(ev SSE) SSE {
	if !listContent.Match(ev.Data) {
		return ev
	}
	var top struct {
		Choices []map[string]jsontext.Value `json:"choices"`
	}
	if unmarshal(ev.Data, &top) != nil {
		return ev
	}
	for _, c := range top.Choices {
		var delta map[string]jsontext.Value
		var parts []contentPart
		if c["delta"].Kind() != '{' || unmarshal(c["delta"], &delta) != nil || delta["content"].Kind() != '[' {
			continue
		}
		if unmarshal(delta["content"], &parts) != nil || slices.ContainsFunc(parts, func(p contentPart) bool { return p.Type != "text" && p.Type != "thinking" }) {
			return ev // something that only Mistral's own agents ask for
		}
		text, thought := "", ""
		for _, p := range parts {
			text, thought = text+p.Text, thought+p.thought()
		}
		delete(delta, "content")
		if text != "" {
			delta["content"] = marshal(text)
		}
		if thought != "" {
			delta["reasoning_content"] = marshal(thought)
		}
		c["delta"] = marshal(delta)
	}
	data, err := EditTop(ev.Data, map[string]any{"choices": top.Choices}, nil)
	if err != nil {
		return ev
	}
	return SSE{Event: ev.Event, Data: data, Raw: AppendSSE(nil, ev.Event, data)}
}

const (
	openThink  = "<think>"
	closeThink = "</think>"
	blank      = " \t\r\n"
)

// thinkSection writes reasoning the way models with such marks do.
func thinkSection(text string) string {
	return openThink + "\n" + text + "\n" + closeThink + "\n\n"
}

// Inline finds a <think> section at the very start of a reply and makes it
// reasoning. Servers leave it in the text when nobody told them how their model
// marks its thoughts.
type Inline struct {
	state inlineState
	start Event  // of the member's first text block
	held  string // text that can't be placed yet
	began bool   // the reasoning block was started
}

type inlineState int

const (
	atStart  inlineState = iota // nothing but the reply's start was seen
	unsure                      // the text may begin with a section
	inside                      // the section
	afterIt                     // only blanks since the section
	answer                      // the text goes on as it is
	finished                    // the first text block is over, or wasn't text
)

func (t *Inline) Split(in []Event) []Event {
	if t.state == finished {
		return in
	}
	out := make([]Event, 0, len(in)+2)
	for _, e := range in {
		switch {
		case t.state == finished:
		case t.state == atStart && e.Kind == EvBlockStart:
			if t.state = finished; e.Block.Kind == KindText {
				t.state, t.start = unsure, e
				continue
			}
		case t.state == atStart:
		case e.Kind == EvDelta && e.Index == t.start.Index:
			t.held += e.Delta
			out = t.place(out, false)
			continue
		case e.Kind == EvBlockStop, e.Kind == EvBlockStart, e.Kind == EvStop, e.Kind == EvError:
			out = t.place(out, true)
			text := t.state == answer
			if t.state = finished; e.Kind == EvBlockStop && !text {
				continue // the block that it closes was never begun
			}
		}
		out = append(out, e)
	}
	return out
}

func (t *Inline) add(out []Event, s string) []Event {
	if s == "" {
		return out
	}
	return append(out, Event{Kind: EvDelta, Index: t.start.Index, Delta: s})
}

// place moves held text to where it belongs. At the end of the block nothing
// may stay behind.
func (t *Inline) place(out []Event, end bool) []Event {
	for {
		switch t.state {
		case unsure:
			s := strings.TrimLeft(t.held, blank)
			if rest, ok := strings.CutPrefix(s, openThink); ok {
				t.state, t.held = inside, rest
				continue
			}
			if !end && strings.HasPrefix(openThink, s) {
				return out
			}
			out, t.state = append(out, t.start), answer
		case inside:
			text, rest, over := strings.Cut(t.held, closeThink)
			if !over && !end {
				n := settled(text)
				text, rest = text[:n], text[n:]
			}
			if over || end {
				text = strings.TrimRight(text, blank)
			}
			if !t.began {
				if text = strings.TrimLeft(text, blank); text != "" {
					t.began = true
					out = append(out, Event{Kind: EvBlockStart, Index: t.start.Index, Block: &Block{Kind: KindThinking, Thinking: &Thinking{}}})
				}
			}
			out, t.held = t.add(out, text), rest
			if !over && !end {
				return out
			}
			if t.began {
				out = append(out, Event{Kind: EvSignature, Index: t.start.Index, Delta: inText}, Event{Kind: EvBlockStop, Index: t.start.Index})
			}
			t.state = afterIt
		case afterIt:
			if t.held = strings.TrimLeft(t.held, blank); t.held == "" {
				return out
			}
			out, t.state = append(out, t.start), answer
		case answer:
			out, t.held = t.add(out, t.held), ""
			return out
		default:
			return out
		}
	}
}

// settled is how much of the text is certainly part of the section: all but the
// beginning of its closing mark and the blanks before that.
func settled(s string) int {
	for n := min(len(closeThink)-1, len(s)); n > 0; n-- {
		if strings.HasSuffix(s, closeThink[:n]) {
			s = s[:len(s)-n]
			break
		}
	}
	return len(strings.TrimRight(s, blank))
}
