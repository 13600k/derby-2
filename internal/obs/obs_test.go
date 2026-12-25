package obs

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/store"
)

func setup(t *testing.T) (*Recorder, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return NewRecorder(st, "test"), st, dir
}

func sample(id string) *Record {
	return &Record{ID: id, At: time.Now(), KeyID: "k", Model: "coder", API: "messages", Session: "s1", Agent: id, Client: "claude-cli", Member: "m-b", Status: 200, Stop: "end",
		DurationMS: 1200, FirstMS: 300, Input: 100, CacheRead: 900, Output: 50, Cost: 0.01, Tries: 2, Flags: []string{"loop"},
		Detail: Detail{Attempts: []route.Attempt{{Member: "m-a", Name: `A "quoted"`, Model: "x", Start: time.Now(), Class: dialect.RateLimit, Status: 429}, {Member: "m-b", Name: "B", Model: "y", Start: time.Now(), Status: 200}}}}
}

func TestRecordsAreKept(t *testing.T) {
	r, _, dir := setup(t)
	ctx, stop := context.WithCancel(t.Context())
	go r.Run(ctx)
	a, b := sample("r1"), sample("r2")
	b.Prompt = []byte("my private prompt")
	b.At = b.At.Add(time.Millisecond)
	r.Record(a)
	r.Record(b)
	stop() // what is queued must still be written
	r.Wait()

	l, err := r.List(Filter{Session: "s1"})
	if err != nil || len(l) != 2 || l[0].ID != "r2" || l[0].Detail.Attempts[0].Class != dialect.RateLimit || l[0].Flags[0] != "loop" {
		t.Fatalf("%v %+v", err, l)
	}
	if l, _ := r.List(Filter{Model: "other"}); len(l) != 0 {
		t.Fatal("the filter does nothing")
	}
	if p, err := r.Prompt("r2"); err != nil || string(p) != "my private prompt" {
		t.Fatalf("%q %v", p, err)
	}
	if p, _ := r.Prompt("r1"); p != nil {
		t.Fatal("a prompt was kept without being asked to")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		if raw, _ := os.ReadFile(f); bytes.Contains(raw, []byte("private prompt")) {
			t.Fatalf("the prompt is readable in %s", f)
		}
	}
	s, err := r.Sessions(10)
	if err != nil || len(s) != 1 || s[0].Requests != 2 || s[0].Agents != 2 || s[0].Moved != 2 || s[0].Input != 2000 {
		t.Fatalf("%v %+v", err, s)
	}
	sum, err := r.Summary(time.Hour, 5*time.Minute)
	total := 0
	for _, b := range sum {
		total += b.Requests
	}
	if err != nil || total != 2 || len(sum) < 12 {
		t.Fatalf("%v %d in %d steps", err, total, len(sum))
	}
	if u, err := r.Use(); err != nil || u["k"].Tokens != 2100 {
		t.Fatalf("%v %+v", err, u)
	}
}

// TestALogEntryThatIsCompletedLater is about videos, which take longer than the
// request for them.
func TestALogEntryThatIsCompletedLater(t *testing.T) {
	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer srv.Close()
	r, st, _ := setup(t)
	if err := st.Update("test", "x", "", func(e *store.Edit) error { e.Settings.OTLPEndpoint = srv.URL; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	go r.Run(ctx)
	a := sample("film")
	a.Stop, a.Cost, a.Model = Running, 0, "movies"
	r.Record(a)
	for l := []*Record(nil); len(l) == 0; time.Sleep(10 * time.Millisecond) {
		l, _ = r.List(Filter{})
	}
	r.Finish("film", "movies", "B", "", 0.4, func(x *Record) { x.Stop, x.Cost, x.DurationMS = "", 0.4, 90_000 })
	r.Finish("long-gone", "movies", "B", "server_error", 0, func(x *Record) { t.Error("there is nothing to change") })
	stop()
	r.Wait()
	if l, err := r.List(Filter{}); err != nil || len(l) != 1 || l[0].Cost != 0.4 || l[0].Stop != "" || l[0].DurationMS != 90_000 || len(l[0].Detail.Attempts) != 2 {
		t.Errorf("%v %+v", err, l)
	}
	if u, _ := r.Use(); u["k"].Cost != 0.4 {
		t.Errorf("a restart would forget what the key has spent: %+v", u)
	}
	var b bytes.Buffer
	r.Metrics.Write(&b, nil)
	for _, want := range []string{`derby2_videos_total{model="movies",member="B",outcome="ok"} 1`, `derby2_videos_total{model="movies",member="B",outcome="server_error"} 1`, `derby2_cost_dollars_total{model="movies",member="B"} 0.4`, `derby2_requests_total{model="movies",api="messages",outcome="ok"} 1`} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %s in\n%s", want, b.String())
		}
	}
	select {
	case sent := <-got:
		if !strings.Contains(sent, "0.4") {
			t.Errorf("exported before it was complete: %s", sent)
		}
	case <-time.After(3 * time.Second):
		t.Error("it was never exported")
	}
}

func TestABrokenDatabaseNeverBlocks(t *testing.T) {
	r, st, _ := setup(t)
	st.Close()
	ctx, stop := context.WithCancel(t.Context())
	go r.Run(ctx)
	start := time.Now()
	for range 10_000 {
		r.Record(sample("x"))
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("recording took %v", d)
	}
	stop()
	r.Wait()
	if r.Dropped() != 10_000 {
		t.Fatalf("%d of 10000 lost records were counted", r.Dropped())
	}
}

func TestMetrics(t *testing.T) {
	r, _, _ := setup(t)
	r.Record(sample("a"))
	var b bytes.Buffer
	r.Metrics.Write(&b, []Gauge{{"derby2_member_ready", []string{"member", "B"}, 1}})
	for _, want := range []string{
		`derby2_requests_total{model="coder",api="messages",outcome="ok"} 1`, `derby2_attempts_total{model="coder",member="A \"quoted\"",outcome="rate_limit"} 1`,
		`derby2_tokens_total{model="coder",member="B",type="cache_read"} 900`, `derby2_first_token_seconds_bucket{model="coder",member="B",le="0.5"} 1`, `derby2_first_token_seconds_bucket{model="coder",member="B",le="0.25"} 0`,
		`derby2_member_ready{member="B"} 1`,
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %s in\n%s", want, b.String())
		}
	}
}

func TestTraces(t *testing.T) {
	got := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/traces" {
			got <- b
		}
	}))
	defer srv.Close()
	rec := sample("a")
	rec.Trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	newExporter("test").send(srv.URL, []*Record{rec})
	var v struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct{ TraceID, SpanID, ParentSpanID, Name string }
			}
		}
	}
	select {
	case b := <-got:
		if err := json.Unmarshal(b, &v, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was sent")
	}
	s := v.ResourceSpans[0].ScopeSpans[0].Spans
	if len(s) != 3 || s[0].TraceID != "0af7651916cd43dd8448eb211c80319c" || s[0].ParentSpanID != "b7ad6b7169203331" || s[1].ParentSpanID != s[0].SpanID {
		t.Fatalf("%+v", s)
	}
}
