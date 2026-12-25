package upstream

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/store"
)

// askLimit is how long one question about a model may take.
var askLimit = 5 * time.Second

// ask sends a question to a server's own API and reads the JSON it answers with.
func (c *Client) ask(ctx context.Context, e *store.Endpoint, secret, method, addr string, body, into any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	status, _, got, err := c.call(ctx, method, e, secret, addr, payload)
	switch {
	case err != nil:
		return err
	case status != 200:
		return fmt.Errorf("status %d", status)
	}
	return json.Unmarshal(got, into)
}

// refusals names a reasoning level the way each API does, for a model that
// doesn't have it.
func refusals(level string) []string {
	if level == "none" {
		return []string{"reasoning_effort.none", "reasoning.effort.none", "thinking.disabled"}
	}
	return []string{"reasoning_effort." + level, "reasoning.effort." + level, "output_config.effort." + level}
}

// thinks records how a model's reasoning can be set. Options are levels, or a
// switch written as off and on, or as false and true. A model with a mere switch
// takes every level, and does the same for all of them.
func (f *Found) thinks(options []any) {
	var levels []string
	off := false
	for _, o := range options {
		switch s := fmt.Sprint(o); {
		case s == "false" || s == "off" || s == "none":
			off = true
		case slices.Contains(caps.Efforts, s):
			levels = append(levels, s)
		}
	}
	if len(levels) > 0 {
		f.Reported.Put("reasoning_efforts", levels, caps.Reported)
		for _, l := range caps.Efforts {
			if !slices.Contains(levels, l) {
				f.Rejects = append(f.Rejects, refusals(l)...)
			}
		}
	}
	if len(options) > 0 && !off {
		f.Reported.Put("reasoning_always_on", true, caps.Reported)
		f.Rejects = append(f.Rejects, refusals("none")...)
	}
}

func (f *Found) sees(images bool) {
	in := []string{"text"}
	if images {
		in = append(in, "image")
	}
	f.Reported.Put("input_modalities", in, caps.Reported)
}

// ollama fills in what an Ollama server says about each model. Its list has only
// names.
func (c *Client) ollama(ctx context.Context, e *store.Endpoint, secret string, out []Found) {
	var wg sync.WaitGroup
	gate := make(chan struct{}, 8)
	for i := range out {
		wg.Go(func() {
			gate <- struct{}{}
			defer func() { <-gate }()
			ctx, cancel := context.WithTimeout(ctx, askLimit)
			defer cancel()
			c.ollamaModel(ctx, e, secret, &out[i])
		})
	}
	wg.Wait()
	defer unsure(out)

	unknown := func(f Found) bool { _, ok := f.Reported["context_window"]; return !ok }
	if !slices.ContainsFunc(out, unknown) {
		return
	}
	var running struct {
		Models []struct {
			Name    string `json:"name"`
			Context int    `json:"context_length"`
		} `json:"models"`
	}
	ctx, cancel := context.WithTimeout(ctx, askLimit)
	defer cancel()
	if c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/ps", nil, &running) != nil {
		return
	}
	for i := range out {
		for _, m := range running.Models {
			if unknown(out[i]) && sameTag(m.Name, out[i].ID) {
				out[i].Reported.Put("context_window", m.Context, caps.Reported)
			}
		}
	}
}

// unsure marks the models without a window. Their server tells it once they are
// loaded, or it didn't answer now.
func unsure(out []Found) {
	for i := range out {
		_, known := out[i].Reported["context_window"]
		out[i].Cold = !known
	}
}

// sameTag compares names of Ollama models, where no tag means the latest.
func sameTag(a, b string) bool {
	return strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(b, ":latest")
}

func (c *Client) ollamaModel(ctx context.Context, e *store.Endpoint, secret string, f *Found) {
	var m struct {
		Capabilities []string `json:"capabilities"`
		Thinking     *struct {
			Values []any `json:"values"`
		} `json:"thinking"`
		Details struct {
			Quant string `json:"quantization_level"`
		} `json:"details"`
		Info       map[string]any `json:"model_info"`
		Parameters string         `json:"parameters"`
		Serving    int            `json:"serving_context_length"`
	}
	if c.ask(ctx, e, secret, "POST", rootOf(e)+"/api/show", map[string]string{"model": f.ID}, &m) != nil {
		return
	}
	// The window is what the server sets aside for a request. The model's own
	// maximum is often ten times that, and a longer conversation is cut silently.
	window := m.Serving
	for line := range strings.Lines(m.Parameters) {
		if p := strings.Fields(line); window == 0 && len(p) == 2 && p[0] == "num_ctx" {
			window, _ = strconv.Atoi(p[1])
		}
	}
	f.Reported.Put("context_window", window, caps.Reported)
	f.Reported.Put("quantization", m.Details.Quant, caps.Reported)
	if m.Capabilities == nil { // an old version
		return
	}
	can := func(what string) bool { return slices.Contains(m.Capabilities, what) }
	if can("embedding") && !can("completion") {
		f.Type = caps.Embedding
		arch, _ := m.Info["general.architecture"].(string)
		if n, ok := m.Info[arch+".embedding_length"].(float64); ok {
			f.Reported.Put("dimensions", int(n), caps.Reported)
		}
		return
	}
	f.Type = caps.Language
	f.Reported.Put("tools", can("tools"), caps.Reported)
	f.Reported.Put("reasoning", can("thinking"), caps.Reported)
	f.sees(can("vision"))
	if m.Thinking != nil && can("thinking") {
		f.thinks(m.Thinking.Values)
	}
}

// lmstudio fills in what LM Studio says about each model. A model gets its
// window when it is loaded, so one that isn't loaded has none yet.
func (c *Client) lmstudio(ctx context.Context, e *store.Endpoint, secret string, out []Found) {
	ctx, cancel := context.WithTimeout(ctx, askLimit)
	defer cancel()
	for i := range out {
		delete(out[i].Reported, "context_window")
	}
	defer unsure(out)
	var list struct {
		Models []struct {
			Type  string `json:"type"`
			Key   string `json:"key"`
			Quant struct {
				Name string `json:"name"`
			} `json:"quantization"`
			Loaded []struct {
				ID     string `json:"id"`
				Config struct {
					Context  int `json:"context_length"`
					Parallel int `json:"parallel"`
				} `json:"config"`
			} `json:"loaded_instances"`
			Can *struct {
				Vision    bool `json:"vision"`
				Tools     bool `json:"trained_for_tool_use"`
				Reasoning *struct {
					Options []any `json:"allowed_options"`
				} `json:"reasoning"`
			} `json:"capabilities"`
		} `json:"models"`
	}
	if c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/v1/models", nil, &list) != nil {
		c.oldLMStudio(ctx, e, secret, out)
		return
	}
	for i := range out {
		f := &out[i]
		for _, m := range list.Models {
			ours := m.Key == f.ID
			for _, l := range m.Loaded { // each copy in memory has a name of its own
				if l.ID == f.ID || ours && f.Slots == 0 {
					ours, f.Slots = true, l.Config.Parallel
					f.Reported.Put("context_window", l.Config.Context, caps.Reported)
				}
			}
			if !ours {
				continue
			}
			f.Reported.Put("quantization", m.Quant.Name, caps.Reported)
			if m.Type == "embedding" {
				f.Type = caps.Embedding
			} else if f.Type = caps.Language; m.Can != nil {
				f.Reported.Put("tools", m.Can.Tools, caps.Reported)
				f.Reported.Put("reasoning", m.Can.Reasoning != nil, caps.Reported)
				f.sees(m.Can.Vision)
				if m.Can.Reasoning != nil {
					f.thinks(m.Can.Reasoning.Options)
				}
			}
			break
		}
	}
}

func (c *Client) oldLMStudio(ctx context.Context, e *store.Endpoint, secret string, out []Found) {
	var list struct {
		Data []struct {
			ID     string   `json:"id"`
			Type   string   `json:"type"`
			Quant  string   `json:"quantization"`
			Loaded int      `json:"loaded_context_length"`
			Can    []string `json:"capabilities"`
		} `json:"data"`
	}
	if c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/v0/models", nil, &list) != nil {
		return
	}
	for i := range out {
		f := &out[i]
		for _, m := range list.Data {
			if m.ID != f.ID {
				continue
			}
			f.Reported.Put("context_window", m.Loaded, caps.Reported)
			f.Reported.Put("quantization", m.Quant, caps.Reported)
			if m.Type == "embeddings" {
				f.Type = caps.Embedding
				break
			}
			f.Type = caps.Language
			f.sees(m.Type == "vlm")
			if slices.Contains(m.Can, "tool_use") { // missing says nothing: not every version lists it
				f.Reported.Put("tools", true, caps.Reported)
			}
			break
		}
	}
}
