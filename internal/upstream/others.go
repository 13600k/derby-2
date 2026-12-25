package upstream

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// Lists of models rarely say what each is for, but the names do.
var typeNames = []struct {
	typ  caps.Type
	name *regexp.Regexp
}{
	{caps.RealtimeVoice, regexp.MustCompile(`realtime|(^|[/_-])voice[-_.]`)},
	{caps.Video, regexp.MustCompile(`(^|[/_-])(video|veo|sora|wan|ltx|hunyuanvideo|cogvideox)([-_.0-9]|$)|^gemini-omni-`)},
	{caps.Rerank, regexp.MustCompile(`rerank`)},
	{caps.Embedding, regexp.MustCompile(`embed|minilm|(^|[/_-])(bge|e5|gte)[-_.]`)},
	{caps.Transcription, regexp.MustCompile(`whisper|transcri|(^|[/_-])(parakeet|canary)[-_.]`)},
	{caps.Speech, regexp.MustCompile(`(^|[^a-z])tts([^a-z]|$)|kokoro|text-to-speech`)},
	{caps.Image, regexp.MustCompile(`(^|[/_-])(image|imagen|dall-e|flux|sdxl)([-_.0-9]|$)|stable-diffusion`)},
}

// TypeOf guesses what a model is for. It only helps people choose.
func TypeOf(kind, model string) caps.Type {
	model = strings.ToLower(model)
	for _, t := range typeNames {
		if t.name.MatchString(model) {
			return t.typ
		}
	}
	switch kind {
	case "voyage", "jina":
		return caps.Embedding
	case "whispercpp":
		return caps.Transcription
	case "sdcpp":
		return caps.Image
	}
	return caps.Language
}

// only returns the one type that an endpoint without a language API serves, if
// there is just one.
func only(e *store.Endpoint) (caps.Type, bool) {
	if len(e.Formats) > 0 || len(e.Services) == 0 {
		return "", false
	}
	for _, t := range caps.Types[1:] {
		if !slices.ContainsFunc(e.Services, func(s caps.Service) bool { return !t.ID.Offers(s) }) {
			return t.ID, true
		}
	}
	return "", false
}

// Offers finds the APIs an endpoint serves. It sends each an empty request: a
// path that exists complains about the request, one that doesn't answers 404.
func (c *Client) Offers(ctx context.Context, e *store.Endpoint, secret string) ([]dialect.Format, []caps.Service) {
	if k := KindOf(e.Kind); k.BaseURL != "" {
		return k.Formats, append([]caps.Service{}, k.Services...)
	}
	paths := []struct{ f, path string }{}
	formats := []dialect.Format{chat, responses, messages}
	for _, f := range formats {
		paths = append(paths, struct{ f, path string }{string(f), path(f, "")})
	}
	for _, s := range caps.Services {
		paths = append(paths, struct{ f, path string }{"", strings.TrimPrefix(s.Path(), "/v1")})
	}
	ok := make([]bool, len(paths))
	var wg sync.WaitGroup
	for i, p := range paths {
		wg.Go(func() {
			if p.path == "/realtime" {
				ok[i] = c.talks(ctx, e, secret)
				return
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(e.BaseURL, "/")+p.path, strings.NewReader("{}"))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/json")
			c.sign(req, e, dialect.Format(p.f), secret)
			res, err := c.http.Do(req)
			if err != nil {
				return
			}
			res.Body.Close()
			ok[i] = slices.Contains([]int{200, 400, 415, 422, 500}, res.StatusCode)
		})
	}
	wg.Wait()
	var speaks []dialect.Format
	offers := []caps.Service{}
	for i, f := range formats {
		if ok[i] {
			speaks = append(speaks, f)
		}
	}
	for i, s := range caps.Services {
		if ok[len(formats)+i] {
			offers = append(offers, s)
		}
	}
	has := func(s caps.Service) bool { return slices.Contains(offers, s) }
	switch {
	case e.Kind == "whispercpp" && has(caps.Transcriptions):
		offers = slices.Clone(KindOf(e.Kind).Services) // it translates at the same path
	case e.Kind == "llamacpp" && c.several(ctx, e, secret): // no path says which of its models it is for
	case e.Kind == "llamacpp" && has(caps.Reranking): // its one model does nothing else, though other paths answer
		speaks, offers = nil, []caps.Service{caps.Reranking}
	case e.Kind == "sdcpp":
		offers = c.sdModes(ctx, e, secret, offers)
	case e.Kind == "llamacpp" && has(caps.Realtime): // it talks, listens and writes
	case e.Kind == "llamacpp" && (has(caps.Embeddings) || has(caps.Speaking)):
		speaks = nil
	}
	return speaks, offers
}

// several reports whether a llama.cpp server starts another one for each model.
func (c *Client) several(ctx context.Context, e *store.Endpoint, secret string) bool {
	var props struct {
		Role string `json:"role"`
	}
	return c.ask(ctx, e, secret, "GET", rootOf(e)+"/props", nil, &props) == nil && props.Role == "router"
}

// talks opens a realtime session for a moment. Only its first event tells
// whether a server holds conversations: llama.cpp opens the connection for every
// model, and answers a plain request with 404 for all of them.
func (c *Client) talks(ctx context.Context, e *store.Endpoint, secret string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, fail := c.dial(ctx, e, secret, "")
	if fail != nil {
		return false
	}
	defer conn.CloseNow()
	_, b, err := conn.Read(ctx)
	var first struct {
		Type string `json:"type"`
	}
	return err == nil && json.Unmarshal(b, &first) == nil && first.Type == "session.created"
}

// sdModes corrects what stable-diffusion.cpp offers. Its paths answer whatever
// kind of model it runs.
func (c *Client) sdModes(ctx context.Context, e *store.Endpoint, secret string, offers []caps.Service) []caps.Service {
	var can struct {
		Modes []string `json:"supported_modes"`
	}
	_, _, body, err := c.get(ctx, e, secret, strings.TrimSuffix(strings.TrimRight(e.BaseURL, "/"), "/v1")+"/sdcpp/v1/capabilities")
	if err != nil || json.Unmarshal(body, &can) != nil || len(can.Modes) == 0 {
		return offers
	}
	if !slices.Contains(can.Modes, "img_gen") {
		offers = []caps.Service{}
	}
	if slices.Contains(can.Modes, "vid_gen") {
		offers = append(offers, caps.Videos)
	}
	return offers
}

// videoModels reads OpenRouter's list of video models, which is a separate one.
func (c *Client) videoModels(ctx context.Context, e *store.Endpoint, secret string) (out []Found) {
	var list struct {
		Data []struct {
			ID        string            `json:"id"`
			Name      string            `json:"name"`
			Durations []float64         `json:"supported_durations"`
			Sizes     []string          `json:"supported_sizes"`
			Frames    []string          `json:"supported_frame_images"`
			Tasks     []string          `json:"supported_tasks"`
			Sound     *bool             `json:"generate_audio"`
			Prices    map[string]string `json:"pricing_skus"`
		} `json:"data"`
	}
	status, _, body, err := c.get(ctx, e, secret, strings.TrimRight(e.BaseURL, "/")+"/videos/models")
	if err != nil || status != 200 || json.Unmarshal(body, &list) != nil {
		return []Found{}
	}
	out = []Found{}
	for _, m := range list.Data {
		if m.ID == "" {
			continue
		}
		s := caps.Set{}
		s.Put("video_sizes", m.Sizes, caps.Reported)
		if len(m.Durations) > 0 {
			s.Put("max_seconds", slices.Max(m.Durations), caps.Reported)
		}
		s.Put("video_from_image", slices.Contains(m.Frames, "first_frame"), caps.Reported)
		s.Put("video_edits", slices.Contains(m.Tasks, "edit"), caps.Reported)
		s.Put("video_extensions", slices.Contains(m.Tasks, "extend"), caps.Reported)
		if m.Sound != nil {
			s.Put("sound", *m.Sound, caps.Reported)
		}
		for _, sku := range []string{"duration_seconds_with_audio", "duration_seconds", "duration_seconds_without_audio"} {
			if v, err := strconv.ParseFloat(m.Prices[sku], 64); err == nil {
				s.Put("price_second", v, caps.Reported)
				break
			}
		}
		out = append(out, Found{ID: m.ID, Name: m.Name, Type: caps.Video, Reported: s})
	}
	return out
}

// transcripts adds the formats that the router makes out of others.
func transcripts(native ...string) []string {
	if slices.Contains(native, "json") {
		native = append(native, "text")
	}
	if slices.Contains(native, "verbose_json") {
		native = append(native, "srt", "vtt")
	}
	return native
}

var openaiVoices = []string{"alloy", "ash", "ballad", "cedar", "coral", "echo", "fable", "marin", "nova", "onyx", "sage", "shimmer", "verse"}

// otherFacts is what the public list and the providers' documentation say about
// a model that is not a language model.
func otherFacts(d *caps.Directory, kind, model string, typ caps.Type) caps.Set {
	k, s, info := KindOf(kind), caps.Set{}, caps.InfoOf(typ)
	if info == nil {
		return s
	}
	for key, v := range d.Find(k.Directory, model) {
		if slices.Contains(info.Fields, key) {
			s[key] = v
		}
	}
	put := func(key string, v any) {
		if _, ok := s[key]; !ok && slices.Contains(info.Fields, key) {
			s.Put(key, v, caps.Catalog)
		}
	}
	if k.Own {
		for _, f := range info.Fields {
			if strings.HasPrefix(f, "price_") {
				put(f, 0)
			}
		}
	}
	name := strings.ToLower(model)
	switch string(typ) + " " + kind {
	case "embedding openai":
		put("max_batch", 2048)
		put("context_window", 8191)
		put("shorter_vectors", strings.Contains(name, "embedding-3"))
	case "embedding cohere":
		put("max_batch", 96)
	case "embedding voyage":
		put("max_batch", 1000)
	case "embedding gemini":
		put("max_batch", 100)
	case "embedding llamacpp": // it takes the setting and ignores it
		put("shorter_vectors", false)
	case "rerank cohere", "rerank voyage":
		put("max_documents", 1000)
	case "transcription openai":
		put("max_file_mb", 25)
		put("translates", name == "whisper-1")
		switch {
		case name == "whisper-1":
			put("transcript_formats", transcripts("json", "verbose_json"))
		case strings.Contains(name, "diarize"):
			put("transcript_formats", transcripts("json", "diarized_json"))
		default:
			put("transcript_formats", transcripts("json"))
		}
	case "transcription groq":
		put("max_file_mb", 25)
		put("translates", !strings.Contains(name, "turbo"))
		put("transcript_formats", transcripts("json", "verbose_json"))
	case "transcription openrouter", "transcription whispercpp":
		put("transcript_formats", transcripts("json", "verbose_json"))
	case "speech openai":
		put("voices", openaiVoices)
		put("audio_formats", caps.Lookup("audio_formats").Options)
		put("max_characters", 4096)
	case "speech llamacpp":
		put("audio_formats", []string{"wav", "pcm"})
	case "image openai":
		put("image_edits", true)
		put("image_formats", []string{"png", "jpeg", "webp"})
		put("max_images", 10)
	case "image xai":
		put("image_edits", true)
		put("max_images", 10)
	case "image gemini":
		put("image_edits", false)
	case "realtime openai":
		put("turn_detection", true)
		put("tools", true)
		put("input_modalities", []string{"text", "image", "audio"})
		put("output_modalities", []string{"text", "audio"})
		put("live_audio_formats", []string{"pcm", "pcmu", "pcma"})
		put("voices", []string{"alloy", "ash", "ballad", "cedar", "coral", "echo", "marin", "sage", "shimmer", "verse"})
	case "realtime xai":
		put("turn_detection", true)
		put("tools", true)
		put("input_modalities", []string{"text", "audio"})
		put("output_modalities", []string{"text", "audio"})
		put("live_audio_formats", []string{"pcm", "pcmu", "pcma", "opus"})
		if strings.HasPrefix(name, "grok-voice") {
			put("price_minute", 0.08)
		}
	case "realtime vllm":
		put("live_audio_formats", []string{"pcm"})
	case "realtime llamacpp":
		put("turn_detection", false)
		put("live_audio_formats", []string{"pcm"})
	case "video xai":
		older := name == "grok-imagine-video"
		put("video_from_image", true)
		put("video_edits", older)
		put("video_extensions", older)
		put("max_seconds", 15)
		put("sound", true)
	case "video gemini":
		put("video_from_image", true)
		put("video_edits", true)
		put("video_extensions", true)
		put("video_sizes", []string{"1280x720", "720x1280", "1920x1080", "1080x1920", "640x360", "360x640"})
		put("max_seconds", 15)
		put("sound", true)
	case "video vllm":
		put("video_extensions", false)
	case "video sdcpp":
		put("video_edits", false)
		put("video_extensions", false)
	case "image sdcpp":
		put("image_formats", []string{"png", "jpeg", "webp"})
	}
	return s
}
