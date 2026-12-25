package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

// Config is everything an administrator sets. It never holds provider
// credentials; those are kept apart, see Store.Secret.
type Config struct {
	Endpoints []Endpoint     `json:"endpoints"`
	Models    []LogicalModel `json:"models"`
	Keys      []APIKey       `json:"keys"`
	Settings  Settings       `json:"settings"`
}

// A Claude plan has no credential here. Claude Code sends its own login with
// each request, and it may only go to Anthropic.
const (
	ClaudeCode    = "claude-code" // the kind of such an endpoint
	ClaudeCodeURL = "https://api.anthropic.com/v1"
	AgentLogin    = "agent" // the way to sign in: with what the agent sent
)

// Endpoint is one place that serves models, with one credential.
type Endpoint struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Kind    string            `json:"kind"`     // openai, anthropic, vllm, ... see upstream.Kinds
	BaseURL string            `json:"base_url"` // up to and including the version, such as https://host/v1
	Formats []dialect.Format  `json:"formats"`  // the language APIs it serves, best first
	Auth    string            `json:"auth"`     // bearer, x-api-key, x-goog-api-key, none or agent
	Hint    string            `json:"secret_hint"`
	Headers map[string]string `json:"headers"`
	Enabled bool              `json:"enabled"`
	Tested  bool              `json:"tested"` // a real reply has come back from it
	// CacheGroup names the storage this server shares with others for its KV
	// cache. Conversations can move within a group without being read again.
	CacheGroup string `json:"cache_group"`
	// SaveEveryTurn keeps a copy of the cache after each reply, so that a crash
	// doesn't lose it. The copy contains the prompt.
	SaveEveryTurn bool `json:"save_every_turn"`
	// Services are the other APIs it serves. Nil means that it was not looked up.
	Services []caps.Service `json:"services,omitzero"`
}

type Placement string

const (
	InOrder  Placement = "order"
	ByLoad   Placement = "load"
	Fastest  Placement = "fastest"
	Cheapest Placement = "cheapest"
)

type Stickiness string

const (
	WhileCached Stickiness = "cache"
	WholeTalk   Stickiness = "session"
	NotSticky   Stickiness = "none"
)

// Window says which context window agents are told about.
type Window string

const (
	Smallest Window = "smallest" // every member can take what agents send
	Largest  Window = "largest"  // the router shortens conversations for smaller members
)

// LogicalModel is what agents call: one name for several members.
type LogicalModel struct {
	ID          string     `json:"id"`
	Aliases     []string   `json:"aliases"`
	Type        caps.Type  `json:"type"` // empty means a language model
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Placement   Placement  `json:"placement"`
	Stickiness  Stickiness `json:"stickiness"`
	HoldSeconds int        `json:"hold_seconds"` // how long to wait for a resting member
	Window      Window     `json:"window"`       // empty means smallest
	Members     []Member   `json:"members"`
	Created     time.Time  `json:"created"`
	// Reference is what the vectors of an embedding model look like. Members
	// whose vectors differ never answer, because an index holding both finds
	// the wrong things.
	Reference *Reference `json:"reference"`
}

// Reference holds one model's vectors of the test texts.
type Reference struct {
	ID      string    `json:"id"`
	From    string    `json:"from"` // the model and endpoint they came from
	At      time.Time `json:"at"`
	Size    int       `json:"size"`    // numbers per vector
	Vectors []byte    `json:"vectors"` // as 32-bit floats, one text after the other
}

// SameVectors is how alike two members' vectors of each test text have to be.
// Quantizations of one model reach 0.995, and other models stay below 0.4.
const SameVectors = 0.98

// Room is how many requests the member takes at once, or 0 for any number.
func (m *Member) Room() int {
	if m.MaxConcurrent > 0 {
		return m.MaxConcurrent
	}
	return m.Slots
}

// Member is one endpoint's version of a logical model.
type Member struct {
	ID            string         `json:"id"`
	EndpointID    string         `json:"endpoint_id"`
	Model         string         `json:"model"` // the endpoint's own name for it
	Enabled       bool           `json:"enabled"`
	MaxConcurrent int            `json:"max_concurrent"` // 0 means what the server has room for, if it says so
	Slots         int            `json:"slots"`          // how many requests its server runs at once, 0 if unknown
	Format        dialect.Format `json:"format"`         // empty picks the best one per request
	Timers        Timers         `json:"timers"`
	Rejects       []string       `json:"rejects"` // optional settings it is known to refuse
	Catalog       caps.Set       `json:"catalog"`
	Reported      caps.Set       `json:"reported"`
	Tested        caps.Set       `json:"tested"`
	Override      caps.Set       `json:"override"`
}

// Caps is everything known about the member, strongest source last.
func (m *Member) Caps() caps.Set { return caps.Overlay(m.Catalog, m.Reported, m.Tested, m.Override) }

// Timers are in seconds. Zero means the default.
type Timers struct {
	Connect    float64 `json:"connect"`
	FirstToken float64 `json:"first_token"`
	Thinking   float64 `json:"thinking"`
	Gap        float64 `json:"gap"`
}

var DefaultTimers = Timers{Connect: 5, FirstToken: 120, Thinking: 600, Gap: 60}

func (t Timers) OrDefault() Timers { return t.For(caps.Language) }

// TimersFor are the defaults for a type of model. An hour of speech or a large
// picture takes a while, and nothing comes before it is done.
func TimersFor(t caps.Type) Timers {
	d := DefaultTimers
	if t == caps.Transcription || t == caps.Image {
		d.FirstToken = 600
	}
	if t == caps.RealtimeVoice { // someone is on the line
		d.FirstToken, d.Gap = 30, 30
	}
	return d
}

// For fills in the defaults of a type of model.
func (t Timers) For(typ caps.Type) Timers {
	std := TimersFor(typ)
	pick := func(v, d float64) float64 {
		if v > 0 {
			return v
		}
		return d
	}
	return Timers{pick(t.Connect, std.Connect), pick(t.FirstToken, std.FirstToken), pick(t.Thinking, std.Thinking), pick(t.Gap, std.Gap)}
}

type LoopAction string

const (
	LoopFlag LoopAction = "flag"
	LoopNote LoopAction = "note"
	LoopStop LoopAction = "stop"
)

// APIKey lets agents in. One key can serve any number of agents.
type APIKey struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Hash      string     `json:"hash"`
	Hint      string     `json:"hint"`
	Created   time.Time  `json:"created"`
	Expires   *time.Time `json:"expires"`
	Revoked   *time.Time `json:"revoked"`
	Limits    Limits     `json:"limits"`
	Loop      LoopAction `json:"loop"`
	LogPrompt bool       `json:"log_prompts"`
}

// Limits are optional; zero and empty mean no limit.
type Limits struct {
	Models          []string `json:"models"`
	RequestsPerMin  int      `json:"requests_per_minute"`
	SpendPerDay     float64  `json:"spend_per_day"`
	TokensPerDay    int      `json:"tokens_per_day"`
	Conversations   int      `json:"conversations"` // running at the same time
	RequestsPerTalk int      `json:"requests_per_session"`
	SpendPerTalk    float64  `json:"spend_per_session"`
}

func (k *APIKey) Active(now time.Time) bool {
	return k.Revoked == nil && (k.Expires == nil || now.Before(*k.Expires))
}

func (k *APIKey) Allows(model string) bool {
	return len(k.Limits.Models) == 0 || slices.Contains(k.Limits.Models, model)
}

type Settings struct {
	PublicURL      string   `json:"public_url"`    // the address agents use
	AllowedHosts   []string `json:"allowed_hosts"` // extra names the admin UI answers to
	StoreReplies   bool     `json:"store_replies"` // for Responses clients that ask for it
	ReplyDays      int      `json:"reply_days"`
	LogDays        int      `json:"log_days"`
	FetchDirectory bool     `json:"fetch_directory"` // download the public models.dev list
	OTLPEndpoint   string   `json:"otlp_endpoint"`
	MetricsPublic  bool     `json:"metrics_public"` // serve /metrics without signing in
	CacheGB        int      `json:"cache_gb"`       // for the saved KV caches of one group
	// ForgetReasoning turns off that reasoning is kept for agents that lose it.
	ForgetReasoning bool `json:"forget_reasoning"`
}

// DefaultCacheGB also stands in for 0, which older settings have.
const DefaultCacheGB = 10

func Default() *Config {
	return &Config{Settings: Settings{StoreReplies: true, ReplyDays: 7, LogDays: 30, FetchDirectory: true, CacheGB: DefaultCacheGB}}
}

// NewID makes a short random ID with a readable prefix.
func NewID(prefix string) string {
	b := make([]byte, 9)
	rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

const keyPrefix = "d2_"

// NewKey returns the key itself, to be shown once, and the record to store.
func NewKey(name string) (string, APIKey) {
	b := make([]byte, 32)
	rand.Read(b)
	plain := keyPrefix + base64.RawURLEncoding.EncodeToString(b)
	return plain, APIKey{ID: NewID("key"), Name: name, Hash: HashKey(plain), Hint: plain[:7] + "…" + plain[len(plain)-4:], Created: time.Now().UTC(), Loop: LoopFlag}
}

// IsKey reports whether text looks like one of this router's own keys.
func IsKey(plain string) bool { return strings.HasPrefix(plain, keyPrefix) }

// HashKey needs no salt or slow hash: the keys are 32 random bytes.
func HashKey(plain string) string {
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])
}

func (c *Config) Endpoint(id string) *Endpoint {
	for i := range c.Endpoints {
		if c.Endpoints[i].ID == id {
			return &c.Endpoints[i]
		}
	}
	return nil
}

// Model finds a logical model by ID or alias.
func (c *Config) Model(name string) *LogicalModel {
	for i := range c.Models {
		if c.Models[i].ID == name || slices.Contains(c.Models[i].Aliases, name) {
			return &c.Models[i]
		}
	}
	return nil
}

func (c *Config) Key(id string) *APIKey {
	for i := range c.Keys {
		if c.Keys[i].ID == id {
			return &c.Keys[i]
		}
	}
	return nil
}

func (c *Config) KeyByHash(hash string) *APIKey {
	for i := range c.Keys {
		if c.Keys[i].Hash == hash {
			return &c.Keys[i]
		}
	}
	return nil
}

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)

// Validate checks a whole config before it goes live.
func (c *Config) Validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }

	ids := map[string]bool{}
	for _, e := range c.Endpoints {
		if e.ID == "" || ids[e.ID] {
			bad("endpoint %q has a missing or repeated ID", e.Name)
		}
		ids[e.ID] = true
		if strings.TrimSpace(e.Name) == "" {
			bad("an endpoint needs a name")
		}
		u, err := url.Parse(e.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("%s: the address must start with http:// or https://", e.Name)
		} else if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			bad("%s: the address must not contain a user name, query or fragment", e.Name)
		}
		if len(e.Formats)+len(e.Services) == 0 {
			bad("%s offers nothing. Choose at least one API", e.Name)
		}
		for _, v := range e.Services {
			if !slices.Contains(caps.Services, v) {
				bad("%s: %q is not a known service", e.Name, v)
			}
		}
		for _, f := range e.Formats {
			if dialect.For(f) == nil {
				bad("%s: %q is not a known API", e.Name, f)
			}
		}
		if e.Kind == ClaudeCode || e.Auth == AgentLogin {
			if e.Kind != ClaudeCode || e.Auth != AgentLogin || e.BaseURL != ClaudeCodeURL || !slices.Equal(e.Formats, []dialect.Format{dialect.Messages}) || len(e.Services) > 0 || e.Hint != "" || len(e.Headers) > 0 || e.CacheGroup != "" {
				bad("%s: a Claude plan is used with Claude Code's own login, which goes unchanged to %s and is never stored. Only its name can be set", e.Name, ClaudeCodeURL)
			}
		} else if !slices.Contains([]string{"bearer", "x-api-key", "x-goog-api-key", "none"}, e.Auth) {
			bad("%s: %q is not a known way to sign in", e.Name, e.Auth)
		}
		if len(e.CacheGroup) > 64 || strings.TrimSpace(e.CacheGroup) != e.CacheGroup {
			bad("%s: the cache group must be at most 64 characters, without spaces around it", e.Name)
		}
		if e.SaveEveryTurn && e.CacheGroup == "" {
			bad("%s: saving the cache needs a cache group", e.Name)
		}
		for k, v := range e.Headers {
			if strings.ContainsAny(k+v, "\r\n") || k == "" {
				bad("%s: header %q is not valid", e.Name, k)
			}
		}
	}

	names, members := map[string]bool{}, map[string]bool{}
	for _, m := range c.Models {
		for _, n := range append([]string{m.ID}, m.Aliases...) {
			if !modelName.MatchString(n) {
				bad("%q can't be a model name: use letters, digits and . _ : / @ + -", n)
			}
			if names[n] {
				bad("the model name %q is used twice", n)
			}
			names[n] = true
		}
		if caps.InfoOf(m.Type) == nil {
			bad("%s: %q is not a known type of model", m.ID, string(m.Type))
		}
		if !slices.Contains([]Placement{InOrder, ByLoad, Fastest, Cheapest}, m.Placement) {
			bad("%s: %q is not a known placement", m.ID, m.Placement)
		}
		if !slices.Contains([]Stickiness{WhileCached, WholeTalk, NotSticky}, m.Stickiness) {
			bad("%s: %q is not a known stickiness", m.ID, m.Stickiness)
		}
		if !slices.Contains([]Window{"", Smallest, Largest}, m.Window) {
			bad("%s: %q is not a known context window setting", m.ID, m.Window)
		}
		if m.HoldSeconds < 0 || m.HoldSeconds > 600 {
			bad("%s: holding a request is limited to 0 to 600 seconds", m.ID)
		}
		for _, x := range m.Members {
			if x.ID == "" || members[x.ID] {
				bad("%s: a member has a missing or repeated ID", m.ID)
			}
			members[x.ID] = true
			e := c.Endpoint(x.EndpointID)
			if e == nil {
				bad("%s: a member points to an endpoint that does not exist", m.ID)
				continue
			}
			if m.Type == caps.Language && len(e.Formats) == 0 {
				bad("%s: %s offers no language API", m.ID, e.Name)
			}
			if m.Type != caps.Language && e.Auth == AgentLogin {
				bad("%s: the Claude plan %s only serves language models", m.ID, e.Name)
			}
			if x.Model == "" {
				bad("%s: the member on %s needs a model name", m.ID, e.Name)
			}
			if x.Format != "" && !slices.Contains(e.Formats, x.Format) {
				bad("%s: %s does not serve the %s API", m.ID, e.Name, x.Format)
			}
			if x.MaxConcurrent < 0 {
				bad("%s: the request limit on %s can't be negative", m.ID, e.Name)
			}
			t := x.Timers
			for _, v := range []float64{t.Connect, t.FirstToken, t.Thinking, t.Gap} {
				if v < 0 || v > 7200 {
					bad("%s: timers on %s are limited to 0 to 7200 seconds", m.ID, e.Name)
					break
				}
			}
		}
	}

	keys := map[string]bool{}
	for _, k := range c.Keys {
		if k.ID == "" || keys[k.ID] || len(k.Hash) != 64 {
			bad("API key %q is damaged", k.Name)
		}
		keys[k.ID] = true
		if strings.TrimSpace(k.Name) == "" {
			bad("an API key needs a name")
		}
		if !slices.Contains([]LoopAction{LoopFlag, LoopNote, LoopStop}, k.Loop) {
			bad("%s: %q is not a known loop action", k.Name, k.Loop)
		}
		l := k.Limits
		if l.RequestsPerMin < 0 || l.SpendPerDay < 0 || l.TokensPerDay < 0 || l.Conversations < 0 || l.RequestsPerTalk < 0 || l.SpendPerTalk < 0 {
			bad("%s: limits can't be negative", k.Name)
		}
	}
	s := c.Settings
	if s.ReplyDays < 0 || s.ReplyDays > 365 || s.LogDays < 1 || s.LogDays > 3650 {
		bad("logs are kept 1 to 3650 days and stored replies 0 to 365 days")
	}
	if s.CacheGB < 0 || s.CacheGB > 100_000 {
		bad("the saved caches of a group can take 1 to 100000 GB")
	}
	return errors.Join(errs...)
}
