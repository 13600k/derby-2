package media

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"slices"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/caps"
	"github.com/13600k/derby-2/internal/dialect"
)

type obj = map[string]any

func js(t *testing.T, b []byte) obj {
	t.Helper()
	var v obj
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("not JSON: %v: %.200s", err, b)
	}
	return v
}

func read(t *testing.T, s caps.Service, body string) *Request {
	t.Helper()
	r, fail := Read(s, "application/json", []byte(body))
	if fail != nil {
		t.Fatal(fail)
	}
	return r
}

// form builds a multipart body. A value that starts with @ is a file.
func form(kv ...string) (string, []byte) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for i := 0; i < len(kv); i += 2 {
		if data, ok := strings.CutPrefix(kv[i+1], "@"); ok {
			p, _ := w.CreateFormFile(kv[i], "a "+kv[i]+".wav")
			_, _ = io.WriteString(p, data)
		} else {
			_ = w.WriteField(kv[i], kv[i+1])
		}
	}
	_ = w.Close()
	return w.FormDataContentType(), b.Bytes()
}

func upload(t *testing.T, s caps.Service, kv ...string) *Request {
	t.Helper()
	kind, body := form(kv...)
	r, fail := Read(s, kind, body)
	if fail != nil {
		t.Fatal(fail)
	}
	return r
}

func write(t *testing.T, r *Request, to Target) *Plan {
	t.Helper()
	p, lacks := r.Write(to)
	if lacks != "" {
		t.Fatalf("lacks %s", lacks)
	}
	return p
}

// fields reads what a member got, whichever way it was written.
func fields(t *testing.T, p *Plan) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	body := bytes.Join(p.Parts, nil)
	kind, params, _ := mime.ParseMediaType(p.Type)
	if kind == "application/json" {
		for k, v := range js(t, body) {
			b, _ := json.Marshal(v)
			out[k] = []string{strings.Trim(string(b), `"`)}
		}
		return out
	}
	rd := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := rd.NextPart()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(part)
		out[part.FormName()] = append(out[part.FormName()], string(b))
	}
}

func b64(v ...float32) string {
	var b []byte
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(x))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestRequestsThatMakeNoSense(t *testing.T) {
	audio, _ := form("model", "m")
	for _, c := range []struct {
		s          caps.Service
		kind, body string
		want       string
	}{
		{caps.Embeddings, "", `{"model":"m"}`, "input"},
		{caps.Embeddings, "", `{"model":"m","input":[]}`, "input"},
		{caps.Embeddings, "", `{"model":"m","input":[{"a":1}]}`, "input"},
		{caps.Embeddings, "", `{"model":"m","input":["a",1]}`, "input"},
		{caps.Embeddings, "", `{"model":"m","input":"a","encoding_format":"int8"}`, "encoding_format"},
		{caps.Embeddings, "", `{"model":"m","input":"a","dimensions":-1}`, "dimensions"},
		{caps.Embeddings, "", `nonsense`, "JSON"},
		{caps.Embeddings, "", `[1]`, "JSON"},
		{caps.Reranking, "", `{"model":"m","documents":["a"]}`, "query"},
		{caps.Reranking, "", `{"model":"m","query":"q","documents":[]}`, "documents"},
		{caps.Reranking, "", `{"model":"m","query":"q","documents":[{"image":"x"}]}`, "documents"},
		{caps.Speaking, "", `{"model":"m","input":""}`, "input"},
		{caps.Speaking, "", `{"model":"m","input":"a","stream_format":"smoke"}`, "stream_format"},
		{caps.Images, "", `{"model":"m"}`, "prompt"},
		{caps.Images, "", `{"model":"m","prompt":"a","n":0}`, "n"},
		{caps.ImageEdits, "", `{"model":"m","prompt":"a"}`, "image"},
		{caps.ImageEdits, "", `{"model":"m","prompt":"a","images":[{"file_id":"f"}]}`, "file_id"},
		{caps.Transcriptions, "", `{"model":"m"}`, "multipart"},
		{caps.Transcriptions, audio, `--x`, "multipart"},
		{caps.Transcriptions, "multipart/form-data", `--x`, "multipart"},
	} {
		if c.kind == "" {
			c.kind = "application/json"
		}
		_, fail := Read(c.s, c.kind, []byte(c.body))
		if fail == nil || fail.Class != dialect.BadRequest || !strings.Contains(fail.Message, c.want) {
			t.Errorf("%s %s: want a complaint about %s, got %v", c.s, c.body, c.want, fail)
		}
	}
	kind, body := form("model", "m", "response_format", "json")
	if _, fail := Read(caps.Transcriptions, kind, body); fail == nil || !strings.Contains(fail.Message, "file") {
		t.Errorf("no file: %v", fail)
	}
}

func TestEmbeddingsAsEachWantsThem(t *testing.T) {
	r := read(t, caps.Embeddings, `{"model":"m","input":["a","b"],"dimensions":2,"input_type":"query","user":"me","encoding_format":"base64"}`)
	for kind, want := range map[string][]string{
		"openai":   {"/embeddings", `model=x dimensions=2 encoding_format=base64 input=["a","b"] user=me`, "input_type"},
		"llamacpp": {"/embeddings", `model=x dimensions=2 input=["a","b"]`, "input_type"},
		"cohere":   {"/embed", `model=x output_dimension=2 texts=["a","b"] input_type=search_query embedding_types=["float"] truncate=NONE`, "user"},
		"voyage":   {"/embeddings", `model=x output_dimension=2 input=["a","b"] input_type=query truncation=false`, "user"},
		"jina":     {"/embeddings", `model=x dimensions=2 input=["a","b"] task=retrieval.query`, "user"},
		"gemini":   {"/openai/embeddings", `model=x dimensions=2 input=["a","b"]`, "input_type"},
	} {
		p := write(t, r, Target{Kind: kind, Model: "x"})
		got := fields(t, p)
		if p.Path != want[0] || !slices.Contains(p.Dropped, want[2]) || p.Bearer != (kind == "gemini") {
			t.Errorf("%s: path %s, dropped %v", kind, p.Path, p.Dropped)
		}
		for _, kv := range strings.Fields(want[1]) {
			k, v, _ := strings.Cut(kv, "=")
			if len(got[k]) != 1 || got[k][0] != v {
				t.Errorf("%s: %s is %v, want %s", kind, k, got[k], v)
			}
		}
	}

	tokens := read(t, caps.Embeddings, `{"model":"m","input":[[1,2],[3]]}`)
	if len(tokens.Texts) != 2 {
		t.Errorf("got %d texts", len(tokens.Texts))
	}
	if _, lacks := tokens.Write(Target{Kind: "cohere"}); lacks == "" {
		t.Error("Cohere takes no token numbers")
	}
	if one := read(t, caps.Embeddings, `{"model":"m","input":[1,2,3]}`); len(one.Texts) != 1 {
		t.Errorf("one text as numbers became %d", len(one.Texts))
	}
	if _, lacks := r.Write(Target{Kind: "openai", Learned: []string{"dimensions"}}); lacks == "" {
		t.Error("a member that ignores dimensions was asked again")
	}
	// Asking for the usual length is no request for shorter vectors.
	r.Usual = 2
	if p, lacks := r.Write(Target{Kind: "openai", Learned: []string{"dimensions"}}); lacks != "" || fields(t, p)["dimensions"] != nil {
		t.Errorf("lacks %q", lacks)
	}
	// Some of the texts, and one of the router's own.
	p := write(t, r, Target{Kind: "openai", Texts: Strings("b", "test")})
	if got := fields(t, p)["input"][0]; got != `["b","test"]` {
		t.Errorf("got %s", got)
	}
}

func TestVectors(t *testing.T) {
	r := read(t, caps.Embeddings, `{"model":"m","input":["a","b"]}`)
	good := []Vector{{1, 0.5}, {0.25, -2}}
	for kind, reply := range map[string]string{
		"openai":   `{"data":[{"index":1,"embedding":[0.25,-2]},{"index":0,"embedding":[1,0.5]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`,
		"llamacpp": `{"data":[{"index":0,"embedding":"` + b64(1, 0.5) + `"},{"index":1,"embedding":"` + b64(0.25, -2) + `"}],"usage":{"prompt_tokens":7}}`,
		"voyage":   `{"data":[{"index":0,"embedding":[1,0.5]},{"index":1,"embedding":[0.25,-2]}],"usage":{"total_tokens":7}}`,
		"cohere":   `{"embeddings":{"float":[[1,0.5],[0.25,-2]]},"meta":{"billed_units":{"input_tokens":7}}}`,
	} {
		v, used, fail := write(t, r, Target{Kind: kind}).Vectors([]byte(reply))
		if fail != nil || fmt.Sprint(v) != fmt.Sprint(good) || used.Input != 7 {
			t.Errorf("%s: got %v %+v %v", kind, v, used, fail)
		}
	}
	for name, reply := range map[string]string{
		"one missing":    `{"data":[{"index":0,"embedding":[1,0.5]}]}`,
		"one twice":      `{"data":[{"index":0,"embedding":[1,0.5]},{"index":0,"embedding":[1,0.5]}]}`,
		"out of range":   `{"data":[{"index":0,"embedding":[1,0.5]},{"index":7,"embedding":[1,0.5]}]}`,
		"empty":          `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[]}]}`,
		"uneven":         `{"data":[{"index":0,"embedding":[1,2]},{"index":1,"embedding":[1]}]}`,
		"no numbers":     `{"data":[{"index":0,"embedding":[1,null]},{"index":1,"embedding":[1,2]}]}`,
		"NaN in base64":  `{"data":[{"index":0,"embedding":"` + b64(float32(math.NaN())) + `"},{"index":1,"embedding":"` + b64(1) + `"}]}`,
		"cut-off base64": `{"data":[{"index":0,"embedding":"AAAA"},{"index":1,"embedding":"AAAA"}]}`,
		"not JSON":       `<html>`,
	} {
		if _, _, fail := write(t, r, Target{Kind: "openai"}).Vectors([]byte(reply)); fail == nil || fail.Class != dialect.Server {
			t.Errorf("%s: got %v", name, fail)
		}
	}

	r.Dimensions = 1
	_, _, fail := write(t, r, Target{Kind: "llamacpp"}).Vectors([]byte(`{"data":[{"index":0,"embedding":[1,0.5]},{"index":1,"embedding":[1,2]}]}`))
	if fail == nil || fail.Code != Ignored || fail.Param != "dimensions" {
		t.Errorf("ignored dimensions: %v", fail)
	}
}

func TestEmbeddingReply(t *testing.T) {
	r := read(t, caps.Embeddings, `{"model":"m","input":["a","b"]}`)
	v := js(t, r.Embeddings([]Vector{{1, 0.5}, {0.1, -2}}, Used{Input: 7}))
	if got, _ := json.Marshal(v, json.Deterministic(true)); string(got) !=
		`{"data":[{"embedding":[1,0.5],"index":0,"object":"embedding"},{"embedding":[0.1,-2],"index":1,"object":"embedding"}],"model":"m","object":"list","usage":{"prompt_tokens":7,"total_tokens":7}}` {
		t.Errorf("got %s", got)
	}
	r = read(t, caps.Embeddings, `{"model":"m","input":"a","encoding_format":"base64"}`)
	if got := string(r.Embeddings([]Vector{{1, 0.5}}, Used{})); !strings.Contains(got, `"embedding":"`+b64(1, 0.5)+`"`) {
		t.Errorf("got %s", got)
	}
}

func TestHowAlikeVectorsAre(t *testing.T) {
	for _, c := range []struct {
		a, b Vector
		want float64
	}{
		{Vector{1, 0}, Vector{1, 0}, 1}, {Vector{1, 0}, Vector{0, 1}, 0}, {Vector{1, 0}, Vector{-1, 0}, -1},
		{Vector{1, 0}, Vector{2, 0}, 0.5}, // same direction, but a search by dot product would favour it
		{Vector{1, 0}, Vector{1, 0, 0}, 0}, {Vector{0, 0}, Vector{0, 0}, 0},
	} {
		if got := Alike(c.a, c.b); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%v and %v: %v, want %v", c.a, c.b, got, c.want)
		}
	}
	if got := Unpack(Pack([]Vector{{1, 2}, {3, 4}}), 2); fmt.Sprint(got) != "[[1 2] [3 4]]" {
		t.Errorf("got %v", got)
	}
	if Unpack([]byte{1, 2, 3}, 2) != nil {
		t.Error("a damaged reference was read")
	}
}

func TestRerank(t *testing.T) {
	r := read(t, caps.Reranking, `{"model":"m","query":"q","documents":["a",{"text":"b","id":4},"c"],"top_n":2,"return_documents":true,"max_tokens_per_doc":99}`)
	for kind, path := range map[string]string{"cohere": "/rerank", "voyage": "/rerank", "llamacpp": "/rerank"} {
		p := write(t, r, Target{Kind: kind, Model: "x"})
		f := fields(t, p)
		if p.Path != path || f["model"][0] != "x" || f["query"][0] != "q" || f["documents"][0] != `["a","b","c"]` || f["top_n"] != nil || f["return_documents"] != nil {
			t.Errorf("%s got %v at %s", kind, f, p.Path)
		}
		if kept := f["max_tokens_per_doc"] != nil; kept != (kind == "cohere") || kept == slices.Contains(p.Dropped, "max_tokens_per_doc") {
			t.Errorf("%s: %v, dropped %v", kind, f, p.Dropped)
		}
		list := "results"
		if kind == "voyage" {
			list = "data"
		}
		a, fail := p.Check("application/json", []byte(`{"`+list+`":[{"index":0,"relevance_score":0.1},{"index":2,"relevance_score":0.9},{"index":1,"relevance_score":0.5}],"usage":{"total_tokens":12}}`))
		if fail != nil {
			t.Fatal(kind, fail)
		}
		got, _ := json.Marshal(js(t, a.Body)["results"], json.Deterministic(true))
		if string(got) != `[{"document":{"text":"c"},"index":2,"relevance_score":0.9},{"document":{"id":4,"text":"b"},"index":1,"relevance_score":0.5}]` {
			t.Errorf("%s: got %s", kind, got)
		}
		if a.Used.Input != 12 || a.Used.Documents != 3 || a.Used.Searches != 1 {
			t.Errorf("%s: used %+v", kind, a.Used)
		}
	}
	p := write(t, r, Target{Kind: "vllm"})
	for name, reply := range map[string]string{
		"too few":      `{"results":[{"index":0,"relevance_score":0.1}]}`,
		"twice":        `{"results":[{"index":0,"relevance_score":0.1},{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.1}]}`,
		"out of range": `{"results":[{"index":0,"relevance_score":0.1},{"index":3,"relevance_score":0.1},{"index":1,"relevance_score":0.1}]}`,
		"no score":     `{"results":[{"index":0},{"index":1},{"index":2}]}`,
	} {
		if _, fail := p.Check("application/json", []byte(reply)); fail == nil || fail.Class != dialect.Server {
			t.Errorf("%s: got %v", name, fail)
		}
	}
	few := caps.Set{}
	few.Put("max_documents", 2, caps.Catalog)
	if r.Missing(few) == "" {
		t.Error("a member that takes two documents got three")
	}
}

const verbose = `{"task":"transcribe","language":"english","duration":2.8,"text":" Hi there.\n","segments":[{"id":0,"start":0,"end":1.5,"text":" Hi","words":[{"word":" Hi","start":0,"end":1.5}]},{"id":1,"start":1.5,"end":3661.25,"text":" there."}]}`

func TestTranscription(t *testing.T) {
	for _, c := range []struct{ asked, sent, reply, kind, want string }{
		{"", "json", `{"text":" Hi there.\n"}`, "application/json", `{"text":"Hi there."}`},
		{"text", "json", `{"text":" Hi there.\n"}`, "text/plain; charset=utf-8", "Hi there.\n"},
		{"srt", "verbose_json", verbose, "application/x-subrip", "1\n00:00:00,000 --> 00:00:01,500\nHi\n\n2\n00:00:01,500 --> 01:01:01,250\nthere.\n\n"},
		{"vtt", "verbose_json", verbose, "text/vtt; charset=utf-8", "WEBVTT\n\n00:00:00.000 --> 00:00:01.500\nHi\n\n00:00:01.500 --> 01:01:01.250\nthere.\n\n"},
	} {
		r := upload(t, caps.Transcriptions, "model", "m", "file", "@sound", "response_format", c.asked)
		p := write(t, r, Target{Kind: "openai", Model: "x"})
		f := fields(t, p)
		if p.Path != "/audio/transcriptions" || f["file"][0] != "sound" || f["model"][0] != "x" || f["response_format"][0] != c.sent {
			t.Errorf("%s: sent %v", c.asked, f)
		}
		a, fail := p.Check("application/json", []byte(c.reply))
		if fail != nil || a.Type != c.kind || string(a.Body) != c.want {
			t.Errorf("%s: %v, got %+v", c.asked, fail, a)
		}
	}

	r := upload(t, caps.Transcriptions, "model", "m", "file", "@sound", "response_format", "verbose_json", "timestamp_granularities[]", "word", "timestamp_granularities[]", "segment", "seed", "7")
	p := write(t, r, Target{Kind: "whispercpp", Model: "x"})
	if f := fields(t, p); len(f["timestamp_granularities[]"]) != 2 || f["language"][0] != "auto" || f["seed"][0] != "7" {
		t.Errorf("sent %v", f)
	}
	a, fail := p.Check("application/json", []byte(verbose))
	if fail != nil || a.Used.Seconds != 2.8 {
		t.Fatalf("%v %+v", fail, a)
	}
	if v := js(t, a.Body); v["text"] != "Hi there." || len(v["words"].([]any)) != 1 {
		t.Errorf("got %s", a.Body)
	}
	for asked, reply := range map[string]string{"verbose_json": `{"text":"Hi"}`, "srt": `{"text":"Hi"}`, "diarized_json": `{"text":"Hi","segments":[{"text":"Hi","start":0,"end":1}]}`} {
		p := write(t, upload(t, caps.Transcriptions, "file", "@s", "response_format", asked), Target{Kind: "custom"})
		if _, fail := p.Check("application/json", []byte(reply)); fail == nil || fail.Code != Ignored || !strings.HasPrefix(fail.Param, "response_format.") {
			t.Errorf("%s was ignored: %v", asked, fail)
		}
	}
	if _, fail := p.Check("text/html", []byte("<html>")); fail == nil || fail.Class != dialect.Server {
		t.Errorf("a web page passed as a transcript: %v", fail)
	}
	json := caps.Set{}
	json.Put("transcript_formats", []string{"json"}, caps.Catalog)
	if r := upload(t, caps.Transcriptions, "file", "@s", "response_format", "srt"); r.Missing(json) == "" {
		t.Error("subtitles from a member that has no times")
	}
	if r := upload(t, caps.Transcriptions, "file", "@s", "response_format", "text"); r.Missing(json) != "" {
		t.Error("text can be made of JSON")
	}
}

func TestTranslation(t *testing.T) {
	r := upload(t, caps.Translations, "model", "m", "file", "@sound")
	if p := write(t, r, Target{Kind: "groq"}); p.Path != "/audio/translations" || fields(t, p)["translate"] != nil {
		t.Errorf("at %s", p.Path)
	}
	if p := write(t, r, Target{Kind: "whispercpp"}); p.Path != "/audio/transcriptions" || fields(t, p)["translate"][0] != "true" {
		t.Errorf("at %s", p.Path)
	}
	no := caps.Set{}
	no.Put("translates", false, caps.Tested)
	if r.Missing(no) == "" {
		t.Error("a member that can't translate was asked to")
	}
}

func TestTranscriptEvents(t *testing.T) {
	r := upload(t, caps.Transcriptions, "file", "@s", "stream", "true")
	if !r.Stream {
		t.Fatal("not a stream")
	}
	if p := write(t, r, Target{Kind: "openai"}); fields(t, p)["stream"][0] != "true" {
		t.Error("no stream was asked for")
	}
	p := write(t, r, Target{Kind: "groq"}) // has no streams, so the whole reply becomes one
	if fields(t, p)["stream"] != nil || slices.Contains(p.Dropped, "stream") {
		t.Errorf("sent %v, dropped %v", fields(t, p), p.Dropped)
	}
	a, fail := p.Check("application/json", []byte(`{"text":" Hi."}`))
	if fail != nil || a.Type != "text/event-stream" || string(a.Body) !=
		"data: {\"delta\":\"Hi.\",\"type\":\"transcript.text.delta\"}\n\ndata: {\"text\":\"Hi.\",\"type\":\"transcript.text.done\"}\n\n" {
		t.Errorf("%v: %+v", fail, a)
	}
	var w Watcher
	for _, d := range []string{`{"type":"transcript.text.delta","delta":"Hi"}`, `{"type":"transcript.text.done","text":"Hi","usage":{"type":"tokens","input_tokens":5,"output_tokens":2}}`} {
		if fail := w.Add(dialect.SSE{Data: []byte(d)}); fail != nil {
			t.Fatal(fail)
		}
	}
	if !w.Done || w.Used.Input != 5 || w.Used.Output != 2 {
		t.Errorf("got %+v", w)
	}
	if fail := w.Add(dialect.SSE{Data: []byte(`{"type":"error","error":{"message":"overloaded","code":"server_is_overloaded"}}`)}); fail == nil || fail.Class != dialect.Overloaded {
		t.Errorf("got %v", fail)
	}
}

func TestSpeech(t *testing.T) {
	r := read(t, caps.Speaking, `{"model":"m","input":"héllo","voice":"nova","speed":1.2}`)
	if r.Characters() != 5 {
		t.Errorf("%d characters", r.Characters())
	}
	p := write(t, r, Target{Kind: "custom", Model: "x", Audio: "wav"})
	if f := fields(t, p); p.Path != "/audio/speech" || f["response_format"][0] != "wav" || f["speed"][0] != "1.2" || f["model"][0] != "x" {
		t.Errorf("sent %v", f)
	}
	p = write(t, r, Target{Kind: "custom", Audio: "wav", Learned: []string{"speed"}})
	if fields(t, p)["speed"] != nil || !slices.Contains(p.Dropped, "speed") {
		t.Errorf("dropped %v", p.Dropped)
	}
	starts := map[string]string{"mp3": "ID3\x04", "wav": "RIFF1234WAVE", "flac": "fLaC", "opus": "OggS", "aac": "\xff\xf1\x50", "pcm": "\x01\x00"}
	for asked, start := range starts {
		p := write(t, read(t, caps.Speaking, `{"input":"a","response_format":"`+asked+`"}`), Target{Kind: "custom", Audio: "wav"})
		if kind, fail := p.Sound("application/octet-stream", []byte(start)); fail != nil || !strings.HasPrefix(kind, "audio/") {
			t.Errorf("%s: %s %v", asked, kind, fail)
		}
		if _, fail := p.Sound("application/json", []byte(`{"error":"no"}`)); fail == nil {
			t.Errorf("%s: JSON passed as sound", asked)
		}
	}
	p = write(t, read(t, caps.Speaking, `{"input":"a","response_format":"mp3"}`), Target{Kind: "custom"})
	if _, fail := p.Sound("audio/wav", []byte(starts["wav"])); fail == nil || fail.Code != Ignored || fail.Param != "response_format.mp3" {
		t.Errorf("wav instead of mp3: %v", fail)
	}
	if kind, _ := p.Sound("audio/mpeg", []byte("\xff\xfb\x90\x00")); kind != "audio/mpeg" {
		t.Errorf("mp3 without a tag: %s", kind)
	}

	some, other := caps.Set{}, caps.Set{}
	some.Put("voices", []string{"nova"}, caps.Reported)
	some.Put("audio_formats", []string{"wav", "pcm"}, caps.Reported)
	some.Put("max_characters", 4, caps.Reported)
	other.Put("voices", []string{"echo"}, caps.Reported)
	if r.Missing(some) == "" || r.Missing(other) == "" || r.Missing(caps.Set{}) != "" {
		t.Errorf("%q, %q", r.Missing(some), r.Missing(other))
	}
	if got := CommonAudio([]caps.Set{some, {}}); got != "wav" {
		t.Errorf("got %s", got)
	}
	if got := CommonAudio([]caps.Set{{}}); got != "mp3" {
		t.Errorf("got %s", got)
	}
}

var png = "\x89PNG\r\n\x1a\n rest"

func TestImages(t *testing.T) {
	pic := base64.StdEncoding.EncodeToString([]byte(png))
	r := read(t, caps.Images, `{"model":"m","prompt":"a horse","n":2,"quality":"high","response_format":"url"}`)
	if p := write(t, r, Target{Kind: "openai", Model: "x"}); p.Path != "/images/generations" || fields(t, p)["response_format"] != nil || !slices.Contains(p.Dropped, "response_format") {
		t.Errorf("sent %v, dropped %v", fields(t, p), p.Dropped)
	}
	p := write(t, r, Target{Kind: "xai", Model: "x"})
	if f := fields(t, p); f["response_format"][0] != "b64_json" || f["n"][0] != "2" || f["quality"][0] != "high" {
		t.Errorf("sent %v", f)
	}
	a, fail := p.Check("application/json", []byte(`{"data":[{"b64_json":"`+pic+`"},{"url":"https://img.example/a"}],"usage":{"input_tokens":5,"output_tokens":100}}`))
	if fail != nil || a.Used.Images != 2 || a.Used.Output != 100 || !slices.Equal(a.Links, []string{"https://img.example/a"}) {
		t.Fatalf("%v %+v", fail, a)
	}
	if fail := a.Fill([][]byte{[]byte(png)}); fail != nil {
		t.Fatal(fail)
	}
	for _, d := range js(t, a.Body)["data"].([]any) {
		if d.(obj)["b64_json"] != pic || d.(obj)["url"] != nil {
			t.Errorf("got %v", d)
		}
	}
	for name, reply := range map[string]string{"none": `{"data":[]}`, "empty": `{"data":[{}]}`, "no picture": `{"data":[{"b64_json":"AAAAAAAA"}]}`, "no base64": `{"data":[{"b64_json":"%%%%"}]}`} {
		if _, fail := p.Check("application/json", []byte(reply)); fail == nil || fail.Class != dialect.Server {
			t.Errorf("%s: %v", name, fail)
		}
	}
	p = write(t, read(t, caps.Images, `{"prompt":"a","output_format":"webp"}`), Target{Kind: "sdcpp"})
	if _, fail := p.Check("application/json", []byte(`{"data":[{"b64_json":"`+pic+`"}]}`)); fail == nil || fail.Code != Ignored || fail.Param != "output_format.webp" {
		t.Errorf("png instead of webp: %v", fail)
	}
	p = write(t, read(t, caps.Images, `{"prompt":"a","stream":true,"partial_images":1}`), Target{Kind: "sdcpp"})
	if a, fail := p.Check("application/json", []byte(`{"data":[{"b64_json":"`+pic+`"}]}`)); fail != nil || a.Type != "text/event-stream" || !strings.Contains(string(a.Body), `"type":"image_generation.completed"`) {
		t.Errorf("%v %+v", fail, a)
	}
}

func TestImageEdits(t *testing.T) {
	data := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(png))
	jsonReq := read(t, caps.ImageEdits, `{"model":"m","prompt":"a","images":[{"image_url":"`+data+`"},{"image_url":"https://img.example/b"}],"mask":{"image_url":"`+data+`"},"quality":"low"}`)
	if got := jsonReq.Links(); !slices.Equal(got, []string{"https://img.example/b"}) {
		t.Fatalf("links %v", got)
	}
	jsonReq.Fetched([]File{{Type: "image/png", Data: []byte(png)}})
	formReq := upload(t, caps.ImageEdits, "model", "m", "prompt", "a", "image[]", "@"+png, "image[]", "@"+png, "mask", "@"+png, "quality", "low")
	for i, r := range []*Request{jsonReq, formReq} {
		p := write(t, r, Target{Kind: "sdcpp", Model: "x"})
		f := fields(t, p)
		if p.Path != "/images/edits" || len(f["image[]"]) != 2 || f["image[]"][1] != png || f["mask"][0] != png || f["quality"][0] != "low" || f["prompt"][0] != "a" || f["model"][0] != "x" {
			t.Errorf("%d: sent %v", i, f)
		}
		p = write(t, r, Target{Kind: "xai", Model: "x"})
		if f := fields(t, p); !strings.HasPrefix(p.Type, "application/json") || !strings.Contains(f["images"][0], data) {
			t.Errorf("%d: xAI got %v", i, f)
		}
	}
}

func TestLinksAreNotHandedToOwnServers(t *testing.T) {
	r := read(t, caps.Images, `{"prompt":"see https://a.example","reference":{"deep":["http://10.0.0.1/x"]},"lora":"file:///etc/passwd","steps":4}`)
	p := write(t, r, Target{Kind: "sdcpp", NoLinks: true})
	if f := fields(t, p); f["reference"] != nil || f["lora"] != nil || f["steps"] == nil || f["prompt"][0] != "see https://a.example" || !slices.Contains(p.Dropped, "lora") {
		t.Errorf("sent %v", f)
	}
	if f := fields(t, write(t, r, Target{Kind: "openai"})); f["reference"] == nil {
		t.Error("a provider may have it")
	}
	up := upload(t, caps.Transcriptions, "file", "@s", "url", "http://10.0.0.1/x")
	if f := fields(t, write(t, up, Target{Kind: "whispercpp", NoLinks: true})); f["url"] != nil {
		t.Errorf("sent %v", f)
	}
}

func TestWhatIsLoggedOfAnUpload(t *testing.T) {
	r := upload(t, caps.Transcriptions, "model", "m", "prompt", "Names: Ada", "file", "@secret sound")
	if got := string(r.Log()); !strings.Contains(got, "Ada") || strings.Contains(got, "secret sound") || !strings.Contains(got, "12 bytes") {
		t.Errorf("got %s", got)
	}
	data := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(png))
	if got := string(read(t, caps.ImageEdits, `{"prompt":"a hat","images":[{"image_url":"`+data+`"}]}`).Log()); !strings.Contains(got, "a hat") || strings.Contains(got, data) {
		t.Errorf("got %s", got)
	}
}

func TestSamples(t *testing.T) {
	for _, x := range caps.Types[1:] {
		if !slices.Contains(caps.Relayed, caps.Service(x.APIs[0])) {
			continue // tested in other ways
		}
		r := Sample(x.ID, caps.Set{})
		if r == nil || !x.ID.Offers(r.Service) {
			t.Fatalf("%s has no sample", x.ID)
		}
		for _, k := range []string{"openai", "cohere", "voyage", "jina", "gemini", "whispercpp"} {
			_, _ = r.Write(Target{Kind: k, Model: "x", Audio: "wav"})
		}
	}
	if len(TestTexts) != 5 {
		t.Errorf("%d test texts", len(TestTexts))
	}
}

func FuzzForm(f *testing.F) {
	kind, body := form("model", "m", "file", "@sound", "x", "")
	f.Add(kind, body)
	f.Add("multipart/form-data; boundary=x", []byte("--x\r\n\r\na\r\n--x--"))
	f.Fuzz(func(t *testing.T, kind string, body []byte) {
		r, fail := Read(caps.Transcriptions, kind, body)
		if fail != nil {
			return
		}
		_, params, _ := mime.ParseMediaType(kind)
		rd := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for i, mine := range r.parts {
			p, err := rd.NextRawPart()
			if err != nil {
				return // the library is stricter
			}
			theirs, err := io.ReadAll(p)
			if err == nil && (mine.name != p.FormName() || !bytes.Equal(mine.data, theirs)) {
				t.Fatalf("part %d: %q %q, want %q %q", i, mine.name, mine.data, p.FormName(), theirs)
			}
		}
	})
}

func FuzzRead(f *testing.F) {
	f.Add(byte(0), []byte(`{"model":"m","input":["a"],"dimensions":3}`))
	f.Add(byte(1), []byte(`{"query":"q","documents":["a",{"text":"b"}]}`))
	f.Add(byte(4), []byte(`{"input":"a","voice":{"id":"x"}}`))
	f.Add(byte(6), []byte(`{"prompt":"a","images":[{"image_url":"data:image/png;base64,AAAA"}]}`))
	f.Fuzz(func(t *testing.T, s byte, body []byte) {
		r, fail := Read(caps.Relayed[int(s)%len(caps.Relayed)], "application/json", body)
		if fail != nil {
			return
		}
		r.Log()
		for _, k := range []string{"openai", "cohere", "voyage", "jina", "gemini", "whispercpp", "xai"} {
			if p, lacks := r.Write(Target{Kind: k, Model: "x", NoLinks: true}); lacks == "" {
				_, _ = p.Check("application/json", body)
				_, _, _ = p.Vectors(body)
			}
		}
	})
}
