package media

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"mime"
	"slices"
	"strings"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

// Ignored is the code of a failure where the member answered, but not to what
// it was asked. Param names the setting it ignored.
const Ignored = "ignored_setting"

// Used is what a request took, for the log and the bill.
type Used struct {
	Input      int     `json:"input,omitzero"` // tokens
	Output     int     `json:"output,omitzero"`
	Texts      int     `json:"texts,omitzero"`
	Documents  int     `json:"documents,omitzero"`
	Searches   int     `json:"searches,omitzero"`
	Seconds    float64 `json:"seconds,omitzero"`
	Characters int     `json:"characters,omitzero"`
	Images     int     `json:"images,omitzero"`
}

// Add sums up several calls.
func (u *Used) Add(o Used) {
	u.Input += o.Input
	u.Output += o.Output
	u.Texts += o.Texts
	u.Documents += o.Documents
	u.Searches += o.Searches
	u.Seconds += o.Seconds
	u.Characters += o.Characters
	u.Images += o.Images
}

// Cost is the price of what was used. A price for the thing itself counts
// before one for tokens.
func (u Used) Cost(s caps.Set) float64 {
	for key, n := range map[string]float64{"price_image": float64(u.Images), "price_minute": u.Seconds / 60, "price_characters": float64(u.Characters) / 1e6, "price_search": float64(u.Searches) / 1000} {
		if p, ok := s.Num(key); ok && n > 0 {
			return p * n
		}
	}
	in, _ := s.Num("price_input")
	out, _ := s.Num("price_output")
	return (float64(u.Input)*in + float64(u.Output)*out) / 1e6
}

// Answer is a whole reply, checked and in the shape the agent expects.
type Answer struct {
	Type string
	Body []byte
	Used Used
	// Links are pictures the member only gave an address for. Fill puts them in.
	Links []string

	r    *Request
	raw  []byte
	pics []map[string]jsontext.Value
}

func wrong(format string, a ...any) *dialect.APIError {
	return &dialect.APIError{Class: dialect.Server, Status: 502, Type: "api_error", Message: "The member's reply is no use: " + fmt.Sprintf(format, a...) + "."}
}

func ignored(setting, what string) *dialect.APIError {
	return &dialect.APIError{Class: dialect.BadRequest, Status: 400, Type: "invalid_request_error", Code: Ignored, Param: setting, Message: "The member can't do this: " + what + "."}
}

type usage struct {
	Prompt  float64 `json:"prompt_tokens"`
	Input   float64 `json:"input_tokens"`
	Output  float64 `json:"output_tokens"`
	Written float64 `json:"completion_tokens"`
	Total   float64 `json:"total_tokens"`
	Seconds float64 `json:"seconds"`
}

func count(f float64) int { return int(min(max(f, 0), 1e12)) }

// amounts reads what a member says it used. Nonsense there spoils no reply.
func amounts(raw jsontext.Value) (u Used) {
	var v struct {
		Usage    jsontext.Value `json:"usage"`
		Duration jsontext.Value `json:"duration"`
		Meta     jsontext.Value `json:"meta"`
	}
	if json.Unmarshal(raw, &v, lenient) != nil {
		return u
	}
	var got usage
	if json.Unmarshal(v.Usage, &got, lenient) == nil {
		u.Output = count(cmp.Or(got.Output, got.Written))
		u.Input = count(cmp.Or(got.Prompt, got.Input, got.Total-float64(u.Output)))
		u.Seconds = max(got.Seconds, 0)
	}
	var meta struct {
		Billed usage `json:"billed_units"`
	}
	if u.Input == 0 && json.Unmarshal(v.Meta, &meta, lenient) == nil {
		u.Input = count(meta.Billed.Input)
	}
	if u.Seconds == 0 && json.Unmarshal(v.Duration, &u.Seconds) != nil {
		u.Seconds = 0
	}
	return u
}

// Vectors reads an embeddings reply. The vectors are in the order of the texts.
func (p *Plan) Vectors(body []byte) ([]Vector, Used, *dialect.APIError) {
	var v struct {
		Data []struct {
			Index     int            `json:"index"`
			Embedding jsontext.Value `json:"embedding"`
		} `json:"data"`
		Embeddings struct {
			Float []jsontext.Value `json:"float"`
		} `json:"embeddings"`
	}
	if json.Unmarshal(body, &v, lenient) != nil {
		return nil, Used{}, wrong("it holds no vectors")
	}
	out := make([]Vector, p.texts)
	put := func(i int, raw jsontext.Value) *dialect.APIError {
		if i < 0 || i >= len(out) || out[i] != nil {
			return wrong("the vectors don't belong to the texts")
		}
		if out[i] = vector(raw); out[i] == nil || len(out[i]) != len(out[0]) && out[0] != nil {
			return wrong("a vector can't be read")
		}
		return nil
	}
	for _, d := range v.Data {
		if fail := put(d.Index, d.Embedding); fail != nil {
			return nil, Used{}, fail
		}
	}
	for i, raw := range v.Embeddings.Float {
		if fail := put(i, raw); fail != nil {
			return nil, Used{}, fail
		}
	}
	for _, x := range out {
		if len(x) == 0 || len(x) != len(out[0]) {
			return nil, Used{}, wrong("a vector is missing or of another length")
		}
	}
	if p.length > 0 && len(out) > 0 && len(out[0]) != p.length {
		return nil, Used{}, ignored("dimensions", fmt.Sprintf("vectors of %d numbers. It sends %d", p.length, len(out[0])))
	}
	return out, amounts(body), nil
}

func vector(raw jsontext.Value) (v Vector) {
	switch raw.Kind() {
	case '[':
		if bytes.Contains(raw, []byte("null")) || json.Unmarshal(raw, &v) != nil {
			return nil
		}
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil
		}
		v = unpack(b)
	}
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil
		}
	}
	return v
}

func unpack(b []byte) (v Vector) {
	if len(b)%4 != 0 {
		return nil
	}
	for ; len(b) > 0; b = b[4:] {
		v = append(v, math.Float32frombits(binary.LittleEndian.Uint32(b)))
	}
	return v
}

// Check reads a whole reply of every API but embeddings.
func (p *Plan) Check(contentType string, body []byte) (*Answer, *dialect.APIError) {
	if !jsontext.Value(body).IsValid(lenient) || jsontext.Value(body).Kind() != '{' {
		return nil, wrong("it is not the JSON that was asked for")
	}
	a := &Answer{Type: "application/json", Used: amounts(body), r: p.r, raw: body}
	switch p.r.Service {
	case caps.Reranking:
		return a, a.scores()
	case caps.Transcriptions, caps.Translations:
		return a, a.transcript(p.ask)
	case caps.Images, caps.ImageEdits:
		return a, a.pictures(p.ask)
	}
	return nil, wrong("a reply in one piece was not expected")
}

func object(v any) []byte {
	b, err := json.Marshal(v, json.Deterministic(true), lenient)
	if err != nil {
		panic("media: " + err.Error())
	}
	return b
}

func (a *Answer) scores() *dialect.APIError {
	type score struct {
		Index int      `json:"index"`
		Score *float64 `json:"relevance_score"`
	}
	var v struct {
		ID      jsontext.Value `json:"id"`
		Results []score        `json:"results"`
		Data    []score        `json:"data"` // Voyage
	}
	if json.Unmarshal(a.raw, &v, lenient) != nil {
		return wrong("it holds no scores")
	}
	list, n := append(v.Results, v.Data...), len(a.r.Documents)
	seen := make([]bool, n)
	for _, s := range list {
		if s.Score == nil || s.Index < 0 || s.Index >= n || seen[s.Index] {
			return wrong("the scores don't belong to the documents")
		}
		seen[s.Index] = true
	}
	if len(list) != n {
		return wrong("it scores %d of %d documents", len(list), n)
	}
	slices.SortStableFunc(list, func(x, y score) int { return cmp.Or(cmp.Compare(*y.Score, *x.Score), cmp.Compare(x.Index, y.Index)) })
	if a.r.top > 0 {
		list = list[:min(a.r.top, n)]
	}
	out := []map[string]any{}
	for _, s := range list {
		one := map[string]any{"index": s.Index, "relevance_score": *s.Score}
		if a.r.echo {
			one["document"] = a.r.Documents[s.Index]
			if a.r.Documents[s.Index].Kind() == '"' {
				one["document"] = map[string]any{"text": a.r.Documents[s.Index]}
			}
		}
		out = append(out, one)
	}
	a.Used.Documents, a.Used.Searches = n, 1
	reply := map[string]any{"object": "list", "model": a.r.Model, "results": out, "usage": map[string]int{"total_tokens": a.Used.Input},
		"meta": map[string]any{"billed_units": map[string]int{"search_units": 1}}}
	if v.ID.Kind() == '"' {
		reply["id"] = v.ID
	}
	a.Body = object(reply)
	return nil
}

type segment struct {
	Start   float64          `json:"start"`
	End     float64          `json:"end"`
	Text    string           `json:"text"`
	Speaker jsontext.Value   `json:"speaker"`
	Words   []jsontext.Value `json:"words"`
}

func (a *Answer) transcript(ask string) *dialect.APIError {
	var v struct {
		Text     *string           `json:"text"`
		Segments *[]segment        `json:"segments"`
		Words    *[]jsontext.Value `json:"words"`
	}
	if json.Unmarshal(a.raw, &v, lenient) != nil || v.Text == nil {
		return wrong("it holds no transcript")
	}
	switch timed := v.Segments != nil; {
	case ask == "verbose_json" && !timed && (v.Words == nil || a.r.Format != ask):
		return ignored("response_format."+ask, "transcripts with times")
	case ask == "diarized_json" && (!timed || len(*v.Segments) > 0 && (*v.Segments)[0].Speaker == nil):
		return ignored("response_format."+ask, "transcripts that tell speakers apart")
	}
	text := strings.TrimSpace(*v.Text)
	set := map[string]any{}
	if text != *v.Text {
		set["text"] = text
	}
	if v.Words == nil && v.Segments != nil && a.r.wantsWords() { // whisper.cpp keeps them inside the segments
		words := []jsontext.Value{}
		for _, s := range *v.Segments {
			words = append(words, s.Words...)
		}
		set["words"] = words
	}
	switch a.r.Format {
	case "text":
		a.Type, a.Body = "text/plain; charset=utf-8", []byte(text+"\n")
	case "srt":
		a.Type, a.Body = "application/x-subrip", subtitles(*v.Segments, ",")
	case "vtt":
		a.Type, a.Body = "text/vtt; charset=utf-8", append([]byte("WEBVTT\n\n"), subtitles(*v.Segments, ".")...)
	default:
		b, err := dialect.EditTop(a.raw, set, nil)
		if err != nil {
			return wrong("it holds no transcript")
		}
		a.Body = b
	}
	if a.r.Stream {
		done := map[string]any{"type": "transcript.text.done", "text": text}
		if a.Used.Input > 0 {
			done["usage"] = map[string]any{"type": "tokens", "input_tokens": a.Used.Input, "output_tokens": a.Used.Output, "total_tokens": a.Used.Input + a.Used.Output}
		}
		a.Type = "text/event-stream"
		a.Body = dialect.AppendSSE(nil, "", object(map[string]any{"type": "transcript.text.delta", "delta": text}))
		a.Body = dialect.AppendSSE(a.Body, "", object(done))
	}
	return nil
}

func (r *Request) wantsWords() bool {
	return slices.ContainsFunc(r.parts, func(p part) bool {
		return strings.TrimSuffix(p.name, "[]") == "timestamp_granularities" && string(p.data) == "word"
	})
}

func subtitles(segments []segment, point string) []byte {
	at := func(s float64) string {
		ms := int64(math.Round(min(max(s, 0), 1e7) * 1000))
		return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3600000, ms/60000%60, ms/1000%60, point, ms%1000)
	}
	var b bytes.Buffer
	n := 0
	for _, s := range segments {
		text := strings.TrimSpace(s.Text)
		if text == "" {
			continue
		}
		if n++; point == "," {
			fmt.Fprintf(&b, "%d\n", n)
		}
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", at(s.Start), at(s.End), text)
	}
	return b.Bytes()
}

// picture tells the format of an image from its first bytes.
func picture(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG")):
		return "png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(b, []byte("GIF8")):
		return "gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	case bytes.HasPrefix(b, []byte("<svg")), bytes.HasPrefix(b, []byte("<?xml")):
		return "svg"
	}
	return ""
}

func (a *Answer) pictures(ask string) *dialect.APIError {
	var v struct {
		Data []map[string]jsontext.Value `json:"data"`
	}
	if json.Unmarshal(a.raw, &v, lenient) != nil || len(v.Data) == 0 {
		return wrong("it holds no picture")
	}
	a.pics, a.Used.Images = v.Data, len(v.Data)
	for _, d := range v.Data {
		var s string
		if json.Unmarshal(d["b64_json"], &s) == nil && s != "" {
			b, err := base64.StdEncoding.DecodeString(s)
			if fail := drawn(b, err, ask); fail != nil {
				return fail
			}
			continue
		}
		if json.Unmarshal(d["url"], &s) != nil || s == "" {
			return wrong("a picture is missing")
		}
		delete(d, "b64_json")
		a.Links = append(a.Links, s)
	}
	if len(a.Links) == 0 {
		return a.finish()
	}
	return nil
}

func drawn(b []byte, err error, ask string) *dialect.APIError {
	is := picture(b)
	if err != nil || is == "" {
		return wrong("a picture can't be read")
	}
	if ask != "" && ask != is && !(ask == "jpg" && is == "jpeg") {
		return ignored("output_format."+ask, ask+" pictures. It sends "+is)
	}
	return nil
}

// Fill puts in the pictures of Links, in their order.
func (a *Answer) Fill(files [][]byte) *dialect.APIError {
	for _, d := range a.pics {
		if d["b64_json"] != nil {
			continue
		}
		if len(files) == 0 {
			return wrong("a picture is missing")
		}
		if fail := drawn(files[0], nil, a.r.Format); fail != nil {
			return fail
		}
		delete(d, "url")
		d["b64_json"], files = object(base64.StdEncoding.EncodeToString(files[0])), files[1:]
	}
	return a.finish()
}

func (a *Answer) finish() *dialect.APIError {
	if a.r.Stream {
		name := map[caps.Service]string{caps.Images: "image_generation", caps.ImageEdits: "image_edit"}[a.r.Service] + ".completed"
		var top map[string]jsontext.Value
		_ = json.Unmarshal(a.raw, &top, lenient)
		a.Type = "text/event-stream"
		for i, d := range a.pics {
			d["type"] = object(name)
			if i == 0 && top["usage"] != nil {
				d["usage"] = top["usage"]
			}
			a.Body = dialect.AppendSSE(a.Body, name, object(d))
		}
		return nil
	}
	b, err := dialect.EditTop(a.raw, map[string]any{"data": a.pics}, nil)
	if err != nil {
		return wrong("it can't be read")
	}
	a.Body = b
	return nil
}

var soundTypes = map[string]string{"mp3": "audio/mpeg", "wav": "audio/wav", "flac": "audio/flac", "opus": "audio/ogg", "aac": "audio/aac", "pcm": "audio/pcm"}

// Sound checks the beginning of spoken audio, and returns its type.
func (p *Plan) Sound(contentType string, start []byte) (string, *dialect.APIError) {
	kind, _, _ := mime.ParseMediaType(contentType)
	if len(start) == 0 || strings.HasPrefix(kind, "text/") || strings.Contains(kind, "json") {
		return "", wrong("it is not audio")
	}
	is, sure := "", true
	switch {
	case bytes.HasPrefix(start, []byte("RIFF")):
		is = "wav"
	case bytes.HasPrefix(start, []byte("ID3")):
		is = "mp3"
	case bytes.HasPrefix(start, []byte("fLaC")):
		is = "flac"
	case bytes.HasPrefix(start, []byte("OggS")):
		is = "opus"
	case len(start) > 1 && start[0] == 0xff && start[1]&0xf6 == 0xf0:
		is, sure = "aac", false
	case len(start) > 1 && start[0] == 0xff && start[1]&0xe0 == 0xe0:
		is, sure = "mp3", false
	}
	if is != "" && is != p.ask && (sure || p.ask != "pcm") { // plain samples can look like anything
		return "", ignored("response_format."+p.ask, p.ask+" audio. It sends "+is)
	}
	if strings.HasPrefix(kind, "audio/") {
		return clean.Replace(contentType), nil
	}
	if t := soundTypes[p.ask]; t != "" {
		return t, nil
	}
	return "application/octet-stream", nil
}

// Watcher follows a reply that comes as events.
type Watcher struct {
	Done bool // the last event has come
	Used Used
}

// Add looks at one event. It returns an error the member reports.
func (w *Watcher) Add(ev dialect.SSE) *dialect.APIError {
	var v struct {
		Type  string         `json:"type"`
		Error jsontext.Value `json:"error"`
	}
	if len(ev.Data) == 0 || string(ev.Data) == "[DONE]" {
		return nil
	}
	if json.Unmarshal(ev.Data, &v, lenient) != nil {
		return wrong("an event can't be read")
	}
	if ev.Event == "error" || v.Type == "error" || v.Error != nil && v.Error.Kind() != 'n' {
		return dialect.Classify(dialect.Chat, 0, nil, ev.Data)
	}
	if strings.HasSuffix(v.Type, ".completed") {
		w.Used.Images++
		w.Done = true
	}
	w.Done = w.Done || strings.HasSuffix(v.Type, ".done")
	w.Used.Add(amounts(ev.Data))
	return nil
}
