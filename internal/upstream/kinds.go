// Package upstream talks to model servers: sign-in, transport, finding out what
// a server offers, and testing it.
package upstream

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// Kind is what is known in advance about a provider or server program.
type Kind struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	BaseURL   string           `json:"base_url"`
	Formats   []dialect.Format `json:"formats"` // best first
	Auth      string           `json:"auth"`
	Directory string           `json:"-"` // its name on models.dev
	// Own marks server programs people run themselves.
	Own bool `json:"own"`
	// FetchMedia means the router downloads linked images itself, because the
	// server can't, or must not be sent to addresses an agent chose.
	FetchMedia bool `json:"-"`
	// Quiet means it reasons without sending anything, so a long wait for the
	// first token is normal.
	Quiet    bool                        `json:"-"`
	CacheTTL time.Duration               `json:"-"`
	Rejects  map[dialect.Format][]string `json:"-"`
}

const (
	chat      = dialect.Chat
	responses = dialect.Responses
	messages  = dialect.Messages
	gemini    = dialect.Gemini
)

// Some servers accept tool types they don't know with a 200 and leave them out,
// so nothing can be learned from an error. Only OpenAI is trusted with them.
var (
	ownRejects    = map[dialect.Format][]string{responses: {"tools.custom", "tools.namespace", "prompt_cache_key"}, chat: {"prompt_cache_key", "verbosity"}}
	llamaRejects  = map[dialect.Format][]string{responses: append([]string{"tools.hosted"}, ownRejects[responses]...), messages: {"tools.hosted"}, chat: ownRejects[chat]}
	hostedRejects = map[dialect.Format][]string{responses: {"tools.namespace"}}
)

// Kinds lists the presets, in the order the UI offers them.
var Kinds = []Kind{
	{ID: "openai", Name: "OpenAI", BaseURL: "https://api.openai.com/v1", Formats: []dialect.Format{responses, chat}, Auth: "bearer", Directory: "openai", Quiet: true, CacheTTL: 10 * time.Minute, Rejects: map[dialect.Format][]string{chat: {"max_tokens", "top_k"}}},
	{ID: "anthropic", Name: "Anthropic", BaseURL: "https://api.anthropic.com/v1", Formats: []dialect.Format{messages}, Auth: "x-api-key", Directory: "anthropic", CacheTTL: 5 * time.Minute},
	{ID: store.ClaudeCode, Name: "Claude plan, for Claude Code only", BaseURL: store.ClaudeCodeURL, Formats: []dialect.Format{messages}, Auth: store.AgentLogin, Directory: "anthropic", CacheTTL: 5 * time.Minute},
	{ID: "gemini", Name: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta", Formats: []dialect.Format{gemini}, Auth: "x-goog-api-key", Directory: "google", FetchMedia: true, CacheTTL: 5 * time.Minute},
	{ID: "openrouter", Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", Formats: []dialect.Format{chat, messages, responses}, Auth: "bearer", Directory: "openrouter", Quiet: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "xai", Name: "xAI", BaseURL: "https://api.x.ai/v1", Formats: []dialect.Format{responses, chat}, Auth: "bearer", Directory: "xai", Quiet: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "deepseek", Name: "DeepSeek", BaseURL: "https://api.deepseek.com/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "deepseek", CacheTTL: time.Hour},
	{ID: "mistral", Name: "Mistral", BaseURL: "https://api.mistral.ai/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "mistral", CacheTTL: 5 * time.Minute, Rejects: map[dialect.Format][]string{chat: {"stream_options"}}},
	{ID: "groq", Name: "Groq", BaseURL: "https://api.groq.com/openai/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "groq", CacheTTL: 5 * time.Minute},
	{ID: "together", Name: "Together AI", BaseURL: "https://api.together.xyz/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "togetherai", CacheTTL: 5 * time.Minute},
	{ID: "fireworks", Name: "Fireworks", BaseURL: "https://api.fireworks.ai/inference/v1", Formats: []dialect.Format{chat, responses, messages}, Auth: "bearer", Directory: "fireworks-ai", CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "cerebras", Name: "Cerebras", BaseURL: "https://api.cerebras.ai/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "cerebras", CacheTTL: 5 * time.Minute},
	{ID: "vllm", Name: "vLLM", Formats: []dialect.Format{chat, responses, messages}, Auth: "none", Own: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "sglang", Name: "SGLang", Formats: []dialect.Format{chat}, Auth: "none", Own: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "llamacpp", Name: "llama.cpp", Formats: []dialect.Format{chat, messages, responses}, Auth: "none", Own: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: llamaRejects},
	{ID: "ollama", Name: "Ollama", Formats: []dialect.Format{chat}, Auth: "none", Own: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "lmstudio", Name: "LM Studio", Formats: []dialect.Format{chat}, Auth: "none", Own: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "custom", Name: "Other, OpenAI-compatible", Formats: []dialect.Format{chat}, Auth: "bearer", FetchMedia: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
}

// KindOf returns the preset, or the general one for an unknown ID.
func KindOf(id string) *Kind {
	i := slices.IndexFunc(Kinds, func(k Kind) bool { return k.ID == id })
	if i < 0 {
		i = len(Kinds) - 1
	}
	return &Kinds[i]
}

func kindForHost(base string) *Kind {
	u, err := url.Parse(base)
	if err != nil {
		return nil
	}
	for i := range Kinds {
		if k, err := url.Parse(Kinds[i].BaseURL); err == nil && k.Host != "" && Kinds[i].Auth != store.AgentLogin && strings.EqualFold(k.Host, u.Host) {
			return &Kinds[i]
		}
	}
	return nil
}

// Settings that a later 400 can teach the router to leave out, by the names the
// codecs use.
var optional = []string{
	"temperature", "top_p", "top_k", "seed", "stop", "stop_sequences", "frequency_penalty", "presence_penalty", "prompt_cache_key",
	"parallel_tool_calls", "stream_options", "max_tokens", "verbosity", "reasoning.summary",
}

// Accepts returns the check the codecs use for one member.
func Accepts(e *store.Endpoint, mem *store.Member, f dialect.Format, learned []string) func(string) bool {
	fixed := KindOf(e.Kind).Rejects[f]
	return func(s string) bool {
		return !slices.Contains(fixed, s) && !slices.Contains(mem.Rejects, s) && !slices.Contains(learned, s)
	}
}

// Rejects lists what is known in advance and what was learned.
func Rejects(e *store.Endpoint, mem *store.Member, f dialect.Format, learned []string) []string {
	return slices.Concat(KindOf(e.Kind).Rejects[f], mem.Rejects, learned)
}

// Learn reads a rejection and returns the settings to leave out next time, or
// nothing when the request itself was at fault. sent is the request's own
// reasoning level.
func Learn(f dialect.Format, e *dialect.APIError, sent string) []string {
	if e.Class != dialect.BadRequest {
		return nil
	}
	msg := strings.ToLower(e.Message)
	about := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(msg, w) })
	}
	if !strings.HasPrefix(e.Code, "unsupported") && e.Code != "unknown_parameter" &&
		!about("not supported", "unsupported", "not support", "deprecated", "not permitted", "unrecognized", "unknown parameter", "unknown field", "unexpected role", "cannot both be specified", "not allowed") {
		return nil
	}
	switch {
	case about("cannot both be specified") && about("top_p"):
		return []string{"temperature+top_p"}
	case about("thinking.type.enabled", `"thinking.type": "enabled"`, "budget_tokens"):
		return []string{"thinking.enabled"}
	case about("adaptive thinking", "thinking.type.adaptive"):
		return []string{"thinking.adaptive"}
	case about("thinking.type.disabled", "thinking cannot be disabled", "disabling thinking"):
		return []string{"thinking.disabled"}
	case about("role") && about("system") && about("unexpected role", "not supported", "not allowed"):
		return []string{"messages.system"}
	case e.Param == "include" || about("encrypted content"):
		return []string{"include.reasoning"}
	case about("prefill", "must end with a user message"):
		return []string{"prefill"}
	}
	name := e.Param
	if name == "" {
		name = quoted(e.Message)
	}
	switch name = strings.TrimSuffix(name, "."); name {
	case "reasoning_effort", "reasoning.effort", "output_config.effort":
		if sent != "" && sent != "none" {
			return []string{name + "." + sent}
		}
		return []string{name}
	case "text.verbosity":
		return []string{"verbosity"}
	case "tool_choice":
		return []string{"tool_choice.forced"}
	}
	if slices.Contains(optional, name) {
		return []string{name}
	}
	return nil
}

// quoted returns the first name in quotes or backticks, or the path before the
// first colon, which is how providers point at a field.
func quoted(s string) string {
	for _, q := range []string{"`", "'", `"`} {
		if _, rest, ok := strings.Cut(s, q); ok {
			if name, _, ok := strings.Cut(rest, q); ok {
				return name
			}
		}
	}
	name, _, _ := strings.Cut(s, ":")
	return name
}
