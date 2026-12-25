// Package upstream talks to model servers: sign-in, transport, finding out what
// a server offers, and testing it.
package upstream

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// Kind is what is known in advance about a provider or server program.
type Kind struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	BaseURL   string           `json:"base_url"`
	Formats   []dialect.Format `json:"formats"`  // best first
	Services  []caps.Service   `json:"services"` // that it may offer, beside the formats
	Auth      string           `json:"auth"`
	Directory string           `json:"-"` // its name on models.dev
	// Own marks server programs people run themselves.
	Own bool `json:"own"`
	// Cuts lists the APIs in which a conversation that is too long loses its
	// oldest messages without a word, or may do so.
	Cuts []dialect.Format `json:"-"`
	// Loads marks programs that may load a model only when it is asked for, and
	// unload it again later.
	Loads bool `json:"-"`
	// FetchMedia means the router downloads linked images itself, because the
	// server can't, or must not be sent to addresses an agent chose.
	FetchMedia bool `json:"-"`
	// Quiet means it reasons without sending anything, so a long wait for the
	// first token is normal.
	Quiet bool `json:"-"`
	// Reasoning is where it takes reasoning that another server wrote, in the
	// Chat API. It is empty for providers that sign or encrypt theirs, or that
	// may not take any.
	Reasoning string `json:"-"`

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
	{ID: "openai", Name: "OpenAI", BaseURL: "https://api.openai.com/v1", Formats: []dialect.Format{responses, chat}, Services: []caps.Service{caps.Embeddings, caps.Transcriptions, caps.Translations, caps.Speaking, caps.Images, caps.ImageEdits, caps.Realtime}, Auth: "bearer", Directory: "openai", Quiet: true, CacheTTL: 10 * time.Minute, Rejects: map[dialect.Format][]string{chat: {"max_tokens", "top_k"}}},
	{ID: "anthropic", Name: "Anthropic", BaseURL: "https://api.anthropic.com/v1", Formats: []dialect.Format{messages}, Auth: "x-api-key", Directory: "anthropic", CacheTTL: 5 * time.Minute},
	{ID: store.ClaudeCode, Name: "Claude plan, for Claude Code only", BaseURL: store.ClaudeCodeURL, Formats: []dialect.Format{messages}, Auth: store.AgentLogin, Directory: "anthropic", CacheTTL: 5 * time.Minute},
	{ID: "gemini", Name: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta", Formats: []dialect.Format{gemini}, Services: []caps.Service{caps.Embeddings, caps.Images, caps.Videos, caps.VideoEdits, caps.VideoExtensions}, Auth: "x-goog-api-key", Directory: "google", FetchMedia: true, CacheTTL: 5 * time.Minute},
	{ID: "openrouter", Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", Formats: []dialect.Format{chat, messages, responses}, Services: []caps.Service{caps.Embeddings, caps.Transcriptions, caps.Speaking, caps.Images, caps.Videos, caps.VideoEdits, caps.VideoExtensions}, Auth: "bearer", Directory: "openrouter", Quiet: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "xai", Name: "xAI", BaseURL: "https://api.x.ai/v1", Formats: []dialect.Format{responses, chat}, Services: []caps.Service{caps.Images, caps.ImageEdits, caps.Realtime, caps.Videos, caps.VideoEdits, caps.VideoExtensions}, Auth: "bearer", Directory: "xai", Quiet: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "deepseek", Name: "DeepSeek", BaseURL: "https://api.deepseek.com/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "deepseek", Reasoning: "reasoning_content", CacheTTL: time.Hour},
	{ID: "mistral", Name: "Mistral", BaseURL: "https://api.mistral.ai/v1", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings, caps.Transcriptions}, Auth: "bearer", Directory: "mistral", CacheTTL: 5 * time.Minute, Rejects: map[dialect.Format][]string{chat: {"stream_options", "tool_ids", "messages.reasoning"}}},
	{ID: "groq", Name: "Groq", BaseURL: "https://api.groq.com/openai/v1", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Transcriptions, caps.Translations, caps.Speaking}, Auth: "bearer", Directory: "groq", CacheTTL: 5 * time.Minute},
	{ID: "together", Name: "Together AI", BaseURL: "https://api.together.xyz/v1", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Translations, caps.Speaking, caps.Images}, Auth: "bearer", Directory: "togetherai", CacheTTL: 5 * time.Minute},
	{ID: "fireworks", Name: "Fireworks", BaseURL: "https://api.fireworks.ai/inference/v1", Formats: []dialect.Format{chat, responses, messages}, Services: []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Translations}, Auth: "bearer", Directory: "fireworks-ai", CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
	{ID: "cerebras", Name: "Cerebras", BaseURL: "https://api.cerebras.ai/v1", Formats: []dialect.Format{chat}, Auth: "bearer", Directory: "cerebras", CacheTTL: 5 * time.Minute},
	{ID: "cohere", Name: "Cohere", BaseURL: "https://api.cohere.com/v2", Services: []caps.Service{caps.Embeddings, caps.Reranking}, Auth: "bearer", Directory: "cohere"},
	{ID: "voyage", Name: "Voyage AI", BaseURL: "https://api.voyageai.com/v1", Services: []caps.Service{caps.Embeddings, caps.Reranking}, Auth: "bearer", Directory: "voyageai"},
	{ID: "jina", Name: "Jina AI", BaseURL: "https://api.jina.ai/v1", Services: []caps.Service{caps.Embeddings, caps.Reranking}, Auth: "bearer", Directory: "jina"},
	{ID: "vllm", Name: "vLLM", Formats: []dialect.Format{chat, responses, messages}, Services: []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Translations, caps.Speaking, caps.Images, caps.ImageEdits, caps.Realtime, caps.Videos}, Auth: "none", Own: true, Reasoning: "reasoning", FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "sglang", Name: "SGLang", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings, caps.Reranking}, Auth: "none", Own: true, Reasoning: "reasoning_content", FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "llamacpp", Name: "llama.cpp", Formats: []dialect.Format{chat, messages, responses}, Services: []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Speaking, caps.Realtime}, Auth: "none", Own: true, Reasoning: "reasoning_content", Loads: true, FetchMedia: true, CacheTTL: time.Hour, Rejects: llamaRejects},
	{ID: "ollama", Name: "Ollama", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings}, Auth: "none", Own: true, Reasoning: "reasoning", Loads: true, Cuts: []dialect.Format{chat, messages}, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "lmstudio", Name: "LM Studio", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings}, Auth: "none", Own: true, Reasoning: "reasoning_content", Loads: true, Cuts: []dialect.Format{chat, messages, responses}, FetchMedia: true, CacheTTL: time.Hour, Rejects: ownRejects},
	{ID: "whispercpp", Name: "whisper.cpp", Services: []caps.Service{caps.Transcriptions, caps.Translations}, Auth: "none", Own: true, FetchMedia: true},
	{ID: "sdcpp", Name: "stable-diffusion.cpp", Services: []caps.Service{caps.Images, caps.ImageEdits, caps.Videos}, Auth: "none", Own: true, FetchMedia: true},
	{ID: "custom", Name: "Other, OpenAI-compatible", Formats: []dialect.Format{chat}, Services: []caps.Service{caps.Embeddings, caps.Reranking, caps.Transcriptions, caps.Translations, caps.Speaking, caps.Images, caps.ImageEdits, caps.Realtime, caps.Videos, caps.VideoEdits, caps.VideoExtensions}, Auth: "bearer", FetchMedia: true, CacheTTL: 5 * time.Minute, Rejects: hostedRejects},
}

// What packing a model for some server adds to its name.
var packing = regexp.MustCompile(`[-_.](i?q\d\w*|(nv|mx)?fp\d+|b?f\d+|u?int\d+|\d+bit|awq|gptq|gguf|mlx|ud|latest)$`)

// SameModel reports whether two names mean the same model, such as
// "Qwen/Qwen3-8B-AWQ" and "qwen3:8b-q4_K_M".
func SameModel(a, b string) bool { return plainName(a) == plainName(b) }

func plainName(s string) string {
	s = strings.ToLower(s[strings.LastIndex(s, "/")+1:])
	s = strings.ReplaceAll(s, ":", "-")
	for {
		short := packing.ReplaceAllString(s, "")
		if short == s {
			return s
		}
		s = short
	}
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

var refusing = []string{"not supported", "unsupported", "not support", "deprecated", "not permitted", "unrecognized", "unknown parameter", "unknown field", "unexpected role", "cannot both be specified", "not allowed"}

// Refused returns the name of the setting that a member says it doesn't know or
// take, or nothing.
func Refused(e *dialect.APIError) string {
	msg := strings.ToLower(e.Message)
	if e.Class != dialect.BadRequest || !strings.HasPrefix(e.Code, "unsupported") && e.Code != "unknown_parameter" &&
		!slices.ContainsFunc(refusing, func(w string) bool { return strings.Contains(msg, w) }) {
		return ""
	}
	name := e.Param
	if name == "" {
		name = quoted(e.Message)
	}
	return strings.TrimSuffix(name, ".")
}

// Rules about the conversation itself, by the words of the members that have
// them. The codecs can keep to them.
var rules = []struct {
	name string
	text *regexp.Regexp
}{
	{"tool_ids", regexp.MustCompile(`tool call id was .* but must be`)},
	{"tool_ids.plain", regexp.MustCompile(`(tool_use\.id|tool_use_id|tool_calls\[\d+\]\.id|tool_call_id|call_id)\b.*(match pattern|too long)`)},
	{"messages.reasoning", regexp.MustCompile(`messages.*\b(reasoning|reasoning_content|reasoning_details)\b.*(not permitted|unsupported|unexpected|unrecognized|not allowed)|not allowed.*\b(reasoning|reasoning_content|reasoning_details)\b.*messages`)},
	{"messages.system", regexp.MustCompile(`system message must be (at the beginning|the first)|unexpected message role|unexpected role 'system'`)},
	{"messages.order", regexp.MustCompile(`roles must alternate|unexpected role 'user' after role 'tool'`)},
	{"prefill", regexp.MustCompile(`expected last role user`)},
	{NoReasoning, regexp.MustCompile(`reasoning_content.*(must be passed back|is missing)`)},
}

// NoReasoning is the rule of members that want the reasoning of every earlier
// step. NoNotes is learned from those that don't take a note in its place.
const (
	NoReasoning = "messages.no_reasoning"
	NoNotes     = "messages.notes"
)

// Learn reads a rejection and returns the settings to leave out next time, or
// nothing when the request itself was at fault. sent is the request's own
// reasoning level.
func Learn(f dialect.Format, e *dialect.APIError, sent string) []string {
	msg := strings.ToLower(e.Message)
	for _, r := range rules {
		if e.Class == dialect.BadRequest && r.text.MatchString(msg) {
			return []string{r.name}
		}
	}
	name := Refused(e)
	if name == "" {
		return nil
	}
	about := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(msg, w) })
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
	switch name {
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
