package media

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

// Target is the member a request is written for.
type Target struct {
	Kind    string // of its endpoint
	Model   string
	Learned []string // settings it refused or ignored before
	// NoLinks leaves out settings that hold a link, because the server might
	// open it.
	NoLinks bool
	Texts   []jsontext.Value // to embed, instead of those of the request
	Audio   string           // the format to ask for when the agent named none
	Source  string           // the member's own ID of the video to edit or continue, if it made it
}

// Plan is a request as one member wants it, and what its reply has to look
// like.
type Plan struct {
	Path   string // below the endpoint's address
	Root   bool   // below that of the server, without its /v1
	Type   string // of the body
	Parts  [][]byte
	Bearer bool // the key goes into Authorization, whatever the endpoint's usual way is
	// Dropped lists settings of the agent that the member doesn't get.
	Dropped []string

	r      *Request
	to     Target
	texts  int
	ask    string // the format the member was asked for
	length int    // of the vectors, if it was asked for
}

// known are the settings a kind of endpoint is known to refuse, or to ignore
// without saying so.
var known = map[string]map[caps.Service][]string{
	"openai":     {caps.Images: {"response_format", "style"}, caps.ImageEdits: {"response_format", "style"}},
	"groq":       {caps.Transcriptions: {"stream"}},
	"mistral":    {caps.Transcriptions: {"stream"}},
	"openrouter": {caps.Transcriptions: {"stream"}},
	"whispercpp": {caps.Transcriptions: {"stream"}},
	"vllm":       {caps.Videos: {"frame_interpolation_model_path"}}, // from which it would load code
	"sdcpp":      {caps.Images: {"stream", "partial_images", "response_format"}, caps.ImageEdits: {"stream", "partial_images", "response_format"}},
}

// Optional lists the settings a member may do without. The rest of a request is
// what makes the reply the one the agent wanted.
func Optional(s caps.Service) []string {
	switch s {
	case caps.Embeddings:
		return []string{"encoding_format", "user", "input_type"}
	case caps.Transcriptions, caps.Translations:
		return []string{"stream", "temperature", "prompt", "language", "chunking_strategy", "include[]", "include", "keywords"}
	case caps.Speaking:
		return []string{"speed", "instructions", "response_format"}
	case caps.Images, caps.ImageEdits:
		return []string{"stream", "partial_images", "response_format", "quality", "background", "output_compression", "moderation", "style", "user", "input_fidelity"}
	case caps.Videos, caps.VideoEdits, caps.VideoExtensions:
		return []string{"seed", "user", "negative_prompt", "quality", "num_inference_steps", "guidance_scale"}
	}
	return nil
}

// quiet settings are made up for by the router, so the agent misses nothing.
var quiet = map[string]bool{"stream": true, "encoding_format": true}

func (t Target) refuses(s caps.Service, name string) bool {
	return slices.Contains(t.Learned, name) || slices.Contains(known[t.Kind][s], name)
}

// asks is the transcript format to ask a member for. The router makes the
// simpler ones itself, so members don't need them.
func asks(format string) string {
	switch format {
	case "", "text":
		return "json"
	case "srt", "vtt":
		return "verbose_json"
	}
	return format
}

// Write puts the request in the member's shape. If the member is known to be
// unable to do it, lacks says what is missing.
func (r *Request) Write(t Target) (p *Plan, lacks string) {
	p = &Plan{r: r, to: t}
	switch r.Service {
	case caps.Embeddings:
		return p, p.embed()
	case caps.Reranking:
		p.rank()
	case caps.Transcriptions, caps.Translations:
		return p, p.transcribe()
	case caps.Speaking:
		return p, p.speak()
	case caps.Videos, caps.VideoEdits, caps.VideoExtensions:
		return p, p.film()
	default:
		return p, p.draw()
	}
	return p, ""
}

// send writes a JSON body from set and the agent's other fields.
func (p *Plan) send(path string, set map[string]any, drop ...string) {
	s := p.r.Service
	for name := range p.r.fields {
		if _, ours := set[name]; ours || slices.Contains(drop, name) {
			continue
		}
		if p.to.refuses(s, name) || p.to.NoLinks && !texts[name] && linked(p.r.fields[name]) {
			drop = append(drop, name)
			if !quiet[name] {
				p.Dropped = append(p.Dropped, name)
			}
		}
	}
	slices.Sort(p.Dropped)
	b, err := dialect.EditTop(p.r.body, set, drop)
	if err != nil { // it was read before
		panic("media: " + err.Error())
	}
	p.Path, p.Type, p.Parts = path, "application/json", [][]byte{b}
}

// only writes a JSON body that holds nothing but set, and names what the agent
// asked for beyond the settings in done.
func (p *Plan) only(path string, set map[string]any, done ...string) {
	for name := range p.r.fields {
		if set[name] == nil && !slices.Contains(done, name) && name != "model" {
			p.Dropped = append(p.Dropped, name)
		}
	}
	slices.Sort(p.Dropped)
	b, err := json.Marshal(set, json.Deterministic(true), lenient)
	if err != nil {
		panic("media: " + err.Error())
	}
	p.Path, p.Type, p.Parts = path, "application/json", [][]byte{b}
}

// texts are fields where a link is just something to read.
var texts = map[string]bool{"model": true, "input": true, "prompt": true, "instructions": true, "user": true, "voice": true, "negative_prompt": true}

func linked(v jsontext.Value) bool {
	switch v.Kind() {
	case '"':
		var s string
		return json.Unmarshal(v, &s, lenient) != nil || hasLink.MatchString(s)
	case '[':
		var l []jsontext.Value
		return json.Unmarshal(v, &l, lenient) != nil || slices.ContainsFunc(l, linked)
	case '{':
		var m map[string]jsontext.Value
		return json.Unmarshal(v, &m, lenient) != nil || slices.ContainsFunc(slices.Collect(maps.Values(m)), linked)
	}
	return false
}

func (p *Plan) embed() string {
	r, t := p.r, p.to
	in := t.Texts
	if in == nil {
		in = r.Texts
	}
	p.texts = len(in)
	if r.shorter() {
		if t.refuses(caps.Embeddings, "dimensions") {
			return "shorter vectors"
		}
		p.length = r.Dimensions
	}
	set := map[string]any{"model": t.Model}
	size := func(name string) {
		if p.length > 0 {
			set[name] = p.length
		}
	}
	other := func(names map[string]string, or string) string {
		if v := names[r.Purpose]; v != "" {
			return v
		}
		if r.Purpose != "" {
			return r.Purpose
		}
		return or
	}
	if r.Tokens && (t.Kind == "cohere" || t.Kind == "voyage" || t.Kind == "jina" || t.Kind == "gemini") {
		return "texts given as token numbers"
	}
	done := []string{"input", "dimensions", "encoding_format", "input_type"}
	switch t.Kind {
	case "cohere": // cutting a long text short would go unnoticed
		set["texts"], set["embedding_types"], set["truncate"] = in, []string{"float"}, "NONE"
		set["input_type"] = other(map[string]string{"query": "search_query", "document": "search_document"}, "search_document")
		size("output_dimension")
		p.only("/embed", set, done...)
	case "voyage":
		set["input"], set["truncation"] = in, false
		if r.Purpose == "query" || r.Purpose == "document" {
			set["input_type"] = r.Purpose
		}
		size("output_dimension")
		p.only("/embeddings", set, done...)
	case "jina":
		set["input"], set["truncate"] = in, false
		if v := other(map[string]string{"query": "retrieval.query", "document": "retrieval.passage"}, ""); v != "" {
			set["task"] = v
		}
		size("dimensions")
		p.only("/embeddings", set, done...)
	default:
		drop := []string{"input_type"}
		if r.fields["input_type"] != nil {
			p.Dropped = append(p.Dropped, "input_type")
		}
		if size("dimensions"); p.length == 0 {
			drop = append(drop, "dimensions")
		}
		if t.Texts != nil {
			set["input"] = in
		}
		path := "/embeddings"
		if t.Kind == "gemini" {
			path, p.Bearer = "/openai/embeddings", true
		}
		p.send(path, set, drop...)
	}
	return ""
}

// rank always asks for every document's score. The router sorts and cuts the
// list itself, which works with every server and shows when a score is missing.
func (p *Plan) rank() {
	set := map[string]any{"model": p.to.Model, "query": p.r.Query, "documents": p.r.documents}
	switch p.to.Kind {
	case "cohere":
		if v := p.r.fields["max_tokens_per_doc"]; v != nil {
			set["max_tokens_per_doc"] = v
		}
	case "voyage":
		set["truncation"] = false
	}
	p.only("/rerank", set, "top_n", "top_k", "return_documents")
}

func (p *Plan) speak() string {
	r, t := p.r, p.to
	if p.ask = r.Format; p.ask == "" {
		p.ask = t.Audio
	}
	if p.ask == "" {
		p.ask = "mp3"
	}
	if t.refuses(caps.Speaking, "response_format."+p.ask) {
		return p.ask + " audio"
	}
	if r.Stream && t.refuses(caps.Speaking, "stream_format") {
		return "speech as events"
	}
	set := map[string]any{"model": t.Model}
	drop := []string{}
	if t.refuses(caps.Speaking, "response_format") {
		drop = append(drop, "response_format") // the reply shows whether it matters
	} else {
		set["response_format"] = p.ask
	}
	p.send("/audio/speech", set, drop...)
	return ""
}

func (p *Plan) draw() string {
	r, t := p.r, p.to
	if p.ask = r.Format; p.ask != "" && t.refuses(r.Service, "output_format."+p.ask) {
		return p.ask + " pictures"
	}
	set := map[string]any{"model": t.Model}
	if f := r.text("response_format"); f != "" && f != "b64_json" {
		p.Dropped = append(p.Dropped, "response_format")
	}
	drop := []string{"response_format"}
	if !t.refuses(r.Service, "response_format") && !r.Stream {
		set["response_format"], drop = "b64_json", nil
	}
	if r.Service == caps.ImageEdits {
		if t.Kind == "xai" {
			p.redraw(set)
			return ""
		}
		p.form("/images/edits", set, drop...)
		return ""
	}
	path := "/images/generations"
	if t.Kind == "gemini" {
		path, p.Bearer = "/openai"+path, true
	}
	p.send(path, set, drop...)
	return ""
}

// redraw writes an edit as JSON, with the pictures inside.
func (p *Plan) redraw(set map[string]any) {
	var pics []map[string]string
	for _, x := range p.r.parts {
		switch {
		case x.name == "image[]":
			pics = append(pics, map[string]string{"type": "image_url", "url": "data:" + pictureType(x) + ";base64," + base64.StdEncoding.EncodeToString(x.data)})
		case x.isFile() || p.to.refuses(p.r.Service, x.name):
			p.Dropped = append(p.Dropped, x.name)
		case set[x.name] == nil && x.name != "response_format":
			if v := jsontext.Value(x.data); x.name != "prompt" && (v.Kind() == '0' || v.Kind() == 't' || v.Kind() == 'f') && v.IsValid() {
				set[x.name] = v
			} else {
				set[x.name] = string(x.data)
			}
		}
	}
	if set["images"] = pics; len(pics) == 1 {
		delete(set, "images")
		set["image"] = pics[0]
	}
	b, err := json.Marshal(set, json.Deterministic(true), lenient)
	if err != nil {
		panic("media: " + err.Error())
	}
	slices.Sort(p.Dropped)
	p.Path, p.Type, p.Parts = "/images/edits", "application/json", [][]byte{b}
}

func pictureType(x part) string {
	if k := picture(x.data); k != "" && k != "svg" {
		return "image/" + k
	}
	return "image/png"
}

func (p *Plan) transcribe() string {
	r, t := p.r, p.to
	p.ask = asks(r.Format)
	if t.refuses(r.Service, "response_format."+p.ask) {
		return "transcripts as " + p.ask
	}
	set, drop := map[string]any{"model": t.Model, "response_format": p.ask}, []string{}
	path := "/audio/" + string(r.Service)
	if p.ask != r.Format { // times by word are only part of verbose_json
		drop = append(drop, "timestamp_granularities[]")
	}
	if t.Kind == "whispercpp" {
		if r.text("language") == "" {
			set["language"] = "auto" // its own default is English
		}
		if r.Service == caps.Translations {
			path, set["translate"] = "/audio/transcriptions", "true"
		}
	}
	p.form(path, set, drop...)
	return ""
}

// form writes multipart/form-data. The files are not copied.
func (p *Plan) form(path string, set map[string]any, drop ...string) {
	s, boundary := p.r.Service, "derby2-"+rand.Text()
	add := func(name string, x part) {
		head := "--" + boundary + "\r\nContent-Disposition: form-data; name=" + quote(name)
		if x.isFile() {
			kind := x.kind
			if name == "video" {
				kind = x.mime()
			}
			if strings.HasPrefix(name, "image") || name == "input_reference" || name == "mask" || name == "markup" {
				kind = pictureType(x)
			}
			if kind == "" {
				kind = "application/octet-stream"
			}
			head += "; filename=" + quote(x.file) + "\r\nContent-Type: " + clean.Replace(kind)
		}
		p.Parts = append(p.Parts, []byte(head+"\r\n\r\n"), x.data, []byte("\r\n"))
	}
	for _, name := range slices.Sorted(maps.Keys(set)) {
		add(name, part{data: []byte(fmt.Sprint(set[name]))})
	}
	for _, x := range p.r.parts {
		_, ours := set[x.name]
		switch {
		case ours || slices.Contains(drop, x.name) || len(x.data) == 0 && !x.isFile():
		case !x.isFile() && (p.to.refuses(s, x.name) || p.to.NoLinks && !texts[x.name] && leads(x.data)):
			if !quiet[x.name] && !slices.Contains(p.Dropped, x.name) {
				p.Dropped = append(p.Dropped, x.name)
			}
		default:
			add(x.name, x)
		}
	}
	slices.Sort(p.Dropped)
	p.Path, p.Type = path, "multipart/form-data; boundary="+boundary
	p.Parts = append(p.Parts, []byte("--"+boundary+"--\r\n"))
}

// leads reports whether the text of a form field is, or holds, a link.
func leads(b []byte) bool {
	v := jsontext.Value(bytes.TrimSpace(b))
	return hasLink.Match(b) || len(v) > 0 && (v[0] == '{' || v[0] == '[') && v.IsValid(lenient) && linked(v)
}

var clean = strings.NewReplacer("\r", "", "\n", "")

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "").Replace(s) + `"`
}

// CommonAudio is the format to use when an agent names none: one that all
// members have, MP3 if possible.
func CommonAudio(members []caps.Set) string {
	for _, f := range caps.Lookup("audio_formats").Options {
		if !slices.ContainsFunc(members, func(s caps.Set) bool { return s.Lacks("audio_formats", f) }) {
			return f
		}
	}
	return "mp3"
}

// Asked is the format the member was asked for.
func (p *Plan) Asked() string { return p.ask }
