package obs

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
)

// Metrics counts requests in the form Prometheus reads.
type Metrics struct {
	mu       sync.Mutex
	counters map[string]map[string]float64 // name -> labels -> value
	first    map[string]*histogram
}

type histogram struct {
	buckets []int
	count   int
	sum     float64
}

var bounds = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

func newMetrics() *Metrics {
	return &Metrics{counters: map[string]map[string]float64{}, first: map[string]*histogram{}}
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func labels(kv ...string) string {
	var out []string
	for i := 0; i < len(kv); i += 2 {
		out = append(out, kv[i]+`="`+escape.Replace(kv[i+1])+`"`)
	}
	return "{" + strings.Join(out, ",") + "}"
}

func (m *Metrics) inc(name, label string, v float64) {
	if m.counters[name] == nil {
		m.counters[name] = map[string]float64{}
	}
	m.counters[name][label] += v
}

func (m *Metrics) add(r *Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	outcome := r.Class
	if outcome == "" {
		outcome = "ok"
	}
	m.inc("derby2_requests_total", labels("model", r.Model, "api", r.API, "outcome", outcome), 1)
	name := ""
	for _, a := range r.Detail.Attempts {
		result := string(a.Class)
		if result == "" {
			result = "ok"
		}
		name = a.Name
		m.inc("derby2_attempts_total", labels("model", r.Model, "member", a.Name, "outcome", result), 1)
	}
	by := []string{"model", r.Model, "member", name}
	for kind, n := range map[string]int{"input": r.Input, "cache_read": r.CacheRead, "cache_write": r.CacheWrite, "output": r.Output} {
		if n > 0 {
			m.inc("derby2_tokens_total", labels(append(by, "type", kind)...), float64(n))
		}
	}
	if r.Cost > 0 {
		m.inc("derby2_cost_dollars_total", labels(by...), r.Cost)
	}
	if r.FirstMS > 0 {
		l := labels(by...)
		h := m.first[l]
		if h == nil {
			h = &histogram{buckets: make([]int, len(bounds))}
			m.first[l] = h
		}
		s := float64(r.FirstMS) / 1000
		h.count, h.sum = h.count+1, h.sum+s
		for i, b := range bounds {
			if s <= b {
				h.buckets[i]++
			}
		}
	}
}

// finish counts a video that is done, or has failed.
func (m *Metrics) finish(model, member, class string, cost float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if class == "" {
		class = "ok"
	}
	m.inc("derby2_videos_total", labels("model", model, "member", member, "outcome", class), 1)
	if cost > 0 {
		m.inc("derby2_cost_dollars_total", labels("model", model, "member", member), cost)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Gauge is a value measured when metrics are read.
type Gauge struct {
	Name   string
	Labels []string
	Value  float64
}

// Write prints everything counted so far, and the gauges.
func (m *Metrics) Write(w io.Writer, gauges []Gauge) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range keys(m.counters) {
		fmt.Fprintf(w, "# TYPE %s counter\n", name)
		for _, l := range keys(m.counters[name]) {
			fmt.Fprintf(w, "%s%s %g\n", name, l, m.counters[name][l])
		}
	}
	const h = "derby2_first_token_seconds"
	if len(m.first) > 0 {
		fmt.Fprintf(w, "# TYPE %s histogram\n", h)
	}
	for _, l := range keys(m.first) {
		v := m.first[l]
		for i, b := range bounds {
			fmt.Fprintf(w, "%s_bucket%s,le=\"%g\"} %d\n", h, strings.TrimSuffix(l, "}"), b, v.buckets[i])
		}
		fmt.Fprintf(w, "%s_bucket%s,le=\"+Inf\"} %d\n%s_sum%s %g\n%s_count%s %d\n", h, strings.TrimSuffix(l, "}"), v.count, h, l, v.sum, h, l, v.count)
	}
	seen := ""
	for _, g := range gauges {
		if g.Name != seen {
			seen = g.Name
			fmt.Fprintf(w, "# TYPE %s gauge\n", g.Name)
		}
		l := ""
		if len(g.Labels) > 0 {
			l = labels(g.Labels...)
		}
		fmt.Fprintf(w, "%s%s %g\n", g.Name, l, g.Value)
	}
}
