// Package metrics is a small Prometheus registry: labelled counters and
// gauges and one duration histogram per name, written in the text format.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Labels is a label set.
type Labels map[string]string

func (l Labels) String() string {
	if len(l) == 0 {
		return ""
	}
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%q", k, l[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

var buckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type hist struct {
	counts []float64
	sum    float64
	n      float64
}

// Registry holds the metrics. The zero value is not usable; use New.
type Registry struct {
	mu       sync.Mutex
	counters map[string]map[string]float64
	gauges   map[string]map[string]float64
	hists    map[string]map[string]*hist
	help     map[string]string
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{
		counters: map[string]map[string]float64{},
		gauges:   map[string]map[string]float64{},
		hists:    map[string]map[string]*hist{},
		help:     map[string]string{},
	}
}

// Help sets a metric's HELP text.
func (r *Registry) Help(name, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.help[name] = text
}

// Inc adds one to a counter.
func (r *Registry) Inc(name string, l Labels) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counters[name] == nil {
		r.counters[name] = map[string]float64{}
	}
	r.counters[name][l.String()]++
}

// Set sets a gauge.
func (r *Registry) Set(name string, l Labels, v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gauges[name] == nil {
		r.gauges[name] = map[string]float64{}
	}
	r.gauges[name][l.String()] = v
}

// Observe records a duration in seconds.
func (r *Registry) Observe(name string, l Labels, seconds float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hists[name] == nil {
		r.hists[name] = map[string]*hist{}
	}
	h := r.hists[name][l.String()]
	if h == nil {
		h = &hist{counts: make([]float64, len(buckets))}
		r.hists[name][l.String()] = h
	}
	for i, b := range buckets {
		if seconds <= b {
			h.counts[i]++
		}
	}
	h.sum += seconds
	h.n++
}

// Value returns a counter or gauge value, for tests.
func (r *Registry) Value(name string, l Labels) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.counters[name][l.String()]; ok {
		return v
	}
	return r.gauges[name][l.String()]
}

// Write writes every metric in the Prometheus text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	family := func(kind string, m map[string]map[string]float64) {
		for _, name := range sortedKeys(m) {
			r.header(w, name, kind)
			for _, l := range sortedKeys(m[name]) {
				fmt.Fprintf(w, "%s%s %g\n", name, l, m[name][l])
			}
		}
	}
	family("counter", r.counters)
	family("gauge", r.gauges)
	for _, name := range sortedKeys(r.hists) {
		r.header(w, name, "histogram")
		for _, l := range sortedKeys(r.hists[name]) {
			h := r.hists[name][l]
			inner := strings.TrimSuffix(strings.TrimPrefix(l, "{"), "}")
			sep := ""
			if inner != "" {
				sep = ","
			}
			for i, b := range buckets {
				fmt.Fprintf(w, "%s_bucket{%s%sle=\"%g\"} %g\n", name, inner, sep, b, h.counts[i])
			}
			fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %g\n", name, inner, sep, h.n)
			fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %g\n", name, l, h.sum, name, l, h.n)
		}
	}
}

func (r *Registry) header(w io.Writer, name, kind string) {
	if h := r.help[name]; h != "" {
		fmt.Fprintf(w, "# HELP %s %s\n", name, h)
	}
	fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
}

// Handler serves the registry.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		r.Write(w)
	})
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
