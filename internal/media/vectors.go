package media

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"math"

	"github.com/13600k/derby-2/internal/caps"
)

// Vector is one embedding.
type Vector []float32

// TestTexts are what members of an embedding model are compared by. Changing
// them makes every stored reference useless. The first one also goes along with
// requests to people's own servers.
var TestTexts = []string{
	"The grey horse won the race in the rain.",
	"How do I reset my password?",
	"def area(r): return 3.14159 * r ** 2",
	"La réunion est reportée à jeudi à 14 h 30.",
	"Invoice 4471: 3 boxes of copper wire, $1,250.00, due 30 June.",
}

// Strings turns texts into what Target.Texts takes.
func Strings(texts ...string) (out []jsontext.Value) {
	for _, t := range texts {
		out = append(out, object(t))
	}
	return out
}

// Alike compares two vectors of the same text: 1 means that they are the same.
// It is their cosine, or the ratio of their lengths if that is lower, because
// some searches use the length too.
func Alike(a, b Vector) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, x, y float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		x += float64(a[i]) * float64(a[i])
		y += float64(b[i]) * float64(b[i])
	}
	if x, y = math.Sqrt(x), math.Sqrt(y); x == 0 || y == 0 {
		return 0
	}
	return min(dot/x/y, min(x, y)/max(x, y))
}

// Pack stores vectors as 32-bit floats, one after the other.
func Pack(vs []Vector) (b []byte) {
	for _, v := range vs {
		for _, x := range v {
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(x))
		}
	}
	return b
}

// Unpack reads n vectors, or returns nil if there are not as many.
func Unpack(b []byte, n int) (out []Vector) {
	if n <= 0 || len(b) == 0 || len(b)%(4*n) != 0 {
		return nil
	}
	for one := len(b) / n; len(b) > 0; b = b[one:] {
		out = append(out, unpack(b[:one]))
	}
	return out
}

// Embeddings writes the reply to the agent.
func (r *Request) Embeddings(vs []Vector, used Used) []byte {
	var b bytes.Buffer
	b.WriteString(`{"object":"list","model":`)
	b.Write(object(r.Model))
	b.WriteString(`,"data":[`)
	for i, v := range vs {
		if i > 0 {
			b.WriteByte(',')
		}
		one := map[string]any{"object": "embedding", "index": i, "embedding": v}
		if r.base64 {
			one["embedding"] = base64.StdEncoding.EncodeToString(Pack([]Vector{v}))
		}
		b.Write(object(one))
	}
	b.WriteString(`],"usage":`)
	b.Write(object(map[string]int{"prompt_tokens": used.Input, "total_tokens": used.Input}))
	b.WriteByte('}')
	return b.Bytes()
}

// Sample is the smallest useful request to test a member with. extra adds
// settings, as names and values.
func Sample(t caps.Type, s caps.Set, extra ...string) *Request {
	service, body := caps.Service(caps.InfoOf(t).APIs[0]), map[string]any{}
	form := []part{{name: "file", file: "test.wav", kind: "audio/wav", data: hum()}}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i]] = extra[i+1]
		form = append(form, part{name: extra[i], data: []byte(extra[i+1])})
	}
	switch t {
	case caps.Embedding:
		body["input"] = TestTexts
	case caps.Rerank:
		body["query"], body["documents"] = "Which animal won the race?", []string{"The meeting is on Thursday.", "The grey horse won the race."}
	case caps.Speech:
		body["input"] = "This is a test."
		if v, _ := s.List("voices"); len(v) > 0 {
			body["voice"] = v[0]
		}
	case caps.Image, caps.Video:
		body["prompt"] = "A plain red circle on a white background"
	case caps.Transcription:
		format, _ := body["response_format"].(string)
		return &Request{Service: service, parts: form, Format: format}
	}
	r, fail := Read(service, "application/json", object(body))
	if fail != nil {
		panic("media: " + fail.Message)
	}
	return r
}

// hum is a second of a quiet tone, as a WAV file.
func hum() []byte {
	const rate = 16000
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt ")
	binary.LittleEndian.PutUint32(b[4:], 36+2*rate)
	for _, v := range []uint32{16, 1 | 1<<16, rate, 2 * rate, 2 | 16<<16} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	b = binary.LittleEndian.AppendUint32(append(b, "data"...), 2*rate)
	for i := range rate {
		b = binary.LittleEndian.AppendUint16(b, uint16(int16(2000*math.Sin(2*math.Pi*440*float64(i)/rate))))
	}
	return b
}

// AlikeStart compares a vector with one that may have been shortened on
// request, which keeps its first numbers.
func AlikeStart(full, v Vector) float64 {
	if len(v) >= len(full) {
		return Alike(full, v)
	}
	var dot, x, y float64
	for i := range v {
		dot += float64(full[i]) * float64(v[i])
		x += float64(full[i]) * float64(full[i])
		y += float64(v[i]) * float64(v[i])
	}
	if x == 0 || y == 0 {
		return 0
	}
	return dot / math.Sqrt(x*y)
}
