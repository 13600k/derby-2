package dialect

import (
	"encoding/json/jsontext"
	"slices"
	"strconv"
	"strings"
)

// geminiCodec speaks Google's generateContent. It is used only for members, so
// agents never see this format and the agent-facing half is not implemented.
type geminiCodec struct{}

func (geminiCodec) Format() Format { return Gemini }

// foreignCall is Google's documented stand-in for the signature of a tool call
// that another model made.
const foreignCall = "skip_thought_signature_validator"

func (geminiCodec) DecodeRequest([]byte) (*Request, error) {
	return nil, badRequest("the Gemini format is not offered to agents")
}

func (geminiCodec) EncodeRequest(r *Request, o EncodeOptions) ([]byte, []string, error) {
	if err := needsOwnFormat(r); err != nil {
		return nil, nil, err
	}
	lost := drops(slices.Clone(r.Unmapped))
	body, config := obj{}, obj{}

	system := joinText(r.System)
	if out := r.Output; out != nil {
		config["responseMimeType"] = "application/json"
		if out.Schema != nil {
			if !o.accepts("response_schema") {
				return nil, nil, &Unsupported{"structured output"}
			}
			config["responseJsonSchema"] = out.Schema
		}
	}
	if system != "" {
		body["systemInstruction"] = obj{"parts": []obj{{"text": system}}}
	}

	contents := []obj{}
	add := func(role string, parts []obj) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1]["role"] == role {
			contents[n-1]["parts"] = append(contents[n-1]["parts"].([]obj), parts...)
			return
		}
		contents = append(contents, obj{"role": role, "parts": parts})
	}
	for _, t := range r.Turns {
		if t.Role == System {
			add("user", []obj{{"text": "<system-message>\n" + joinText(t.Blocks) + "\n</system-message>"}})
			continue
		}
		parts, err := encodeGeminiParts(r, o, t, &lost)
		if err != nil {
			return nil, nil, err
		}
		role := "user"
		if t.Role == Assistant {
			role = "model"
		}
		add(role, parts)
	}
	if n := len(contents); n > 0 && contents[n-1]["role"] == "model" && !o.accepts("prefill") {
		return nil, nil, &Unsupported{"continuing an unfinished assistant message"}
	}
	body["contents"] = contents

	if len(r.Tools) > 0 {
		decls := []obj{}
		for i := range r.Tools {
			t := &r.Tools[i]
			d := obj{"name": wireName(t.Namespace, t.Name), "description": t.describe()}
			switch {
			case t.Freeform:
				d["parametersJsonSchema"] = freeformSchema
			case !isNull(t.Schema):
				d["parametersJsonSchema"] = t.Schema
			}
			if t.Strict != nil && *t.Strict {
				lost.add("tools.strict")
			}
			decls = append(decls, d)
		}
		body["tools"] = []obj{{"functionDeclarations": decls}}
		if r.ParallelTools != nil && !*r.ParallelTools {
			lost.add("parallel_tool_calls")
		}
	}
	for _, h := range r.HostedTools {
		lost.add("tools." + h)
	}
	switch c := r.ToolChoice; c.Mode {
	case "", "auto":
	case "none":
		body["toolConfig"] = obj{"functionCallingConfig": obj{"mode": "NONE"}}
	default:
		cfg := obj{"mode": "ANY"}
		if c.Mode == "tool" {
			name := wireName(c.Namespace, c.Name)
			if newToolNames(r.Tools)[name] == nil {
				return nil, nil, &Unsupported{"the hosted tool " + c.Name}
			}
			cfg["allowedFunctionNames"] = []string{name}
		}
		body["toolConfig"] = obj{"functionCallingConfig": cfg}
	}

	if n := r.MaxTokens; n > 0 {
		if o.MaxOutput > 0 && n > o.MaxOutput {
			n = o.MaxOutput
			lost.add("max_tokens (lowered to this member's limit)")
		}
		config["maxOutputTokens"] = n
	}
	for _, s := range []struct {
		name, key string
		set       bool
		v         any
	}{
		{"temperature", "temperature", r.Temperature != nil, r.Temperature}, {"top_p", "topP", r.TopP != nil, r.TopP},
		{"top_k", "topK", r.TopK != nil, r.TopK}, {"seed", "seed", r.Seed != nil, r.Seed},
		{"frequency_penalty", "frequencyPenalty", r.FrequencyPenalty != nil, r.FrequencyPenalty},
		{"presence_penalty", "presencePenalty", r.PresencePenalty != nil, r.PresencePenalty},
	} {
		if s.set && o.accepts(s.name) {
			config[s.key] = s.v
		} else if s.set {
			lost.add(s.name)
		}
	}
	if len(r.Stop) > 5 {
		return nil, nil, &Unsupported{"more than five stop sequences"}
	}
	if len(r.Stop) > 0 {
		config["stopSequences"] = r.Stop
	}
	if r.Verbosity != "" {
		lost.add("verbosity")
	}
	if thinking := geminiThinking(r, o, &lost); len(thinking) > 0 {
		config["thinkingConfig"] = thinking
	}
	if len(config) > 0 {
		body["generationConfig"] = config
	}
	return marshal(body), lost, nil
}

func geminiThinking(r *Request, o EncodeOptions, lost *drops) obj {
	th, out := r.Reasoning, obj{}
	if !o.accepts("thinking") {
		if th.Wanted() {
			lost.add("reasoning")
		}
		return out
	}
	want := th.Effort
	if th.Off || want == "none" {
		want = "minimal"
	}
	switch {
	case o.accepts("thinking_level") && want != "":
		level := nearestEffort(want, "thinking_level.", o)
		if level == "max" {
			level = "xhigh"
		}
		if level != th.Effort {
			lost.add("reasoning effort (nearest level used)")
		}
		if level != "" {
			out["thinkingLevel"] = strings.ToUpper(level)
		}
	case th.Off:
		out["thinkingBudget"] = 0
	case th.Budget > 0:
		out["thinkingBudget"] = th.Budget
	case effortBudget[want] > 0:
		out["thinkingBudget"] = effortBudget[want]
	}
	if th.Show {
		out["includeThoughts"] = true
	}
	return out
}

func encodeGeminiParts(r *Request, o EncodeOptions, t Turn, lost *drops) ([]obj, error) {
	parts := []obj{}
	firstCall := true
	for _, b := range resultsFirst(t.Blocks) {
		switch b.Kind {
		case KindText, KindRefusal:
			if b.Text != "" {
				parts = append(parts, obj{"text": b.Text})
			}
		case KindThinking:
			// Summaries are not sent back. Only a token matters here, and only
			// when it belongs to text; the tokens of calls travel with the call.
			_, token, _, ok := o.reasoning(r, Gemini, b.Thinking)
			if !ok {
				lost.add("earlier reasoning")
			} else if token != "" {
				parts = append(parts, obj{"text": "", "thoughtSignature": token})
			}
		case KindToolCall:
			c := b.Call
			args := c.Args
			if c.Freeform {
				args = freeformArgs(args)
			}
			p := obj{"functionCall": obj{"id": wireID(c.ID), "name": wireName(c.Namespace, c.Name), "args": argsObject(args)}}
			sig := c.Signature
			if sig == "" && o.CallSignature != nil && !o.DropReasoning {
				sig = o.CallSignature(c.ID)
			}
			if sig == "" && firstCall {
				sig = foreignCall
			}
			if sig != "" && o.accepts("thought_signature") {
				p["thoughtSignature"] = sig
			}
			firstCall = false
			parts = append(parts, p)
		case KindToolResult:
			text := joinText(b.Result.Blocks)
			key := "output"
			if b.Result.IsError {
				key = "error"
			}
			fr := obj{"id": wireID(b.Result.ID), "name": b.Result.Name, "response": obj{key: text}}
			var media []obj
			for _, x := range b.Result.Blocks {
				if x.Media == nil {
					continue
				}
				if x.Media.Data == "" {
					return nil, &Unsupported{"tool results with linked files"}
				}
				media = append(media, obj{"inlineData": obj{"mimeType": x.Media.MIME, "data": x.Media.Data}})
			}
			if len(media) > 0 {
				fr["parts"] = media
			}
			parts = append(parts, obj{"functionResponse": fr})
		default:
			m := b.Media
			switch {
			case m.FileID != "":
				return nil, &Unsupported{"a file uploaded to another provider"}
			case m.Data != "":
				parts = append(parts, obj{"inlineData": obj{"mimeType": m.MIME, "data": m.Data}})
			default:
				file := obj{"fileUri": m.URL}
				if m.MIME != "" {
					file["mimeType"] = m.MIME
				}
				parts = append(parts, obj{"fileData": file})
			}
		}
	}
	return parts, nil
}

type geminiChunk struct {
	ResponseID   string `json:"responseId"`
	ModelVersion string `json:"modelVersion"`
	Candidates   []struct {
		Content struct {
			Parts []struct {
				Text             *string        `json:"text"`
				Thought          bool           `json:"thought"`
				ThoughtSignature string         `json:"thoughtSignature"`
				FunctionCall     *geminiCall    `json:"functionCall"`
				InlineData       jsontext.Value `json:"inlineData"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage *struct {
		Prompt     int `json:"promptTokenCount"`
		ToolPrompt int `json:"toolUsePromptTokenCount"`
		Cached     int `json:"cachedContentTokenCount"`
		Output     int `json:"candidatesTokenCount"`
		Thoughts   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
	Error jsontext.Value `json:"error"`
}

type geminiCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args jsontext.Value `json:"args"`
}

type geminiDecoder struct {
	started bool
	next    int
	open    int
	kind    BlockKind
	calls   bool
	stop    *Stop
	done    bool
}

func (geminiCodec) NewDecoder() StreamDecoder { return &geminiDecoder{open: -1} }

func (d *geminiDecoder) shut(out []Event) []Event {
	if d.open >= 0 {
		out = append(out, Event{Kind: EvBlockStop, Index: d.open})
		d.open = -1
	}
	return out
}

func (d *geminiDecoder) begin(out []Event, b Block) []Event {
	out = d.shut(out)
	d.open, d.kind = d.next, b.Kind
	d.next++
	return append(out, Event{Kind: EvBlockStart, Index: d.open, Block: &b})
}

func (d *geminiDecoder) Decode(s SSE) ([]Event, error) {
	if len(s.Data) == 0 {
		return []Event{{Kind: EvPing}}, nil
	}
	var c geminiChunk
	if err := unmarshal(s.Data, &c); err != nil {
		return nil, err
	}
	if !isNull(c.Error) {
		return []Event{{Kind: EvError, Err: Classify(Gemini, 0, nil, s.Data)}}, nil
	}
	var out []Event
	if !d.started {
		d.started = true
		out = append(out, Event{Kind: EvStart, ID: c.ResponseID, Model: c.ModelVersion})
	}
	if u := c.Usage; u != nil {
		out = append(out, Event{Kind: EvUsage, Usage: &Usage{
			Input: max(0, u.Prompt+u.ToolPrompt-u.Cached), CacheRead: u.Cached, Output: u.Output + u.Thoughts, Reasoning: u.Thoughts,
		}})
	}
	if p := c.PromptFeedback; p != nil && p.BlockReason != "" {
		d.stop = &Stop{Reason: StopRefusal, Category: strings.ToLower(p.BlockReason)}
	}
	if len(c.Candidates) == 0 {
		return out, nil
	}
	cand := c.Candidates[0]
	for _, p := range cand.Content.Parts {
		switch {
		case p.FunctionCall != nil:
			d.calls = true
			f := p.FunctionCall
			out = d.begin(out, Block{Kind: KindToolCall, Call: &ToolCall{ID: f.ID, Name: f.Name}})
			if p.ThoughtSignature != "" {
				out = append(out, Event{Kind: EvSignature, Index: d.open, Delta: p.ThoughtSignature})
			}
			if !isNull(f.Args) {
				out = append(out, Event{Kind: EvDelta, Index: d.open, Delta: compact(f.Args)})
			}
			out = d.shut(out)
		case p.Text != nil:
			kind := KindText
			b := Block{Kind: KindText}
			if p.Thought {
				kind = KindThinking
				b = Block{Kind: KindThinking, Thinking: &Thinking{}}
			}
			if *p.Text != "" {
				if d.open < 0 || d.kind != kind {
					out = d.begin(out, b)
				}
				out = append(out, Event{Kind: EvDelta, Index: d.open, Delta: *p.Text})
			}
			if p.ThoughtSignature != "" { // belongs to the turn; keep it as reasoning
				out = d.begin(out, Block{Kind: KindThinking, Thinking: &Thinking{}})
				out = append(out, Event{Kind: EvSignature, Index: d.open, Delta: p.ThoughtSignature})
				out = d.shut(out)
			}
		default:
			out = append(out, Event{Kind: EvOther})
		}
	}
	if cand.FinishReason != "" && cand.FinishReason != "FINISH_REASON_UNSPECIFIED" {
		out = d.shut(out)
		stop, err := geminiStop(cand.FinishReason, cand.FinishMessage, d.calls)
		if err != nil {
			return append(out, Event{Kind: EvError, Err: err}), nil
		}
		d.stop = stop
	}
	return out, nil
}

func geminiStop(reason, message string, calls bool) (*Stop, *APIError) {
	switch reason {
	case "STOP":
		if calls {
			return &Stop{Reason: StopTool}, nil
		}
		return &Stop{Reason: StopEnd}, nil
	case "MAX_TOKENS":
		return &Stop{Reason: StopLength}, nil
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "LANGUAGE",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return &Stop{Reason: StopRefusal, Category: strings.ToLower(reason), Explanation: message}, nil
	}
	if message == "" {
		message = "The model stopped with the reason " + strconv.Quote(reason) + "."
	}
	return nil, &APIError{Class: Server, Status: 502, Type: "server_error", Code: strings.ToLower(reason), Message: message}
}

// End gives the stop event: Google sends no closing message of its own.
func (d *geminiDecoder) End() []Event {
	if d.stop == nil || d.done {
		return nil
	}
	d.done = true
	return []Event{{Kind: EvStop, Stop: d.stop}}
}

func (geminiCodec) NewEncoder(ReplyMeta) StreamEncoder                           { return nil }
func (geminiCodec) NewAggregator() Aggregator                                    { return nil }
func (geminiCodec) EncodeResponse(*Response, ReplyMeta) []byte                   { return nil }
func (geminiCodec) EncodeError(e *APIError) []byte                               { return chatCodec{}.EncodeError(e) }
func (geminiCodec) EncodeStreamError(*APIError, ReplyMeta, int) []byte           { return nil }
func (geminiCodec) StripReasoning(b []byte, _ func(string) bool) ([]byte, error) { return b, nil }
