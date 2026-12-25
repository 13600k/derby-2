package dialect

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"slices"
	"sort"
	"strings"
)

// messagesCodec speaks the Anthropic Messages API.
type messagesCodec struct{}

func (messagesCodec) Format() Format { return Messages }

type msgCache struct {
	TTL string `json:"ttl"`
}

type msgRequest struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	System    jsontext.Value `json:"system"`
	Messages  []struct {
		Role    Role           `json:"role"`
		Content jsontext.Value `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Type         string         `json:"type"`
		Name         string         `json:"name"`
		Description  string         `json:"description"`
		InputSchema  jsontext.Value `json:"input_schema"`
		Strict       *bool          `json:"strict"`
		CacheControl *msgCache      `json:"cache_control"`
	} `json:"tools"`
	ToolChoice *struct {
		Type            string `json:"type"`
		Name            string `json:"name"`
		DisableParallel *bool  `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Temperature   *float64 `json:"temperature"`
	TopP          *float64 `json:"top_p"`
	TopK          *int     `json:"top_k"`
	StopSequences []string `json:"stop_sequences"`
	Stream        bool     `json:"stream"`
	Thinking      *struct {
		Type    string `json:"type"`
		Budget  int    `json:"budget_tokens"`
		Display string `json:"display"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string `json:"effort"`
		Format *struct {
			Type   string         `json:"type"`
			Schema jsontext.Value `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
	Metadata *struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	CacheControl jsontext.Value            `json:"cache_control"`
	Rest         map[string]jsontext.Value `json:",embed"`
}

func (messagesCodec) DecodeRequest(body []byte) (*Request, error) {
	var w msgRequest
	if err := unmarshal(body, &w); err != nil {
		return nil, badJSON(err)
	}
	r := &Request{
		Format: Messages, Model: w.Model, MaxTokens: w.MaxTokens, Stream: w.Stream,
		Temperature: w.Temperature, TopP: w.TopP, TopK: w.TopK, Stop: w.StopSequences,
	}
	var lost drops
	for k := range w.Rest {
		lost.add(k)
	}
	sort.Strings(lost)

	var err error
	if r.System, err = decodeMsgContent(w.System, &lost); err != nil {
		return nil, badJSON(err)
	}
	for _, m := range w.Messages {
		if m.Role != User && m.Role != Assistant && m.Role != System {
			return nil, badRequest("messages: role %q is not user, assistant or system", m.Role)
		}
		blocks, err := decodeMsgContent(m.Content, &lost)
		if err != nil {
			return nil, badJSON(err)
		}
		r.addTurn(m.Role, blocks...)
	}
	for _, t := range w.Tools {
		if t.Type != "" && t.Type != "custom" {
			r.HostedTools = append(r.HostedTools, t.Type)
			continue
		}
		tool := Tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema, Strict: t.Strict}
		if t.CacheControl != nil {
			tool.Cache = &CacheHint{TTL: t.CacheControl.TTL}
		}
		r.Tools = append(r.Tools, tool)
	}
	if c := w.ToolChoice; c != nil {
		switch c.Type {
		case "any":
			r.ToolChoice.Mode = "required"
		default:
			r.ToolChoice = ToolChoice{Mode: c.Type, Name: c.Name}
		}
		if c.DisableParallel != nil {
			r.ParallelTools = ptr(!*c.DisableParallel)
		}
	}
	if t := w.Thinking; t != nil {
		r.Reasoning.Off = t.Type == "disabled"
		r.Reasoning.Budget = t.Budget
		r.Reasoning.Show = t.Display == "summarized"
		r.Reasoning.Auto = t.Type == "adaptive"
	}
	if c := w.OutputConfig; c != nil {
		r.Reasoning.Effort = c.Effort
		if c.Format != nil {
			r.Output = &OutputSpec{Schema: c.Format.Schema}
		}
	}
	if w.Metadata != nil {
		r.User = w.Metadata.UserID
	}
	repairIDs(r.Turns)
	r.Unmapped = lost
	return r, nil
}

func cacheHint(c *msgCache) *CacheHint {
	if c == nil {
		return nil
	}
	return &CacheHint{TTL: c.TTL}
}

func decodeMsgContent(raw jsontext.Value, lost *drops) ([]Block, error) {
	if isNull(raw) {
		return nil, nil
	}
	if raw.Kind() == '"' {
		var s string
		if err := unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []Block{{Kind: KindText, Text: s}}, nil
	}
	var items []jsontext.Value
	if err := unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]Block, 0, len(items))
	for _, item := range items {
		b, ok, err := decodeMsgBlock(item, lost)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, b)
		}
	}
	return out, nil
}

func decodeMsgBlock(raw jsontext.Value, lost *drops) (Block, bool, error) {
	var head struct {
		Type  string    `json:"type"`
		Cache *msgCache `json:"cache_control"`
	}
	if err := unmarshal(raw, &head); err != nil {
		return Block{}, false, err
	}
	b := Block{Cache: cacheHint(head.Cache)}
	switch head.Type {
	case "text":
		var v struct {
			Text string `json:"text"`
		}
		err := unmarshal(raw, &v)
		b.Kind, b.Text = KindText, v.Text
		return b, true, err
	case "thinking", "redacted_thinking":
		var v struct {
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			Data      string `json:"data"`
		}
		err := unmarshal(raw, &v)
		b.Kind = KindThinking
		b.Thinking = &Thinking{Text: v.Thinking, Opaque: v.Signature + v.Data, Redacted: head.Type != "thinking"}
		return b, true, err
	case "tool_use":
		var v struct {
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input jsontext.Value `json:"input"`
		}
		err := unmarshal(raw, &v)
		b.Kind = KindToolCall
		b.Call = &ToolCall{ID: v.ID, Name: v.Name, Args: compact(v.Input)}
		if isNull(v.Input) {
			b.Call.Args = "{}"
		}
		return b, true, err
	case "tool_result":
		var v struct {
			ID      string         `json:"tool_use_id"`
			Content jsontext.Value `json:"content"`
			IsError bool           `json:"is_error"`
		}
		if err := unmarshal(raw, &v); err != nil {
			return b, false, err
		}
		blocks, err := decodeMsgContent(v.Content, lost)
		b.Kind = KindToolResult
		b.Result = &ToolResult{ID: v.ID, Blocks: blocks, IsError: v.IsError}
		return b, true, err
	case "image", "document":
		var v struct {
			Title  string `json:"title"`
			Source struct {
				Type      string         `json:"type"`
				MediaType string         `json:"media_type"`
				Data      string         `json:"data"`
				URL       string         `json:"url"`
				FileID    string         `json:"file_id"`
				Content   jsontext.Value `json:"content"`
			} `json:"source"`
		}
		if err := unmarshal(raw, &v); err != nil {
			return b, false, err
		}
		b.Kind = KindImage
		if head.Type == "document" {
			b.Kind = KindFile
		}
		s := v.Source
		if s.Type == "content" {
			parts, err := decodeMsgContent(s.Content, lost)
			b.Kind, b.Text = KindText, strings.TrimSpace(v.Title+"\n"+PlainText(parts))
			return b, true, err
		}
		b.Media = &Media{MIME: s.MediaType, Data: s.Data, URL: s.URL, FileID: s.FileID, Name: v.Title}
		if s.Type == "text" {
			b.Media.Data = base64.StdEncoding.EncodeToString([]byte(s.Data))
		}
		return b, true, nil
	case "search_result":
		var v struct {
			Source  string         `json:"source"`
			Title   string         `json:"title"`
			Content jsontext.Value `json:"content"`
		}
		if err := unmarshal(raw, &v); err != nil {
			return b, false, err
		}
		parts, err := decodeMsgContent(v.Content, lost)
		b.Kind, b.Text = KindText, v.Title+"\n"+v.Source+"\n"+PlainText(parts)
		return b, true, err
	}
	lost.add("content." + head.Type)
	return b, false, nil
}

func msgCacheControl(c *CacheHint) obj {
	out := obj{"type": "ephemeral"}
	if c.TTL != "" {
		out["ttl"] = c.TTL
	}
	return out
}

const defaultMaxOutput = 8192

func (messagesCodec) EncodeRequest(r *Request, o EncodeOptions) ([]byte, []string, error) {
	if err := needsOwnFormat(r); err != nil {
		return nil, nil, err
	}
	lost := drops(slices.Clone(r.Unmapped))
	body := obj{"model": o.Model}
	if r.Stream {
		body["stream"] = true
	}
	hints := false

	system, err := encodeMsgBlocks(r, o, r.System, &lost, &hints)
	if err != nil {
		return nil, nil, err
	}
	messages := []obj{}
	add := func(role Role, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(messages); n > 0 && messages[n-1]["role"] == role {
			messages[n-1]["content"] = append(messages[n-1]["content"].([]any), blocks...)
			return
		}
		messages = append(messages, obj{"role": role, "content": blocks})
	}
	for _, t := range o.arrange(r) {
		blocks, err := encodeMsgBlocks(r, o, resultsFirst(t.Blocks), &lost, &hints)
		if err != nil {
			return nil, nil, err
		}
		n := 0
		for _, b := range t.Blocks {
			if b.Kind == KindToolResult {
				n++
			}
		}
		if n > 0 && len(blocks) > n && !o.accepts("messages.order") {
			add(t.Role, blocks[:n:n])
			add(Assistant, []any{obj{"type": "text", "text": between}})
			blocks = blocks[n:]
		}
		add(t.Role, blocks)
	}
	if n := len(messages); n > 0 && messages[n-1]["role"] == Assistant && !o.accepts("prefill") {
		return nil, nil, &Unsupported{"continuing an unfinished assistant message"}
	}

	if out := r.Output; out != nil {
		if out.Schema == nil {
			system = append(system, obj{"type": "text", "text": jsonOnlyHint})
			lost.add("response_format (asked for in the prompt instead)")
		} else if !o.accepts("output_config.format") {
			return nil, nil, &Unsupported{"structured output"}
		}
	}

	names := newToolNames(r.Tools)
	if len(r.Tools) > 0 {
		tools := make([]obj, 0, len(r.Tools))
		for i := range r.Tools {
			t := &r.Tools[i]
			schema := t.Schema
			if t.Freeform {
				schema = freeformSchema
			}
			if isNull(schema) {
				schema = jsontext.Value(`{"type":"object","properties":{}}`)
			}
			tool := obj{"name": wireName(t.Namespace, t.Name), "input_schema": schema}
			if d := t.describe(); d != "" {
				tool["description"] = d
			}
			if t.Strict != nil && *t.Strict {
				if o.accepts("tools.strict") {
					tool["strict"] = true
				} else {
					lost.add("tools.strict")
				}
			}
			if t.Cache != nil {
				hints = true
				tool["cache_control"] = msgCacheControl(t.Cache)
			}
			tools = append(tools, tool)
		}
		body["tools"] = tools
	}
	if len(r.HostedTools) > 0 {
		o.accepts("tools.hosted")
	}
	for _, h := range r.HostedTools {
		lost.add("tools." + h)
	}
	if err := encodeMsgToolChoice(r, o, names, body); err != nil {
		return nil, nil, err
	}

	if len(system) > 0 {
		body["system"] = system
	}
	body["messages"] = messages

	limit := o.MaxOutput
	body["max_tokens"] = r.MaxTokens
	switch {
	case r.MaxTokens == 0 && limit > 0:
		body["max_tokens"] = limit
	case r.MaxTokens == 0:
		body["max_tokens"] = defaultMaxOutput
	case limit > 0 && r.MaxTokens > limit:
		body["max_tokens"] = limit
		lost.add("max_tokens (lowered to this member's limit)")
	}

	config := obj{}
	encodeMsgThinking(r, o, body, config, &lost)
	if r.Output != nil && r.Output.Schema != nil {
		config["format"] = obj{"type": "json_schema", "schema": r.Output.Schema}
	}
	if len(config) > 0 {
		body["output_config"] = config
	}

	if r.Temperature != nil {
		setOrDrop(body, &lost, o, "temperature", *r.Temperature)
	}
	if r.TopP != nil {
		if body["temperature"] != nil && !o.accepts("temperature+top_p") {
			lost.add("top_p")
		} else {
			setOrDrop(body, &lost, o, "top_p", *r.TopP)
		}
	}
	if r.TopK != nil {
		setOrDrop(body, &lost, o, "top_k", *r.TopK)
	}
	if len(r.Stop) > 0 {
		setOrDrop(body, &lost, o, "stop_sequences", r.Stop)
	}
	dropUnsupported(&lost, map[string]bool{
		"frequency_penalty": r.FrequencyPenalty != nil, "presence_penalty": r.PresencePenalty != nil,
		"seed": r.Seed != nil, "verbosity": r.Verbosity != "",
	})
	if !hints && o.accepts("cache_control") {
		body["cache_control"] = obj{"type": "ephemeral"}
	}
	return marshal(body), lost, nil
}

func setOrDrop(body obj, lost *drops, o EncodeOptions, name string, v any) {
	if o.accepts(name) {
		body[name] = v
	} else {
		lost.add(name)
	}
}

// dropUnsupported records the settings that are set, in a fixed order.
func dropUnsupported(lost *drops, set map[string]bool) {
	names := make([]string, 0, len(set))
	for k, on := range set {
		if on {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		lost.add(n)
	}
}

func encodeMsgToolChoice(r *Request, o EncodeOptions, names toolNames, body obj) error {
	choice := obj{}
	switch r.ToolChoice.Mode {
	case "none":
		choice["type"] = "none"
	case "required", "tool":
		if !o.accepts("tool_choice.forced") {
			return &Unsupported{"forcing a tool call"}
		}
		choice["type"] = "any"
		if r.ToolChoice.Mode == "tool" {
			name := wireName(r.ToolChoice.Namespace, r.ToolChoice.Name)
			if names[name] == nil {
				return &Unsupported{"the hosted tool " + r.ToolChoice.Name}
			}
			choice["type"], choice["name"] = "tool", name
		}
	}
	if len(r.Tools) == 0 {
		return nil
	}
	if r.ParallelTools != nil && !*r.ParallelTools && choice["type"] != "none" {
		if choice["type"] == nil {
			choice["type"] = "auto"
		}
		choice["disable_parallel_tool_use"] = true
	}
	if len(choice) > 0 {
		body["tool_choice"] = choice
	}
	return nil
}

var effortBudget = map[string]int{"minimal": 1024, "low": 2048, "medium": 8192, "high": 16384, "xhigh": 32768, "max": 49152}

// nearestEffort finds the closest level the member takes, preferring a lower one.
func nearestEffort(want, prefix string, o EncodeOptions) string {
	levels := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	at := slices.Index(levels, want)
	if at < 0 {
		return ""
	}
	for i := at; i >= 0; i-- {
		if o.accepts(prefix + levels[i]) {
			return levels[i]
		}
	}
	for i := at + 1; i < len(levels); i++ {
		if o.accepts(prefix + levels[i]) {
			return levels[i]
		}
	}
	return ""
}

func encodeMsgThinking(r *Request, o EncodeOptions, body, config obj, lost *drops) {
	th := r.Reasoning
	if th.Effort == "none" || th.Off {
		if o.accepts("thinking.disabled") {
			body["thinking"] = obj{"type": "disabled"}
		} else {
			lost.add("reasoning (this model cannot turn it off)")
		}
		return
	}
	if !th.Wanted() {
		return
	}
	if th.Effort != "" {
		// The Messages API has no "minimal", so it becomes "low".
		level := nearestEffort(th.Effort, "output_config.effort.", EncodeOptions{Accepts: func(s string) bool {
			return s != "output_config.effort.minimal" && o.accepts(s) && o.accepts("output_config.effort")
		}})
		if level != "" {
			config["effort"] = level
		}
		if level != th.Effort {
			lost.add("reasoning effort (nearest level used)")
		}
	}
	display := func(t obj) obj {
		if th.Show && o.accepts("thinking.display") {
			t["display"] = "summarized"
		}
		return t
	}
	switch {
	case o.accepts("thinking.adaptive"):
		body["thinking"] = display(obj{"type": "adaptive"})
	case o.accepts("thinking.enabled"):
		budget := th.Budget
		if budget == 0 {
			budget = effortBudget[th.Effort]
		}
		if budget == 0 {
			budget = effortBudget["medium"]
		}
		if limit := body["max_tokens"].(int); budget >= limit {
			budget = limit / 2
		}
		if budget < 1024 {
			lost.add("reasoning (max_tokens is too small for it)")
			return
		}
		body["thinking"] = display(obj{"type": "enabled", "budget_tokens": budget})
	default:
		lost.add("reasoning")
	}
}

func encodeMsgBlocks(r *Request, o EncodeOptions, blocks []Block, lost *drops, hints *bool) ([]any, error) {
	out := []any{}
	for _, b := range blocks {
		var w obj
		switch b.Kind {
		case KindText, KindRefusal:
			if strings.TrimSpace(b.Text) == "" {
				continue // the API refuses empty text
			}
			w = obj{"type": "text", "text": b.Text}
		case KindThinking:
			text, token, redacted, ok := o.reasoning(r, Messages, b.Thinking)
			if !ok || token == "" && !o.reads(o.Origin) { // only servers that take plain reasoning can do without a signature
				lost.reasoning(r, b.Thinking)
				continue
			}
			if token == inText {
				w = obj{"type": "text", "text": thinkSection(text)}
			} else if redacted {
				w = obj{"type": "redacted_thinking", "data": token}
			} else {
				w = obj{"type": "thinking", "thinking": text, "signature": token}
			}
			out = append(out, w)
			continue // caching hints are not allowed here
		case KindToolCall:
			args := b.Call.Args
			if b.Call.Freeform {
				args = freeformArgs(args)
			}
			w = obj{"type": "tool_use", "id": o.wireID(b.Call.ID), "name": wireName(b.Call.Namespace, b.Call.Name), "input": argsObject(args)}
		case KindToolResult:
			w = obj{"type": "tool_result", "tool_use_id": o.wireID(b.Result.ID)}
			content, err := encodeMsgBlocks(r, o, b.Result.Blocks, lost, hints)
			if err != nil {
				return nil, err
			}
			if len(content) > 0 {
				w["content"] = content
			}
			if b.Result.IsError {
				w["is_error"] = true
			}
		case KindImage, KindFile:
			source, err := encodeMsgSource(r, b)
			if err != nil {
				return nil, err
			}
			w = obj{"type": "image", "source": source}
			if b.Kind == KindFile {
				w["type"] = "document"
				if b.Media.Name != "" {
					w["title"] = b.Media.Name
				}
			}
		default:
			return nil, &Unsupported{string(b.Kind) + " input"}
		}
		if b.Cache != nil {
			*hints = true
			w["cache_control"] = msgCacheControl(b.Cache)
		}
		out = append(out, w)
	}
	return out, nil
}

func encodeMsgSource(r *Request, b Block) (obj, error) {
	m := b.Media
	switch {
	case m.FileID != "":
		if r.Format != Messages {
			return nil, &Unsupported{"a file uploaded to another provider"}
		}
		return obj{"type": "file", "file_id": m.FileID}, nil
	case m.Data == "":
		return obj{"type": "url", "url": m.URL}, nil
	case b.Kind == KindImage || m.MIME == "application/pdf":
		return obj{"type": "base64", "media_type": m.MIME, "data": m.Data}, nil
	case strings.HasPrefix(m.MIME, "text/"):
		text, err := m.text()
		if err != nil {
			return nil, err
		}
		return obj{"type": "text", "media_type": "text/plain", "data": text}, nil
	}
	return nil, &Unsupported{"files of type " + m.MIME}
}

type msgUsage struct {
	Input      *int `json:"input_tokens"`
	CacheRead  *int `json:"cache_read_input_tokens"`
	CacheWrite *int `json:"cache_creation_input_tokens"`
	Output     *int `json:"output_tokens"`
	Details    *struct {
		Thinking int `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

// apply overwrites the counts that are present; the API sends running totals.
func (w *msgUsage) apply(u *Usage) {
	set := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set(&u.Input, w.Input)
	set(&u.CacheRead, w.CacheRead)
	set(&u.CacheWrite, w.CacheWrite)
	set(&u.Output, w.Output)
	if w.Details != nil {
		u.Reasoning = w.Details.Thinking
	}
}

func msgUsageOut(u Usage) obj {
	return obj{
		"input_tokens": u.Input, "output_tokens": u.Output,
		"cache_read_input_tokens": u.CacheRead, "cache_creation_input_tokens": u.CacheWrite,
	}
}

type msgEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string    `json:"id"`
		Model string    `json:"model"`
		Usage *msgUsage `json:"usage"`
	} `json:"message"`
	ContentBlock jsontext.Value `json:"content_block"`
	Delta        struct {
		Type         string `json:"type"`
		Text         string `json:"text"`
		PartialJSON  string `json:"partial_json"`
		Thinking     string `json:"thinking"`
		Signature    string `json:"signature"`
		StopReason   string `json:"stop_reason"`
		StopSequence string `json:"stop_sequence"`
		StopDetails  *struct {
			Category    string `json:"category"`
			Explanation string `json:"explanation"`
		} `json:"stop_details"`
	} `json:"delta"`
	Usage *msgUsage      `json:"usage"`
	Error jsontext.Value `json:"error"`
}

type msgDecoder struct {
	usage Usage
	stop  *Stop
	done  bool
	known map[int]bool
}

func (messagesCodec) NewDecoder() StreamDecoder { return &msgDecoder{known: map[int]bool{}} }

var msgStops = map[string]StopReason{
	"end_turn": StopEnd, "max_tokens": StopLength, "stop_sequence": StopSequence, "tool_use": StopTool,
	"pause_turn": StopPause, "refusal": StopRefusal, "model_context_window_exceeded": StopContext,
	"schema_enforcement_failed": StopSchema,
}

func (d *msgDecoder) Decode(s SSE) ([]Event, error) {
	if len(s.Data) == 0 {
		return []Event{{Kind: EvPing}}, nil
	}
	var e msgEvent
	if err := unmarshal(s.Data, &e); err != nil {
		return nil, err
	}
	switch e.Type {
	case "message_start":
		if e.Message == nil {
			return nil, nil
		}
		if e.Message.Usage != nil {
			e.Message.Usage.apply(&d.usage)
		}
		u := d.usage
		return []Event{{Kind: EvStart, ID: e.Message.ID, Model: e.Message.Model}, {Kind: EvUsage, Usage: &u}}, nil
	case "content_block_start":
		b, ok, err := decodeMsgBlock(e.ContentBlock, new(drops))
		if err != nil {
			return nil, err
		}
		if !ok {
			return []Event{{Kind: EvOther}}, nil
		}
		d.known[e.Index] = true
		var first []Event
		switch b.Kind {
		case KindText:
			if b.Text != "" {
				first = []Event{{Kind: EvDelta, Index: e.Index, Delta: b.Text}}
			}
			b.Text = ""
		case KindToolCall:
			if b.Call.Args != "{}" { // some servers send the whole input here
				first = []Event{{Kind: EvDelta, Index: e.Index, Delta: b.Call.Args}}
			}
			b.Call.Args = ""
		}
		return append([]Event{{Kind: EvBlockStart, Index: e.Index, Block: &b}}, first...), nil
	case "content_block_delta":
		if !d.known[e.Index] {
			return []Event{{Kind: EvOther}}, nil
		}
		if e.Delta.Type == "signature_delta" {
			return []Event{{Kind: EvSignature, Index: e.Index, Delta: e.Delta.Signature}}, nil
		}
		text := e.Delta.Text + e.Delta.PartialJSON + e.Delta.Thinking
		if text == "" {
			// Empty thinking deltas are how the API says it is still thinking.
			return []Event{{Kind: EvPing}}, nil
		}
		return []Event{{Kind: EvDelta, Index: e.Index, Delta: text}}, nil
	case "content_block_stop":
		if !d.known[e.Index] {
			return []Event{{Kind: EvOther}}, nil
		}
		return []Event{{Kind: EvBlockStop, Index: e.Index}}, nil
	case "message_delta":
		if e.Usage != nil {
			e.Usage.apply(&d.usage)
		}
		if e.Delta.StopReason != "" {
			reason, ok := msgStops[e.Delta.StopReason]
			if !ok {
				reason = StopEnd
			}
			d.stop = &Stop{Reason: reason, Sequence: e.Delta.StopSequence}
			if x := e.Delta.StopDetails; x != nil {
				d.stop.Category, d.stop.Explanation = x.Category, x.Explanation
			}
		}
		u := d.usage
		return []Event{{Kind: EvUsage, Usage: &u}}, nil
	case "message_stop":
		return d.End(), nil
	case "error":
		return []Event{{Kind: EvError, Err: Classify(Messages, 0, nil, s.Data)}}, nil
	}
	return []Event{{Kind: EvPing}}, nil
}

func (d *msgDecoder) End() []Event {
	if d.stop == nil || d.done {
		return nil
	}
	d.done = true
	return []Event{{Kind: EvStop, Stop: d.stop}}
}

type msgEncoder struct {
	meta  ReplyMeta
	usage Usage
	kinds map[int]BlockKind
}

func (messagesCodec) NewEncoder(m ReplyMeta) StreamEncoder {
	return &msgEncoder{meta: m, kinds: map[int]BlockKind{}}
}

func msgSSE(kind string, body obj) []byte {
	body["type"] = kind
	return AppendSSE(nil, kind, marshal(body))
}

func (x *msgEncoder) Encode(e Event) []byte {
	switch e.Kind {
	case EvPing, EvOther:
		return msgSSE("ping", obj{})
	case EvStart:
		return msgSSE("message_start", obj{"message": obj{
			"id": x.meta.ID, "type": "message", "role": "assistant", "model": x.meta.Model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil, "usage": msgUsageOut(x.usage),
		}})
	case EvBlockStart:
		x.kinds[e.Index] = e.Block.Kind
		b := *e.Block
		if b.Kind == KindThinking && b.Thinking.Redacted {
			b.Thinking = &Thinking{} // the sealed token follows as a signature
		}
		return msgSSE("content_block_start", obj{"index": e.Index, "content_block": msgBlockOut(b)})
	case EvDelta:
		delta := obj{"type": "text_delta", "text": e.Delta}
		switch x.kinds[e.Index] {
		case KindThinking:
			delta = obj{"type": "thinking_delta", "thinking": e.Delta}
		case KindToolCall:
			delta = obj{"type": "input_json_delta", "partial_json": e.Delta}
		}
		return msgSSE("content_block_delta", obj{"index": e.Index, "delta": delta})
	case EvSignature:
		return msgSSE("content_block_delta", obj{"index": e.Index, "delta": obj{"type": "signature_delta", "signature": e.Delta}})
	case EvBlockStop:
		return msgSSE("content_block_stop", obj{"index": e.Index})
	case EvUsage:
		x.usage = *e.Usage
	case EvStop:
		reason, seq, details := msgStopOut(*e.Stop)
		out := msgSSE("message_delta", obj{
			"delta": obj{"stop_reason": reason, "stop_sequence": seq, "stop_details": details}, "usage": msgUsageOut(x.usage),
		})
		return append(out, msgSSE("message_stop", obj{})...)
	case EvError:
		return messagesCodec{}.EncodeStreamError(e.Err, x.meta, 0)
	}
	return nil
}

func msgStopOut(s Stop) (reason string, seq, details any) {
	reason = "end_turn"
	for name, r := range msgStops {
		if r == s.Reason {
			reason = name
		}
	}
	if s.Sequence != "" {
		seq = s.Sequence
	}
	if s.Reason == StopRefusal {
		d := obj{"type": "refusal", "category": nil, "explanation": nil}
		if s.Category != "" {
			d["category"] = s.Category
		}
		if s.Explanation != "" {
			d["explanation"] = s.Explanation
		}
		details = d
	}
	return reason, seq, details
}

func msgBlockOut(b Block) obj {
	switch b.Kind {
	case KindThinking:
		return obj{"type": "thinking", "thinking": b.Thinking.Text, "signature": b.Thinking.Opaque}
	case KindToolCall:
		return obj{"type": "tool_use", "id": b.Call.ID, "name": b.Call.Name, "input": argsObject(b.Call.Args)}
	}
	return obj{"type": "text", "text": b.Text}
}

func (messagesCodec) EncodeResponse(r *Response, m ReplyMeta) []byte {
	content := []any{}
	for _, b := range r.Blocks {
		content = append(content, msgBlockOut(b))
	}
	reason, seq, details := msgStopOut(r.Stop)
	return marshal(obj{
		"id": m.ID, "type": "message", "role": "assistant", "model": m.Model, "content": content,
		"stop_reason": reason, "stop_sequence": seq, "stop_details": details, "usage": msgUsageOut(r.Usage),
	})
}

func msgErrorType(e *APIError) string {
	switch e.Class {
	case RateLimit, Limited:
		return "rate_limit_error"
	case Overloaded, Resting:
		return "overloaded_error"
	case Denied:
		return "authentication_error"
	case NotFound:
		return "not_found_error"
	case TooLong, BadRequest, Policy, BadReasoning, Loop:
		if strings.HasSuffix(e.Type, "_error") || e.Type == msgTooLarge {
			return e.Type
		}
		return "invalid_request_error"
	case Stalled, FirstToken:
		return "timeout_error"
	}
	return "api_error"
}

// msgTooLarge is Anthropic's error for too many bytes, as opposed to tokens.
const msgTooLarge = "request_too_large"

func (messagesCodec) EncodeError(e *APIError) []byte {
	msg := e.Message
	if e.Class == TooLong && e.Type != msgTooLarge && !strings.Contains(strings.ToLower(msg), "prompt is too long") {
		msg = "Prompt is too long: " + msg // agents look for this phrase before compacting
	}
	inner := obj{"type": msgErrorType(e), "message": msg}
	if e.Code != "" {
		inner["details"] = obj{"error_code": e.Code}
	}
	return marshal(obj{"type": "error", "error": inner})
}

func (c messagesCodec) EncodeStreamError(e *APIError, _ ReplyMeta, _ int) []byte {
	return AppendSSE(nil, "error", c.EncodeError(e))
}

// msgAggregator rebuilds a Message from its stream.
type msgAggregator struct {
	message map[string]jsontext.Value
	usage   map[string]jsontext.Value
	blocks  []*aggBlock
	done    bool
}

type aggBlock struct {
	raw       map[string]jsontext.Value
	text      map[string]*strings.Builder // field name -> appended text
	input     strings.Builder
	citations []jsontext.Value
}

func (messagesCodec) NewAggregator() Aggregator {
	return &msgAggregator{usage: map[string]jsontext.Value{}}
}

func (a *msgAggregator) Add(s SSE) error {
	if len(s.Data) == 0 {
		return nil
	}
	var e struct {
		Type         string                    `json:"type"`
		Index        int                       `json:"index"`
		Message      map[string]jsontext.Value `json:"message"`
		ContentBlock map[string]jsontext.Value `json:"content_block"`
		Delta        map[string]jsontext.Value `json:"delta"`
		Usage        map[string]jsontext.Value `json:"usage"`
	}
	if err := unmarshal(s.Data, &e); err != nil {
		return err
	}
	if a.message == nil && e.Type != "message_start" && e.Type != "ping" {
		return badRequest("the member's reply had no start")
	}
	switch e.Type {
	case "message_start":
		if a.message = e.Message; a.message == nil {
			a.message = map[string]jsontext.Value{}
		}
		if raw := e.Message["usage"]; !isNull(raw) {
			return unmarshal(raw, &a.usage)
		}
	case "content_block_start":
		if e.Index != len(a.blocks) {
			return badRequest("the member sent content out of order")
		}
		if e.ContentBlock == nil {
			return badRequest("the member sent a block without content")
		}
		a.blocks = append(a.blocks, &aggBlock{raw: e.ContentBlock, text: map[string]*strings.Builder{}})
	case "content_block_delta":
		if e.Index < 0 || e.Index >= len(a.blocks) {
			return badRequest("the member sent content out of order")
		}
		b := a.blocks[e.Index]
		for k, v := range e.Delta {
			switch k {
			case "text", "thinking", "signature", "data":
				var s string
				if err := unmarshal(v, &s); err != nil {
					return err
				}
				if b.text[k] == nil {
					b.text[k] = &strings.Builder{}
				}
				b.text[k].WriteString(s)
			case "partial_json":
				var s string
				if err := unmarshal(v, &s); err != nil {
					return err
				}
				b.input.WriteString(s)
			case "citation":
				b.citations = append(b.citations, v)
			}
		}
	case "message_delta":
		for k, v := range e.Delta {
			a.message[k] = v
		}
		for k, v := range e.Usage {
			if !isNull(v) {
				a.usage[k] = v
			}
		}
	case "message_stop":
		a.done = true
	}
	return nil
}

func (a *msgAggregator) Result() ([]byte, error) {
	if a.message == nil {
		return nil, badRequest("the member's reply had no start")
	}
	content := make([]any, 0, len(a.blocks))
	for _, b := range a.blocks {
		for k, sb := range b.text {
			var first string
			if raw := b.raw[k]; !isNull(raw) {
				if err := unmarshal(raw, &first); err != nil {
					return nil, err
				}
			}
			b.raw[k] = marshal(first + sb.String())
		}
		if b.input.Len() > 0 {
			b.raw["input"] = argsObject(b.input.String())
		}
		if len(b.citations) > 0 {
			b.raw["citations"] = marshal(b.citations)
		}
		content = append(content, b.raw)
	}
	a.message["content"] = marshal(content)
	a.message["usage"] = marshal(a.usage)
	return marshal(a.message), nil
}

func (messagesCodec) StripReasoning(body []byte, keep func(string) bool) ([]byte, error) {
	var w struct {
		Messages []map[string]jsontext.Value `json:"messages"`
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, err
	}
	kept := w.Messages[:0]
	for _, m := range w.Messages {
		if raw := m["content"]; raw.Kind() == '[' {
			var items, out []jsontext.Value
			if err := unmarshal(raw, &items); err != nil {
				return nil, err
			}
			for _, item := range items {
				var b struct {
					Type      string `json:"type"`
					Signature string `json:"signature"`
					Data      string `json:"data"`
				}
				if err := unmarshal(item, &b); err != nil {
					return nil, err
				}
				if (b.Type == "thinking" || b.Type == "redacted_thinking") && !keep(b.Signature+b.Data) {
					continue
				}
				out = append(out, item)
			}
			if len(out) == 0 && len(items) > 0 {
				continue // the turn held nothing else
			}
			if len(out) < len(items) {
				m["content"] = marshal(out)
			}
		}
		kept = append(kept, m)
	}
	return EditTop(body, map[string]any{"messages": kept}, nil)
}
