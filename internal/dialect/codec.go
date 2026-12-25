package dialect

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
)

// Codec converts one wire format to and from the internal format.
type Codec interface {
	Format() Format

	DecodeRequest(body []byte) (*Request, error)
	// EncodeRequest returns the body and the names of optional settings it had
	// to leave out. It returns *Unsupported when the member lacks something the
	// request depends on.
	EncodeRequest(r *Request, o EncodeOptions) (body []byte, dropped []string, err error)

	NewDecoder() StreamDecoder
	NewEncoder(m ReplyMeta) StreamEncoder
	// NewAggregator rebuilds the provider's own non-streamed reply from its
	// stream, keeping fields this router does not know.
	NewAggregator() Aggregator

	EncodeResponse(r *Response, m ReplyMeta) []byte
	EncodeError(e *APIError) []byte
	// EncodeStreamError ends a stream that was being passed through. seq is the
	// next sequence number, for formats that have one.
	EncodeStreamError(e *APIError, m ReplyMeta, seq int) []byte

	// StripReasoning removes reasoning whose opaque token keep rejects.
	StripReasoning(body []byte, keep func(opaque string) bool) ([]byte, error)
}

type StreamDecoder interface {
	Decode(SSE) ([]Event, error)
	// End is called when the stream closes. It returns the stop event if the
	// member finished without its usual last message, or nothing if it was cut.
	End() []Event
}

type StreamEncoder interface{ Encode(Event) []byte }

type Aggregator interface {
	Add(SSE) error
	Result() ([]byte, error)
}

// EncodeOptions describes the member a request is being encoded for.
type EncodeOptions struct {
	Model string
	// Accepts reports false for settings the member is known to reject. Nil
	// accepts everything.
	Accepts   func(setting string) bool
	MaxOutput int // the member's output limit, 0 if unknown
	Origin    Origin
	Sealer    *Sealer
	// CallSignature returns the provider token that belongs to a tool call, for
	// providers whose tokens the agent's format has no place for.
	CallSignature func(callID string) string
	DropReasoning bool
	// Reads reports whether the member can use the plain reasoning that another
	// one wrote, and Field is where it takes that in the Chat API.
	Reads func(Origin) bool
	Field string
	// Forget leaves out the reasoning that only the router remembers, so the
	// member gets what the agent sent.
	Forget bool
}

func (o EncodeOptions) accepts(s string) bool { return o.Accepts == nil || o.Accepts(s) }

// reasoning returns the provider's own text and token for a thinking block, or
// false when the member could not use it. Plain text that another member wrote
// has no token.
func (o EncodeOptions) reasoning(r *Request, target Format, t *Thinking) (text, token string, redacted, ok bool) {
	switch {
	case o.DropReasoning || o.Forget && r.recalled(t):
		return "", "", false, false
	case Sealed(t.Opaque):
		if o.Sealer == nil {
			return "", "", false, false
		}
		s, err := o.Sealer.Open(t.Opaque)
		if err != nil {
			return "", "", false, false
		}
		if s.Origin != o.Origin {
			if s.Text == "" || !o.reads(s.Origin) && !(t.Sent && target == Chat) {
				return "", "", false, false
			}
			s = SealedReasoning{Text: s.Text}
		}
		text, token, redacted = s.Text, s.Token, s.Redacted
	case r.Format == target:
		text, token, redacted = t.Text, t.Opaque, t.Redacted
	default:
		return "", "", false, false
	}
	if target == Chat && token != inContent && token != inText && !o.accepts("messages.reasoning") {
		return "", "", false, false
	}
	return text, token, redacted, true
}

func (o EncodeOptions) reads(from Origin) bool { return o.Reads != nil && o.Reads(from) }

// recalled reports whether only the router knew of this reasoning. The Chat API
// has no tokens, so an agent can't have sent one.
func (r *Request) recalled(t *Thinking) bool {
	return r.Format == Chat && Sealed(t.Opaque) && !t.Sent
}

// Recalled counts the replies that get their reasoning back from the router,
// and the size of the reasoning that this member has no use for.
func (o EncodeOptions) Recalled(r *Request) (replies, unused int) {
	for _, t := range r.Turns {
		used := false
		for _, b := range t.Blocks {
			if b.Kind != KindThinking || !r.recalled(b.Thinking) {
				continue
			}
			if _, _, _, ok := o.reasoning(r, o.Origin.Format, b.Thinking); ok {
				used = true
			} else {
				unused += b.Thinking.Chars
			}
		}
		if used {
			replies++
		}
	}
	return replies, unused
}

// ReplyMeta describes the reply being written to the agent.
type ReplyMeta struct {
	ID      string
	Model   string
	Created int64
	Request *Request
	Origin  Origin
	Sealer  *Sealer
	// KeepSignature receives provider tokens bound to a tool call, which no
	// agent-facing format can carry.
	KeepSignature func(callID, token string)
}

// Unsupported means a member cannot serve this request at all.
type Unsupported struct{ Feature string }

func (u *Unsupported) Error() string { return "not supported by this member: " + u.Feature }

// For returns the codec of a format.
func For(f Format) Codec {
	switch f {
	case Messages:
		return messagesCodec{}
	case Chat:
		return chatCodec{}
	case Responses:
		return responsesCodec{}
	case Gemini:
		return geminiCodec{}
	}
	return nil
}

type obj = map[string]any

// drops collects names of settings left out, without repeats.
type drops []string

func (d *drops) add(name string) {
	for _, x := range *d {
		if x == name {
			return
		}
	}
	*d = append(*d, name)
}

// reasoning notes that the member can't use a piece of reasoning. An agent isn't
// told of what only the router knew.
func (d *drops) reasoning(r *Request, t *Thinking) {
	if !r.recalled(t) {
		d.add("earlier reasoning")
	}
}

func badRequest(format string, a ...any) *APIError {
	return &APIError{Class: BadRequest, Status: 400, Type: "invalid_request_error", Message: fmt.Sprintf(format, a...)}
}

func badJSON(err error) *APIError {
	return badRequest("The request body is not valid: %s", strings.TrimPrefix(err.Error(), "json: "))
}

// argsObject returns tool arguments as a JSON object. Text that is not an
// object is wrapped, so that history with a broken call can still be sent.
func argsObject(args string) jsontext.Value {
	v := jsontext.Value(ValidArgs(args))
	if v.Kind() == '{' && v.IsValid(lenientText) {
		v = v.Clone()
		if v.Compact(lenientText) == nil {
			return v
		}
	}
	return marshal(obj{"input": args})
}

// tokenJSON returns a reasoning token that is itself JSON of the given kind.
// Agents send tokens back, so the text can be anything.
func tokenJSON(token string, kind jsontext.Kind) (jsontext.Value, bool) {
	v := jsontext.Value(token)
	if len(v) == 0 || jsontext.Kind(v[0]) != kind || CheckDepth(v, maxTokenDepth) != nil || !v.IsValid(lenientText) {
		return nil, false
	}
	return v, true
}

const maxTokenDepth = 100

func compact(v jsontext.Value) string {
	c := v.Clone()
	if c.Compact(lenientText) != nil {
		return string(v)
	}
	return string(c)
}

func isNull(v jsontext.Value) bool { return len(v) == 0 || v.Kind() == 'n' }

// dataURL splits a data: URL into its type and base64 data.
func dataURL(u string) (mime, data string, ok bool) {
	rest, found := strings.CutPrefix(u, "data:")
	if !found {
		return "", "", false
	}
	head, data, found := strings.Cut(rest, ",")
	mime, isBase64 := strings.CutSuffix(head, ";base64")
	if !found || !isBase64 {
		return "", "", false
	}
	mime, _, _ = strings.Cut(mime, ";")
	return mime, data, true
}

func (m *Media) dataURL() string {
	if m.Data == "" {
		return m.URL
	}
	return "data:" + m.MIME + ";base64," + m.Data
}

// text decodes a text file.
func (m *Media) text() (string, error) {
	raw, err := base64.StdEncoding.DecodeString(m.Data)
	if err != nil {
		return "", badRequest("a file is not valid base64")
	}
	return string(raw), nil
}

// addTurn appends blocks, joining consecutive turns of the same role.
func (r *Request) addTurn(role Role, blocks ...Block) {
	if len(blocks) == 0 {
		return
	}
	if n := len(r.Turns); n > 0 && r.Turns[n-1].Role == role {
		if last := r.Turns[n-1].Blocks; last[len(last)-1].said() && blocks[0].said() {
			r.loose("messages.order")
		}
		r.Turns[n-1].Blocks = append(r.Turns[n-1].Blocks, blocks...)
		return
	}
	r.Turns = append(r.Turns, Turn{Role: role, Blocks: blocks})
}

func (b Block) said() bool {
	return b.Kind != KindToolCall && b.Kind != KindToolResult && b.Kind != KindThinking
}

func (r *Request) loose(rule string) {
	if !slices.Contains(r.Loose, rule) {
		r.Loose = append(r.Loose, rule)
	}
}

// arrange fits the order of a conversation to a member with rules about it. It
// asks about a rule only when the conversation breaks it, so that all others get
// what the agent wrote.
func (o EncodeOptions) arrange(r *Request) []Turn {
	late := slices.ContainsFunc(r.Turns, func(t Turn) bool { return t.Role == System })
	refuses := func(rule string) bool { return (late || slices.Contains(r.Loose, rule)) && !o.accepts(rule) }
	first, strict := refuses("messages.system"), refuses("messages.order")
	if !late || !first && !strict {
		return r.Turns
	}
	var out Request
	for _, t := range r.Turns {
		role, blocks := t.Role, slices.Clone(t.Blocks)
		if role == System {
			role, blocks = User, []Block{{Kind: KindText, Text: "<system-message>\n" + joinText(blocks) + "\n</system-message>"}}
		}
		if strict {
			out.addTurn(role, blocks...)
		} else {
			out.Turns = append(out.Turns, Turn{Role: role, Blocks: blocks})
		}
	}
	return out.Turns
}

// between is what the assistant says between a tool result and a user message,
// for members that don't take one right after the other.
const between = " "

// resultsFirst moves tool results ahead of other content, as providers require.
func resultsFirst(blocks []Block) []Block {
	out := make([]Block, 0, len(blocks))
	for _, b := range blocks {
		if b.Kind == KindToolResult {
			out = append(out, b)
		}
	}
	for _, b := range blocks {
		if b.Kind != KindToolResult {
			out = append(out, b)
		}
	}
	return out
}

func needsOwnFormat(r *Request) error {
	if len(r.Needs) > 0 {
		return &Unsupported{strings.Join(r.Needs, ", ")}
	}
	return nil
}

const jsonOnlyHint = "Reply with a single JSON object and nothing else."
