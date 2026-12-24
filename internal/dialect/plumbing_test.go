package dialect

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReplaceModelTouchesNothingElse(t *testing.T) {
	in := `{ "b":1.50, "model" : "old\"x" ,"nest":{"model":"keep"},"s":"\u00e9 é", "a":[1, 2 ] }` + "\n"
	want := `{ "b":1.50, "model" : "new" ,"nest":{"model":"keep"},"s":"\u00e9 é", "a":[1, 2 ] }` + "\n"
	got, err := ReplaceModel([]byte(in), "new")
	if err != nil || string(got) != want {
		t.Fatalf("got %s err %v", got, err)
	}
	if _, err := ReplaceModel([]byte(`{"model":"a","model":"b"}`), "c"); err == nil {
		t.Fatal("duplicate model keys were accepted")
	}
	for _, bad := range []string{`[]`, `{"model":"a"} x`, `{"model":`, ``} {
		if _, err := ReplaceModel([]byte(bad), "c"); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestEditTop(t *testing.T) {
	cases := []struct {
		in   string
		set  map[string]any
		drop []string
		want string
	}{
		{`{"a":1,"b":2,"c":3}`, nil, []string{"a"}, `{"b":2,"c":3}`},
		{`{"a":1,"b":2,"c":3}`, nil, []string{"b"}, `{"a":1,"c":3}`},
		{`{"a":1,"b":2,"c":3}`, nil, []string{"c"}, `{"a":1,"b":2}`},
		{`{"a":1,"b":2,"c":3}`, nil, []string{"a", "b"}, `{"c":3}`},
		{`{"a":1,"b":2,"c":3}`, nil, []string{"b", "c"}, `{"a":1}`},
		{`{"a":1,"b":2}`, nil, []string{"a", "b"}, `{}`},
		{`{"a":1,"b":2}`, map[string]any{"z": true, "y": "q"}, []string{"a", "b"}, `{"y":"q","z":true}`},
		{`{}`, map[string]any{"z": 1}, nil, `{"z":1}`},
		{`{"a":1,"b":2}`, map[string]any{"b": 9}, []string{"a"}, `{"b":9}`},
	}
	for _, c := range cases {
		got, err := EditTop([]byte(c.in), c.set, c.drop)
		if err != nil || string(got) != c.want {
			t.Errorf("%s drop %v: got %s, want %s (%v)", c.in, c.drop, got, c.want, err)
		}
	}
}

func TestCheckDepth(t *testing.T) {
	deep := strings.Repeat("[", 200) + strings.Repeat("]", 200)
	if CheckDepth([]byte(deep), 128) == nil {
		t.Fatal("200 levels passed a limit of 128")
	}
	if err := CheckDepth([]byte(`{"a":"[[[[\"[["}`), 2); err != nil {
		t.Fatal("brackets inside strings were counted")
	}
}

func TestSSEReader(t *testing.T) {
	in := ": hi\n\nevent: a\r\ndata: one\r\ndata: tw\u00f6\r\n\r\ndata:{\"x\":1}\n\n\n\ndata: last"
	r := NewSSEReader(iotest.OneByteReader(strings.NewReader(in)), 1<<10)
	var got []SSE
	for {
		ev, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ev)
	}
	if len(got) != 4 || !got[0].Comment() || got[1].Event != "a" || string(got[1].Data) != "one\ntwö" ||
		string(got[2].Data) != `{"x":1}` || string(got[3].Data) != "last" {
		t.Fatalf("got %+v", got)
	}
	if string(got[1].Raw) != "event: a\r\ndata: one\r\ndata: tw\u00f6\r\n\r\n" {
		t.Fatalf("raw bytes changed: %q", got[1].Raw)
	}
	r = NewSSEReader(strings.NewReader("data: "+strings.Repeat("x", 100_000)), 50_000)
	if _, err := r.Next(); err != ErrLineTooLong {
		t.Fatalf("got %v", err)
	}
}

// JavaScript agents cut strings in the middle of an emoji, which leaves half of
// a surrogate pair. That must neither fail nor change on the way through.
func TestBrokenTextPassesThrough(t *testing.T) {
	in := `{"model":"a","x":"cut \ud83d here"}`
	got, err := ReplaceModel([]byte(in), "b")
	if err != nil || string(got) != `{"model":"b","x":"cut \ud83d here"}` {
		t.Fatalf("got %s err %v", got, err)
	}
	var v struct {
		X string `json:"x"`
	}
	if err := unmarshal([]byte(in), &v); err != nil || v.X != "cut \ufffd here" {
		t.Fatalf("got %q err %v", v.X, err)
	}
}
