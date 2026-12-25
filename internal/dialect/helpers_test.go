package dialect

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"strconv"
	"strings"
	"testing"
)

func canon(t *testing.T, raw []byte) string {
	t.Helper()
	v := jsontext.Value(bytes.Clone(raw))
	if err := v.Canonicalize(); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, raw)
	}
	return string(v)
}

func sameJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	if g, w := canon(t, got), canon(t, []byte(want)); g != w {
		t.Fatalf("\n got %s\nwant %s", g, w)
	}
}

func events(t *testing.T, stream string) []SSE {
	t.Helper()
	r := NewSSEReader(strings.NewReader(stream), 1<<20)
	var out []SSE
	for {
		ev, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
}

// read decodes a whole stream the way the router does.
func read(t *testing.T, f Format, stream string) ([]Event, *Collector) {
	t.Helper()
	d := For(f).NewDecoder()
	var all []Event
	for _, s := range events(t, stream) {
		evs, err := d.Decode(s)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, evs...)
	}
	all = append(all, d.End()...)
	c := &Collector{}
	for _, e := range all {
		c.Add(e)
	}
	c.Finish()
	return all, c
}

func aggregate(t *testing.T, f Format, stream string) []byte {
	t.Helper()
	a := For(f).NewAggregator()
	for _, s := range events(t, stream) {
		if err := a.Add(s); err != nil {
			t.Fatal(err)
		}
	}
	out, err := a.Result()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func decode(t *testing.T, f Format, body string) *Request {
	t.Helper()
	r, err := For(f).DecodeRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func encode(t *testing.T, f Format, r *Request, o EncodeOptions) ([]byte, []string) {
	t.Helper()
	if o.Model == "" {
		o.Model = "m"
	}
	b, dropped, err := For(f).EncodeRequest(r, o)
	if err != nil {
		t.Fatal(err)
	}
	return b, dropped
}

func rejects(names ...string) func(string) bool {
	return func(s string) bool {
		for _, n := range names {
			if n == s {
				return false
			}
		}
		return true
	}
}

func field(t *testing.T, body []byte, path ...string) string {
	t.Helper()
	v := jsontext.Value(body)
	for _, p := range path {
		if v.Kind() == '[' {
			var l []jsontext.Value
			i, err := strconv.Atoi(p)
			if err != nil || json.Unmarshal(v, &l) != nil || i >= len(l) {
				t.Fatalf("no item %s in %s", p, v)
			}
			v = l[i]
			continue
		}
		var m map[string]jsontext.Value
		if err := json.Unmarshal(v, &m); err != nil {
			t.Fatalf("%v in %s", err, v)
		}
		v = m[p]
	}
	if len(v) == 0 {
		return ""
	}
	return canon(t, v)
}

func sse(lines ...string) string {
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString("data: " + l + "\n\n")
	}
	return sb.String()
}
