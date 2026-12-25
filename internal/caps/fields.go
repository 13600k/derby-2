// Package caps holds what is known about models and works out what a group of
// them has in common.
package caps

import (
	"encoding/json/v2"
	"slices"
)

// Kind is the type of a capability's value.
type Kind string

const (
	Bool Kind = "bool"
	Int  Kind = "int"
	Num  Kind = "number"
	List Kind = "list"
	Text Kind = "text"
)

// Rule says how the members' values combine into one that holds for all.
type Rule string

const (
	All      Rule = "all"      // yes only if every member says yes
	Any      Rule = "any"      // yes if one member says yes, for restrictions
	Smallest Rule = "smallest" // the lowest limit
	Largest  Rule = "largest"  // the highest minimum
	Common   Rule = "common"   // what every list contains
	Range    Rule = "range"    // lowest to highest
	Each     Rule = "each"     // every distinct value
)

type Field struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Group string `json:"group"`
	Kind  Kind   `json:"kind"`
	Rule  Rule   `json:"rule"`
	// Options are the values a list may hold, or nil for any.
	Options []string `json:"options,omitempty"`
}

var Efforts = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// Fields is every capability. Types says which ones a model of a type has, and in
// which order they are shown.
var Fields = []Field{
	{"context_window", "Context window", "Limits", Int, Smallest, nil},
	{"max_output_tokens", "Longest reply", "Limits", Int, Smallest, nil},
	{"input_modalities", "Accepts", "Input and output", List, Common, []string{"text", "image", "audio", "pdf", "video"}},
	{"output_modalities", "Produces", "Input and output", List, Common, []string{"text", "image", "audio"}},
	{"tools", "Tool calls", "Tools", Bool, All, nil},
	{"parallel_tool_calls", "Several calls at once", "Tools", Bool, All, nil},
	{"forced_tool_choice", "Forcing a tool call", "Tools", Bool, All, nil},
	{"strict_tools", "Strict tool schemas", "Tools", Bool, All, nil},
	{"structured_output", "Replies that follow a schema", "Output", Bool, All, nil},
	{"json_mode", "JSON mode", "Output", Bool, All, nil},
	{"reasoning", "Reasoning", "Reasoning", Bool, All, nil},
	{"reasoning_efforts", "Reasoning levels", "Reasoning", List, Common, Efforts},
	{"reasoning_always_on", "Reasoning can't be turned off", "Reasoning", Bool, Any, nil},
	{"prompt_cache", "Prompt caching", "Caching", Bool, All, nil},
	{"cache_ttl_seconds", "Cache lifetime (seconds)", "Caching", Int, Smallest, nil},
	{"cache_min_tokens", "Shortest cacheable prompt", "Caching", Int, Largest, nil},
	{"sampling", "Temperature and top_p", "Settings", Bool, All, nil},
	{"settings", "Accepted settings", "Settings", List, Common, []string{"temperature", "top_p", "top_k", "stop", "seed", "frequency_penalty", "presence_penalty", "verbosity"}},
	{"price_input", "Input, $ per million tokens", "Price", Num, Range, nil},
	{"price_output", "Output, $ per million tokens", "Price", Num, Range, nil},
	{"price_cache_read", "Cached input, $ per million tokens", "Price", Num, Range, nil},
	{"price_cache_write", "Cache writes, $ per million tokens", "Price", Num, Range, nil},
	{"quantization", "Quantization", "Model", Text, Each, nil},
	{"knowledge", "Knowledge cutoff", "Model", Text, Smallest, nil},

	{"dimensions", "Numbers per vector", "Vectors", Int, Smallest, nil},
	{"shorter_vectors", "Shorter vectors on request", "Vectors", Bool, All, nil},
	{"max_batch", "Texts in one request to it", "Limits", Int, Smallest, nil},
	{"max_documents", "Documents in one request", "Limits", Int, Smallest, nil},
	{"transcript_formats", "Transcript formats", "Input and output", List, Common, []string{"json", "text", "srt", "vtt", "verbose_json", "diarized_json"}},
	{"translates", "Translates into English", "Input and output", Bool, All, nil},
	{"max_file_mb", "Largest file, in MB", "Limits", Int, Smallest, nil},
	{"voices", "Voices", "Input and output", List, Common, nil},
	{"audio_formats", "Audio formats", "Input and output", List, Common, []string{"mp3", "wav", "opus", "aac", "flac", "pcm"}},
	{"max_characters", "Longest text, in characters", "Limits", Int, Smallest, nil},
	{"image_edits", "Edits pictures", "Input and output", Bool, All, nil},
	{"image_formats", "Picture formats", "Input and output", List, Common, []string{"png", "jpeg", "webp", "gif", "svg"}},
	{"max_images", "Pictures in one request", "Limits", Int, Smallest, nil},
	{"price_search", "$ per thousand searches", "Price", Num, Range, nil},
	{"price_minute", "$ per minute of audio", "Price", Num, Range, nil},
	{"price_characters", "$ per million characters", "Price", Num, Range, nil},
	{"price_image", "$ per picture", "Price", Num, Range, nil},
	{"turn_detection", "Notices when someone stops talking", "Input and output", Bool, All, nil},
	{"live_audio_formats", "Audio formats", "Input and output", List, Common, []string{"pcm", "pcmu", "pcma", "opus"}},
	{"price_audio_input", "Audio input, $ per million tokens", "Price", Num, Range, nil},
	{"price_audio_output", "Audio output, $ per million tokens", "Price", Num, Range, nil},
	{"video_from_image", "Starts from a picture", "Input and output", Bool, All, nil},
	{"video_edits", "Edits videos", "Input and output", Bool, All, nil},
	{"video_extensions", "Continues videos", "Input and output", Bool, All, nil},
	{"video_sizes", "Sizes", "Input and output", List, Common, nil},
	{"max_seconds", "Longest video, in seconds", "Limits", Int, Smallest, nil},
	{"sound", "Videos with sound", "Input and output", Bool, All, nil},
	{"price_second", "$ per second of video", "Price", Num, Range, nil},
}

var byKey = func() map[string]*Field {
	m := map[string]*Field{}
	for i := range Fields {
		m[Fields[i].Key] = &Fields[i]
	}
	return m
}()

// Lookup returns a field by key, or nil.
func Lookup(key string) *Field { return byKey[key] }

// Source says where a fact came from.
type Source string

const (
	Catalog  Source = "catalog"
	Reported Source = "reported"
	Tested   Source = "tested"
	Override Source = "override"
)

type Value struct {
	V      any    `json:"v"`
	Source Source `json:"source"`
}

// Set is what is known about one model. A missing key means unknown.
type Set map[string]Value

// Put stores a value converted to its field's type, and drops anything that
// does not fit.
func (s Set) Put(key string, v any, src Source) bool {
	f := byKey[key]
	if f == nil {
		return false
	}
	c, ok := convert(f, v)
	if ok {
		s[key] = Value{c, src}
	}
	return ok
}

func convert(f *Field, v any) (any, bool) {
	switch f.Kind {
	case Bool:
		b, ok := v.(bool)
		return b, ok
	case Text:
		t, ok := v.(string)
		return t, ok && t != ""
	case Int, Num:
		var n float64
		switch x := v.(type) {
		case int:
			n = float64(x)
		case int64:
			n = float64(x)
		case float64:
			n = x
		default:
			return nil, false
		}
		if n < 0 || f.Kind == Int && (n == 0 || n > 1e12) {
			return nil, false
		}
		if f.Kind == Int {
			return int(n), true
		}
		return n, true
	case List:
		var in []string
		switch x := v.(type) {
		case []string:
			in = x
		case []any:
			for _, e := range x {
				if s, ok := e.(string); ok {
					in = append(in, s)
				}
			}
		default:
			return nil, false
		}
		if f.Options == nil {
			in = slices.DeleteFunc(slices.Clone(in), func(s string) bool { return s == "" })
			slices.Sort(in)
			return slices.Compact(in), len(in) > 0
		}
		out := []string{}
		for _, o := range f.Options { // a fixed order, and only known values
			if slices.Contains(in, o) {
				out = append(out, o)
			}
		}
		return out, true
	}
	return nil, false
}

// UnmarshalJSON restores the Go types that JSON does not keep.
func (s *Set) UnmarshalJSON(b []byte) error {
	var raw map[string]Value
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = Set{}
	for k, v := range raw {
		s.Put(k, v.V, v.Source)
	}
	return nil
}

func (s Set) Int(key string) (int, bool)   { v, ok := s[key].V.(int); return v, ok }
func (s Set) Bool(key string) (v, ok bool) { v, ok = s[key].V.(bool); return v, ok }
func (s Set) Num(key string) (float64, bool) {
	v, ok := s[key].V.(float64)
	return v, ok
}
func (s Set) List(key string) ([]string, bool) { v, ok := s[key].V.([]string); return v, ok }

// Lacks reports whether the model is known not to have something. Unknown is
// not the same as lacking.
func (s Set) Lacks(key, item string) bool {
	if item == "" {
		v, ok := s.Bool(key)
		return ok && !v
	}
	l, ok := s.List(key)
	return ok && !slices.Contains(l, item)
}

// Overlay combines sets, later ones winning.
func Overlay(sets ...Set) Set {
	out := Set{}
	for _, s := range sets {
		for k, v := range s {
			out[k] = v
		}
	}
	return out
}
