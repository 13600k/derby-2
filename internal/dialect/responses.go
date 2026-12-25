package dialect

import (
	"encoding/json/jsontext"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// responsesCodec speaks the OpenAI Responses API.
type responsesCodec struct{}

func (responsesCodec) Format() Format { return Responses }

type respTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  jsontext.Value `json:"parameters"`
	Strict      *bool          `json:"strict"`
	Format      jsontext.Value `json:"format"`
	Tools       []respTool     `json:"tools"`
}

type respItem struct {
	Type             string         `json:"type"`
	ID               string         `json:"id"`
	Role             string         `json:"role"`
	Content          jsontext.Value `json:"content"`
	CallID           string         `json:"call_id"`
	Name             string         `json:"name"`
	Namespace        string         `json:"namespace"`
	Arguments        jsontext.Value `json:"arguments"`
	Input            string         `json:"input"`
	Output           jsontext.Value `json:"output"`
	EncryptedContent string         `json:"encrypted_content"`
	Summary          []struct {
		Text string `json:"text"`
	} `json:"summary"`
	Tools     []respTool `json:"tools"`
	Author    string     `json:"author"`
	Recipient string     `json:"recipient"`
}

type respRequest struct {
	Model             string         `json:"model"`
	Input             jsontext.Value `json:"input"`
	Instructions      jsontext.Value `json:"instructions"`
	Tools             []respTool     `json:"tools"`
	ToolChoice        jsontext.Value `json:"tool_choice"`
	ParallelToolCalls *bool          `json:"parallel_tool_calls"`
	MaxOutputTokens   int            `json:"max_output_tokens"`
	Temperature       *float64       `json:"temperature"`
	TopP              *float64       `json:"top_p"`
	Reasoning         *struct {
		Effort  string `json:"effort"`
		Summary string `json:"summary"`
	} `json:"reasoning"`
	Text *struct {
		Verbosity string `json:"verbosity"`
		Format    *struct {
			Type   string         `json:"type"`
			Name   string         `json:"name"`
			Schema jsontext.Value `json:"schema"`
			Strict *bool          `json:"strict"`
		} `json:"format"`
	} `json:"text"`
	Stream       bool                      `json:"stream"`
	Store        *bool                     `json:"store"`
	PreviousID   string                    `json:"previous_response_id"`
	CacheKey     string                    `json:"prompt_cache_key"`
	User         string                    `json:"user"`
	Background   bool                      `json:"background"`
	Conversation jsontext.Value            `json:"conversation"`
	Prompt       jsontext.Value            `json:"prompt"`
	Include      []string                  `json:"include"`
	Rest         map[string]jsontext.Value `json:",embed"`
}

func (responsesCodec) DecodeRequest(body []byte) (*Request, error) {
	var w respRequest
	if err := unmarshal(body, &w); err != nil {
		return nil, badJSON(err)
	}
	r := &Request{
		Format: Responses, Model: w.Model, MaxTokens: w.MaxOutputTokens, Stream: w.Stream,
		Temperature: w.Temperature, TopP: w.TopP, ParallelTools: w.ParallelToolCalls,
		Store: w.Store, PreviousID: w.PreviousID, CacheKey: w.CacheKey, User: w.User, WantUsage: true,
	}
	var lost drops
	for k := range w.Rest {
		lost.add(k)
	}
	sort.Strings(lost)
	if w.Background {
		r.Needs = append(r.Needs, "background replies")
	}
	if !isNull(w.Conversation) {
		r.Needs = append(r.Needs, "conversations stored by the provider")
	}
	if !isNull(w.Prompt) {
		r.Needs = append(r.Needs, "prompts stored by the provider")
	}
	if x := w.Reasoning; x != nil {
		r.Reasoning = Reasoning{Effort: x.Effort, Off: x.Effort == "none", Show: x.Summary != "" && x.Summary != "none"}
	}
	if x := w.Text; x != nil {
		r.Verbosity = x.Verbosity
		if f := x.Format; f != nil && f.Type != "text" {
			r.Output = &OutputSpec{Name: f.Name, Schema: f.Schema, Strict: f.Strict}
		}
	}
	if !isNull(w.Instructions) {
		if w.Instructions.Kind() == '"' {
			b, err := decodeRespContent(w.Instructions, &lost)
			if err != nil {
				return nil, badJSON(err)
			}
			r.System = append(r.System, b...)
		} else {
			lost.add("instructions (given as items)")
		}
	}
	if w.Input.Kind() == '"' {
		b, err := decodeRespContent(w.Input, &lost)
		if err != nil {
			return nil, badJSON(err)
		}
		r.addTurn(User, b...)
	} else if !isNull(w.Input) {
		var items []respItem
		if err := unmarshal(w.Input, &items); err != nil {
			return nil, badJSON(err)
		}
		for i := range items {
			if err := r.addItem(&items[i], &lost); err != nil {
				return nil, err
			}
		}
	}
	r.addTools(w.Tools, "")
	if err := decodeOpenAIToolChoice(w.ToolChoice, r); err != nil {
		return nil, err
	}
	repairIDs(r.Turns)
	r.Unmapped = append(lost, r.Unmapped...)
	return r, nil
}

func (r *Request) addTools(tools []respTool, namespace string) {
	for _, t := range tools {
		switch t.Type {
		case "function":
			r.Tools = append(r.Tools, Tool{Name: t.Name, Description: t.Description, Schema: t.Parameters, Strict: t.Strict, Namespace: namespace})
		case "custom":
			r.Tools = append(r.Tools, Tool{Name: t.Name, Description: t.Description, Freeform: true, Grammar: t.Format, Namespace: namespace})
		case "namespace":
			r.addTools(t.Tools, t.Name)
		default:
			r.HostedTools = append(r.HostedTools, t.Type)
		}
	}
}

func (r *Request) addItem(it *respItem, lost *drops) error {
	switch it.Type {
	case "", "message":
		content, err := decodeRespContent(it.Content, lost)
		if err != nil {
			return badJSON(err)
		}
		switch it.Role {
		case "system", "developer":
			if len(r.Turns) == 0 {
				if len(r.System) > 0 || it.Role == "developer" {
					r.loose("messages.system")
				}
				r.System = append(r.System, content...)
			} else {
				r.addTurn(System, content...)
			}
		case "assistant":
			r.addTurn(Assistant, content...)
		case "user":
			r.addTurn(User, content...)
		default:
			return badRequest("input: role %q is not known", it.Role)
		}
	case "function_call":
		_, args, _ := chatCall{Function: &struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		}{Arguments: it.Arguments}}.parts()
		r.addTurn(Assistant, Block{Kind: KindToolCall, Call: &ToolCall{ID: it.CallID, Namespace: it.Namespace, Name: it.Name, Args: ValidArgs(args)}})
	case "custom_tool_call":
		r.addTurn(Assistant, Block{Kind: KindToolCall, Call: &ToolCall{ID: it.CallID, Namespace: it.Namespace, Name: it.Name, Args: it.Input, Freeform: true}})
	case "function_call_output", "custom_tool_call_output":
		content, err := decodeRespContent(it.Output, lost)
		if err != nil {
			return badJSON(err)
		}
		r.addTurn(User, Block{Kind: KindToolResult, Result: &ToolResult{ID: it.CallID, Blocks: content, Freeform: it.Type != "function_call_output"}})
	case "reasoning":
		var text []string
		for _, s := range it.Summary {
			text = append(text, s.Text)
		}
		r.addTurn(Assistant, Block{Kind: KindThinking, Thinking: &Thinking{ID: it.ID, Text: strings.Join(text, "\n\n"), Opaque: it.EncryptedContent}})
	case "additional_tools":
		r.addTools(it.Tools, "")
	case "agent_message":
		content, err := decodeRespContent(it.Content, lost)
		if err != nil {
			return badJSON(err)
		}
		if text := PlainText(content); text != "" {
			r.addTurn(User, Block{Kind: KindText, Text: "Message from " + it.Author + " to " + it.Recipient + ":\n" + text})
		}
	case "compaction", "compaction_summary", "context_compaction", "compaction_trigger":
		r.Needs = append(r.Needs, "history compacted by the provider")
	case "item_reference":
		r.Needs = append(r.Needs, "items stored by the provider")
	default:
		lost.add("input." + it.Type)
	}
	return nil
}

func decodeRespContent(raw jsontext.Value, lost *drops) ([]Block, error) {
	if isNull(raw) {
		return nil, nil
	}
	if raw.Kind() == '"' {
		var s string
		if err := unmarshal(raw, &s); err != nil {
			return nil, err
		}
		if s == "" {
			return nil, nil
		}
		return []Block{{Kind: KindText, Text: s}}, nil
	}
	var parts []struct {
		Type       string         `json:"type"`
		Text       string         `json:"text"`
		Refusal    string         `json:"refusal"`
		ImageURL   string         `json:"image_url"`
		Detail     string         `json:"detail"`
		FileID     string         `json:"file_id"`
		FileURL    string         `json:"file_url"`
		FileData   string         `json:"file_data"`
		Filename   string         `json:"filename"`
		AudioURL   string         `json:"audio_url"`
		InputAudio jsontext.Value `json:"input_audio"`
	}
	if err := unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	var out []Block
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "summary_text":
			out = append(out, Block{Kind: KindText, Text: p.Text})
		case "refusal":
			out = append(out, Block{Kind: KindRefusal, Text: p.Refusal})
		case "input_image":
			m := mediaFromURL(p.ImageURL)
			m.Detail, m.FileID = p.Detail, p.FileID
			out = append(out, Block{Kind: KindImage, Media: m})
		case "input_file":
			m := mediaFromURL(p.FileURL + p.FileData)
			m.Name, m.FileID = p.Filename, p.FileID
			out = append(out, Block{Kind: KindFile, Media: m})
		case "input_audio":
			if p.AudioURL != "" {
				out = append(out, Block{Kind: KindAudio, Media: mediaFromURL(p.AudioURL)})
				continue
			}
			var a struct {
				Data   string `json:"data"`
				Format string `json:"format"`
			}
			if !isNull(p.InputAudio) {
				if err := unmarshal(p.InputAudio, &a); err != nil {
					return nil, err
				}
			}
			out = append(out, Block{Kind: KindAudio, Media: &Media{MIME: audioTypes[a.Format], Data: a.Data}})
		default:
			lost.add("content." + p.Type)
		}
	}
	return out, nil
}

func (responsesCodec) EncodeRequest(r *Request, o EncodeOptions) ([]byte, []string, error) {
	if err := needsOwnFormat(r); err != nil {
		return nil, nil, err
	}
	lost := drops(slices.Clone(r.Unmapped))
	body := obj{"model": o.Model}
	if r.Stream {
		body["stream"] = true
	}
	// The router keeps conversation state itself, so members should not.
	if o.accepts("store") {
		body["store"] = false
	}
	if o.accepts("include.reasoning") {
		body["include"] = []string{"reasoning.encrypted_content"}
	}

	system := joinText(r.System)
	text := obj{}
	if out := r.Output; out != nil {
		switch {
		case out.Schema != nil && o.accepts("text.format"):
			name := out.Name
			if name == "" {
				name = "reply"
			}
			text["format"] = obj{"type": "json_schema", "name": name, "schema": out.Schema, "strict": out.Strict == nil || *out.Strict}
		case out.Schema != nil:
			return nil, nil, &Unsupported{"structured output"}
		case o.accepts("text.format"):
			text["format"] = obj{"type": "json_object"}
		default:
			system = strings.TrimSpace(system + "\n\n" + jsonOnlyHint)
			lost.add("response_format (asked for in the prompt instead)")
		}
	}
	if r.Verbosity != "" {
		if o.accepts("verbosity") {
			text["verbosity"] = r.Verbosity
		} else {
			lost.add("verbosity")
		}
	}
	if len(text) > 0 {
		body["text"] = text
	}
	if system != "" {
		body["instructions"] = system
	}

	input := []any{}
	for _, t := range o.arrange(r) {
		items, err := encodeRespTurn(r, o, t, &lost)
		if err != nil {
			return nil, nil, err
		}
		input = append(input, items...)
	}
	body["input"] = input

	if len(r.Tools) > 0 {
		tools := make([]obj, 0, len(r.Tools))
		for i := range r.Tools {
			tools = append(tools, encodeRespTool(&r.Tools[i], o))
		}
		body["tools"] = tools
		if r.ParallelTools != nil {
			setOrDrop(body, &lost, o, "parallel_tool_calls", *r.ParallelTools)
		}
	}
	if slices.ContainsFunc(r.Tools, func(t Tool) bool { return t.Namespace != "" }) {
		o.accepts("tools.namespace") // flattened either way; this says that it matters
	}
	if len(r.HostedTools) > 0 {
		o.accepts("tools.hosted")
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
			tool := newToolNames(r.Tools)[name]
			if tool == nil {
				return nil, nil, &Unsupported{"the hosted tool " + c.Name}
			}
			kind := "function"
			if tool.Freeform && o.accepts("tools.custom") {
				kind = "custom"
			}
			body["tool_choice"] = obj{"type": kind, "name": name}
		}
	}

	if n := r.MaxTokens; n > 0 {
		if o.MaxOutput > 0 && n > o.MaxOutput {
			n = o.MaxOutput
			lost.add("max_tokens (lowered to this member's limit)")
		}
		setOrDrop(body, &lost, o, "max_output_tokens", n)
	}
	encodeOpenAICommon(r, o, body, &lost)
	reasoning := obj{}
	if level, ok := openAIEffort(r, o, "reasoning.effort", &lost); ok {
		reasoning["effort"] = level
	}
	if r.Reasoning.Show && o.accepts("reasoning.summary") {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	dropUnsupported(&lost, map[string]bool{
		"stop": len(r.Stop) > 0, "frequency_penalty": r.FrequencyPenalty != nil, "presence_penalty": r.PresencePenalty != nil,
		"seed": r.Seed != nil, "top_k": r.TopK != nil,
	})
	return marshal(body), lost, nil
}

func encodeRespTool(t *Tool, o EncodeOptions) obj {
	name := wireName(t.Namespace, t.Name)
	if t.Freeform && o.accepts("tools.custom") {
		tool := obj{"type": "custom", "name": name, "description": t.Description}
		if !isNull(t.Grammar) {
			// Chat leaves out the type that Responses needs.
			var g map[string]jsontext.Value
			if unmarshal(t.Grammar, &g) == nil {
				if isNull(g["type"]) {
					g["type"] = jsontext.Value(`"grammar"`)
				}
				tool["format"] = g
			}
		}
		return tool
	}
	tool := obj{"type": "function", "name": name, "strict": t.Strict != nil && *t.Strict && o.accepts("tools.strict")}
	if d := t.describe(); d != "" {
		tool["description"] = d
	}
	switch {
	case t.Freeform:
		tool["parameters"] = freeformSchema
	case isNull(t.Schema):
		tool["parameters"] = jsontext.Value(`{"type":"object","properties":{}}`)
	default:
		tool["parameters"] = t.Schema
	}
	return tool
}

func encodeRespTurn(r *Request, o EncodeOptions, t Turn, lost *drops) ([]any, error) {
	var out []any
	role, part := string(t.Role), "input_text"
	switch t.Role {
	case Assistant:
		part = "output_text"
	case System:
		role = "developer"
	}
	var parts []obj
	flush := func() {
		if len(parts) > 0 {
			out = append(out, obj{"type": "message", "role": role, "content": parts})
			parts = nil
		}
	}
	answered := false
	for _, b := range resultsFirst(t.Blocks) {
		if b.Kind == KindToolResult {
			answered = true
		} else if answered {
			if answered = false; !o.accepts("messages.order") {
				out = append(out, obj{"type": "message", "role": "assistant", "content": []obj{{"type": "output_text", "text": between}}})
			}
		}
		switch b.Kind {
		case KindText:
			if b.Text != "" {
				parts = append(parts, obj{"type": part, "text": b.Text})
			}
		case KindRefusal:
			parts = append(parts, obj{"type": "refusal", "refusal": b.Text})
		case KindImage, KindFile, KindAudio:
			p, err := encodeRespMedia(r, b)
			if err != nil {
				return nil, err
			}
			parts = append(parts, p)
		case KindThinking:
			flush()
			text, token, _, ok := o.reasoning(r, Responses, b.Thinking)
			if ok && token == "" && o.reads(o.Origin) { // servers differ in which of the two they read
				out = append(out, obj{"type": "reasoning", "id": "rs_" + shortHash(text), "summary": []obj{{"type": "summary_text", "text": text}}, "content": []obj{{"type": "reasoning_text", "text": text}}})
				continue
			}
			if !ok || token == "" {
				lost.reasoning(r, b.Thinking)
				continue
			}
			if token == inText {
				parts = append(parts, obj{"type": part, "text": thinkSection(text)})
				continue
			}
			if own, ok := tokenJSON(token, '{'); ok { // the member's own item
				out = append(out, own)
				continue
			}
			item := obj{"type": "reasoning", "encrypted_content": token, "summary": []obj{}}
			if b.Thinking.ID != "" {
				item["id"] = b.Thinking.ID
			}
			if text != "" {
				item["summary"] = []obj{{"type": "summary_text", "text": text}}
			}
			out = append(out, item)
		case KindToolCall:
			flush()
			c := b.Call
			name := wireName(c.Namespace, c.Name)
			switch {
			case c.Freeform && o.accepts("tools.custom"):
				out = append(out, obj{"type": "custom_tool_call", "call_id": o.wireID(c.ID), "name": name, "input": c.Args})
			case c.Freeform:
				out = append(out, obj{"type": "function_call", "call_id": o.wireID(c.ID), "name": name, "arguments": freeformArgs(c.Args)})
			default:
				out = append(out, obj{"type": "function_call", "call_id": o.wireID(c.ID), "name": name, "arguments": ValidArgs(c.Args)})
			}
		case KindToolResult:
			flush()
			item, err := encodeRespResult(r, o, b.Result)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
	}
	flush()
	return out, nil
}

func encodeRespResult(r *Request, o EncodeOptions, res *ToolResult) (obj, error) {
	kind := "function_call_output"
	if res.Freeform && o.accepts("tools.custom") {
		kind = "custom_tool_call_output"
	}
	item := obj{"type": kind, "call_id": o.wireID(res.ID)}
	text := joinText(res.Blocks)
	if res.IsError {
		text = strings.TrimSpace("[error] " + text)
	}
	item["output"] = text
	var parts []obj
	for _, b := range res.Blocks {
		if b.Media == nil {
			continue
		}
		p, err := encodeRespMedia(r, b)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	if len(parts) > 0 {
		if text != "" {
			parts = append([]obj{{"type": "input_text", "text": text}}, parts...)
		}
		item["output"] = parts
	}
	return item, nil
}

func encodeRespMedia(r *Request, b Block) (obj, error) {
	m := b.Media
	if m.FileID != "" && r.Format == Messages {
		return nil, &Unsupported{"a file uploaded to another provider"}
	}
	switch b.Kind {
	case KindImage:
		p := obj{"type": "input_image"}
		if m.FileID != "" {
			p["file_id"] = m.FileID
		} else {
			p["image_url"] = m.dataURL()
		}
		if m.Detail != "" {
			p["detail"] = m.Detail
		}
		return p, nil
	case KindAudio:
		return obj{"type": "input_audio", "input_audio": obj{"data": m.Data, "format": audioFormat(m.MIME)}}, nil
	}
	switch {
	case m.FileID != "":
		return obj{"type": "input_file", "file_id": m.FileID}, nil
	case m.Data == "":
		return obj{"type": "input_file", "file_url": m.URL}, nil
	case strings.HasPrefix(m.MIME, "text/"):
		text, err := m.text()
		return obj{"type": "input_text", "text": text}, err
	}
	name := m.Name
	if name == "" {
		name = "file"
	}
	return obj{"type": "input_file", "filename": name, "file_data": m.dataURL()}, nil
}

type respUsage struct {
	Input   int `json:"input_tokens"`
	Output  int `json:"output_tokens"`
	Details *struct {
		Cached int `json:"cached_tokens"`
		Write  int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutDetails *struct {
		Reasoning int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (w respUsage) usage() Usage {
	u := Usage{Output: w.Output}
	if w.Details != nil {
		u.CacheRead, u.CacheWrite = w.Details.Cached, w.Details.Write
	}
	if w.OutDetails != nil {
		u.Reasoning = w.OutDetails.Reasoning
	}
	u.Input = max(0, w.Input-u.CacheRead-u.CacheWrite)
	return u
}

func respUsageOut(u Usage) obj {
	return obj{
		"input_tokens": u.Prompt(), "output_tokens": u.Output, "total_tokens": u.Prompt() + u.Output,
		"input_tokens_details":  obj{"cached_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite},
		"output_tokens_details": obj{"reasoning_tokens": u.Reasoning},
	}
}

type respEvent struct {
	Type         string         `json:"type"`
	OutputIndex  int            `json:"output_index"`
	ContentIndex int            `json:"content_index"`
	SummaryIndex int            `json:"summary_index"`
	Delta        jsontext.Value `json:"delta"`
	Item         jsontext.Value `json:"item"`
	Part         *struct {
		Type string `json:"type"`
	} `json:"part"`
	Response *struct {
		ID                string     `json:"id"`
		Model             string     `json:"model"`
		Status            string     `json:"status"`
		Usage             *respUsage `json:"usage"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
}

type respBlock struct {
	index int
	kind  BlockKind
	any   bool
	open  bool
}

type respDecoder struct {
	next    int
	blocks  map[[2]int]*respBlock
	refused bool
	calls   bool
	stop    *Stop
	done    bool
}

func (responsesCodec) NewDecoder() StreamDecoder {
	return &respDecoder{blocks: map[[2]int]*respBlock{}}
}

func (d *respDecoder) begin(out []Event, key [2]int, b Block) ([]Event, *respBlock) {
	x := &respBlock{index: d.next, kind: b.Kind, open: true}
	d.next++
	d.blocks[key] = x
	return append(out, Event{Kind: EvBlockStart, Index: x.index, Block: &b}), x
}

func (d *respDecoder) delta(out []Event, key [2]int, kind BlockKind, s string) []Event {
	x := d.blocks[key]
	if x == nil {
		b := Block{Kind: kind}
		if kind == KindThinking {
			b.Thinking = &Thinking{}
		}
		if kind == KindToolCall {
			return append(out, Event{Kind: EvOther})
		}
		out, x = d.begin(out, key, b)
	}
	if s == "" {
		return out
	}
	x.any = true
	return append(out, Event{Kind: EvDelta, Index: x.index, Delta: s})
}

func (d *respDecoder) Decode(s SSE) ([]Event, error) {
	if len(s.Data) == 0 {
		return []Event{{Kind: EvPing}}, nil
	}
	if string(s.Data) == "[DONE]" {
		return d.End(), nil
	}
	var e respEvent
	if err := unmarshal(s.Data, &e); err != nil {
		return nil, err
	}
	item, part := [2]int{e.OutputIndex, -1}, [2]int{e.OutputIndex, e.ContentIndex}
	var delta string
	if e.Delta.Kind() == '"' {
		if err := unmarshal(e.Delta, &delta); err != nil {
			return nil, err
		}
	}
	var out []Event
	switch e.Type {
	case "response.created":
		if e.Response != nil {
			out = append(out, Event{Kind: EvStart, ID: e.Response.ID, Model: e.Response.Model})
		}
	case "response.output_item.added":
		var it respItem
		if err := unmarshal(e.Item, &it); err != nil {
			return nil, err
		}
		switch it.Type {
		case "function_call", "custom_tool_call":
			d.calls = true
			name := it.Name
			if it.Namespace != "" {
				name = wireName(it.Namespace, it.Name)
			}
			out, _ = d.begin(out, item, Block{Kind: KindToolCall, Call: &ToolCall{ID: it.CallID, Name: name, Freeform: it.Type == "custom_tool_call"}})
		case "reasoning":
			out, _ = d.begin(out, item, Block{Kind: KindThinking, Thinking: &Thinking{}})
		case "message":
			out = append(out, Event{Kind: EvPing})
		default:
			out = append(out, Event{Kind: EvOther})
		}
	case "response.output_text.delta":
		out = d.delta(out, part, KindText, delta)
	case "response.refusal.delta":
		d.refused = true
		out = d.delta(out, part, KindRefusal, delta)
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		out = d.delta(out, item, KindToolCall, delta)
	case "response.reasoning_summary_part.added":
		if x := d.blocks[item]; x != nil && x.any {
			out = d.delta(out, item, KindThinking, "\n\n")
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		out = d.delta(out, item, KindThinking, delta)
	case "response.content_part.done":
		if x := d.blocks[part]; x != nil && x.open {
			x.open = false
			out = append(out, Event{Kind: EvBlockStop, Index: x.index})
		}
	case "response.output_item.done":
		return d.itemDone(e.Item, e.OutputIndex)
	case "response.completed", "response.incomplete":
		if e.Response == nil {
			return nil, nil
		}
		if e.Response.Usage != nil {
			u := e.Response.Usage.usage()
			out = append(out, Event{Kind: EvUsage, Usage: &u})
		}
		d.stop = &Stop{Reason: StopEnd}
		if d.calls {
			d.stop.Reason = StopTool
		}
		if d.refused {
			d.stop.Reason = StopRefusal
		}
		if x := e.Response.IncompleteDetails; x != nil {
			switch x.Reason {
			case "max_output_tokens":
				d.stop.Reason = StopLength
			case "content_filter":
				d.stop.Reason = StopRefusal
			}
		}
		out = append(out, d.End()...)
	case "response.failed", "error":
		return []Event{{Kind: EvError, Err: Classify(Responses, 0, nil, s.Data)}}, nil
	}
	if len(out) == 0 {
		out = append(out, Event{Kind: EvPing})
	}
	return out, nil
}

// itemDone closes a block. Servers that skip the deltas put everything here.
func (d *respDecoder) itemDone(raw jsontext.Value, index int) ([]Event, error) {
	var it respItem
	if err := unmarshal(raw, &it); err != nil {
		return nil, err
	}
	key := [2]int{index, -1}
	x := d.blocks[key]
	var out []Event
	switch it.Type {
	case "function_call", "custom_tool_call":
		if x == nil {
			d.calls = true
			out, x = d.begin(out, key, Block{Kind: KindToolCall, Call: &ToolCall{ID: it.CallID, Name: it.Name, Freeform: it.Type == "custom_tool_call"}})
		}
		if !x.any {
			args := it.Input
			if it.Arguments.Kind() == '"' {
				if err := unmarshal(it.Arguments, &args); err != nil {
					return nil, err
				}
			}
			out = d.delta(out, key, KindToolCall, args)
		}
	case "reasoning":
		if x == nil {
			out, x = d.begin(out, key, Block{Kind: KindThinking, Thinking: &Thinking{}})
		}
		if !x.any {
			for i, s := range it.Summary {
				if i > 0 {
					out = d.delta(out, key, KindThinking, "\n\n")
				}
				out = d.delta(out, key, KindThinking, s.Text)
			}
		}
		out = append(out, Event{Kind: EvSignature, Index: x.index, Delta: compact(raw)})
	case "message":
		content, err := decodeRespContent(it.Content, new(drops))
		if err != nil {
			return nil, err
		}
		for i, b := range content {
			k := [2]int{index, i}
			if d.blocks[k] == nil {
				d.refused = d.refused || b.Kind == KindRefusal
				out = d.delta(out, k, b.Kind, b.Text)
			}
			if y := d.blocks[k]; y != nil && y.open {
				y.open = false
				out = append(out, Event{Kind: EvBlockStop, Index: y.index})
			}
		}
		return out, nil
	default:
		return []Event{{Kind: EvOther}}, nil
	}
	x.open = false
	return append(out, Event{Kind: EvBlockStop, Index: x.index}), nil
}

func (d *respDecoder) End() []Event {
	if d.stop == nil || d.done {
		return nil
	}
	d.done = true
	return []Event{{Kind: EvStop, Stop: d.stop}}
}

type respEncoder struct {
	meta  ReplyMeta
	usage Usage
	seq   int
	items []obj          // finished output, by position
	open  map[int]*Block // blocks being written
	parts map[int]bool   // reasoning blocks whose summary has begun
	queue []obj          // final events held back until the reply is known to be good
	hold  bool
}

func (responsesCodec) NewEncoder(m ReplyMeta) StreamEncoder {
	return &respEncoder{meta: m, open: map[int]*Block{}, parts: map[int]bool{}}
}

func (x *respEncoder) emit(out []byte, kind string, body obj) []byte {
	body["type"] = kind
	body["sequence_number"] = x.seq
	x.seq++
	return AppendSSE(out, kind, marshal(body))
}

func respID(m ReplyMeta, b *Block, i int) string {
	prefix := map[BlockKind]string{KindThinking: "rs_", KindToolCall: "fc_"}[b.Kind]
	if b.Kind == KindToolCall && b.Call.Freeform {
		prefix = "ctc_"
	}
	if prefix == "" {
		prefix = "msg_"
	}
	return prefix + shortHash(m.ID, strconv.Itoa(i))
}

func respItemOut(m ReplyMeta, b *Block, i int, status string) obj {
	item := obj{"id": respID(m, b, i), "status": status}
	switch b.Kind {
	case KindThinking:
		item["type"], item["summary"] = "reasoning", []obj{}
		delete(item, "status")
		if b.Thinking.Text != "" {
			item["summary"] = []obj{{"type": "summary_text", "text": b.Thinking.Text}}
		}
		if b.Thinking.Opaque != "" {
			item["encrypted_content"] = b.Thinking.Opaque
		}
	case KindToolCall:
		item["type"], item["call_id"], item["name"], item["arguments"] = "function_call", b.Call.ID, b.Call.Name, b.Call.Args
		if b.Call.Freeform {
			item["type"], item["input"] = "custom_tool_call", b.Call.Args
			delete(item, "arguments")
		}
		if b.Call.Namespace != "" {
			item["namespace"] = b.Call.Namespace
		}
	default:
		item["type"], item["role"], item["content"] = "message", "assistant", []obj{respPart(b)}
	}
	return item
}

func respPart(b *Block) obj {
	if b.Kind == KindRefusal {
		return obj{"type": "refusal", "refusal": b.Text}
	}
	return obj{"type": "output_text", "text": b.Text, "annotations": []any{}, "logprobs": []any{}}
}

func respObject(m ReplyMeta, status string, output []obj, usage any) obj {
	if output == nil {
		output = []obj{}
	}
	out := obj{
		"id": m.ID, "object": "response", "created_at": m.Created, "status": status, "model": m.Model, "output": output,
		"usage": usage, "error": nil, "incomplete_details": nil, "instructions": nil, "metadata": obj{},
		"parallel_tool_calls": true, "tool_choice": "auto", "tools": []any{}, "temperature": nil, "top_p": nil, "previous_response_id": nil,
	}
	if r := m.Request; r != nil {
		if r.ParallelTools != nil {
			out["parallel_tool_calls"] = *r.ParallelTools
		}
		if r.PreviousID != "" {
			out["previous_response_id"] = r.PreviousID
		}
	}
	return out
}

func respFinish(o obj, s Stop) (kind string) {
	switch s.Reason {
	case StopLength, StopContext:
		o["status"], o["incomplete_details"] = "incomplete", obj{"reason": "max_output_tokens"}
		return "response.incomplete"
	case StopRefusal:
		o["status"], o["incomplete_details"] = "incomplete", obj{"reason": "content_filter"}
		return "response.incomplete"
	}
	o["status"] = "completed"
	return "response.completed"
}

// Encode holds back the final event of each tool call until the stop reason is
// known, because agents such as Codex run a call as soon as they see that event.
func (x *respEncoder) Encode(e Event) []byte {
	switch e.Kind {
	case EvPing, EvOther:
		return []byte(": keep-alive\n\n")
	case EvStart:
		out := x.emit(nil, "response.created", obj{"response": respObject(x.meta, "in_progress", nil, nil)})
		return x.emit(out, "response.in_progress", obj{"response": respObject(x.meta, "in_progress", nil, nil)})
	case EvBlockStart:
		b := *e.Block
		if b.Call != nil {
			c := *b.Call
			b.Call = &c
		}
		if b.Thinking != nil {
			b.Thinking = &Thinking{}
		}
		x.open[e.Index] = &b
		item := respItemOut(x.meta, &b, e.Index, "in_progress")
		if item["type"] == "message" {
			item["content"] = []obj{}
		}
		out := x.emit(nil, "response.output_item.added", obj{"output_index": e.Index, "item": item})
		if item["type"] == "message" {
			out = x.emit(out, "response.content_part.added", obj{"output_index": e.Index, "content_index": 0, "item_id": item["id"], "part": respPart(&b)})
		}
		return out
	case EvDelta:
		b := x.open[e.Index]
		at := obj{"output_index": e.Index, "item_id": respID(x.meta, b, e.Index), "delta": e.Delta}
		switch b.Kind {
		case KindThinking:
			var out []byte
			if !x.parts[e.Index] {
				x.parts[e.Index] = true
				out = x.emit(out, "response.reasoning_summary_part.added", obj{"output_index": e.Index, "item_id": at["item_id"], "summary_index": 0, "part": obj{"type": "summary_text", "text": ""}})
			}
			b.Thinking.Text += e.Delta
			at["summary_index"] = 0
			return x.emit(out, "response.reasoning_summary_text.delta", at)
		case KindToolCall:
			b.Call.Args += e.Delta
			if b.Call.Freeform {
				return x.emit(nil, "response.custom_tool_call_input.delta", at)
			}
			return x.emit(nil, "response.function_call_arguments.delta", at)
		}
		b.Text += e.Delta
		at["content_index"] = 0
		if b.Kind == KindRefusal {
			return x.emit(nil, "response.refusal.delta", at)
		}
		at["logprobs"] = []any{}
		return x.emit(nil, "response.output_text.delta", at)
	case EvSignature:
		x.open[e.Index].Thinking.Opaque = e.Delta
	case EvBlockStop:
		return x.finishBlock(e.Index)
	case EvUsage:
		x.usage = *e.Usage
	case EvStop:
		var out []byte
		if e.Stop.Reason == StopRefusal {
			for _, item := range x.items {
				if item["type"] == "function_call" || item["type"] == "custom_tool_call" {
					item["status"] = "incomplete"
				}
			}
		} else {
			for _, q := range x.queue {
				out = x.emit(out, q["type"].(string), q)
			}
		}
		resp := respObject(x.meta, "completed", x.items, respUsageOut(x.usage))
		kind := respFinish(resp, *e.Stop)
		return x.emit(out, kind, obj{"response": resp})
	case EvError:
		return responsesCodec{}.EncodeStreamError(e.Err, x.meta, x.seq)
	}
	return nil
}

func (x *respEncoder) finishBlock(i int) []byte {
	b := x.open[i]
	delete(x.open, i)
	item := respItemOut(x.meta, b, i, "completed")
	x.items = append(x.items, item)
	at := func(kind string, extra obj) obj {
		extra["type"], extra["output_index"], extra["item_id"] = kind, i, item["id"]
		return extra
	}
	var evs []obj
	switch b.Kind {
	case KindThinking:
		if x.parts[i] {
			evs = append(evs, at("response.reasoning_summary_text.done", obj{"summary_index": 0, "text": b.Thinking.Text}),
				at("response.reasoning_summary_part.done", obj{"summary_index": 0, "part": obj{"type": "summary_text", "text": b.Thinking.Text}}))
		}
	case KindToolCall:
		x.hold = true
		if b.Call.Freeform {
			evs = append(evs, at("response.custom_tool_call_input.done", obj{"input": b.Call.Args}))
		} else {
			evs = append(evs, at("response.function_call_arguments.done", obj{"arguments": b.Call.Args, "name": b.Call.Name}))
		}
	case KindRefusal:
		evs = append(evs, at("response.refusal.done", obj{"content_index": 0, "refusal": b.Text}), at("response.content_part.done", obj{"content_index": 0, "part": respPart(b)}))
	default:
		evs = append(evs, at("response.output_text.done", obj{"content_index": 0, "text": b.Text, "logprobs": []any{}}), at("response.content_part.done", obj{"content_index": 0, "part": respPart(b)}))
	}
	evs = append(evs, obj{"type": "response.output_item.done", "output_index": i, "item": item})
	if x.hold { // later items wait too, so they keep their order
		x.queue = append(x.queue, evs...)
		return nil
	}
	var out []byte
	for _, e := range evs {
		out = x.emit(out, e["type"].(string), e)
	}
	return out
}

func (responsesCodec) EncodeResponse(r *Response, m ReplyMeta) []byte {
	items := []obj{}
	for i := range r.Blocks {
		status := "completed"
		if r.Stop.Reason == StopRefusal && r.Blocks[i].Kind == KindToolCall {
			status = "incomplete"
		}
		items = append(items, respItemOut(m, &r.Blocks[i], i, status))
	}
	out := respObject(m, "completed", items, respUsageOut(r.Usage))
	respFinish(out, r.Stop)
	return marshal(out)
}

func (responsesCodec) EncodeError(e *APIError) []byte { return chatCodec{}.EncodeError(e) }

func (responsesCodec) EncodeStreamError(e *APIError, m ReplyMeta, seq int) []byte {
	inner := openAIErrorOut(e)
	code := inner["code"]
	if code == nil {
		code = "server_error"
	}
	resp := respObject(m, "failed", nil, nil)
	resp["error"] = obj{"code": code, "message": e.Message}
	return AppendSSE(nil, "response.failed", marshal(obj{"type": "response.failed", "sequence_number": seq, "response": resp}))
}

// respAggregator takes the reply from the final event, which holds all of it.
type respAggregator struct {
	final jsontext.Value
	items []jsontext.Value
}

func (responsesCodec) NewAggregator() Aggregator { return &respAggregator{} }

func (a *respAggregator) Add(s SSE) error {
	if len(s.Data) == 0 || string(s.Data) == "[DONE]" {
		return nil
	}
	var e struct {
		Type     string         `json:"type"`
		Response jsontext.Value `json:"response"`
		Item     jsontext.Value `json:"item"`
	}
	if err := unmarshal(s.Data, &e); err != nil {
		return err
	}
	switch e.Type {
	case "response.completed", "response.incomplete", "response.failed":
		a.final = e.Response
	case "response.output_item.done":
		a.items = append(a.items, e.Item)
	}
	return nil
}

func (a *respAggregator) Result() ([]byte, error) {
	if a.final == nil {
		return nil, badRequest("the member's reply had no end")
	}
	var v struct {
		Output []jsontext.Value `json:"output"`
	}
	if err := unmarshal(a.final, &v); err != nil {
		return nil, err
	}
	if len(v.Output) == 0 && len(a.items) > 0 {
		return EditTop(a.final, map[string]any{"output": a.items}, nil)
	}
	return a.final, nil
}

func (responsesCodec) StripReasoning(body []byte, keep func(string) bool) ([]byte, error) {
	var w struct {
		Input jsontext.Value `json:"input"`
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, err
	}
	if w.Input.Kind() != '[' {
		return body, nil
	}
	var items []map[string]jsontext.Value
	if err := unmarshal(w.Input, &items); err != nil {
		return nil, err
	}
	kept := items[:0]
	for _, it := range items {
		if string(it["type"]) == `"reasoning"` {
			var token string
			if raw := it["encrypted_content"]; !isNull(raw) {
				if err := unmarshal(raw, &token); err != nil {
					return nil, err
				}
			}
			if !keep(token) {
				continue
			}
		}
		kept = append(kept, it)
	}
	if len(kept) < len(items) {
		// OpenAI refuses an item whose ID it remembers as following reasoning
		// that is no longer there.
		for _, it := range kept {
			delete(it, "id")
		}
	}
	return EditTop(body, map[string]any{"input": kept}, nil)
}
