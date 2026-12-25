package dialect

import (
	"encoding/json/jsontext"
	"maps"
	"slices"
	"sort"
	"strings"
)

// chatCodec speaks OpenAI Chat Completions, as OpenAI and the many servers that
// imitate it do.
type chatCodec struct{}

func (chatCodec) Format() Format { return Chat }

type chatCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function *struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"` // a string, or an object from some servers
	} `json:"function"`
	Custom *struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"custom"`
}

func (c chatCall) parts() (name, args string, freeform bool) {
	if c.Custom != nil {
		return c.Custom.Name, c.Custom.Input, true
	}
	if c.Function == nil {
		return "", "", false
	}
	if c.Function.Arguments.Kind() == '"' {
		_ = unmarshal(c.Function.Arguments, &args)
	} else if !isNull(c.Function.Arguments) {
		args = compact(c.Function.Arguments)
	}
	return c.Function.Name, args, false
}

type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role             string         `json:"role"`
		Content          jsontext.Value `json:"content"`
		Refusal          string         `json:"refusal"`
		ReasoningContent string         `json:"reasoning_content"`
		Reasoning        jsontext.Value `json:"reasoning"`
		ToolCalls        []chatCall     `json:"tool_calls"`
		ToolCallID       string         `json:"tool_call_id"`
	} `json:"messages"`
	Tools []struct {
		Type     string `json:"type"`
		Function *struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  jsontext.Value `json:"parameters"`
			Strict      *bool          `json:"strict"`
		} `json:"function"`
		Custom *struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Format      *struct {
				Grammar jsontext.Value `json:"grammar"`
			} `json:"format"`
		} `json:"custom"`
	} `json:"tools"`
	ToolChoice          jsontext.Value `json:"tool_choice"`
	ParallelToolCalls   *bool          `json:"parallel_tool_calls"`
	MaxTokens           int            `json:"max_tokens"`
	MaxCompletionTokens int            `json:"max_completion_tokens"`
	Temperature         *float64       `json:"temperature"`
	TopP                *float64       `json:"top_p"`
	TopK                *int           `json:"top_k"`
	FrequencyPenalty    *float64       `json:"frequency_penalty"`
	PresencePenalty     *float64       `json:"presence_penalty"`
	Seed                *int64         `json:"seed"`
	Stop                jsontext.Value `json:"stop"`
	ResponseFormat      *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name   string         `json:"name"`
			Schema jsontext.Value `json:"schema"`
			Strict *bool          `json:"strict"`
		} `json:"json_schema"`
	} `json:"response_format"`
	ReasoningEffort string `json:"reasoning_effort"`
	Reasoning       *struct {
		Effort    string `json:"effort"`
		MaxTokens int    `json:"max_tokens"`
	} `json:"reasoning"`
	Verbosity     string `json:"verbosity"`
	Stream        bool   `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Store      *bool                     `json:"store"`
	CacheKey   string                    `json:"prompt_cache_key"`
	User       string                    `json:"user"`
	N          int                       `json:"n"`
	Logprobs   bool                      `json:"logprobs"`
	Modalities []string                  `json:"modalities"`
	Rest       map[string]jsontext.Value `json:",embed"`
}

func (chatCodec) DecodeRequest(body []byte) (*Request, error) {
	var w chatRequest
	if err := unmarshal(body, &w); err != nil {
		return nil, badJSON(err)
	}
	r := &Request{
		Format: Chat, Model: w.Model, MaxTokens: max(w.MaxTokens, w.MaxCompletionTokens), Stream: w.Stream,
		Temperature: w.Temperature, TopP: w.TopP, TopK: w.TopK, Seed: w.Seed,
		FrequencyPenalty: w.FrequencyPenalty, PresencePenalty: w.PresencePenalty,
		ParallelTools: w.ParallelToolCalls, Verbosity: w.Verbosity, Store: w.Store, CacheKey: w.CacheKey, User: w.User,
	}
	r.WantUsage = w.StreamOptions != nil && w.StreamOptions.IncludeUsage
	r.Reasoning = Reasoning{Effort: w.ReasoningEffort, Off: w.ReasoningEffort == "none"}
	if x := w.Reasoning; x != nil {
		r.Reasoning = Reasoning{Effort: x.Effort, Budget: x.MaxTokens, Off: x.Effort == "none"}
	}
	r.Reasoning.Show = r.Reasoning.Wanted()

	var lost drops
	for k := range w.Rest {
		lost.add(k)
	}
	sort.Strings(lost)
	if w.N > 1 {
		r.Needs = append(r.Needs, "several choices (n)")
	}
	if w.Logprobs {
		r.Needs = append(r.Needs, "logprobs")
	}
	if slices.Contains(w.Modalities, "audio") {
		r.Needs = append(r.Needs, "audio output")
	}
	if !isNull(w.Stop) {
		if w.Stop.Kind() == '"' {
			r.Stop = make([]string, 1)
			_ = unmarshal(w.Stop, &r.Stop[0])
		} else if err := unmarshal(w.Stop, &r.Stop); err != nil {
			return nil, badJSON(err)
		}
	}
	if f := w.ResponseFormat; f != nil && f.Type != "text" {
		r.Output = &OutputSpec{}
		if f.JSONSchema != nil {
			*r.Output = OutputSpec{Name: f.JSONSchema.Name, Schema: f.JSONSchema.Schema, Strict: f.JSONSchema.Strict}
		}
	}

	for i, m := range w.Messages {
		content, err := decodeChatContent(m.Content, &lost)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case "system", "developer":
			if len(r.Turns) == 0 {
				if len(r.System) > 0 || m.Role == "developer" {
					r.loose("messages.system")
				}
				r.System = append(r.System, content...)
			} else {
				r.addTurn(System, content...)
			}
		case "user":
			r.addTurn(User, content...)
		case "assistant":
			var blocks []Block
			text, place := m.ReasoningContent, ""
			if text == "" && m.Reasoning.Kind() == '"' {
				_ = unmarshal(m.Reasoning, &text)
				place = "reasoning"
			}
			if text != "" {
				blocks = append(blocks, Block{Kind: KindThinking, Thinking: &Thinking{Text: text, Opaque: place}})
			}
			blocks = append(blocks, content...)
			if m.Refusal != "" {
				blocks = append(blocks, Block{Kind: KindRefusal, Text: m.Refusal})
			}
			for _, c := range m.ToolCalls {
				name, args, freeform := c.parts()
				if !freeform {
					args = ValidArgs(args)
				}
				blocks = append(blocks, Block{Kind: KindToolCall, Call: &ToolCall{ID: c.ID, Name: name, Args: args, Freeform: freeform}})
			}
			for k := range blocks {
				blocks[k].Message = i
			}
			r.addTurn(Assistant, blocks...)
		case "tool", "function":
			r.addTurn(User, Block{Kind: KindToolResult, Result: &ToolResult{ID: m.ToolCallID, Blocks: content}})
		default:
			return nil, badRequest("messages: role %q is not known", m.Role)
		}
	}
	for _, t := range w.Tools {
		switch {
		case t.Function != nil:
			f := t.Function
			r.Tools = append(r.Tools, Tool{Name: f.Name, Description: f.Description, Schema: f.Parameters, Strict: f.Strict})
		case t.Custom != nil:
			tool := Tool{Name: t.Custom.Name, Description: t.Custom.Description, Freeform: true}
			if t.Custom.Format != nil {
				tool.Grammar = t.Custom.Format.Grammar
			}
			r.Tools = append(r.Tools, tool)
		default:
			r.HostedTools = append(r.HostedTools, t.Type)
		}
	}
	if err := decodeOpenAIToolChoice(w.ToolChoice, r); err != nil {
		return nil, err
	}
	repairIDs(r.Turns)
	r.Unmapped = lost
	return r, nil
}

// decodeOpenAIToolChoice reads both OpenAI shapes: Chat nests the name.
func decodeOpenAIToolChoice(raw jsontext.Value, r *Request) error {
	if isNull(raw) {
		return nil
	}
	if raw.Kind() == '"' {
		return unmarshal(raw, &r.ToolChoice.Mode)
	}
	type named struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	var c struct {
		Type     string `json:"type"`
		Mode     string `json:"mode"`
		Function *named `json:"function"`
		Custom   *named `json:"custom"`
		named    `json:",embed"`
	}
	if err := unmarshal(raw, &c); err != nil {
		return badJSON(err)
	}
	n := c.named
	if c.Function != nil {
		n = *c.Function
	}
	if c.Custom != nil {
		n = *c.Custom
	}
	switch {
	case c.Type == "allowed_tools":
		r.ToolChoice.Mode = c.Mode
		r.Unmapped = append(r.Unmapped, "tool_choice.allowed_tools")
	case n.Name == "":
		r.ToolChoice = ToolChoice{Mode: "tool", Name: c.Type}
	default:
		r.ToolChoice = ToolChoice{Mode: "tool", Name: n.Name, Namespace: n.Namespace}
	}
	return nil
}

var audioTypes = map[string]string{"wav": "audio/wav", "mp3": "audio/mpeg", "flac": "audio/flac", "opus": "audio/opus", "pcm16": "audio/pcm"}

func audioFormat(mime string) string {
	for f, m := range audioTypes {
		if m == mime {
			return f
		}
	}
	return strings.TrimPrefix(mime, "audio/")
}

func mediaFromURL(url string) *Media {
	if mime, data, ok := dataURL(url); ok {
		return &Media{MIME: mime, Data: data}
	}
	return &Media{URL: url}
}

func decodeChatContent(raw jsontext.Value, lost *drops) ([]Block, error) {
	if isNull(raw) {
		return nil, nil
	}
	if raw.Kind() == '"' {
		var s string
		if err := unmarshal(raw, &s); err != nil {
			return nil, badJSON(err)
		}
		if s == "" {
			return nil, nil
		}
		return []Block{{Kind: KindText, Text: s}}, nil
	}
	var parts []struct {
		contentPart `json:",embed"`
		Refusal     string `json:"refusal"`
		ImageURL    *struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url"`
		InputAudio *struct {
			Data   string `json:"data"`
			Format string `json:"format"`
		} `json:"input_audio"`
		File *struct {
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
			FileID   string `json:"file_id"`
		} `json:"file"`
		Cache *msgCache `json:"cache_control"`
	}
	if err := unmarshal(raw, &parts); err != nil {
		return nil, badJSON(err)
	}
	var out []Block
	for _, p := range parts {
		b := Block{Cache: cacheHint(p.Cache)}
		switch {
		case p.Type == "text":
			b.Kind, b.Text = KindText, p.Text
		case p.Type == "refusal":
			b.Kind, b.Text = KindRefusal, p.Refusal
		case p.Type == "thinking":
			b.Kind, b.Thinking = KindThinking, &Thinking{Text: p.thought(), Opaque: inContent}
		case p.ImageURL != nil:
			b.Kind, b.Media = KindImage, mediaFromURL(p.ImageURL.URL)
			b.Media.Detail = p.ImageURL.Detail
		case p.InputAudio != nil:
			mime := audioTypes[p.InputAudio.Format]
			if mime == "" {
				mime = "audio/" + p.InputAudio.Format
			}
			b.Kind, b.Media = KindAudio, &Media{MIME: mime, Data: p.InputAudio.Data}
		case p.File != nil:
			b.Kind, b.Media = KindFile, mediaFromURL(p.File.FileData)
			b.Media.Name, b.Media.FileID = p.File.Filename, p.File.FileID
		default:
			lost.add("content." + p.Type)
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

func joinText(blocks []Block) string {
	var sb strings.Builder
	for _, b := range blocks {
		if (b.Kind == KindText || b.Kind == KindRefusal) && b.Text != "" {
			if sb.Len() > 0 && !b.Rest {
				sb.WriteString("\n\n")
			}
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

func (chatCodec) EncodeRequest(r *Request, o EncodeOptions) ([]byte, []string, error) {
	if err := needsOwnFormat(r); err != nil {
		return nil, nil, err
	}
	lost := drops(slices.Clone(r.Unmapped))
	body := obj{"model": o.Model}
	if r.Stream {
		body["stream"] = true
		if o.accepts("stream_options") {
			body["stream_options"] = obj{"include_usage": true}
		}
	}

	system := joinText(r.System)
	if out := r.Output; out != nil {
		switch {
		case out.Schema != nil && o.accepts("response_format.json_schema"):
			name := out.Name
			if name == "" {
				name = "reply"
			}
			js := obj{"name": name, "schema": out.Schema}
			if out.Strict == nil || *out.Strict {
				js["strict"] = true
			}
			body["response_format"] = obj{"type": "json_schema", "json_schema": js}
		case out.Schema != nil:
			return nil, nil, &Unsupported{"structured output"}
		case o.accepts("response_format.json_object"):
			body["response_format"] = obj{"type": "json_object"}
		default:
			system = strings.TrimSpace(system + "\n\n" + jsonOnlyHint)
			lost.add("response_format (asked for in the prompt instead)")
		}
	}

	messages := []obj{}
	if system != "" {
		messages = append(messages, obj{"role": "system", "content": system})
	}
	for _, t := range o.arrange(r) {
		var err error
		if messages, err = encodeChatTurn(messages, r, o, t, &lost); err != nil {
			return nil, nil, err
		}
	}
	if len(r.Turns) > 0 && r.Turns[len(r.Turns)-1].Role == Assistant && !o.accepts("prefill") {
		return nil, nil, &Unsupported{"continuing an unfinished assistant message"}
	}
	body["messages"] = messages
	for _, m := range messages {
		if m["role"] == "assistant" && m["reasoning_content"] == nil && r.lacksReasoning(o) {
			if m["reasoning_content"] = notKnown; !o.accepts("messages.notes") {
				body["thinking"] = obj{"type": "disabled"}
				lost.add(othersSteps)
				break
			}
		}
	}

	if len(r.Tools) > 0 {
		tools := make([]obj, 0, len(r.Tools))
		for i := range r.Tools {
			t := &r.Tools[i]
			fn := obj{"name": wireName(t.Namespace, t.Name)}
			if d := t.describe(); d != "" {
				fn["description"] = d
			}
			switch {
			case t.Freeform:
				fn["parameters"] = freeformSchema
			case isNull(t.Schema):
				fn["parameters"] = jsontext.Value(`{"type":"object","properties":{}}`)
			default:
				fn["parameters"] = t.Schema
			}
			if t.Strict != nil && *t.Strict {
				if o.accepts("tools.strict") {
					fn["strict"] = true
				} else {
					lost.add("tools.strict")
				}
			}
			tools = append(tools, obj{"type": "function", "function": fn})
		}
		body["tools"] = tools
		if r.ParallelTools != nil {
			setOrDrop(body, &lost, o, "parallel_tool_calls", *r.ParallelTools)
		}
	}
	for _, h := range r.HostedTools {
		lost.add("tools." + h)
	}
	switch c := r.ToolChoice; c.Mode {
	case "", "auto":
	case "none":
		if len(r.Tools) > 0 {
			body["tool_choice"] = "none"
		}
	default:
		if !o.accepts("tool_choice.forced") {
			return nil, nil, &Unsupported{"forcing a tool call"}
		}
		body["tool_choice"] = "required"
		if c.Mode == "tool" {
			name := wireName(c.Namespace, c.Name)
			if newToolNames(r.Tools)[name] == nil {
				return nil, nil, &Unsupported{"the hosted tool " + c.Name}
			}
			body["tool_choice"] = obj{"type": "function", "function": obj{"name": name}}
		}
	}

	if n := r.MaxTokens; n > 0 {
		if o.MaxOutput > 0 && n > o.MaxOutput {
			n = o.MaxOutput
			lost.add("max_tokens (lowered to this member's limit)")
		}
		if o.accepts("max_tokens") {
			body["max_tokens"] = n
		} else {
			body["max_completion_tokens"] = n
		}
	}
	encodeOpenAICommon(r, o, body, &lost)
	if len(r.Stop) > 0 {
		setOrDrop(body, &lost, o, "stop", r.Stop)
	}
	if r.FrequencyPenalty != nil {
		setOrDrop(body, &lost, o, "frequency_penalty", *r.FrequencyPenalty)
	}
	if r.PresencePenalty != nil {
		setOrDrop(body, &lost, o, "presence_penalty", *r.PresencePenalty)
	}
	if r.Seed != nil {
		setOrDrop(body, &lost, o, "seed", *r.Seed)
	}
	if r.TopK != nil {
		setOrDrop(body, &lost, o, "top_k", *r.TopK)
	}
	if r.Verbosity != "" {
		setOrDrop(body, &lost, o, "verbosity", r.Verbosity)
	}
	if level, ok := openAIEffort(r, o, "reasoning_effort", &lost); ok && body["thinking"] == nil {
		body["reasoning_effort"] = level
	}
	return marshal(body), lost, nil
}

// Some members want the reasoning of every step that led to a tool call. When
// another model took a step, they get a note instead. If they refuse that too,
// they have to answer without reasoning.
const (
	notKnown    = "(The reasoning behind this step is not available.)"
	othersSteps = "reasoning (another model took earlier steps)"
)

func (r *Request) lacksReasoning(o EncodeOptions) bool {
	return len(r.Tools) > 0 && !r.Reasoning.Off && !o.accepts("messages.no_reasoning")
}

// encodeOpenAICommon sets what Chat and Responses share.
func encodeOpenAICommon(r *Request, o EncodeOptions, body obj, lost *drops) {
	if r.Temperature != nil {
		setOrDrop(body, lost, o, "temperature", *r.Temperature)
	}
	if r.TopP != nil {
		setOrDrop(body, lost, o, "top_p", *r.TopP)
	}
	if r.CacheKey != "" && o.accepts("prompt_cache_key") {
		body["prompt_cache_key"] = r.CacheKey
	}
}

func openAIEffort(r *Request, o EncodeOptions, setting string, lost *drops) (string, bool) {
	th := r.Reasoning
	want := th.Effort
	if th.Off {
		want = "none"
	}
	if want == "" && th.Budget > 0 {
		want = "low"
		for _, l := range []string{"medium", "high", "xhigh"} {
			if th.Budget >= effortBudget[l] {
				want = l
			}
		}
	}
	if want == "" {
		return "", false
	}
	if !o.accepts(setting) {
		lost.add("reasoning effort")
		return "", false
	}
	level := want
	if want != "none" {
		level = nearestEffort(want, setting+".", o)
	} else if !o.accepts(setting + ".none") {
		level = nearestEffort("minimal", setting+".", o)
	}
	if level != want {
		lost.add("reasoning effort (nearest level used)")
	}
	return level, level != ""
}

func encodeChatTurn(messages []obj, r *Request, o EncodeOptions, t Turn, lost *drops) ([]obj, error) {
	switch t.Role {
	case System:
		return append(messages, obj{"role": "system", "content": joinText(t.Blocks)}), nil
	case Assistant:
		m := obj{"role": "assistant", "content": nil}
		text := joinText(t.Blocks)
		if text != "" {
			m["content"] = text
		}
		maps.Copy(m, o.thoughts(r, t.Blocks, lost))
		var calls []obj
		for _, b := range t.Blocks {
			if b.Kind == KindToolCall {
				args := ValidArgs(b.Call.Args)
				if b.Call.Freeform {
					args = freeformArgs(b.Call.Args)
				}
				calls = append(calls, obj{"id": o.wireID(b.Call.ID), "type": "function",
					"function": obj{"name": wireName(b.Call.Namespace, b.Call.Name), "arguments": args}})
			}
		}
		if len(calls) > 0 {
			m["tool_calls"] = calls
		}
		if text == "" && len(calls) == 0 {
			return messages, nil // only reasoning was left
		}
		return append(messages, m), nil
	}

	// Chat tool messages hold only text, so media in results follows them.
	var rest []Block
	answered := false
	for _, b := range t.Blocks {
		if b.Kind != KindToolResult {
			continue
		}
		text := joinText(b.Result.Blocks)
		if b.Result.IsError {
			text = strings.TrimSpace("[error] " + text)
		}
		id := o.wireID(b.Result.ID)
		answered = true
		for _, x := range b.Result.Blocks {
			if x.Media != nil {
				rest = append(rest, Block{Kind: KindText, Text: "Returned by tool call " + id + ":"}, x)
			}
		}
		messages = append(messages, obj{"role": "tool", "tool_call_id": id, "content": text})
	}
	for _, b := range t.Blocks {
		if b.Kind != KindToolResult {
			rest = append(rest, b)
		}
	}
	if len(rest) == 0 {
		return messages, nil
	}
	if answered && !o.accepts("messages.order") {
		messages = append(messages, obj{"role": "assistant", "content": between})
	}
	if !slices.ContainsFunc(rest, func(b Block) bool { return b.Media != nil }) {
		return append(messages, obj{"role": "user", "content": joinText(rest)}), nil
	}
	parts := []obj{}
	for _, b := range rest {
		m := b.Media
		if m != nil && m.FileID != "" && r.Format == Messages {
			return nil, &Unsupported{"a file uploaded to another provider"}
		}
		switch b.Kind {
		case KindText, KindRefusal:
			parts = append(parts, obj{"type": "text", "text": b.Text})
		case KindImage:
			if m.FileID != "" {
				return nil, &Unsupported{"an image given by file ID"}
			}
			img := obj{"url": m.dataURL()}
			if m.Detail != "" {
				img["detail"] = m.Detail
			}
			parts = append(parts, obj{"type": "image_url", "image_url": img})
		case KindAudio:
			parts = append(parts, obj{"type": "input_audio", "input_audio": obj{"data": m.Data, "format": audioFormat(m.MIME)}})
		case KindFile:
			switch {
			case m.FileID != "":
				parts = append(parts, obj{"type": "file", "file": obj{"file_id": m.FileID}})
			case m.Data == "":
				return nil, &Unsupported{"a file given by URL"}
			case strings.HasPrefix(m.MIME, "text/"):
				text, err := m.text()
				if err != nil {
					return nil, err
				}
				parts = append(parts, obj{"type": "text", "text": text})
			default:
				name := m.Name
				if name == "" {
					name = "file"
				}
				parts = append(parts, obj{"type": "file", "file": obj{"filename": name, "file_data": m.dataURL()}})
			}
		}
	}
	return append(messages, obj{"role": "user", "content": parts}), nil
}

// thoughts returns the fields of an assistant message that hold its reasoning.
// The content is one of them if some of it has to go there.
func (o EncodeOptions) thoughts(r *Request, blocks []Block, lost *drops) obj {
	out := obj{}
	var parts []obj
	var details reasoningDetail
	inline, listed := "", false
	add := func(field, text string) {
		so, _ := out[field].(string)
		out[field] = so + text
	}
	for _, b := range blocks {
		if b.Kind == KindText && b.Text != "" {
			parts = append(parts, obj{"type": "text", "text": b.Text})
		}
		if b.Kind != KindThinking {
			continue
		}
		text, token, _, ok := o.reasoning(r, Chat, b.Thinking)
		switch list, own := tokenJSON(token, '['); {
		case !ok:
			lost.reasoning(r, b.Thinking)
		case token == inContent:
			parts, listed = append(parts, thoughtPart(text)), true
		case token == inText:
			inline += thinkSection(text)
		case own:
			var items []jsontext.Value
			_ = unmarshal(list, &items)
			for _, item := range items {
				details.add(item)
			}
			out["reasoning_details"] = jsontext.Value(details.token())
		case token == "reasoning":
			add(token, text)
		case token == "" && o.Field != "":
			add(o.Field, text)
		default:
			add("reasoning_content", text)
		}
	}
	if listed {
		out["content"] = parts
	} else if inline != "" {
		out["content"] = inline + joinText(blocks)
	}
	return out
}

// PutReasoning adds the reasoning that the router put into a request to the
// body that the agent wrote, and leaves the rest of it as it is. It returns the
// names of settings that had to go.
func PutReasoning(body []byte, r *Request, o EncodeOptions) ([]byte, []string, error) {
	back := map[int][]Block{} // by message
	for _, t := range r.Turns {
		for _, b := range t.Blocks {
			if b.Kind == KindThinking && Sealed(b.Thinking.Opaque) {
				back[b.Message] = []Block{}
			}
		}
	}
	strict := r.lacksReasoning(o)
	if len(back) == 0 && !strict {
		return body, nil, nil
	}
	for _, t := range r.Turns {
		for _, b := range t.Blocks {
			if l, ok := back[b.Message]; ok && t.Role == Assistant {
				back[b.Message] = append(l, b)
			}
		}
	}
	var w struct {
		Messages []jsontext.Value `json:"messages"`
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, nil, err
	}
	var lost drops
	top, changed := map[string]any{}, false
	for i, raw := range w.Messages {
		if back[i] == nil && !strict {
			continue
		}
		var m map[string]jsontext.Value
		if err := unmarshal(raw, &m); err != nil {
			return nil, nil, err
		}
		if string(m["role"]) != `"assistant"` {
			continue
		}
		holds := func(k string, v any) bool { // the agent sent it itself
			var s string
			return k == "reasoning_details" && !isNull(m[k]) || m[k].Kind() == '"' && unmarshal(m[k], &s) == nil && s == v
		}
		set := o.thoughts(r, back[i], new(drops))
		for k, v := range set {
			if holds(k, v) {
				delete(set, k)
			}
		}
		if strict && set["reasoning_content"] == nil && (isNull(m["reasoning_content"]) || holds("reasoning_content", "")) {
			if !o.accepts("messages.notes") {
				top["thinking"] = obj{"type": "disabled"}
				lost.add(othersSteps)
			} else {
				set["reasoning_content"] = notKnown
			}
		}
		if len(set) == 0 {
			continue
		}
		var err error
		if w.Messages[i], err = EditTop(raw, set, nil); err != nil {
			return nil, nil, err
		}
		changed = true
	}
	if changed {
		top["messages"] = w.Messages
	}
	var drop []string
	if top["thinking"] != nil {
		drop = []string{"reasoning_effort", "reasoning"}
	}
	if len(top) == 0 {
		return body, nil, nil
	}
	body, err := EditTop(body, top, drop)
	return body, lost, err
}

type chatUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Details    *struct {
		Cached int `json:"cached_tokens"`
		Write  int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	OutDetails *struct {
		Reasoning int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	DeepSeekHit int `json:"prompt_cache_hit_tokens"`
}

func (w chatUsage) usage() Usage {
	u := Usage{Output: w.Completion, CacheRead: w.DeepSeekHit}
	if w.Details != nil {
		u.CacheRead, u.CacheWrite = max(u.CacheRead, w.Details.Cached), w.Details.Write
	}
	if w.OutDetails != nil {
		u.Reasoning = w.OutDetails.Reasoning
	}
	u.Input = max(0, w.Prompt-u.CacheRead-u.CacheWrite)
	return u
}

func chatUsageOut(u Usage) obj {
	return obj{
		"prompt_tokens": u.Prompt(), "completion_tokens": u.Output, "total_tokens": u.Prompt() + u.Output,
		"prompt_tokens_details":     obj{"cached_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite},
		"completion_tokens_details": obj{"reasoning_tokens": u.Reasoning},
	}
}

type chatChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          jsontext.Value   `json:"content"`
			Refusal          string           `json:"refusal"`
			ReasoningContent string           `json:"reasoning_content"`
			Reasoning        jsontext.Value   `json:"reasoning"`
			ReasoningDetails []jsontext.Value `json:"reasoning_details"`
			ToolCalls        []chatCall       `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string         `json:"finish_reason"`
		Error        jsontext.Value `json:"error"`
	} `json:"choices"`
	Usage *chatUsage     `json:"usage"`
	Error jsontext.Value `json:"error"`
}

type chatDecoder struct {
	started  bool
	next     int
	open     int // index of the open block, -1 if none
	kind     BlockKind
	call     int             // the member's index of the open tool call
	callID   string          // and its ID
	closed   map[int]bool    // the member's tool call indexes already finished
	details  reasoningDetail // OpenRouter's structured reasoning
	field    string          // which name the member uses for reasoning
	refused  bool
	hadCalls bool
	stop     *Stop
	done     bool
}

func (chatCodec) NewDecoder() StreamDecoder { return &chatDecoder{open: -1, closed: map[int]bool{}} }

func (d *chatDecoder) shut(out []Event) []Event {
	if d.open < 0 {
		return out
	}
	switch d.kind {
	case KindThinking:
		token := d.field
		if t := d.details.token(); t != "" {
			token = t
		}
		out = append(out, Event{Kind: EvSignature, Index: d.open, Delta: token})
	case KindToolCall:
		d.closed[d.call] = true
	}
	out = append(out, Event{Kind: EvBlockStop, Index: d.open})
	d.open = -1
	return out
}

func (d *chatDecoder) begin(out []Event, b Block) []Event {
	out = d.shut(out)
	d.open, d.kind = d.next, b.Kind
	d.next++
	return append(out, Event{Kind: EvBlockStart, Index: d.open, Block: &b})
}

func (d *chatDecoder) text(out []Event, kind BlockKind, s string) []Event {
	if s == "" {
		return out
	}
	if d.open < 0 || d.kind != kind {
		b := Block{Kind: kind}
		if kind == KindThinking {
			b.Thinking = &Thinking{}
			d.details = reasoningDetail{}
		}
		out = d.begin(out, b)
	}
	return append(out, Event{Kind: EvDelta, Index: d.open, Delta: s})
}

func (d *chatDecoder) Decode(s SSE) ([]Event, error) {
	if len(s.Data) == 0 {
		return []Event{{Kind: EvPing}}, nil
	}
	if string(s.Data) == "[DONE]" {
		return d.End(), nil
	}
	var c chatChunk
	if err := unmarshal(s.Data, &c); err != nil {
		return nil, err
	}
	if !isNull(c.Error) || s.Event == "error" {
		return []Event{{Kind: EvError, Err: Classify(Chat, 0, nil, s.Data)}}, nil
	}
	var out []Event
	if !d.started {
		d.started = true
		out = append(out, Event{Kind: EvStart, ID: c.ID, Model: c.Model})
	}
	for _, ch := range c.Choices {
		if !isNull(ch.Error) {
			return append(out, Event{Kind: EvError, Err: Classify(Chat, 0, nil, marshal(obj{"error": ch.Error}))}), nil
		}
		if ch.Index != 0 {
			out = append(out, Event{Kind: EvOther})
			continue
		}
		x := ch.Delta
		thinking := x.ReasoningContent
		if thinking != "" {
			d.field = "reasoning_content"
		} else if x.Reasoning.Kind() == '"' {
			_ = unmarshal(x.Reasoning, &thinking)
			if thinking != "" {
				d.field = "reasoning"
			}
		}
		out = d.text(out, KindThinking, thinking)
		for _, item := range x.ReasoningDetails {
			if d.open < 0 || d.kind != KindThinking { // such as Gemini's token for a tool call
				d.details = reasoningDetail{}
				out = d.begin(out, Block{Kind: KindThinking, Thinking: &Thinking{}})
			}
			d.details.add(item)
		}
		if x.Content.Kind() == '"' {
			var text string
			if err := unmarshal(x.Content, &text); err != nil {
				return nil, err
			}
			out = d.text(out, KindText, text)
		} else if x.Content.Kind() == '[' {
			var parts []contentPart
			if err := unmarshal(x.Content, &parts); err != nil {
				return nil, err
			}
			for _, p := range parts {
				if t := p.thought(); t != "" {
					d.field = inContent
					out = d.text(out, KindThinking, t)
				}
				out = d.text(out, KindText, p.Text)
			}
		}
		if x.Refusal != "" {
			d.refused = true
			out = d.text(out, KindRefusal, x.Refusal)
		}
		for _, tc := range x.ToolCalls {
			var err error
			if out, err = d.toolCall(out, tc); err != nil {
				return nil, err
			}
		}
		if ch.FinishReason != "" && d.stop == nil {
			out = d.shut(out)
			d.stop = d.reason(ch.FinishReason)
			if d.stop == nil {
				return append(out, Event{Kind: EvError, Err: &APIError{Class: Server, Status: 502, Type: "server_error",
					Message: "The member ended its reply with the reason \"" + ch.FinishReason + "\"."}}), nil
			}
		}
	}
	if c.Usage != nil {
		u := c.Usage.usage()
		out = append(out, Event{Kind: EvUsage, Usage: &u})
	}
	if len(out) == 0 {
		out = append(out, Event{Kind: EvPing})
	}
	return out, nil
}

func (d *chatDecoder) reason(finish string) *Stop {
	switch finish {
	case "length":
		return &Stop{Reason: StopLength}
	case "content_filter":
		return &Stop{Reason: StopRefusal}
	case "error", "abort":
		return nil
	}
	if d.refused {
		return &Stop{Reason: StopRefusal}
	}
	if finish == "tool_calls" || finish == "function_call" || d.hadCalls {
		return &Stop{Reason: StopTool}
	}
	return &Stop{Reason: StopEnd}
}

func (d *chatDecoder) toolCall(out []Event, tc chatCall) ([]Event, error) {
	name, args, freeform := tc.parts()
	idx := d.call
	if tc.Index != nil {
		idx = *tc.Index
	}
	inCall := d.open >= 0 && d.kind == KindToolCall
	// Some servers leave the index out, or send 0 for every call, so a new ID
	// with a name also starts a new call.
	fresh := !inCall || idx != d.call || (tc.ID != "" && tc.ID != d.callID && name != "")
	if fresh {
		if tc.Index != nil && d.closed[idx] && name == "" {
			return nil, badRequest("the member mixed the arguments of several tool calls")
		}
		if name == "" && args == "" && tc.ID == "" {
			return out, nil
		}
		if tc.Index == nil && d.hadCalls {
			idx = d.call + 1
		}
		out = d.begin(out, Block{Kind: KindToolCall, Call: &ToolCall{ID: tc.ID, Name: name, Freeform: freeform}})
		d.call, d.callID, d.hadCalls = idx, tc.ID, true
	}
	if args != "" {
		out = append(out, Event{Kind: EvDelta, Index: d.open, Delta: args})
	}
	return out, nil
}

// Over reports whether the reply is whole, though its last lines are missing.
func (d *chatDecoder) Over() bool { return d.stop != nil }

func (d *chatDecoder) End() []Event {
	if d.stop == nil || d.done {
		return nil
	}
	d.done = true
	return []Event{{Kind: EvStop, Stop: d.stop}}
}

// reasoningDetail joins OpenRouter's reasoning_details pieces so they can be
// sent back as they were.
type reasoningDetail struct{ items []map[string]jsontext.Value }

func (r *reasoningDetail) add(raw jsontext.Value) {
	var item map[string]jsontext.Value
	if unmarshal(raw, &item) != nil {
		return
	}
	if n := len(r.items); n > 0 {
		last := r.items[n-1]
		if string(last["type"]) == string(item["type"]) && string(last["index"]) == string(item["index"]) && len(item["index"]) > 0 {
			for k, v := range item {
				if k == "text" || k == "summary" || k == "data" {
					var a, b string
					if !isNull(last[k]) {
						_ = unmarshal(last[k], &a)
					}
					if !isNull(v) {
						_ = unmarshal(v, &b)
					}
					last[k] = marshal(a + b)
				} else if !isNull(v) {
					last[k] = v
				}
			}
			return
		}
	}
	r.items = append(r.items, item)
}

func (r *reasoningDetail) token() string {
	if len(r.items) == 0 {
		return ""
	}
	return string(marshal(r.items))
}

type chatEncoder struct {
	meta  ReplyMeta
	usage Usage
	kinds map[int]BlockKind
	calls int
	held  []byte // the newest piece of the open tool call
	begun bool   // an earlier piece of it was sent
	seen  map[int]int
	free  map[int]bool
}

func (chatCodec) NewEncoder(m ReplyMeta) StreamEncoder {
	return &chatEncoder{meta: m, kinds: map[int]BlockKind{}, seen: map[int]int{}, free: map[int]bool{}}
}

func (x *chatEncoder) chunk(delta obj, finish any) []byte {
	return AppendSSE(nil, "", marshal(obj{
		"id": x.meta.ID, "object": "chat.completion.chunk", "created": x.meta.Created, "model": x.meta.Model,
		"choices": []obj{{"index": 0, "delta": delta, "finish_reason": finish}},
	}))
}

// Encode holds back the newest piece of a tool call until something follows it.
// If a refusal follows, that piece is never sent, so agents that ignore the
// finish reason are left with a call they cannot run.
func (x *chatEncoder) Encode(e Event) []byte {
	switch e.Kind {
	case EvPing, EvOther:
		return []byte(": keep-alive\n\n")
	case EvStart:
		return x.chunk(obj{"role": "assistant", "content": ""}, nil)
	case EvBlockStart:
		x.kinds[e.Index] = e.Block.Kind
		if c := e.Block.Call; c != nil {
			out := x.release()
			x.seen[e.Index] = x.calls
			x.free[e.Index] = c.Freeform
			call := obj{"index": x.calls, "id": c.ID, "type": "function", "function": obj{"name": c.Name, "arguments": ""}}
			if c.Freeform {
				call = obj{"index": x.calls, "id": c.ID, "type": "custom", "custom": obj{"name": c.Name, "input": ""}}
			}
			x.calls++
			x.held, x.begun = x.chunk(obj{"tool_calls": []obj{call}}, nil), false
			return out
		}
	case EvDelta:
		switch x.kinds[e.Index] {
		case KindThinking:
			return x.chunk(obj{"reasoning_content": e.Delta}, nil)
		case KindRefusal:
			return x.chunk(obj{"refusal": e.Delta}, nil)
		case KindToolCall:
			piece := obj{"index": x.seen[e.Index], "function": obj{"arguments": e.Delta}}
			if x.free[e.Index] {
				piece = obj{"index": x.seen[e.Index], "custom": obj{"input": e.Delta}}
			}
			next := x.chunk(obj{"tool_calls": []obj{piece}}, nil)
			if !x.begun { // keep the start together with the first piece
				x.held, x.begun = append(x.held, next...), true
				return nil
			}
			out := x.held
			x.held = next
			return out
		}
		return append(x.release(), x.chunk(obj{"content": e.Delta}, nil)...)
	case EvUsage:
		x.usage = *e.Usage
	case EvStop:
		var out []byte
		if e.Stop.Reason != StopRefusal {
			out = x.release()
		}
		out = append(out, x.chunk(obj{}, chatFinish(*e.Stop, x.calls > 0))...)
		if x.meta.Request == nil || x.meta.Request.WantUsage {
			out = AppendSSE(out, "", marshal(obj{
				"id": x.meta.ID, "object": "chat.completion.chunk", "created": x.meta.Created, "model": x.meta.Model,
				"choices": []obj{}, "usage": chatUsageOut(x.usage),
			}))
		}
		return append(out, "data: [DONE]\n\n"...)
	case EvError:
		return chatCodec{}.EncodeStreamError(e.Err, x.meta, 0)
	}
	return nil
}

func (x *chatEncoder) release() []byte {
	out := x.held
	x.held = nil
	return out
}

func chatFinish(s Stop, calls bool) string {
	switch s.Reason {
	case StopRefusal:
		return "content_filter"
	case StopLength, StopContext:
		return "length"
	case StopTool:
		if calls {
			return "tool_calls"
		}
	}
	return "stop"
}

func (chatCodec) EncodeResponse(r *Response, m ReplyMeta) []byte {
	msg := obj{"role": "assistant", "content": nil, "refusal": nil}
	refused := r.Stop.Reason == StopRefusal
	var text, thinking, refusal strings.Builder
	calls := []obj{}
	for _, b := range r.Blocks {
		switch b.Kind {
		case KindText:
			text.WriteString(b.Text)
		case KindThinking:
			thinking.WriteString(b.Thinking.Text)
		case KindRefusal:
			refusal.WriteString(b.Text)
		case KindToolCall:
			c := b.Call
			switch {
			case refused: // calls before a refusal must not run
			case c.Freeform:
				calls = append(calls, obj{"id": c.ID, "type": "custom", "custom": obj{"name": c.Name, "input": c.Args}})
			default:
				calls = append(calls, obj{"id": c.ID, "type": "function", "function": obj{"name": c.Name, "arguments": ValidArgs(c.Args)}})
			}
		}
	}
	if text.Len() > 0 {
		msg["content"] = text.String()
	}
	if thinking.Len() > 0 {
		msg["reasoning_content"] = thinking.String()
	}
	if refusal.Len() > 0 {
		msg["refusal"] = refusal.String()
	} else if refused {
		msg["refusal"] = r.Stop.refusalText()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	return marshal(obj{
		"id": m.ID, "object": "chat.completion", "created": m.Created, "model": m.Model,
		"choices": []obj{{"index": 0, "message": msg, "finish_reason": chatFinish(r.Stop, len(calls) > 0), "logprobs": nil}},
		"usage":   chatUsageOut(r.Usage),
	})
}

func (s Stop) refusalText() string {
	if s.Explanation != "" {
		return s.Explanation
	}
	return "The model provider declined this request."
}

func openAIErrorOut(e *APIError) obj {
	kind, code := "server_error", any(nil)
	switch e.Class {
	case RateLimit, Limited:
		kind, code = "rate_limit_error", "rate_limit_exceeded"
	case Overloaded, Resting:
		kind, code = "server_error", "server_is_overloaded"
	case Denied:
		kind, code = "authentication_error", "invalid_api_key"
	case TooLong:
		kind, code = "invalid_request_error", "context_length_exceeded"
	case BadRequest, Policy, NotFound, BadReasoning, Loop:
		kind = "invalid_request_error"
		if e.Code != "" {
			code = e.Code
		}
	}
	if e.Code == OutcomeUnknown {
		code = e.Code
	}
	return obj{"message": e.Message, "type": kind, "param": nil, "code": code}
}

func (chatCodec) EncodeError(e *APIError) []byte {
	return marshal(obj{"error": openAIErrorOut(e)})
}

func (c chatCodec) EncodeStreamError(e *APIError, _ ReplyMeta, _ int) []byte {
	return AppendSSE(nil, "", c.EncodeError(e))
}

// chatAggregator rebuilds a chat completion from its chunks.
type chatAggregator struct {
	top     map[string]jsontext.Value
	choices map[int]*chatAggChoice
	usage   jsontext.Value
}

type chatAggChoice struct {
	rest     map[string]jsontext.Value
	message  map[string]jsontext.Value
	text     map[string]*strings.Builder
	calls    []map[string]jsontext.Value
	args     []*strings.Builder
	inputs   []*strings.Builder
	details  reasoningDetail
	logprobs map[string][]jsontext.Value
}

func (chatCodec) NewAggregator() Aggregator {
	return &chatAggregator{choices: map[int]*chatAggChoice{}}
}

func (a *chatAggregator) Add(s SSE) error {
	if len(s.Data) == 0 || string(s.Data) == "[DONE]" {
		return nil
	}
	var top map[string]jsontext.Value
	if err := unmarshal(s.Data, &top); err != nil {
		return err
	}
	var choices []map[string]jsontext.Value
	if raw := top["choices"]; !isNull(raw) {
		if err := unmarshal(raw, &choices); err != nil {
			return err
		}
	}
	if u := top["usage"]; !isNull(u) {
		a.usage = u
	}
	delete(top, "choices")
	delete(top, "usage")
	if a.top == nil {
		a.top = top
	}
	for _, c := range choices {
		if err := a.choice(c); err != nil {
			return err
		}
	}
	return nil
}

func (a *chatAggregator) choice(c map[string]jsontext.Value) error {
	var idx int
	if raw := c["index"]; !isNull(raw) {
		if err := unmarshal(raw, &idx); err != nil {
			return err
		}
	}
	x := a.choices[idx]
	if x == nil {
		x = &chatAggChoice{rest: map[string]jsontext.Value{}, message: map[string]jsontext.Value{},
			text: map[string]*strings.Builder{}, logprobs: map[string][]jsontext.Value{}}
		a.choices[idx] = x
	}
	var delta map[string]jsontext.Value
	if raw := c["delta"]; !isNull(raw) {
		if err := unmarshal(raw, &delta); err != nil {
			return err
		}
	}
	if raw := c["logprobs"]; !isNull(raw) {
		var lp map[string]jsontext.Value
		if err := unmarshal(raw, &lp); err != nil {
			return err
		}
		for k, v := range lp {
			var items []jsontext.Value
			if v.Kind() == '[' && unmarshal(v, &items) == nil {
				x.logprobs[k] = append(x.logprobs[k], items...)
			}
		}
	}
	for k, v := range c {
		if k != "delta" && k != "logprobs" && (!isNull(v) || x.rest[k] == nil) {
			x.rest[k] = v
		}
	}
	for k, v := range delta {
		switch {
		case k == "tool_calls":
			var calls []chatCall
			var raws []map[string]jsontext.Value
			if err := unmarshal(v, &calls); err != nil {
				return err
			}
			if err := unmarshal(v, &raws); err != nil {
				return err
			}
			for i, tc := range calls {
				x.addCall(tc, raws[i])
			}
		case k == "reasoning_details" && v.Kind() == '[':
			var items []jsontext.Value
			if err := unmarshal(v, &items); err != nil {
				return err
			}
			for _, item := range items {
				x.details.add(item)
			}
		case v.Kind() == '"' && (k == "content" || k == "refusal" || k == "reasoning" || k == "reasoning_content"):
			var s string
			if err := unmarshal(v, &s); err != nil {
				return err
			}
			if x.text[k] == nil {
				x.text[k] = &strings.Builder{}
			}
			x.text[k].WriteString(s)
		case !isNull(v) || x.message[k] == nil:
			x.message[k] = v
		}
	}
	return nil
}

func (x *chatAggChoice) addCall(tc chatCall, raw map[string]jsontext.Value) {
	name, args, freeform := tc.parts()
	at := len(x.calls) - 1
	if tc.Index != nil {
		at = *tc.Index
	}
	if at < 0 || at >= len(x.calls) || (tc.ID != "" && name != "" && string(x.calls[at]["id"]) != string(marshal(tc.ID))) {
		delete(raw, "index")
		x.calls = append(x.calls, raw)
		x.args = append(x.args, &strings.Builder{})
		x.inputs = append(x.inputs, &strings.Builder{})
		at = len(x.calls) - 1
	}
	if freeform {
		x.inputs[at].WriteString(args)
	} else {
		x.args[at].WriteString(args)
	}
}

func (a *chatAggregator) Result() ([]byte, error) {
	if a.top == nil {
		return nil, badRequest("the member's reply was empty")
	}
	order := make([]int, 0, len(a.choices))
	for i := range a.choices {
		order = append(order, i)
	}
	sort.Ints(order)
	out := []any{}
	for _, i := range order {
		x := a.choices[i]
		if x.message["content"] == nil {
			x.message["content"] = jsontext.Value("null")
		}
		for k, sb := range x.text {
			if sb.Len() > 0 {
				x.message[k] = marshal(sb.String())
			}
		}
		if t := x.details.token(); t != "" {
			x.message["reasoning_details"] = jsontext.Value(t)
		}
		for j, call := range x.calls {
			for _, part := range []struct {
				key, field string
				text       *strings.Builder
			}{{"function", "arguments", x.args[j]}, {"custom", "input", x.inputs[j]}} {
				if isNull(call[part.key]) {
					continue
				}
				var inner map[string]jsontext.Value
				if err := unmarshal(call[part.key], &inner); err != nil {
					return nil, err
				}
				inner[part.field] = marshal(part.text.String())
				if part.key == "function" {
					inner[part.field] = marshal(ValidArgs(part.text.String()))
				}
				call[part.key] = marshal(inner)
			}
		}
		if len(x.calls) > 0 {
			x.message["tool_calls"] = marshal(x.calls)
		}
		choice := obj{"message": x.message, "logprobs": nil}
		if len(x.logprobs) > 0 {
			choice["logprobs"] = x.logprobs
		}
		for k, v := range x.rest {
			choice[k] = v
		}
		out = append(out, choice)
	}
	a.top["object"] = jsontext.Value(`"chat.completion"`)
	a.top["choices"] = marshal(out)
	if !isNull(a.usage) {
		a.top["usage"] = a.usage
	}
	return marshal(a.top), nil
}

func (chatCodec) StripReasoning(body []byte, keep func(string) bool) ([]byte, error) {
	var w struct {
		Messages []map[string]jsontext.Value `json:"messages"`
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, err
	}
	if keep("") {
		return body, nil
	}
	found := false
	for _, m := range w.Messages {
		for _, k := range []string{"reasoning_details", "reasoning_content", "reasoning"} {
			if _, ok := m[k]; ok {
				delete(m, k)
				found = true
			}
		}
	}
	if !found {
		return body, nil
	}
	return EditTop(body, map[string]any{"messages": w.Messages}, nil)
}
