package caps

import (
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
)

func TestEveryTypeIsComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, x := range Types {
		if x.Name == "" || len(x.APIs) == 0 || len(x.Fields) == 0 {
			t.Errorf("%q is incomplete: %+v", x.ID, x)
		}
		for _, k := range x.Fields {
			if Lookup(k) == nil {
				t.Errorf("%q lists %q, which is no field", x.ID, k)
			}
			seen[k] = true
		}
		if InfoOf(x.ID).Name != x.Name {
			t.Errorf("%q is not found", x.ID)
		}
	}
	for _, f := range Fields {
		if !seen[f.Key] {
			t.Errorf("no type uses the field %q", f.Key)
		}
	}
	if Types[0].ID != Language || Language != "" {
		t.Error("a config without a type has to stay a language model")
	}
}

func TestListsWithoutFixedOptions(t *testing.T) {
	s := Set{}
	if !s.Put("voices", []any{"nova", "alloy", "nova", ""}, Reported) {
		t.Fatal("not stored")
	}
	if l, _ := s.List("voices"); !slices.Equal(l, []string{"alloy", "nova"}) {
		t.Fatalf("got %v", l)
	}
	a, b := Set{}, Set{}
	a.Put("voices", []string{"alloy", "echo", "nova"}, Reported)
	b.Put("voices", []string{"nova", "alloy"}, Reported)
	m := MergeAs(Speech, []Named{{"a", a}, {"b", b}}, false)
	if !slices.Equal(m.List("voices"), []string{"alloy", "nova"}) || !slices.Equal(m.LimitedBy["voices"], []string{"b"}) {
		t.Fatalf("got %+v", m)
	}
}

func TestMergeUsesTheFieldsOfTheType(t *testing.T) {
	a := Set{}
	a.Put("dimensions", 384, Tested)
	a.Put("tools", true, Catalog)
	m := MergeAs(Embedding, []Named{{"a", a}}, false)
	if m.Int("dimensions") != 384 || m.Values["tools"] != nil || m.Unknown["tools"] != nil || m.Unknown["max_batch"] == nil {
		t.Fatalf("got %+v", m)
	}
}

func TestListingSaysWhatAModelIsFor(t *testing.T) {
	a := Set{}
	a.Put("dimensions", 384, Tested)
	e := Entry{ID: "embed", Type: Embedding, Merged: MergeAs(Embedding, []Named{{"a", a}}, false)}
	var v struct {
		Derby map[string]any `json:"derby2"`
	}
	if err := json.Unmarshal(One(e), &v); err != nil {
		t.Fatal(err)
	}
	if v.Derby["type"] != "embedding" || v.Derby["dimensions"] != 384.0 {
		t.Fatalf("got %v", v.Derby)
	}
	if apis, _ := v.Derby["apis"].([]any); len(apis) != 1 || apis[0] != "embeddings" {
		t.Fatalf("got %v", v.Derby["apis"])
	}
	if _, there := v.Derby["tools"]; there {
		t.Error("an embedding model says something about tools")
	}
	if err := json.Unmarshal(One(Entry{ID: "chat"}), &v); err != nil || v.Derby["type"] != "language" {
		t.Fatalf("got %v, %v", v.Derby["type"], err)
	}
	if got := string(CodexCatalog([]Entry{{ID: "chat"}, {ID: "embed", Type: Embedding}})); strings.Contains(got, "embed") || !strings.Contains(got, "chat") {
		t.Errorf("Codex is told about models it can't use: %s", got)
	}
}

func TestServicesOfRealtimeAndVideo(t *testing.T) {
	for s, want := range map[Service]string{Embeddings: "POST /v1/embeddings", Realtime: "GET /v1/realtime", Videos: "POST /v1/videos", VideoEdits: "POST /v1/videos/edits", VideoExtensions: "POST /v1/videos/extensions"} {
		if got := s.Method() + " " + s.Path(); got != want {
			t.Errorf("%s is at %s, want %s", s, got, want)
		}
	}
	if !RealtimeVoice.Offers(Realtime) || !Video.Offers(VideoExtensions) || Video.Offers(Realtime) || Speech.Offers(Realtime) {
		t.Error("a type offers the wrong services")
	}
	if slices.Contains(Relayed, Realtime) || slices.Contains(Relayed, Videos) || len(Services) != len(Relayed)+4 {
		t.Error("only requests with one reply can be relayed")
	}
	a, b := Set{}, Set{}
	a.Put("live_audio_formats", []string{"pcm", "opus", "pcmu"}, Catalog)
	b.Put("live_audio_formats", []string{"pcm"}, Catalog)
	a.Put("turn_detection", true, Catalog)
	b.Put("turn_detection", false, Catalog)
	m := MergeAs(RealtimeVoice, []Named{{"a", a}, {"b", b}}, false)
	if m.Bool("turn_detection") || !slices.Equal(m.List("live_audio_formats"), []string{"pcm"}) {
		t.Errorf("got %+v", m.Values)
	}
}
