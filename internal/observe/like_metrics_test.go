package observe

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Both paths exist from the start, at 0, so "never written directly" is not confused with "not reported".
func TestLikeMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewLikeMetrics(registry)
	count := func(want map[string]float64) {
		t.Helper()
		for path, value := range want {
			got, ok := find(t, registry, "gostream_likes_accepted_total", "path", path)
			if !ok || got.value != value {
				t.Fatalf("path %q: want %v, got %v (series found: %v)", path, value, got.value, ok)
			}
		}
		if n := len(gather(t, registry, "gostream_likes_accepted_total")); n != len(want) {
			t.Fatalf("want %d series, got %d", len(want), n)
		}
	}
	count(map[string]float64{"queue": 0, "direct": 0})
	for _, path := range []string{"queue", "direct", "queue"} {
		metrics.Accepted(path)
	}
	count(map[string]float64{"queue": 2, "direct": 1})
	if problems, err := testutil.GatherAndLint(registry); err != nil || len(problems) != 0 {
		t.Fatalf("names and help texts must pass promlint: %v %v", problems, err)
	}
}
