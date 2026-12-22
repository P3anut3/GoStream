package observe

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"gostream/internal/feed"
)

// TestInboxMetrics: every value the feed package may pass exists from the start, at 0, and nothing else does;
// a page and a build count where they belong.
func TestInboxMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	m := NewInboxMetrics(registry)
	for _, counter := range []struct {
		name, label string
		values      []string
		count       func(string)
	}{
		{"gostream_feed_following_pages_total", "source", []string{feed.SourceInbox, feed.SourceLight, feed.SourceMissing,
			feed.SourceBeyond, feed.SourceStale, feed.SourceError}, m.Page},
		{"gostream_feed_inbox_builds_total", "result", []string{feed.BuildOK, feed.BuildLight, feed.BuildLost, feed.BuildError}, m.Build},
	} {
		check := func(want func(i int) float64) {
			t.Helper()
			for i, value := range counter.values {
				got, ok := find(t, registry, counter.name, counter.label, value)
				if !ok || got.value != want(i) {
					t.Errorf("%s{%s=%q}: want %v, got %v (series found: %v)", counter.name, counter.label, value, want(i), got.value, ok)
				}
			}
			if n := len(gather(t, registry, counter.name)); n != len(counter.values) {
				t.Errorf("%s must have exactly %d series, got %d", counter.name, len(counter.values), n)
			}
		}
		check(func(int) float64 { return 0 })
		for i, value := range counter.values {
			for range i + 1 {
				counter.count(value)
			}
		}
		check(func(i int) float64 { return float64(i + 1) })
	}
	if problems, err := testutil.GatherAndLint(registry); err != nil || len(problems) != 0 {
		t.Errorf("names and help texts must pass promlint: %v %v", problems, err)
	}
}
