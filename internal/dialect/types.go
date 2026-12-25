// Package dialect converts between the API formats agents and model servers
// speak. Every format has a Codec that maps to and from the types in this file.
package dialect

import (
	"encoding/json/jsontext"
	"strings"
)

// Format names one wire format.
type Format string

const (
	Chat      Format = "chat"
	Responses Format = "responses"
	Messages  Format = "messages"
	Gemini    Format = "gemini"
)

// Path is where a format is served, relative to a base URL that ends before /v1.
func (f Format) Path() string {
	switch f {
	case Chat:
		return "/v1/chat/completions"
	case Responses:
		return "/v1/responses"
	case Messages:
		return "/v1/messages"
	}
	return ""
}

type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
	System    Role = "system"
)

// Request is one model call, independent of any wire format.
type Request struct {
	Format Format // the format it was decoded from
	Model  string

	System []Block
	Turns  []Turn

	Tools         []Tool
	HostedTools   []string // tools the provider runs itself, such as web search
	ToolChoice    ToolChoice
	ParallelTools *bool

	MaxTokens        int // 0 means unset
	Temperature      *float64
	TopP             *float64
	TopK             *int
	FrequencyPenalty *float64
	PresencePenalty  *float64
	Seed             *int64
	Stop             []string
	Reasoning        Reasoning
	Output           *OutputSpec
	Verbosity        string

	Stream     bool
	WantUsage  bool // Chat: stream_options.include_usage
	Store      *bool
	PreviousID string
	CacheKey   string
	User       string

	// Unmapped names settings and content the internal format has no place for.
	Unmapped []string
	// Needs names features only members speaking the agent's own format offer.
	Needs []string
	// Loose names rules of strict members that the agent's own messages break,
	// though they read the same here: "messages.system" for system messages other
	// than one at the start, "messages.order" for two of one role in a row.
	Loose []string
}

type Turn struct {
	Role   Role
	Blocks []Block
}

type BlockKind string

const (
	KindText       BlockKind = "text"
	KindImage      BlockKind = "image"
	KindAudio      BlockKind = "audio"
	KindFile       BlockKind = "file"
	KindToolCall   BlockKind = "tool_call"
	KindToolResult BlockKind = "tool_result"
	KindThinking   BlockKind = "thinking"
	KindRefusal    BlockKind = "refusal"
)

// Block is one piece of content. Only the field matching Kind is set.
type Block struct {
	Kind     BlockKind
	Text     string // text and refusal
	Media    *Media
	Call     *ToolCall
	Result   *ToolResult
	Thinking *Thinking
	Cache    *CacheHint

	// Message is the place of the message that this is from in a Chat request,
	// where several of them can make up one turn.
	Message int
	// Rest means that it goes on with the text block before it, because the
	// text was split.
	Rest bool
}

type Media struct {
	MIME   string
	Data   string // base64
	URL    string
	Name   string
	Detail string
	FileID string // a provider-side upload; only valid on that provider
}

type ToolCall struct {
	ID        string
	Namespace string
	Name      string
	Args      string // JSON object, or free text when Freeform
	Freeform  bool
	// Signature is a provider's opaque token bound to this call (Gemini).
	Signature string
}

type ToolResult struct {
	ID       string
	Name     string
	Blocks   []Block
	IsError  bool
	Freeform bool
}

// Thinking is model reasoning. Opaque is the provider's signature or encrypted
// text, either raw or sealed by this router (see Sealer).
type Thinking struct {
	ID       string
	Text     string
	Opaque   string
	Redacted bool
	// Chars is the size of sealed reasoning that the router put into a Chat
	// request, where it counts for the length of the conversation.
	Chars int
	// Sent means that the agent had sent the same reasoning by itself.
	Sent bool
}

type CacheHint struct{ TTL string }

type Tool struct {
	Name        string
	Description string
	Schema      jsontext.Value
	Strict      *bool
	Freeform    bool
	Grammar     jsontext.Value // the freeform tool's format, passed along untouched
	Namespace   string
	Cache       *CacheHint
}

type ToolChoice struct {
	Mode      string // "", auto, none, required, tool
	Name      string
	Namespace string
}

type Reasoning struct {
	Effort string // "", none, minimal, low, medium, high, xhigh, max
	Budget int
	Auto   bool // the model decides how much
	Off    bool
	Show   bool // the agent wants readable reasoning
}

func (r Reasoning) Wanted() bool {
	return !r.Off && r.Effort != "none" && (r.Effort != "" || r.Budget > 0 || r.Auto || r.Show)
}

type OutputSpec struct {
	Name   string
	Schema jsontext.Value // nil means any JSON object
	Strict *bool
}

// EventKind is one step of a streamed reply.
type EventKind int

const (
	EvStart EventKind = iota
	EvBlockStart
	EvDelta     // Delta extends the block at Index
	EvSignature // Delta is the opaque token of the thinking block at Index
	EvBlockStop
	EvUsage
	EvStop
	EvError
	EvPing
	EvOther // output the internal format has no place for, such as a hosted search
)

type Event struct {
	Kind  EventKind
	Index int
	Block *Block // EvBlockStart: kind, IDs and names, without content
	Delta string
	Usage *Usage
	Stop  *Stop
	Err   *APIError
	ID    string // EvStart: the member's reply ID
	Model string // EvStart
}

// Progress reports whether the event proves the model is producing output.
func (e Event) Progress() bool {
	switch e.Kind {
	case EvDelta, EvSignature, EvBlockStart, EvBlockStop, EvStop, EvOther:
		return true
	}
	return false
}

type StopReason string

const (
	StopEnd      StopReason = "end"
	StopLength   StopReason = "length"
	StopTool     StopReason = "tool"
	StopSequence StopReason = "sequence"
	StopRefusal  StopReason = "refusal"
	StopPause    StopReason = "pause"
	StopContext  StopReason = "context" // the context window is full
	StopSchema   StopReason = "schema"  // output broke the required schema; discard it
)

type Stop struct {
	Reason      StopReason
	Sequence    string
	Category    string // refusal category, when given
	Explanation string
}

// Usage counts tokens. Input excludes cached tokens, so the three input counts
// add up to the prompt size.
type Usage struct {
	Input      int
	CacheRead  int
	CacheWrite int
	Output     int
	Reasoning  int
}

func (u Usage) Prompt() int { return u.Input + u.CacheRead + u.CacheWrite }

// Response is a complete reply.
type Response struct {
	ID     string
	Model  string
	Blocks []Block
	Stop   Stop
	Usage  Usage
}

// Collector assembles a Response from events.
type Collector struct {
	Response
	open map[int]int
	Err  *APIError
	Done bool
}

func (c *Collector) Add(e Event) {
	if c.open == nil {
		c.open = map[int]int{}
	}
	switch e.Kind {
	case EvStart:
		c.ID, c.Model = e.ID, e.Model
	case EvBlockStart:
		b := *e.Block
		if b.Call != nil {
			call := *b.Call
			b.Call = &call
		}
		if b.Thinking != nil {
			th := *b.Thinking
			b.Thinking = &th
		}
		c.open[e.Index] = len(c.Blocks)
		c.Blocks = append(c.Blocks, b)
	case EvDelta, EvSignature:
		i, ok := c.open[e.Index]
		if !ok {
			return
		}
		b := &c.Blocks[i]
		switch {
		case e.Kind == EvSignature && b.Thinking != nil:
			b.Thinking.Opaque += e.Delta
		case e.Kind == EvSignature && b.Call != nil:
			b.Call.Signature += e.Delta
		case b.Call != nil:
			b.Call.Args += e.Delta
		case b.Thinking != nil:
			b.Thinking.Text += e.Delta
		default:
			b.Text += e.Delta
		}
	case EvUsage:
		c.Usage = *e.Usage
	case EvStop:
		c.Stop, c.Done = *e.Stop, true
	case EvError:
		c.Err = e.Err
	}
}

// Finish returns the reply with tool arguments made valid.
func (c *Collector) Finish() *Response {
	for i := range c.Blocks {
		if call := c.Blocks[i].Call; call != nil && !call.Freeform {
			call.Args = ValidArgs(call.Args)
		}
	}
	return &c.Response
}

// ValidArgs returns args, or {} when they are empty.
func ValidArgs(args string) string {
	if strings.TrimSpace(args) == "" {
		return "{}"
	}
	return args
}

// PlainText joins the text blocks.
func PlainText(blocks []Block) string {
	var sb strings.Builder
	for _, b := range blocks {
		if b.Kind == KindText || b.Kind == KindRefusal {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

func ptr[T any](v T) *T { return &v }
