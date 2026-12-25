package obs

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// exporter sends traces to an OpenTelemetry collector, as OTLP over HTTP with
// JSON. Names follow OpenTelemetry's conventions for generative AI.
type exporter struct {
	http    *http.Client
	version string
	gate    chan struct{}
}

func newExporter(version string) *exporter {
	return &exporter{http: &http.Client{Timeout: 10 * time.Second}, version: version, gate: make(chan struct{}, 2)}
}

type obj = map[string]any

func attr(k string, v any) obj {
	switch x := v.(type) {
	case int:
		return obj{"key": k, "value": obj{"intValue": strconv.Itoa(x)}}
	case float64:
		return obj{"key": k, "value": obj{"doubleValue": x}}
	}
	return obj{"key": k, "value": obj{"stringValue": v}}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var traceparent = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)

func nano(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func spans(r *Record) []obj {
	trace, parent := randomHex(16), ""
	if m := traceparent.FindStringSubmatch(r.Trace); m != nil {
		trace, parent = m[1], m[2]
	}
	root := randomHex(8)
	status := obj{}
	if r.Class != "" {
		status = obj{"code": 2, "message": r.Class}
	}
	out := []obj{{
		"traceId": trace, "spanId": root, "parentSpanId": parent, "name": "chat " + r.Model, "kind": 2, "status": status,
		"startTimeUnixNano": nano(r.At), "endTimeUnixNano": nano(r.At.Add(time.Duration(r.DurationMS) * time.Millisecond)),
		"attributes": []obj{
			attr("gen_ai.operation.name", "chat"), attr("gen_ai.request.model", r.Model), attr("gen_ai.conversation.id", r.Session),
			attr("gen_ai.usage.input_tokens", r.Input+r.CacheRead+r.CacheWrite), attr("gen_ai.usage.cache_read.input_tokens", r.CacheRead), attr("gen_ai.usage.output_tokens", r.Output),
			attr("derby2.request.id", r.ID), attr("derby2.agent", r.Agent), attr("derby2.client", r.Client), attr("derby2.cost", r.Cost), attr("derby2.flags", strings.Join(r.Flags, " ")),
		},
	}}
	for _, a := range r.Detail.Attempts {
		status := obj{}
		if a.Class != "" {
			status = obj{"code": 2, "message": string(a.Class)}
		}
		out = append(out, obj{
			"traceId": trace, "spanId": randomHex(8), "parentSpanId": root, "name": "chat " + a.Model, "kind": 3, "status": status,
			"startTimeUnixNano": nano(a.Start), "endTimeUnixNano": nano(a.Start.Add(time.Duration(a.MS) * time.Millisecond)),
			"attributes": []obj{attr("gen_ai.request.model", a.Model), attr("derby2.member", a.Name), attr("http.response.status_code", a.Status), attr("derby2.first_token_ms", int(a.FirstMS))},
		})
	}
	return out
}

// send exports a batch without waiting for it. When the collector is slow,
// batches are skipped.
func (e *exporter) send(endpoint string, batch []*Record) {
	if endpoint == "" || len(batch) == 0 {
		return
	}
	select {
	case e.gate <- struct{}{}:
	default:
		return
	}
	var all []obj
	for _, r := range batch {
		all = append(all, spans(r)...)
	}
	body, err := json.Marshal(obj{"resourceSpans": []obj{{
		"resource":   obj{"attributes": []obj{attr("service.name", "derby2"), attr("service.version", e.version)}},
		"scopeSpans": []obj{{"scope": obj{"name": "derby2"}, "spans": all}},
	}}})
	go func() {
		defer func() { <-e.gate }()
		if err != nil {
			return
		}
		addr := strings.TrimRight(endpoint, "/")
		if !strings.HasSuffix(addr, "/v1/traces") {
			addr += "/v1/traces"
		}
		res, err := e.http.Post(addr, "application/json", bytes.NewReader(body))
		if err != nil {
			slog.Warn("traces could not be exported", "error", err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		res.Body.Close()
		if res.StatusCode >= 300 {
			slog.Warn("the trace collector refused traces", "status", res.StatusCode)
		}
	}()
}
