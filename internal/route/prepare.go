package route

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"hash/maphash"
	"slices"
	"strings"
	"sync"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/upstream"
)

// prepared is a request ready to be sent to one member.
type prepared struct {
	body    []byte
	raw     bool // the reply can be passed on byte for byte
	dropped []string

	recalled int // replies that got their reasoning back
	unused   int // size of the reasoning that stayed behind
}

// Settings that shape the whole conversation. When a member refuses one, the
// request has to be written anew instead of patched.
var structural = []string{"tools.custom", "tools.namespace", "tools.hosted", "tools.strict", "prefill"}

// Rules about the order of messages, and the keys that hold them. Only these are
// written anew, so the agent's other settings stay.
func talkKeys(f dialect.Format, setting string) []string {
	switch {
	case setting != "messages.system" && setting != "messages.order":
		return nil
	case f == dialect.Responses:
		return []string{"input", "instructions"}
	}
	return []string{"messages"}
}

// renamed says whether the member was given other tools than the agent wrote, so
// that its reply has to be written anew too.
func renamed(refused []string) bool {
	return slices.Contains(refused, "tools.custom") || slices.Contains(refused, "tools.namespace")
}

// keyOf maps a setting's name to the request key that holds it.
func keyOf(f dialect.Format, setting string) string {
	root, _, _ := strings.Cut(setting, ".")
	switch {
	case setting == "temperature+top_p":
		return "top_p"
	case f == dialect.Responses && root == "verbosity":
		return "text"
	}
	return root
}

// received is the agent's request, as it came in for a Claude plan.
func (j *Job) received(c *candidate) []byte {
	if c.login != "" && j.Received != nil {
		return j.Received
	}
	return j.Body
}

func (e *Engine) prepare(ctx context.Context, j *Job, c *candidate) (*prepared, error) {
	if c.login != "" {
		return e.untouched(j, c)
	}
	r := j.Request
	accepts := upstream.Accepts(c.e, c.m, c.format, e.State.learned(c.e, c.m, c.format))
	var refused []string
	opts := dialect.EncodeOptions{
		Model: c.m.Model, Sealer: e.Sealer, DropReasoning: c.plain,
		Origin:        dialect.Origin{Format: c.format, Endpoint: c.e.ID, Model: c.m.Model},
		CallSignature: e.signature,
		Reads:         j.reads(c), Field: c.kind.Reasoning, Forget: c.forget,
		Accepts: func(s string) bool {
			if accepts(s) {
				return true
			}
			refused = append(refused, s)
			return false
		},
	}
	opts.MaxOutput, _ = c.caps.Int("max_output_tokens")

	linked := false
	if c.kind.FetchMedia {
		var err error
		if r, linked, err = e.download(ctx, j); err != nil {
			return nil, err
		}
	}
	if c.short != nil {
		r = c.short.Apply(r)
	}
	recalled, unused := opts.Recalled(r)
	if c.heir {
		r = j.half.extend(r, opts.Origin, e.Sealer)
	}
	// Members always stream, so that a stall shows even when the agent waits for
	// the whole reply.
	streamed := *r
	streamed.Stream, streamed.WantUsage = true, true
	r = &streamed
	codec := dialect.For(c.format)
	if c.format != j.Format || linked || c.short != nil || c.heir {
		if r.CacheKey == "" {
			r.CacheKey = j.Identity.Session
		}
		body, dropped, err := codec.EncodeRequest(r, opts)
		if c.heir && err == nil && c.e.Kind != "llamacpp" { // vLLM and SGLang have to be told; llama.cpp does it by itself
			body, err = dialect.EditTop(body, map[string]any{"continue_final_message": true, "add_generation_prompt": false}, nil)
		}
		return &prepared{body: body, raw: c.format == j.Format && !renamed(refused), dropped: dropped, recalled: recalled, unused: unused}, err
	}

	// Same format: change only what must change.
	set, drop := map[string]any{"model": c.m.Model}, []string(nil)
	out := prepared{recalled: recalled, unused: unused}
	anew, lost := false, false // the messages are the router's own words, and lack some reasoning
	if len(upstream.Rejects(c.e, c.m, c.format, e.State.learned(c.e, c.m, c.format))) > 0 {
		own := *r
		own.Needs = nil // the member speaks the agent's format and can judge these itself
		body, dropped, err := codec.EncodeRequest(&own, opts)
		if err != nil {
			return nil, err
		}
		if len(r.Needs) == 0 && slices.ContainsFunc(refused, func(s string) bool { return slices.Contains(structural, s) }) {
			return &prepared{body: body, raw: !renamed(refused), dropped: dropped, recalled: recalled, unused: unused}, nil
		}
		lost = slices.Contains(dropped, "earlier reasoning")
		var given, made map[string]jsontext.Value
		if err := errors.Join(json.Unmarshal(j.Body, &given, jsontext.AllowInvalidUTF8(true)), json.Unmarshal(body, &made, jsontext.AllowInvalidUTF8(true))); err != nil {
			return nil, err
		}
		for _, s := range refused {
			if keys := talkKeys(c.format, s); keys != nil {
				for _, k := range keys {
					if v, ok := made[k]; ok {
						set[k] = v
					}
				}
				out.dropped = append(out.dropped, keys[0]+" (adjusted for this member)")
				anew = true
				continue
			}
			if strings.HasPrefix(s, "messages.") {
				continue // see below
			}
			k := keyOf(c.format, s)
			if _, ok := given[k]; !ok || slices.Contains(structural, s) {
				continue
			}
			if v, ok := made[k]; ok {
				if !bytes.Equal(v, given[k]) {
					set[k] = v
					out.dropped = append(out.dropped, k+" (adjusted for this member)")
				}
				continue
			}
			drop = append(drop, k)
			if v, ok := made["max_completion_tokens"]; ok && k == "max_tokens" {
				set["max_completion_tokens"] = v
				continue
			}
			out.dropped = append(out.dropped, k)
		}
	}
	if !j.Request.Stream {
		set["stream"] = true
	}
	if c.format == dialect.Chat && !j.Request.WantUsage && accepts("stream_options") {
		set["stream_options"] = map[string]bool{"include_usage": true}
	}
	body, err := dialect.EditTop(j.Body, set, drop)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(refused, func(s string) bool { return strings.HasPrefix(s, "tool_ids") }) {
		if body, err = dialect.RenameIDs(c.format, body, opts); err != nil {
			return nil, err
		}
	}
	if c.format == dialect.Chat && !accepts("messages.reasoning") {
		if body, err = codec.StripReasoning(body, func(string) bool { return false }); err != nil {
			return nil, err
		}
		if lost {
			out.dropped = append(out.dropped, "earlier reasoning")
		}
	}
	if body, err = e.ownReasoning(body, c); err != nil {
		return nil, err
	}
	if c.format == dialect.Chat && !anew && !c.plain {
		var gone []string
		if body, gone, err = dialect.PutReasoning(body, r, opts); err != nil {
			return nil, err
		}
		out.dropped = append(out.dropped, gone...)
	}
	slices.Sort(out.dropped)
	out.body, out.raw, out.dropped = body, true, slices.Compact(out.dropped)
	return &out, nil
}

// untouched is the request for a Claude plan: what Claude Code wrote, byte for
// byte, unless the plan could not answer it.
func (e *Engine) untouched(j *Job, c *candidate) (*prepared, error) {
	body, set := j.received(c), map[string]any{}
	if j.Request.Model != c.m.Model {
		set["model"] = c.m.Model
	}
	if !j.Request.Stream { // or a stall would not show
		set["stream"] = true
	}
	var err error
	if len(set) > 0 {
		if body, err = dialect.EditTop(body, set, nil); err != nil {
			return nil, err
		}
	}
	body, err = e.ownReasoning(body, c)
	return &prepared{body: body, raw: true}, err
}

// ownReasoning leaves out earlier reasoning that the member would refuse,
// because another one wrote it.
func (e *Engine) ownReasoning(body []byte, c *candidate) ([]byte, error) {
	where := dialect.Origin{Format: c.format, Endpoint: c.e.ID, Model: c.m.Model}
	if !c.plain && !bytes.Contains(body, []byte(`"d2r1_`)) && !e.refused.any(where) {
		return body, nil
	}
	return dialect.For(c.format).StripReasoning(body, func(token string) bool {
		if c.plain {
			e.refused.add(where, token)
			return false
		}
		return !dialect.Sealed(token) && !e.refused.has(where, token)
	})
}

const (
	maxFile  = 20 << 20
	maxFiles = 20
)

// download replaces links in a request with the files themselves, once.
func (e *Engine) download(ctx context.Context, j *Job) (*dialect.Request, bool, error) {
	any := false
	eachMedia(j.Request, func(_ dialect.BlockKind, m *dialect.Media) { any = any || m.URL != "" && m.Data == "" })
	if !any {
		return j.Request, false, nil
	}
	if j.local != nil || j.localErr != nil {
		return j.local, true, j.localErr
	}
	r := *j.Request
	files, n := map[string]*dialect.Media{}, 0
	var copyBlocks func(in []dialect.Block) ([]dialect.Block, error)
	copyBlocks = func(in []dialect.Block) ([]dialect.Block, error) {
		out := slices.Clone(in)
		for i := range out {
			var err error
			if res := out[i].Result; res != nil {
				own := *res
				if own.Blocks, err = copyBlocks(res.Blocks); err != nil {
					return nil, err
				}
				out[i].Result = &own
			}
			m := out[i].Media
			if m == nil || m.URL == "" || m.Data != "" {
				continue
			}
			got := files[m.URL]
			if got == nil {
				if n++; n > maxFiles {
					return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: "The conversation links to more than 20 files. Send them as data instead."}
				}
				kind, data, err := e.Fetcher.Fetch(ctx, m.URL, maxFile)
				if err != nil {
					return nil, &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: "A linked file could not be used: " + err.Error() + "."}
				}
				got = &dialect.Media{MIME: kind, Data: base64.StdEncoding.EncodeToString(data)}
				files[m.URL] = got
			}
			own := *m
			own.MIME, own.Data, own.URL = got.MIME, got.Data, ""
			out[i].Media = &own
		}
		return out, nil
	}
	var err error
	if r.System, err = copyBlocks(r.System); err == nil {
		r.Turns = slices.Clone(r.Turns)
		for i := range r.Turns {
			if r.Turns[i].Blocks, err = copyBlocks(r.Turns[i].Blocks); err != nil {
				break
			}
		}
	}
	if err != nil {
		j.localErr = err
		return nil, true, err
	}
	j.local = &r
	return &r, true, nil
}

// tokens is a bounded set of reasoning tokens that a member refused, so that the
// same history is not refused again on every turn.
type tokens struct {
	mu   sync.Mutex
	seed maphash.Seed
	seen map[dialect.Origin]map[uint64]bool
}

func newTokens() *tokens {
	return &tokens{seed: maphash.MakeSeed(), seen: map[dialect.Origin]map[uint64]bool{}}
}

func (t *tokens) add(o dialect.Origin, token string) {
	if token == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen[o] == nil || len(t.seen[o]) > 100_000 {
		t.seen[o] = map[uint64]bool{}
	}
	t.seen[o][maphash.String(t.seed, token)] = true
}

func (t *tokens) has(o dialect.Origin, token string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return token != "" && t.seen[o][maphash.String(t.seed, token)]
}

func (t *tokens) any(o dialect.Origin) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.seen[o]) > 0
}

// signature and keepSignature hold provider tokens tied to a tool call.
func (e *Engine) signature(callID string) string {
	e.sigMu.Lock()
	defer e.sigMu.Unlock()
	return e.sigs[callID]
}

func (e *Engine) keepSignature(callID, token string) {
	e.sigMu.Lock()
	defer e.sigMu.Unlock()
	if len(e.sigs) > 20_000 {
		clear(e.sigs)
	}
	e.sigs[callID] = token
}
