package route

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/realtime"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
)

// greeting is what a voice model is tested with. It is told to answer in
// writing, because sound costs much more.
var greeting = []string{
	`{"type":"session.update","event_id":"turns","session":{"type":"realtime","audio":{"input":{"turn_detection":{"type":"server_vad"}}}}}`,
	`{"type":"session.update","event_id":"text","session":{"type":"realtime","output_modalities":["text"]}}`,
	`{"type":"conversation.item.create","event_id":"item","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"Say OK."}]}}`,
	`{"type":"response.create","event_id":"reply"}`,
}

// greet has a conversation of one short turn with a voice model. turns reports
// whether the member notices when someone stops talking.
func (e *Engine) greet(ctx context.Context, c *candidate) (turns bool, fail *dialect.APIError) {
	e.State.mu.Lock()
	h := e.State.at(target(c.e, c.m))
	full := c.m.MaxConcurrent > 0 && h.active >= c.m.MaxConcurrent
	if !full {
		h.active++
	}
	e.State.mu.Unlock()
	if full {
		return false, &dialect.APIError{Class: dialect.Overloaded, Status: 503, Type: "overloaded_error", Message: "All its places are taken by conversations, so it can't be tested now."}
	}
	defer e.State.release(c)

	t := c.m.Timers.For(caps.RealtimeVoice)
	ctx, stop := context.WithTimeout(ctx, seconds(t.FirstToken))
	defer stop()
	late := func(fail *dialect.APIError) *dialect.APIError {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return noAnswer()
		}
		return fail
	}
	conn, fail := e.Client.Live(ctx, upstream.Call{Endpoint: c.e, Model: c.m.Model, Connect: seconds(t.Connect)})
	if fail != nil {
		return false, late(fail)
	}
	defer func() { go conn.Close() }()
	talk := realtime.New(c.m.Model)
	if _, fail = talk.Join(ctx, conn, realtime.Target{Kind: c.e.Kind, Model: c.m.Model}); fail != nil {
		return false, late(fail)
	}

	turns = true
	step := func(s realtime.Step) (done bool, fail *dialect.APIError) {
		if s.Fail != nil {
			return false, s.Fail
		}
		if s.Lacks == "turn_detection" {
			turns = false
		}
		for _, raw := range s.Agent {
			var ev struct {
				Type  string `json:"type"`
				Error struct {
					EventID string `json:"event_id"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(raw, &ev) != nil || ev.Type != "error" {
				continue
			}
			switch ev.Error.EventID {
			case "turns":
				turns = false
			case "text": // then it talks
			default:
				return false, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: ev.Error.Message}
			}
		}
		for _, raw := range s.Member {
			if err := conn.Send(ctx, raw); err != nil {
				return false, late(failure(err))
			}
		}
		if s.Done != nil && s.Done.Status == "failed" {
			return false, &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member could not answer."}
		}
		return s.Done != nil, nil
	}
	for _, raw := range greeting {
		if _, fail := step(talk.FromAgent([]byte(raw))); fail != nil {
			return false, fail
		}
	}
	early := talk.Early()
	for {
		var raw []byte
		if len(early) > 0 {
			raw, early = early[0], early[1:]
		} else {
			var err error
			if raw, err = conn.Recv(ctx); err != nil {
				return false, late(failure(err))
			}
		}
		if done, fail := step(talk.FromMember(raw)); done || fail != nil {
			return turns, fail
		}
	}
}

// knock finds out whether a member would take a video job. No video is made,
// because that costs money and takes minutes.
func (e *Engine) knock(ctx context.Context, cfg *store.Config, c *candidate) *dialect.APIError {
	ctx, stop := context.WithTimeout(ctx, seconds(c.m.Timers.For(caps.Video).FirstToken))
	defer stop()
	ask := func(method, path string, root bool) ([]byte, *dialect.APIError) {
		s, fail := e.Client.At(ctx, c.e, method, path, root)
		if fail != nil {
			return nil, fail
		}
		return e.Client.All(ctx, c.e, s)
	}
	switch c.e.Kind {
	case "sdcpp":
		b, fail := ask("GET", "/sdcpp/v1/capabilities", true)
		if fail != nil {
			return fail
		}
		var can struct {
			Modes []string `json:"supported_modes"`
		}
		if json.Unmarshal(b, &can) == nil && len(can.Modes) > 0 && !slices.Contains(can.Modes, "vid_gen") {
			return &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Message: "The model that this server runs makes no videos."}
		}
		return nil
	case "openrouter", "xai", "gemini": // they check the key before they say that there is no such job
		_, fail := e.Ask(ctx, cfg, &Take{Endpoint: c.e.ID, Name: c.name(), Remote: "derby2-test"}, false)
		if fail != nil && fail.Class != dialect.NotFound && fail.Class != dialect.BadRequest {
			return fail
		}
		return nil
	}
	_, fail := ask("GET", "/videos?limit=1", false)
	if fail == nil || fail.Class != dialect.NotFound && fail.Status != 405 {
		return fail
	}
	// Without a list, a request that lacks everything tells whether there is an API.
	_, why := ask("POST", "/videos", false)
	switch {
	case why == nil || why.Class == dialect.BadRequest && why.Status != 405:
		return nil
	case why.Class == dialect.NotFound || why.Status == 405:
		return &dialect.APIError{Class: dialect.NotFound, Status: 404, Type: "not_found_error", Message: "This server has no API for videos."}
	}
	return why
}
