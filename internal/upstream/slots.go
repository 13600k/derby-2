package upstream

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/store"
)

// Print is what two llama.cpp servers must have in common before one may load
// the other's KV cache. The server itself doesn't check: it loads the cache of
// another quantization without an error, and then answers nonsense.
type Print struct {
	File, Quant, Build string
	Bytes, Params      int64
}

// Known reports whether the server told enough to be compared.
func (p Print) Known() bool { return p.File != "" && p.Build != "" && p.Bytes > 0 && p.Params > 0 }

func rootOf(e *store.Endpoint) string {
	return strings.TrimSuffix(strings.TrimRight(e.BaseURL, "/"), "/v1")
}

// Llama asks a llama.cpp server what it runs and how many slots it has.
func (c *Client) Llama(ctx context.Context, e *store.Endpoint) (Print, int, error) {
	var props struct {
		Slots int    `json:"total_slots"`
		FType string `json:"model_ftype"`
		Build string `json:"build_info"`
		Path  string `json:"model_path"`
	}
	var list struct {
		Data []struct {
			Meta struct {
				Bytes  int64 `json:"size"`
				Params int64 `json:"n_params"`
			} `json:"meta"`
		} `json:"data"`
	}
	for addr, into := range map[string]any{rootOf(e) + "/props": &props, rootOf(e) + "/v1/models": &list} {
		status, _, body, err := c.get(ctx, e, c.secret(e.ID), addr)
		if err != nil {
			return Print{}, 0, err
		}
		if status != 200 {
			return Print{}, 0, fmt.Errorf("status %d", status)
		}
		if err := json.Unmarshal(body, into); err != nil {
			return Print{}, 0, errors.New("its description could not be read")
		}
	}
	p := Print{File: props.Path[strings.LastIndexAny(props.Path, `/\`)+1:], Quant: props.FType, Build: props.Build}
	if len(list.Data) == 1 {
		p.Bytes, p.Params = list.Data[0].Meta.Bytes, list.Data[0].Meta.Params
	}
	return p, props.Slots, nil
}

// Held returns how many tokens each slot of a llama.cpp server holds. A server
// that was restarted holds none.
func (c *Client) Held(ctx context.Context, e *store.Endpoint) ([]int, error) {
	status, _, body, err := c.get(ctx, e, c.secret(e.ID), rootOf(e)+"/slots")
	if err != nil {
		return nil, err
	}
	var slots []struct {
		ID     int `json:"id"`
		Tokens int `json:"n_prompt_tokens"`
	}
	if status != 200 {
		return nil, fmt.Errorf("status %d", status)
	}
	if err := json.Unmarshal(body, &slots); err != nil {
		return nil, err
	}
	out := make([]int, len(slots))
	for _, s := range slots {
		if s.ID >= 0 && s.ID < len(out) {
			out[s.ID] = s.Tokens
		}
	}
	return out, nil
}

// Slot saves a slot's KV cache to a file in the server's cache folder, or
// restores it from there. It returns the number of tokens moved and the size of
// the file.
func (c *Client) Slot(ctx context.Context, e *store.Endpoint, slot int, action, file string) (tokens int, size int64, err error) {
	ctx = context.WithValue(ctx, connectKey{}, 2*time.Second)
	body, err := json.Marshal(map[string]string{"filename": file})
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", rootOf(e)+"/slots/"+strconv.Itoa(slot)+"?action="+action, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.sign(req, e, "", c.secret(e.ID))
	res, err := c.http.Do(req)
	if err != nil {
		return 0, 0, unreachable(ctx, err)
	}
	defer res.Body.Close()
	var v struct {
		Saved    int   `json:"n_saved"`
		Restored int   `json:"n_restored"`
		Written  int64 `json:"n_written"`
		Read     int64 `json:"n_read"`
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if err != nil {
		return 0, 0, err
	}
	if res.StatusCode != 200 {
		return 0, 0, fmt.Errorf("status %d", res.StatusCode)
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return 0, 0, err
	}
	return v.Saved + v.Restored, v.Written + v.Read, nil
}
