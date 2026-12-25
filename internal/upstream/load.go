package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/store"
)

// Load is what a server says about how busy it is.
type Load struct {
	Running int // requests, whoever sent them
	Waiting int
	Slots   int   // how many it runs at once, 0 if it doesn't say
	Taken   []int // the llama.cpp slots in use
	Counted bool  // Running is known
	Full    bool  // requests wait there, or its memory is used up
	Loaded  *bool // whether the model is in memory, nil if it doesn't say
	// Lag is how long a request that has ended may still be counted.
	Lag time.Duration
}

type teller func(c *Client, ctx context.Context, e *store.Endpoint, secret, model string) (Load, error)

var tellers = map[string]teller{
	"llamacpp": (*Client).llamaLoad,
	"vllm":     gauges("vllm:num_requests_running", "vllm:num_requests_waiting", 2*time.Second, "vllm:kv_cache_usage_perc", "vllm:gpu_cache_usage_perc"),
	// SGLang counts again only every few steps, and seldom while it is idle.
	"sglang":   gauges("sglang:num_running_reqs", "sglang:num_queue_reqs", 30*time.Second, "sglang:token_usage"),
	"ollama":   (*Client).ollamaLoad,
	"lmstudio": (*Client).lmstudioLoad,
}

// Tells reports whether a program can say how busy it is.
func (k *Kind) Tells() bool { return tellers[k.ID] != nil }

var errUntold = errors.New("it doesn't say how busy it is")

// Load asks a server how busy it is. That costs no tokens, and neither loads a
// model nor wakes a server that sleeps.
func (c *Client) Load(ctx context.Context, e *store.Endpoint, model string) (Load, error) {
	ask := tellers[e.Kind]
	if ask == nil {
		return Load{}, errUntold
	}
	return ask(c, ctx, e, c.secret(e.ID), model)
}

func (c *Client) llamaLoad(ctx context.Context, e *store.Endpoint, secret, model string) (Load, error) {
	var props struct {
		Role    string `json:"role"`
		Slots   int    `json:"total_slots"`
		Asleep  bool   `json:"is_sleeping"`
		Listing *bool  `json:"endpoint_slots"`
		Metrics bool   `json:"endpoint_metrics"`
	}
	// The other questions would keep a server from going to sleep.
	if err := c.ask(ctx, e, secret, "GET", rootOf(e)+"/props", nil, &props); err != nil {
		return Load{}, err
	}
	if props.Role == "router" {
		return c.llamaRouterLoad(ctx, e, secret, model)
	}
	loaded := !props.Asleep
	out := Load{Slots: props.Slots, Loaded: &loaded}
	switch {
	case props.Asleep:
		out.Counted = true
	case props.Listing == nil || *props.Listing:
		return out, c.llamaSlots(ctx, e, secret, rootOf(e)+"/slots", &out)
	case props.Metrics:
		m, err := gauges("llamacpp:requests_processing", "llamacpp:requests_deferred", 0)(c, ctx, e, secret, model)
		out.Running, out.Waiting, out.Counted, out.Full = m.Running, m.Waiting, m.Counted, m.Full
		return out, err
	}
	return out, nil
}

func (c *Client) llamaSlots(ctx context.Context, e *store.Endpoint, secret, addr string, out *Load) error {
	var slots []struct {
		ID   int  `json:"id"`
		Busy bool `json:"is_processing"`
	}
	if err := c.ask(ctx, e, secret, "GET", addr, nil, &slots); err != nil {
		return err
	}
	for _, s := range slots {
		if s.Busy {
			out.Taken = append(out.Taken, s.ID)
		}
	}
	out.Counted, out.Running, out.Slots = true, len(out.Taken), len(slots)
	return nil
}

// llamaRouterLoad asks a llama.cpp server that starts another one for each model.
func (c *Client) llamaRouterLoad(ctx context.Context, e *store.Endpoint, secret, model string) (Load, error) {
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Status struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := c.ask(ctx, e, secret, "GET", rootOf(e)+"/models", nil, &list); err != nil {
		return Load{}, err
	}
	for _, m := range list.Data {
		if m.ID != model {
			continue
		}
		loaded := m.Status.Value == "loaded"
		out := Load{Loaded: &loaded}
		if loaded {
			q := url.Values{"model": {model}, "autoload": {"false"}}
			_ = c.llamaSlots(ctx, e, secret, rootOf(e)+"/slots?"+q.Encode(), &out)
		}
		return out, nil
	}
	return Load{}, errUntold
}

// gauges asks a server that counts in the text format of Prometheus. memory names
// the share of its KV cache in use, which had other names in older versions.
func gauges(running, waiting string, lag time.Duration, memory ...string) teller {
	return func(c *Client, ctx context.Context, e *store.Endpoint, secret, model string) (Load, error) {
		status, _, body, err := c.get(ctx, e, secret, rootOf(e)+"/metrics")
		if err != nil {
			return Load{}, err
		}
		if status != 200 {
			return Load{}, fmt.Errorf("status %d", status)
		}
		text := string(body)
		about := `model_name="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(model) + `"`
		if !strings.Contains(text, about) {
			about = "" // it goes by another name here, such as an adapter's
		}
		sum, most, found := map[string]float64{}, map[string]float64{}, false
		for line := range strings.Lines(text) {
			end := strings.LastIndexByte(line, '}') + 1
			name, labels, _ := strings.Cut(line[:end], "{")
			rest := strings.Fields(line[end:])
			if end == 0 && len(rest) > 1 {
				name, rest = rest[0], rest[1:]
			}
			if len(rest) == 0 || about != "" && !strings.Contains(labels, about) {
				continue
			}
			v, err := strconv.ParseFloat(rest[0], 64)
			if err != nil {
				continue
			}
			sum[name] += v
			most[name] = max(most[name], v)
			found = found || name == running
		}
		if !found {
			return Load{}, errUntold
		}
		out := Load{Running: int(sum[running]), Waiting: int(sum[waiting]), Counted: true, Lag: lag}
		out.Full = out.Waiting > 0
		for _, m := range memory {
			out.Full = out.Full || most[m] >= 0.98
		}
		return out, nil
	}
}

// ollamaLoad asks which models are in memory. Ollama doesn't say how many
// requests it runs.
func (c *Client) ollamaLoad(ctx context.Context, e *store.Endpoint, secret, model string) (Load, error) {
	if strings.HasSuffix(model, "cloud") { // it runs elsewhere
		return Load{}, nil
	}
	var running struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/ps", nil, &running); err != nil {
		return Load{}, err
	}
	loaded := false
	for _, m := range running.Models {
		loaded = loaded || sameTag(m.Name, model)
	}
	return Load{Loaded: &loaded}, nil
}

func (c *Client) lmstudioLoad(ctx context.Context, e *store.Endpoint, secret, model string) (Load, error) {
	var list struct {
		Models []struct {
			Key    string `json:"key"`
			Loaded []struct {
				ID     string `json:"id"`
				Config struct {
					Parallel int `json:"parallel"`
				} `json:"config"`
			} `json:"loaded_instances"`
		} `json:"models"`
	}
	if err := c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/v1/models", nil, &list); err != nil {
		var old struct {
			Data []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"data"`
		}
		if err := c.ask(ctx, e, secret, "GET", rootOf(e)+"/api/v0/models", nil, &old); err != nil {
			return Load{}, err
		}
		for _, m := range old.Data {
			if m.ID == model {
				loaded := m.State == "loaded"
				return Load{Loaded: &loaded}, nil
			}
		}
		return Load{}, errUntold
	}
	for _, m := range list.Models {
		for _, l := range m.Loaded { // each copy in memory has a name of its own
			if loaded := true; m.Key == model || l.ID == model {
				return Load{Loaded: &loaded, Slots: l.Config.Parallel}, nil
			}
		}
		if loaded := false; m.Key == model {
			return Load{Loaded: &loaded}, nil
		}
	}
	return Load{}, errUntold
}
