// Package media handles the APIs beside those for language models: embeddings,
// reranking, transcription, translation, speech and images. It reads an agent's
// request, writes it the way a member wants it, and checks the reply.
package media

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"mime"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

// Request is one request, as the agent meant it.
type Request struct {
	Service caps.Service
	Model   string
	Stream  bool
	// Format is the transcript, audio or picture format the agent asked for, or
	// empty.
	Format string

	Texts      []jsontext.Value // to embed: strings, or lists of token numbers
	Tokens     bool             // they are token numbers
	Dimensions int
	// Usual is the length of the model's vectors, if it is known.
	Usual   int
	Purpose string // what the texts are for: query, document or a provider's own word
	base64  bool

	Query     string
	Documents []jsontext.Value // as they were sent
	documents []string
	top       int
	echo      bool // return the documents too

	Seconds int    // of video
	Size    string // of the picture, as 1280x720
	Source  string // the router's ID of the video to edit or continue

	Count  int // pictures
	input  string
	fields map[string]jsontext.Value // a JSON request
	body   []byte
	parts  []part // a form, or a JSON request with pictures in it
}

// part is one field of a form. Its data is a piece of the request, not a copy.
type part struct {
	name, file, kind string
	data             []byte
	link             string // where a picture has to be fetched from
}

// File is a downloaded picture.
type File struct {
	Type string
	Data []byte
}

var (
	lenient  = jsontext.AllowInvalidUTF8(true)
	hasLink  = regexp.MustCompile(`^\s*[A-Za-z][A-Za-z0-9+.-]*://`)
	maxParts = 200
)

func bad(format string, a ...any) *dialect.APIError {
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Message: fmt.Sprintf(format, a...)}
}

// Read parses a request.
func Read(s caps.Service, contentType string, body []byte) (*Request, *dialect.APIError) {
	r := &Request{Service: s, body: body}
	kind, params, _ := mime.ParseMediaType(contentType)
	switch {
	case s == caps.Transcriptions || s == caps.Translations || (s == caps.ImageEdits || s == caps.Videos || s == caps.VideoEdits || s == caps.VideoExtensions) && kind == "multipart/form-data":
		if kind != "multipart/form-data" || params["boundary"] == "" {
			return nil, bad("Send this request as multipart/form-data, with the audio in the field \"file\".")
		}
		if r.parts = split(body, params["boundary"]); r.parts == nil {
			return nil, bad("The multipart/form-data body can't be read.")
		}
	default:
		if err := json.Unmarshal(body, &r.fields, lenient); err != nil || r.fields == nil {
			return nil, bad("The request body has to be a JSON object.")
		}
	}
	r.Model = r.text("model")
	r.Stream = r.text("stream") == "true"
	read := map[caps.Service]func(*Request) *dialect.APIError{
		caps.Embeddings: (*Request).readTexts, caps.Reranking: (*Request).readDocuments, caps.Transcriptions: (*Request).readAudio, caps.Translations: (*Request).readAudio,
		caps.Speaking: (*Request).readSpeech, caps.Images: (*Request).readPicture, caps.ImageEdits: (*Request).readPicture,
		caps.Videos: (*Request).readVideo, caps.VideoEdits: (*Request).readVideo, caps.VideoExtensions: (*Request).readVideo,
	}[s]
	if read == nil {
		return nil, bad("There is no such API.")
	}
	if fail := read(r); fail != nil {
		fail.Param, _, _ = strings.Cut(fail.Param, " ")
		return nil, fail
	}
	return r, nil
}

// text returns a field, whether it came as JSON or in a form.
func (r *Request) text(name string) string {
	if v, ok := r.fields[name]; ok {
		var s string
		if v.Kind() == '"' && json.Unmarshal(v, &s, lenient) == nil {
			return s
		}
		if v.Kind() == 'n' {
			return ""
		}
		return string(v)
	}
	for _, p := range r.parts {
		if p.name == name && !p.isFile() {
			return string(p.data)
		}
	}
	return ""
}

func (p *part) isFile() bool { return p.file != "" || p.link != "" }

// number reads a whole number from least up, or returns 0 when it is missing.
func (r *Request) number(name string, least int) (int, *dialect.APIError) {
	s := r.text(name)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < least {
		return 0, bad("%q has to be a whole number, %d or more.", name, least)
	}
	return n, nil
}

func (r *Request) readTexts() (fail *dialect.APIError) {
	in, wrong := r.fields["input"], bad("\"input\" has to be a text, a list of texts, or token numbers.")
	switch in.Kind() {
	case '"':
		r.Texts = []jsontext.Value{in}
	case '[':
		if json.Unmarshal(in, &r.Texts, lenient) != nil || len(r.Texts) == 0 {
			return wrong
		}
		kind := r.Texts[0].Kind()
		for _, t := range r.Texts {
			if t.Kind() != kind {
				return wrong
			}
		}
		var numbers []uint32
		switch kind {
		case '"':
		case '0':
			if json.Unmarshal(in, &numbers) != nil {
				return wrong
			}
			r.Texts, r.Tokens = []jsontext.Value{in}, true
		case '[':
			for _, t := range r.Texts {
				if json.Unmarshal(t, &numbers) != nil || len(numbers) == 0 {
					return wrong
				}
			}
			r.Tokens = true
		default:
			return wrong
		}
	default:
		return wrong
	}
	switch f := r.text("encoding_format"); f {
	case "", "float":
	case "base64":
		r.base64 = true
	default:
		return bad("\"encoding_format\" can be \"float\" or \"base64\", not %q.", f)
	}
	switch p := strings.ToLower(r.text("input_type")); p {
	case "query", "search_query", "retrieval.query":
		r.Purpose = "query"
	case "document", "search_document", "passage", "retrieval.passage":
		r.Purpose = "document"
	default:
		r.Purpose = p
	}
	r.Dimensions, fail = r.number("dimensions", 1)
	return fail
}

func (r *Request) readDocuments() (fail *dialect.APIError) {
	if r.Query = r.text("query"); r.Query == "" || r.fields["query"].Kind() != '"' {
		return bad("\"query\" has to be a text.")
	}
	wrong := bad("\"documents\" has to be a list of texts, or of objects with a \"text\".")
	if d := r.fields["documents"]; d.Kind() != '[' || json.Unmarshal(d, &r.Documents, lenient) != nil || len(r.Documents) == 0 {
		return wrong
	}
	for _, d := range r.Documents {
		var s string
		var o struct {
			Text *string `json:"text"`
		}
		switch {
		case d.Kind() == '"' && json.Unmarshal(d, &s, lenient) == nil:
		case d.Kind() == '{' && json.Unmarshal(d, &o, lenient) == nil && o.Text != nil:
			s = *o.Text
		default:
			return wrong
		}
		r.documents = append(r.documents, s)
	}
	name := "top_n"
	if r.fields[name] == nil {
		name = "top_k"
	}
	r.echo = r.text("return_documents") == "true"
	r.top, fail = r.number(name, 1)
	return fail
}

func (r *Request) readAudio() *dialect.APIError {
	if !slices.ContainsFunc(r.parts, func(p part) bool { return p.name == "file" && p.isFile() && len(p.data) > 0 }) {
		return bad("The audio is missing. Send it as a file in the field \"file\".")
	}
	r.Format = r.text("response_format")
	if r.Stream && r.Format != "" && r.Format != "json" && r.Format != "text" {
		return bad("A transcript in the format %q can't be streamed. Use \"json\", or leave out \"stream\".", r.Format)
	}
	return nil
}

func (r *Request) readSpeech() *dialect.APIError {
	if r.input = r.text("input"); r.input == "" || r.fields["input"].Kind() != '"' {
		return bad("\"input\" has to be the text to speak.")
	}
	r.Format = strings.ToLower(r.text("response_format"))
	switch f := r.text("stream_format"); f {
	case "", "audio":
		r.Stream = false
	case "sse":
		r.Stream = true
	default:
		return bad("\"stream_format\" can be \"audio\" or \"sse\", not %q.", f)
	}
	return nil
}

func (r *Request) readPicture() (fail *dialect.APIError) {
	if r.text("prompt") == "" {
		return bad("\"prompt\" is missing.")
	}
	r.Format = strings.ToLower(r.text("output_format"))
	if r.Count, fail = r.number("n", 1); fail != nil {
		return fail
	}
	r.Count = max(r.Count, 1)
	if r.Service == caps.Images {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(r.fields)) {
		v := r.fields[name]
		switch name {
		case "image", "images", "image[]":
			list := []jsontext.Value{v}
			if v.Kind() == '[' && json.Unmarshal(v, &list, lenient) != nil {
				return bad("%q can't be read.", name)
			}
			for _, one := range list {
				if fail := r.picture("image[]", one); fail != nil {
					return fail
				}
			}
		case "mask", "markup":
			if v.Kind() != 'n' {
				if fail := r.picture(name, v); fail != nil {
					return fail
				}
			}
		default:
			if s := r.text(name); s != "" {
				r.parts = append(r.parts, part{name: name, data: []byte(s)})
			}
		}
	}
	r.fields, r.body = nil, nil
	for i, p := range r.parts {
		if p.name == "image" && p.isFile() {
			r.parts[i].name = "image[]"
		}
	}
	if !slices.ContainsFunc(r.parts, func(p part) bool { return p.name == "image[]" && p.isFile() }) {
		return bad("The image to edit is missing. Send it as a file in the field \"image\", or as \"images\": [{\"image_url\": \"data:image/png;base64,...\"}].")
	}
	return nil
}

// picture adds an image that was sent inside JSON.
func (r *Request) picture(name string, v jsontext.Value) *dialect.APIError {
	at := ""
	if v.Kind() == '{' {
		var o struct {
			File  string         `json:"file_id"`
			Image jsontext.Value `json:"image_url"`
			URL   string         `json:"url"`
		}
		if json.Unmarshal(v, &o, lenient) != nil {
			return bad("An image in this request can't be read.")
		}
		if o.File != "" {
			return bad("Images can't be sent as a \"file_id\", because files belong to one provider's account. Send the image itself.")
		}
		if at = o.URL; o.Image.Kind() == '{' {
			_ = json.Unmarshal(o.Image, &struct {
				URL *string `json:"url"`
			}{&at}, lenient)
		} else if o.Image != nil {
			v = o.Image
		}
	}
	if v.Kind() == '"' {
		_ = json.Unmarshal(v, &at, lenient)
	}
	return r.file(name, "image", at)
}

// file adds a file that was sent as a data URL or a link.
func (r *Request) file(name, what, at string) *dialect.APIError {
	if head, data, ok := strings.Cut(at, ","); ok && strings.HasPrefix(head, "data:") {
		kind, encoded := strings.CutSuffix(head[5:], ";base64")
		raw, err := base64.StdEncoding.DecodeString(data)
		if !encoded || err != nil || len(raw) == 0 {
			return bad("The %s in this request is not valid base64.", what)
		}
		r.parts = append(r.parts, part{name: name, file: what, kind: kind, data: raw})
		return nil
	}
	if !strings.HasPrefix(at, "https://") && !strings.HasPrefix(at, "http://") {
		return bad("The %s has to be a data URL or a link.", what)
	}
	r.parts = append(r.parts, part{name: name, link: at})
	return nil
}

// Links lists the pictures that still have to be fetched.
func (r *Request) Links() (out []string) {
	for _, p := range r.parts {
		if p.link != "" {
			out = append(out, p.link)
		}
	}
	return out
}

// Fetched puts the pictures in place, in the order of Links.
func (r *Request) Fetched(files []File) {
	for i := range r.parts {
		if p := &r.parts[i]; p.link != "" && len(files) > 0 {
			p.link, p.file, p.kind, p.data = "", "image", files[0].Type, files[0].Data
			files = files[1:]
		}
	}
}

// Characters is the length of the text to speak.
func (r *Request) Characters() int { return utf8.RuneCountInString(r.input) }

// Longest is the length of the longest single text a member has to read, in
// characters.
func (r *Request) Longest() (n int) {
	for _, t := range r.Texts {
		if r.Tokens {
			n = max(n, 4*(bytes.Count(t, []byte(","))+1))
			continue
		}
		n = max(n, len(t)-2)
	}
	for _, d := range r.documents {
		n = max(n, len(r.Query)+len(d))
	}
	return n
}

// Missing names something this request needs and the member is known to lack.
func (r *Request) Missing(s caps.Set) string {
	over := func(key string, n int) bool {
		most, ok := s.Int(key)
		return ok && n > most
	}
	switch r.Service {
	case caps.Embeddings:
		if r.shorter() && s.Lacks("shorter_vectors", "") {
			return "shorter vectors"
		}
	case caps.Reranking:
		if over("max_documents", len(r.Documents)) {
			return fmt.Sprintf("%d documents at once", len(r.Documents))
		}
	case caps.Transcriptions, caps.Translations:
		if r.Service == caps.Translations && s.Lacks("translates", "") {
			return "translation"
		}
		if s.Lacks("transcript_formats", asks(r.Format)) {
			return "transcripts as " + asks(r.Format)
		}
		if size := r.size(); over("max_file_mb", (size+1<<20-1)>>20) {
			return fmt.Sprintf("a file of %d MB", (size+1<<20-1)>>20)
		}
	case caps.Speaking:
		if v := r.text("voice"); v != "" && r.fields["voice"].Kind() == '"' && s.Lacks("voices", v) {
			return "the voice " + strconv.Quote(v)
		}
		if r.Format != "" && s.Lacks("audio_formats", r.Format) {
			return r.Format + " audio"
		}
		if over("max_characters", r.Characters()) {
			return fmt.Sprintf("a text of %d characters", r.Characters())
		}
	case caps.Images, caps.ImageEdits:
		if r.Service == caps.ImageEdits && s.Lacks("image_edits", "") {
			return "editing pictures"
		}
		if r.Format != "" && s.Lacks("image_formats", r.Format) {
			return r.Format + " pictures"
		}
		if over("max_images", r.Count) {
			return fmt.Sprintf("%d pictures at once", r.Count)
		}
	case caps.Videos, caps.VideoEdits, caps.VideoExtensions:
		switch {
		case r.Service == caps.VideoEdits && s.Lacks("video_edits", ""):
			return "editing videos"
		case r.Service == caps.VideoExtensions && s.Lacks("video_extensions", ""):
			return "continuing videos"
		case r.pick("input_reference") != nil && s.Lacks("video_from_image", ""):
			return "starting a video from a picture"
		case r.Service == caps.Videos && r.Size != "" && s.Lacks("video_sizes", r.Size):
			return "videos of " + r.Size
		case over("max_seconds", r.Seconds):
			return fmt.Sprintf("videos of %d seconds", r.Seconds)
		case r.sound() == "true" && s.Lacks("sound", ""):
			return "videos with sound"
		}
	}
	return ""
}

// Choice returns the first format or voice in the request that lacks reports as
// missing, and the capability that lists the ones there are.
func (r *Request) Choice(lacks func(key, item string) bool) (key, item string) {
	var all [][2]string
	switch r.Service {
	case caps.Transcriptions, caps.Translations:
		all = [][2]string{{"transcript_formats", asks(r.Format)}}
	case caps.Speaking:
		if all = [][2]string{{"audio_formats", r.Format}}; r.fields["voice"].Kind() == '"' {
			all = append(all, [2]string{"voices", r.text("voice")})
		}
	case caps.Images, caps.ImageEdits:
		all = [][2]string{{"image_formats", r.Format}}
	case caps.Videos:
		all = [][2]string{{"video_sizes", r.Size}}
	}
	for _, c := range all {
		if c[1] != "" && lacks(c[0], c[1]) {
			return c[0], c[1]
		}
	}
	return "", ""
}

func (r *Request) shorter() bool { return r.Dimensions > 0 && r.Dimensions != r.Usual }

func (r *Request) size() (n int) {
	for _, p := range r.parts {
		if p.isFile() {
			n += len(p.data)
		}
	}
	return n
}

// Log is what prompt logging keeps: the texts, but no files.
func (r *Request) Log() []byte {
	if r.parts == nil {
		return r.body
	}
	out := map[string][]string{}
	for _, p := range r.parts {
		v := string(p.data)
		if p.link != "" {
			v = p.link
		} else if p.isFile() {
			v = fmt.Sprintf("[a file of %d bytes, not kept]", len(p.data))
		}
		out[p.name] = append(out[p.name], v)
	}
	b, _ := json.Marshal(out, json.Deterministic(true), lenient)
	return b
}

// split cuts a form into its parts without copying them. It returns nil if the
// body is no complete form.
func split(body []byte, boundary string) (out []part) {
	line := []byte("--" + boundary)
	at := 0
	if !bytes.HasPrefix(body, line) {
		if at = bytes.Index(body, append([]byte("\r\n"), line...)) + 2; at < 2 {
			return nil
		}
	}
	for len(out) < maxParts {
		rest := body[at+len(line):]
		if bytes.HasPrefix(rest, []byte("--")) {
			return out
		}
		padded := bytes.TrimLeft(rest, " \t")
		if !bytes.HasPrefix(padded, []byte("\r\n")) {
			return nil
		}
		rest = padded // starts with the line break that ends the boundary
		end := bytes.Index(rest, append([]byte("\r\n"), line...))
		if end < 0 {
			return nil
		}
		at = len(body) - len(rest) + end + 2
		one := rest[:end]
		head, data, ok := bytes.Cut(one, []byte("\r\n\r\n"))
		if !ok || bytes.Count(head, []byte("\n")) != bytes.Count(head, []byte("\r\n")) {
			return nil // a line that ends in a bare \n is read differently by every server
		}
		h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(bytes.Clone(bytes.TrimPrefix(head, []byte("\r\n"))), "\r\n\r\n"...)))).ReadMIMEHeader()
		if err != nil {
			return nil
		}
		p := part{data: data, kind: strings.TrimSpace(h.Get("Content-Type"))}
		if v := h.Get("Content-Disposition"); v != "" {
			kind, params, err := mime.ParseMediaType(v)
			if err != nil {
				return nil
			}
			if kind == "form-data" {
				p.name, p.file = params["name"], params["filename"]
			}
		}
		out = append(out, p)
	}
	return nil
}
