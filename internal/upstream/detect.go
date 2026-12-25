package upstream

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// Found is a model an endpoint offers.
type Found struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Reported caps.Set  `json:"reported"`
	Rejects  []string  `json:"rejects"`
	Slots    int       `json:"slots"` // how many requests its server runs at once, 0 if unknown
	Type     caps.Type `json:"type"`  // a guess, unless the server has only one use
	// Cold means that the server would say more about it if it were loaded.
	Cold bool `json:"-"`
}

type Detected struct {
	Kind     string           `json:"kind"`
	BaseURL  string           `json:"base_url"`
	Auth     string           `json:"auth"`
	Formats  []dialect.Format `json:"formats"`
	Services []caps.Service   `json:"services"`
	Models   []Found          `json:"models"`

	certain bool // an API answered
}

// normalise accepts what people paste: a bare host, or a full request address.
func normalise(base string) (string, error) {
	base = strings.TrimSpace(base)
	if scheme, rest, ok := strings.Cut(base, "://"); ok && (scheme == "ws" || scheme == "wss") {
		base = strings.Replace(scheme, "ws", "http", 1) + "://" + rest // the address of a socket
	}
	if !strings.Contains(base, "://") {
		host, _, _ := strings.Cut(base, "/")
		name := host
		if i := strings.LastIndexByte(host, ':'); i > 0 {
			name = host[:i]
		}
		scheme := "https://"
		if _, err := netip.ParseAddr(strings.Trim(name, "[]")); err == nil || !strings.Contains(name, ".") {
			scheme = "http://"
		}
		base = scheme + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("that is not a web address")
	}
	if u.User != nil {
		return "", errors.New("leave the user name out of the address and enter the key separately")
	}
	u.RawQuery, u.Fragment = "", ""
	p := strings.TrimRight(u.Path, "/")
	ends := []string{"/chat/completions", "/responses", "/messages", "/models", "/completions"}
	for _, v := range caps.Services {
		ends = append(ends, strings.TrimPrefix(v.Path(), "/v1"))
	}
	for _, end := range ends {
		p = strings.TrimSuffix(p, end)
	}
	u.Path = strings.TrimRight(p, "/")
	return u.String(), nil
}

// Detect works out what is running at an address. It costs no tokens.
func (c *Client) Detect(ctx context.Context, base, secret string) (*Detected, error) {
	base, err := normalise(base)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if k := kindForHost(base); k != nil {
		d := &Detected{Kind: k.ID, BaseURL: k.BaseURL, Auth: k.Auth, Formats: k.Formats, Services: append([]caps.Service{}, k.Services...)}
		d.Models, err = c.Models(ctx, &store.Endpoint{Kind: k.ID, BaseURL: d.BaseURL, Auth: d.Auth, Formats: d.Formats, Services: d.Services}, secret)
		return d, err
	}

	auth := []string{"none"}
	if secret != "" {
		auth = []string{"bearer", "x-api-key"}
	}
	bases := []string{base}
	if last := base[strings.LastIndexByte(base, '/')+1:]; len(last) < 2 || last[0] != 'v' || last[1] < '0' || last[1] > '9' {
		bases = []string{base + "/v1", base}
	}
	var first error
	for _, b := range bases {
		for _, a := range auth {
			e := &store.Endpoint{Kind: "custom", BaseURL: b, Auth: a}
			if a == "x-api-key" {
				e.Formats = []dialect.Format{messages}
			}
			found, err := c.Models(ctx, e, secret)
			if err != nil {
				if first == nil || err == errKey || err == errNoKey {
					first = err
				}
				continue
			}
			return c.identify(ctx, e, secret, found), nil
		}
	}
	if first == errKey || first == errNoKey {
		return nil, first
	}
	// Some servers have no list of models, but answer all the same.
	for _, b := range bases {
		for _, a := range auth {
			d := c.identify(ctx, &store.Endpoint{Kind: "custom", BaseURL: b, Auth: a}, secret, nil)
			if d.certain {
				return d, nil
			}
		}
	}
	return nil, first
}

// identify finds out which program an endpoint runs, and what it offers.
func (c *Client) identify(ctx context.Context, e *store.Endpoint, secret string, found []Found) *Detected {
	e.Kind = c.program(ctx, e, secret)
	d := &Detected{Kind: e.Kind, BaseURL: e.BaseURL, Auth: e.Auth, Models: found}
	d.Formats, d.Services = c.Offers(ctx, e, secret)
	if d.certain = len(d.Formats)+len(d.Services) > 0; !d.certain {
		d.Formats = KindOf(d.Kind).Formats
	}
	e.Formats, e.Services = d.Formats, d.Services
	// Read again, now that more is known about the server.
	if again, err := c.Models(ctx, e, secret); err == nil {
		d.Models = again
	}
	if d.Models == nil {
		d.Models = []Found{}
	}
	return d
}

var (
	errKey   = errors.New("the key was not accepted")
	errNoKey = errors.New("it asks for a key")
)

// program recognises self-hosted servers by paths only they have.
func (c *Client) program(ctx context.Context, e *store.Endpoint, secret string) string {
	root := strings.TrimSuffix(e.BaseURL, "/v1")
	tests := []struct{ kind, path, field string }{
		{"llamacpp", "/props", "default_generation_settings"}, {"ollama", "/api/version", "version"}, {"lmstudio", "/api/v0/models", "data"},
		{"sdcpp", "/sdcpp/v1/capabilities", "generation_features"}, {"sglang", "/get_model_info", "model_path"}, {"vllm", "/version", "version"},
	}
	hit := make([]bool, len(tests))
	whisper := false
	var wg sync.WaitGroup
	wg.Go(func() {
		status, _, body, err := c.get(ctx, e, secret, root+"/")
		whisper = err == nil && status == 200 && strings.Contains(string(body), "<title>Whisper.cpp Server</title>")
	})
	for i, t := range tests {
		wg.Go(func() {
			status, _, body, err := c.get(ctx, e, secret, root+t.path)
			var v map[string]any
			hit[i] = err == nil && status == 200 && json.Unmarshal(body, &v) == nil && v[t.field] != nil
		})
	}
	wg.Wait()
	if i := slices.Index(hit, true); i >= 0 {
		return tests[i].kind
	}
	if whisper {
		return "whispercpp"
	}
	return "custom"
}

type listed struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`

	// Context sizes go by many names.
	ContextLength    int `json:"context_length"`
	ContextWindow    int `json:"context_window"`
	MaxModelLen      int `json:"max_model_len"`
	MaxContextLength int `json:"max_context_length"`
	MaxInputTokens   int `json:"max_input_tokens"`
	InputTokenLimit  int `json:"inputTokenLimit"`

	MaxTokens        int   `json:"max_tokens"`
	OutputTokenLimit int   `json:"outputTokenLimit"`
	Thinking         *bool `json:"thinking"`

	Methods      []string `json:"supportedGenerationMethods"`
	Architecture *struct {
		Input  []string `json:"input_modalities"`
		Output []string `json:"output_modalities"`
	} `json:"architecture"`
	TopProvider *struct {
		Context int `json:"context_length"`
		Output  int `json:"max_completion_tokens"`
	} `json:"top_provider"`
	Parameters []string       `json:"supported_parameters"`
	Pricing    map[string]any `json:"pricing"`
	Quant      string         `json:"quantization"`
	Meta       *struct {
		Context int    `json:"n_ctx"`
		Length  int    `json:"n_embd"`
		FType   string `json:"ftype"`
	} `json:"meta"`
	Capabilities map[string]any `json:"capabilities"`
	// Status is what llama.cpp adds when it starts a server for each model.
	Status *struct {
		Value string `json:"value"`
	} `json:"status"`
}

// UnmarshalJSON reads each field on its own. Servers disagree about types, and
// one odd field must not hide the model, let alone the whole list.
func (l *listed) UnmarshalJSON(b []byte) error {
	var raw map[string]jsontext.Value
	if json.Unmarshal(b, &raw) != nil {
		return nil // not an object, so it has no ID and is skipped
	}
	v := reflect.ValueOf(l).Elem()
	for i := range v.NumField() {
		x, ok := raw[v.Type().Field(i).Tag.Get("json")]
		if !ok {
			continue
		}
		if f := reflect.New(v.Field(i).Type()); json.Unmarshal(x, f.Interface()) == nil {
			v.Field(i).Set(f.Elem())
		}
	}
	return nil
}

// Models lists what an endpoint offers and what it says about each model.
func (c *Client) Models(ctx context.Context, e *store.Endpoint, secret string) ([]Found, error) {
	if e.Auth == store.AgentLogin {
		return nil, errors.New("a Claude plan only answers Claude Code")
	}
	if e.Kind == "whispercpp" { // it has no list, and takes any name
		return []Found{{ID: "whisper", Name: "The model it was started with", Type: caps.Transcription, Reported: caps.Set{}}}, nil
	}
	addr := strings.TrimRight(e.BaseURL, "/") + "/models"
	switch e.Kind {
	case "anthropic":
		addr += "?limit=1000"
	case "gemini":
		addr += "?pageSize=1000"
	}
	status, h, body, err := c.get(ctx, e, secret, addr)
	if err != nil {
		var a *dialect.APIError
		if errors.As(err, &a) {
			return nil, errors.New(strings.TrimSuffix(a.Message, "."))
		}
		return nil, err
	}
	switch {
	case status == 401 && secret == "":
		return nil, errNoKey
	case status == 401 || status == 400 && strings.Contains(string(body), "API_KEY_INVALID"):
		return nil, errKey
	case status == 403: // not always about the key, so its own words matter
		why := strings.TrimSuffix(dialect.Classify(dialect.Chat, status, h, body).Message, ".")
		return nil, fmt.Errorf("it refused the request with status 403: %s", why)
	case status != 200:
		return nil, fmt.Errorf("asking for its models gave status %d", status)
	}
	var list struct {
		Data   []listed `json:"data"`
		Models []listed `json:"models"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		var bare []listed // Together answers with a plain list
		if json.Unmarshal(body, &bare) != nil {
			return nil, errors.New("its list of models could not be read")
		}
		list.Data = bare
	}
	if e.Kind == "gemini" || len(list.Data) == 0 {
		list.Data = list.Models
	}
	out := []Found{}
	if e.Kind == "openrouter" {
		out = c.videoModels(ctx, e, secret)
	}
	for _, l := range list.Data {
		embeds := slices.Contains(l.Methods, "embedContent")
		if e.Kind == "gemini" && !embeds && !slices.Contains(l.Methods, "generateContent") {
			continue
		}
		f := l.found(e.Kind)
		if f.Type = TypeOf(e.Kind, f.ID); embeds {
			f.Type = caps.Embedding
		}
		if t, sure := only(e); sure {
			f.Type = t
		} else if in, _ := f.Reported.List("input_modalities"); e.Kind == "llamacpp" && slices.Contains(e.Services, caps.Realtime) && slices.Contains(in, "audio") {
			f.Type = caps.RealtimeVoice
		}
		if l.Meta != nil && f.Type == caps.Embedding {
			f.Reported.Put("dimensions", l.Meta.Length, caps.Reported)
		}
		if f.ID != "" {
			out = append(out, f)
		}
	}
	switch {
	case e.Kind == "llamacpp" && slices.ContainsFunc(list.Data, func(l listed) bool { return l.Status != nil }):
		var wg sync.WaitGroup
		for i := range out {
			if !out[i].Cold { // a question must not load a model
				wg.Go(func() {
					c.llamaProps(ctx, e, secret, "?"+url.Values{"model": {out[i].ID}, "autoload": {"false"}}.Encode(), &out[i])
				})
			}
		}
		wg.Wait()
	case e.Kind == "llamacpp" && len(out) == 1:
		c.llamaProps(ctx, e, secret, "", &out[0])
	case e.Kind == "ollama":
		c.ollama(ctx, e, secret, out)
	case e.Kind == "lmstudio":
		c.lmstudio(ctx, e, secret, out)
	}
	slices.SortFunc(out, func(a, b Found) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (l listed) found(kind string) Found {
	s := caps.Set{}
	f := Found{ID: strings.TrimPrefix(l.ID, "models/"), Name: l.DisplayName, Reported: s}
	if f.ID == "" {
		f.ID = strings.TrimPrefix(l.Name, "models/")
	}
	if f.Name == "" {
		f.Name = l.Name
	}
	put := func(key string, v any) { s.Put(key, v, caps.Reported) }
	for _, n := range []int{l.ContextLength, l.ContextWindow, l.MaxModelLen, l.MaxContextLength, l.MaxInputTokens, l.InputTokenLimit} {
		if n > 0 {
			put("context_window", n)
			break
		}
	}
	put("max_output_tokens", l.OutputTokenLimit)
	if a := l.Architecture; a != nil {
		in := append([]string(nil), a.Input...)
		for i, v := range in {
			if v == "file" {
				in[i] = "pdf"
			}
		}
		if len(in) > 0 {
			put("input_modalities", in)
		}
		if len(a.Output) > 0 {
			put("output_modalities", a.Output)
		}
	}
	if t := l.TopProvider; t != nil {
		put("context_window", t.Context)
		put("max_output_tokens", t.Output)
	}
	if l.Meta != nil {
		put("context_window", l.Meta.Context)
		put("quantization", l.Meta.FType)
	}
	put("quantization", l.Quant)
	f.Cold = kind == "llamacpp" && l.Status != nil && l.Status.Value != "loaded"
	if l.Thinking != nil {
		put("reasoning", *l.Thinking)
	}
	if len(l.Parameters) > 0 {
		has := func(n string) bool { return slices.Contains(l.Parameters, n) }
		put("tools", has("tools"))
		put("forced_tool_choice", has("tool_choice"))
		put("structured_output", has("structured_outputs"))
		put("json_mode", has("response_format"))
		put("reasoning", has("reasoning"))
		put("sampling", has("temperature"))
		put("settings", l.Parameters)
	}
	if kind == "openrouter" {
		for field, key := range map[string]string{"prompt": "price_input", "completion": "price_output", "input_cache_read": "price_cache_read", "input_cache_write": "price_cache_write"} {
			if t, ok := l.Pricing[field].(string); ok {
				if v, err := strconv.ParseFloat(t, 64); err == nil {
					put(key, float64(int64(v*1e12+0.5))/1e6)
				}
			}
		}
		_, cached := l.Pricing["input_cache_read"]
		put("prompt_cache", cached)
	}
	if kind == "anthropic" {
		put("max_output_tokens", l.MaxTokens)
		f.Rejects = claude(l.Capabilities, put)
	}
	return f
}

// claude reads the capability tree of Anthropic's model list. It returns the
// thinking settings the model refuses.
func claude(tree map[string]any, put func(string, any)) (rejects []string) {
	at := func(path ...string) (yes, known bool) {
		var v any = tree
		for _, p := range append(path, "supported") {
			o, ok := v.(map[string]any)
			if !ok {
				return false, false
			}
			v = o[p]
		}
		yes, known = v.(bool)
		return yes, known
	}
	if len(tree) == 0 {
		return nil
	}
	in := []string{"text"}
	if yes, _ := at("image_input"); yes {
		in = append(in, "image")
	}
	if yes, _ := at("pdf_input"); yes {
		in = append(in, "pdf")
	}
	put("input_modalities", in)
	put("output_modalities", []string{"text"})
	if yes, ok := at("structured_outputs"); ok {
		put("structured_output", yes)
		put("strict_tools", yes)
		if !yes {
			rejects = append(rejects, "output_config.format", "tools.strict")
		}
	}
	if yes, ok := at("thinking"); ok {
		put("reasoning", yes)
	}
	levels := []string{}
	for _, l := range caps.Efforts {
		if yes, ok := at("effort", l); yes {
			levels = append(levels, l)
		} else if ok {
			rejects = append(rejects, "output_config.effort."+l)
		}
	}
	if yes, ok := at("effort"); ok {
		put("reasoning_efforts", levels)
		if !yes {
			rejects = append(rejects, "output_config.effort")
		}
	}
	for _, t := range []string{"adaptive", "enabled", "disabled"} {
		if yes, ok := at("thinking", "types", t); ok && !yes {
			rejects = append(rejects, "thinking."+t)
			if t == "disabled" {
				put("reasoning_always_on", true)
			}
		}
	}
	return rejects
}

// llamaProps reads what llama.cpp says about a model that is loaded. The query
// names it if there are several.
func (c *Client) llamaProps(ctx context.Context, e *store.Endpoint, secret, query string, f *Found) {
	s := f.Reported
	status, _, body, err := c.get(ctx, e, secret, rootOf(e)+"/props"+query)
	var p struct {
		Settings struct {
			Context int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Slots int    `json:"total_slots"`
		FType string `json:"model_ftype"`
		// New versions add values of other types to these two.
		Modalities map[string]any `json:"modalities"`
		Template   map[string]any `json:"chat_template_caps"`
		Voices     jsontext.Value `json:"voices"`
	}
	if f.Cold = err != nil || status != 200; f.Cold {
		return
	}
	if err := json.Unmarshal(body, &p); err != nil {
		slog.Warn("llama.cpp's description of itself could not be read, so its slots and features are unknown", "endpoint", e.Name, "error", err)
		return
	}
	f.Slots = max(p.Slots, 0)
	s.Put("context_window", p.Settings.Context, caps.Reported)
	s.Put("quantization", p.FType, caps.Reported)
	var voices []string
	if json.Unmarshal(p.Voices, &voices) == nil && len(voices) > 0 {
		s.Put("voices", voices, caps.Reported)
	}
	in := []string{"text"}
	for _, x := range [][2]string{{"vision", "image"}, {"audio", "audio"}, {"video", "video"}} {
		if p.Modalities[x[0]] == true {
			in = append(in, x[1])
		}
	}
	s.Put("input_modalities", in, caps.Reported)
	for from, to := range map[string]string{"supports_tools": "tools", "supports_parallel_tool_calls": "parallel_tool_calls"} {
		if v, ok := p.Template[from].(bool); ok {
			s.Put(to, v, caps.Reported)
		}
	}
	if levels, _ := p.Template["reasoning_effort_levels"].([]any); len(levels) > 0 {
		s.Put("reasoning", true, caps.Reported)
		s.Put("reasoning_efforts", words(levels), caps.Reported)
	}
	refused, _ := p.Template["reasoning_effort_rejected"].([]any)
	for _, l := range words(refused) {
		f.Rejects = append(f.Rejects, refusals(l)...)
	}
}

func words(list []any) (out []string) {
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Facts is what the public list and the provider's own API documentation say
// about a model, before anything was tested.
func Facts(d *caps.Directory, kind, model string, typ caps.Type) caps.Set {
	if typ != caps.Language {
		return otherFacts(d, kind, model, typ)
	}
	k := KindOf(kind)
	s := caps.Overlay(d.Find(k.Directory, model))
	put := func(key string, v any) {
		if _, ok := s[key]; !ok {
			s.Put(key, v, caps.Catalog)
		}
	}
	all := []string{"temperature", "top_p", "top_k", "stop", "seed", "frequency_penalty", "presence_penalty"}
	settings := []string(nil)
	switch {
	case kind == "openai":
		settings = []string{"temperature", "top_p", "stop", "seed", "frequency_penalty", "presence_penalty", "verbosity"}
		put("cache_min_tokens", 1024)
		put("json_mode", true)
		put("strict_tools", true)
	case kind == "anthropic" || kind == store.ClaudeCode:
		settings = []string{"temperature", "top_p", "top_k", "stop"}
	case kind == "gemini":
		settings = all
		put("json_mode", true)
	case k.Own:
		settings = all
		put("prompt_cache", true)
		put("output_modalities", []string{"text"})
		for _, p := range []string{"price_input", "price_output"} {
			put(p, 0)
		}
	}
	if kind == store.ClaudeCode { // the plan is paid for already
		for _, p := range []string{"price_input", "price_output", "price_cache_read", "price_cache_write"} {
			s.Put(p, 0, caps.Catalog)
		}
	}
	if kind == "openai" || kind == "anthropic" || kind == store.ClaudeCode || kind == "gemini" {
		put("prompt_cache", true)
		put("cache_ttl_seconds", int(k.CacheTTL/time.Second))
		if yes, _ := s.Bool("tools"); yes {
			put("parallel_tool_calls", true)
			put("forced_tool_choice", true)
		}
	}
	if yes, ok := s.Bool("sampling"); ok && !yes {
		settings = slices.DeleteFunc(settings, func(n string) bool { return n == "temperature" || n == "top_p" || n == "top_k" })
	}
	if settings != nil {
		put("settings", settings)
	}
	return s
}
