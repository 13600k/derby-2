package fakellm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/13600k/derby-2/internal/dialect"
)

// TestEveryFormatDecodes checks the hand-written streams against the router's
// decoders, which were built from the providers' documentation.
func TestEveryFormatDecodes(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "one"}))
	defer srv.Close()
	for f, path := range map[dialect.Format]string{dialect.Chat: "/v1/chat/completions", dialect.Responses: "/v1/responses", dialect.Messages: "/v1/messages", dialect.Gemini: "/v1beta/models/MODEL:streamGenerateContent"} {
		for mode, want := range map[string]struct {
			text string
			stop dialect.StopReason
		}{OK: {"Hello from one", dialect.StopEnd}, Tool: {"", dialect.StopTool}, RefuseTool: {"", dialect.StopRefusal}, Think: {"Hello from one", dialect.StopEnd}, Cut: {}} {
			res, err := http.Post(srv.URL+strings.Replace(path, "MODEL", mode, 1), "application/json", strings.NewReader(`{"model":"`+mode+`","stream":true}`))
			if err != nil {
				t.Fatal(err)
			}
			d, c := dialect.For(f).NewDecoder(), &dialect.Collector{}
			r := dialect.NewSSEReader(res.Body, 1<<20)
			var readErr error
			for {
				var s dialect.SSE
				if s, readErr = r.Next(); readErr != nil {
					break
				}
				evs, err := d.Decode(s)
				if err != nil {
					t.Fatalf("%s %s: %v", f, mode, err)
				}
				for _, e := range evs {
					c.Add(e)
				}
			}
			res.Body.Close()
			if mode == Cut {
				if readErr == io.EOF || c.Done {
					t.Errorf("%s: the cut stream looked complete", f)
				}
				continue
			}
			for _, e := range d.End() {
				c.Add(e)
			}
			got := c.Finish()
			if !c.Done || got.Stop.Reason != want.stop || dialect.PlainText(got.Blocks) != want.text || got.Usage.Output != 7 {
				t.Errorf("%s %s: %+v", f, mode, got)
			}
		}
	}
}
