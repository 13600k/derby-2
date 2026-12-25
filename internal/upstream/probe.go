package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

const maxEvent = 32 << 20

// Ask sends one short request to a member and waits for the whole reply.
func (c *Client) Ask(ctx context.Context, e *store.Endpoint, mem *store.Member, req *dialect.Request) (*dialect.Response, *dialect.APIError) {
	f := mem.Format
	if f == "" {
		f = e.Formats[0]
	}
	var learned []string
	for {
		body, _, err := dialect.For(f).EncodeRequest(req, dialect.EncodeOptions{Model: mem.Model, Accepts: Accepts(e, mem, f, learned)})
		if err != nil {
			return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Message: err.Error()}
		}
		s, fail := c.Open(ctx, Call{Endpoint: e, Model: mem.Model, Format: f, Body: body, Connect: 5 * time.Second})
		if fail != nil {
			if more := Learn(f, fail, req.Reasoning.Effort); len(more) > 0 && len(learned) < 6 && Accepts(e, mem, f, learned)(more[0]) {
				learned = append(learned, more...)
				continue
			}
			return nil, fail
		}
		defer s.Body.Close()
		dec, col, rd := dialect.For(f).NewDecoder(), &dialect.Collector{}, dialect.NewSSEReader(s.Body, maxEvent)
		add := func(evs []dialect.Event) {
			for _, ev := range evs {
				col.Add(ev)
			}
		}
		for {
			ev, err := rd.Next()
			if err != nil {
				if err == io.EOF {
					add(dec.End())
				}
				break
			}
			evs, err := dec.Decode(ev)
			if err != nil {
				return nil, &dialect.APIError{Class: dialect.Server, Status: 502, Message: "The endpoint's reply could not be read."}
			}
			add(evs)
		}
		if col.Err != nil {
			return nil, col.Err
		}
		if !col.Done {
			return nil, &dialect.APIError{Class: dialect.Stalled, Status: 502, Message: "The reply broke off."}
		}
		return col.Finish(), nil
	}
}

func say(text string) *dialect.Request {
	return &dialect.Request{Stream: true, MaxTokens: 1024, Turns: []dialect.Turn{{Role: dialect.User, Blocks: []dialect.Block{{Kind: dialect.KindText, Text: text}}}}}
}

// Check sends the smallest useful request, to see whether a member works.
func (c *Client) Check(ctx context.Context, e *store.Endpoint, mem *store.Member) *dialect.APIError {
	r := say("Reply with the word OK.")
	r.MaxTokens = 64
	_, err := c.Ask(ctx, e, mem, r)
	return err
}

// Test is the outcome of one live test.
type Test struct {
	Name   string `json:"name"`
	Result string `json:"result"` // yes, no or unclear
	Detail string `json:"detail"`
}

// AtOnce is how many requests a probe has under way.
const AtOnce = 2

// Probe tries each capability with a short real request. A capability that is
// refused counts as missing. One that is accepted but not used proves nothing,
// since small models often ignore instructions.
func (c *Client) Probe(ctx context.Context, e *store.Endpoint, mem *store.Member) (caps.Set, []Test, *dialect.APIError) {
	if err := c.Check(ctx, e, mem); err != nil {
		return nil, nil, err
	}
	weather := dialect.Tool{Name: "get_weather", Description: "Get the current weather in one city.", Schema: jsontext.Value(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`)}
	tool := func(text, choice string) *dialect.Request {
		r := say(text)
		r.Tools, r.ToolChoice.Mode = []dialect.Tool{weather}, choice
		return r
	}
	calls := func(r *dialect.Response) (n int) {
		for _, b := range r.Blocks {
			if b.Kind == dialect.KindToolCall && b.Call.Name == "get_weather" && jsontext.Value(b.Call.Args).Kind() == '{' {
				n++
			}
		}
		return n
	}
	shape := say("What colour is a ripe banana? Answer in the required JSON format.")
	shape.Output = &dialect.OutputSpec{Name: "colour", Schema: jsontext.Value(`{"type":"object","properties":{"ripe_colour":{"type":"string"}},"required":["ripe_colour"],"additionalProperties":false}`)}
	think := say("Is 91 a prime number? Think it through.")
	think.Reasoning = dialect.Reasoning{Effort: "low", Show: true}
	look := say("What colour is this square? Answer with one word.")
	look.Turns[0].Blocks = append([]dialect.Block{{Kind: dialect.KindImage, Media: &dialect.Media{MIME: "image/png", Data: redSquare()}}}, look.Turns[0].Blocks...)

	tests := []struct {
		key, name string
		req       *dialect.Request
		pass      func(*dialect.Response) (yes, no bool)
	}{
		{"tools", "Tool call", tool("What is the weather in Paris? Use the tool.", ""), func(r *dialect.Response) (bool, bool) { return calls(r) > 0, false }},
		{"forced_tool_choice", "Forced tool call", tool("Hello.", "required"), func(r *dialect.Response) (bool, bool) { return calls(r) > 0, r.Stop.Reason == dialect.StopEnd }},
		{"parallel_tool_calls", "Several calls at once", tool("What is the weather in Paris and in Rome? Call the tool for both cities at the same time.", ""), func(r *dialect.Response) (bool, bool) { return calls(r) > 1, false }},
		{"structured_output", "Reply that follows a schema", shape, func(r *dialect.Response) (bool, bool) {
			var v map[string]any
			ok := json.Unmarshal([]byte(dialect.PlainText(r.Blocks)), &v) == nil && len(v) == 1 && v["ripe_colour"] != nil
			return ok, !ok && r.Stop.Reason == dialect.StopEnd
		}},
		{"image", "Image input", look, func(r *dialect.Response) (bool, bool) {
			return strings.Contains(strings.ToLower(dialect.PlainText(r.Blocks)), "red"), false
		}},
		{"reasoning", "Reasoning", think, func(r *dialect.Response) (bool, bool) {
			for _, b := range r.Blocks {
				if b.Kind == dialect.KindThinking {
					return true, false
				}
			}
			return r.Usage.Reasoning > 0, false
		}},
	}
	out := make([]Test, len(tests))
	verdict := make([]*bool, len(tests))
	gate := make(chan struct{}, AtOnce)
	var wg sync.WaitGroup
	for i, t := range tests {
		wg.Go(func() {
			gate <- struct{}{}
			defer func() { <-gate }()
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			out[i] = Test{Name: t.name, Result: "unclear"}
			reply, err := c.Ask(ctx, e, mem, t.req)
			yes, no := false, false
			switch {
			case err == nil:
				if yes, no = t.pass(reply); !yes {
					out[i].Detail = "It accepted the request but did not use the feature."
				}
			default:
				no = err.Class == dialect.BadRequest
				out[i].Detail = err.Message
			}
			if yes || no {
				verdict[i], out[i].Result = &yes, map[bool]string{true: "yes", false: "no"}[yes]
			}
		})
	}
	wg.Wait()

	s := caps.Set{}
	known := mem.Caps()
	for i, t := range tests {
		v := verdict[i]
		switch {
		case v == nil:
		case t.key == "image":
			in, ok := known.List("input_modalities")
			if !ok {
				in = []string{"text"}
			}
			if *v {
				in = append(append([]string(nil), in...), "image")
			} else {
				in = without(in, "image")
			}
			s.Put("input_modalities", in, caps.Tested)
		default:
			s.Put(t.key, *v, caps.Tested)
		}
	}
	return s, out, nil
}

func without(l []string, x string) (out []string) {
	for _, v := range l {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

func redSquare() string {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{220, 20, 20, 255}), image.Point{}, draw.Src)
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return base64.StdEncoding.EncodeToString(b.Bytes())
}
