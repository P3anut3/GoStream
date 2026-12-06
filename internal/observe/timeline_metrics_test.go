package observe

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func checkCounts(t *testing.T, g prometheus.Gatherer, name string, want map[string]float64) {
	t.Helper()
	for result, value := range want {
		got, ok := find(t, g, name, "result", result)
		if !ok || got.value != value {
			t.Fatalf("%s{result=%q}: want %v, got %v (series found: %v)", name, result, value, got.value, ok)
		}
	}
	if n := len(gather(t, g, name)); n != len(want) {
		t.Fatalf("%s must have exactly %d series, got %d", name, len(want), n)
	}
}

// Every result exists from the start, at 0: "never happened" is not confused with "not reported".
func TestTimelineMetricsStartAtZero(t *testing.T) {
	registry := prometheus.NewRegistry()
	NewTimelineMetrics(registry)
	checkCounts(t, registry, "gostream_feed_timeline_reads_total", map[string]float64{"hit": 0, "rebuilt": 0, "fallback": 0, "error": 0})
	checkCounts(t, registry, "gostream_feed_timeline_rebuilds_total", map[string]float64{"ok": 0, "error": 0})
}

func TestTimelineMetricsCountReadsAndRebuilds(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewTimelineMetrics(registry)
	for _, result := range []string{"hit", "hit", "rebuilt", "fallback", "hit", "error"} {
		metrics.Read(result)
	}
	metrics.Rebuild(nil)
	metrics.Rebuild(errors.New("redis down"))
	metrics.Rebuild(nil)
	checkCounts(t, registry, "gostream_feed_timeline_reads_total", map[string]float64{"hit": 3, "rebuilt": 1, "fallback": 1, "error": 1})
	checkCounts(t, registry, "gostream_feed_timeline_rebuilds_total", map[string]float64{"ok": 2, "error": 1})
}

func TestTimelineMetricsFollowTheNamingConventions(t *testing.T) {
	registry := prometheus.NewRegistry()
	NewTimelineMetrics(registry)
	if problems, err := testutil.GatherAndLint(registry); err != nil || len(problems) != 0 {
		t.Fatalf("names and help texts must pass promlint: %v %v", problems, err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registering the timeline metrics twice in one registry is a wiring mistake and must panic")
		}
	}()
	NewTimelineMetrics(registry)
}
