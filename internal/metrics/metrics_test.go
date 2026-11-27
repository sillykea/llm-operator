package metrics

import (
	"strings"
	"testing"
)

func TestWrite(t *testing.T) {
	r := New()
	r.Help("x_total", "Things.")
	r.Inc("x_total", Labels{"b": "2", "a": `q"uote`})
	r.Inc("x_total", Labels{"b": "2", "a": `q"uote`})
	r.Set("g", nil, 3)
	r.Observe("d_seconds", nil, 0.2)
	r.Observe("d_seconds", Labels{"k": "v"}, 20)
	var b strings.Builder
	r.Write(&b)
	out := b.String()
	for _, want := range []string{
		"# HELP x_total Things.",
		"# TYPE x_total counter",
		`x_total{a="q\"uote",b="2"} 2`,
		"g 3",
		`d_seconds_bucket{le="0.25"} 1`,
		`d_seconds_bucket{le="0.1"} 0`,
		`d_seconds_bucket{k="v",le="+Inf"} 1`,
		`d_seconds_count{k="v"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if r.Value("x_total", Labels{"a": `q"uote`, "b": "2"}) != 2 || r.Value("g", nil) != 3 {
		t.Error("Value")
	}
}
