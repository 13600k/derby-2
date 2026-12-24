package upstream

import (
	"context"
	"net/http"
	"regexp"
	"slices"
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
	case e.Kind == "llamacpp" && has(caps.Reranking): // its one model does nothing else, though other paths answer
		speaks, offers = nil, []caps.Service{caps.Reranking}
	case e.Kind == "llamacpp" && (has(caps.Embeddings) || has(caps.Speaking)):
		speaks = nil
	}
	return speaks, offers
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
	case "image sdcpp":
		put("image_formats", []string{"png", "jpeg", "webp"})
	}
	return s
}
