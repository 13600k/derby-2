package caps

import "slices"

// Type is what a logical model is for. All its members are of the same type.
type Type string

const (
	Language      Type = "" // also what configs from before there were types have
	Embedding     Type = "embedding"
	Rerank        Type = "rerank"
	Transcription Type = "transcription"
	Speech        Type = "speech"
	Image         Type = "image"
	RealtimeVoice Type = "realtime"
	Video         Type = "video"
)

func (t Type) String() string {
	if t == Language {
		return "language"
	}
	return string(t)
}

// Service is one of the APIs beside those for language models.
type Service string

const (
	Embeddings      Service = "embeddings"
	Reranking       Service = "rerank"
	Transcriptions  Service = "transcriptions"
	Translations    Service = "translations"
	Speaking        Service = "speech"
	Images          Service = "images"
	ImageEdits      Service = "image_edits"
	Realtime        Service = "realtime"
	Videos          Service = "videos"
	VideoEdits      Service = "video_edits"
	VideoExtensions Service = "video_extensions"
)

// Relayed are the services where one request gets one reply.
var Relayed = []Service{Embeddings, Reranking, Transcriptions, Translations, Speaking, Images, ImageEdits}

// Services lists them all, in the order the UI shows them.
var Services = slices.Concat(Relayed, []Service{Realtime, Videos, VideoEdits, VideoExtensions})

// Method is how the service is called. Realtime starts as a GET that becomes a
// WebSocket.
func (s Service) Method() string {
	if s == Realtime {
		return "GET"
	}
	return "POST"
}

// Path is where agents find the service.
func (s Service) Path() string {
	switch s {
	case Transcriptions, Translations, Speaking:
		return "/v1/audio/" + string(s)
	case Images:
		return "/v1/images/generations"
	case ImageEdits:
		return "/v1/images/edits"
	case VideoEdits:
		return "/v1/videos/edits"
	case VideoExtensions:
		return "/v1/videos/extensions"
	}
	return "/v1/" + string(s)
}

// TypeInfo describes a type to people and agents.
type TypeInfo struct {
	ID   Type   `json:"id"`
	Name string `json:"name"`
	// APIs are the names used in /v1/models. For all but language models they
	// are services.
	APIs   []string `json:"apis"`
	Fields []string `json:"fields"`
	// Labels replace those of fields that mean something slightly different here.
	Labels map[string]string `json:"labels"`
}

const longest = "Longest text, in tokens"

// Types lists every type, language models first.
var Types = []TypeInfo{
	{Language, "Language model", []string{"responses", "messages", "chat_completions"}, []string{
		"context_window", "max_output_tokens", "input_modalities", "output_modalities", "tools", "parallel_tool_calls", "forced_tool_choice", "strict_tools",
		"structured_output", "json_mode", "reasoning", "reasoning_efforts", "reasoning_always_on", "prompt_cache", "cache_ttl_seconds", "cache_min_tokens",
		"sampling", "settings", "price_input", "price_output", "price_cache_read", "price_cache_write", "quantization", "knowledge"}, nil},
	{Embedding, "Embeddings", []string{"embeddings"}, []string{
		"dimensions", "shorter_vectors", "context_window", "max_batch", "price_input", "quantization"}, map[string]string{"context_window": longest}},
	{Rerank, "Reranking", []string{"rerank"}, []string{
		"context_window", "max_documents", "price_search", "price_input", "quantization"}, map[string]string{"context_window": longest}},
	{Transcription, "Speech to text", []string{"transcriptions", "translations"}, []string{
		"transcript_formats", "translates", "max_file_mb", "price_minute", "price_input", "price_output", "quantization"}, nil},
	{Speech, "Text to speech", []string{"speech"}, []string{
		"voices", "audio_formats", "max_characters", "price_characters", "price_input", "price_output", "quantization"}, nil},
	{Image, "Images", []string{"images", "image_edits"}, []string{
		"image_edits", "image_formats", "max_images", "price_image", "price_input", "price_output", "quantization"}, nil},
	{RealtimeVoice, "Realtime voice", []string{"realtime"}, []string{
		"context_window", "max_output_tokens", "input_modalities", "output_modalities", "turn_detection", "tools", "voices", "live_audio_formats",
		"price_minute", "price_input", "price_output", "price_cache_read", "price_audio_input", "price_audio_output", "quantization"},
		map[string]string{"price_minute": "$ per minute of conversation"}},
	{Video, "Video", []string{"videos", "video_edits", "video_extensions"}, []string{
		"video_from_image", "video_edits", "video_extensions", "video_sizes", "max_seconds", "sound", "price_second", "quantization"}, nil},
}

// InfoOf returns the description of a type, or nil if there is none.
func InfoOf(t Type) *TypeInfo {
	i := slices.IndexFunc(Types, func(x TypeInfo) bool { return x.ID == t })
	if i < 0 {
		return nil
	}
	return &Types[i]
}

// Offers reports whether models of this type answer at the service.
func (t Type) Offers(s Service) bool {
	x := InfoOf(t)
	return t != Language && x != nil && slices.Contains(x.APIs, string(s))
}
