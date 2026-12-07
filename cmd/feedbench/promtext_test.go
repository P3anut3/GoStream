package main

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// The buckets are deliberately out of order: the parser must not rely on it.
const scrapedMetrics = `# HELP gostream_http_request_duration_seconds HTTP 请求耗时（秒）。
# TYPE gostream_http_request_duration_seconds histogram
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="+Inf"} 20
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="0.001"} 4
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="0.0025"} 10
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="0.005"} 18
gostream_http_request_duration_seconds_sum{method="GET",route="/feed"} 0.06
gostream_http_request_duration_seconds_count{method="GET",route="/feed"} 20
gostream_http_request_duration_seconds_bucket{method="GET",route="/videos",le="+Inf"} 7
gostream_feed_timeline_reads_total{result="hit"} 15
gostream_feed_timeline_reads_total{result="rebuilt"} 5
odd_total{path="a\"b\\c\nd",x="1"} 3 1700000000000
go_goroutines 17
`

func parse(t *testing.T, text string) []promSample {
	t.Helper()
	samples, err := parsePromText(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return samples
}

func TestParsePromText(t *testing.T) {
	samples := parse(t, scrapedMetrics)
	if len(samples) != 11 {
		t.Fatalf("expected the 11 sample lines and no comments, got %d", len(samples))
	}
	odd, goroutines := samples[9], samples[10]
	if odd.name != "odd_total" || odd.labels["path"] != "a\"b\\c\nd" || odd.labels["x"] != "1" || odd.value != 3 {
		t.Fatalf("escaped label values and a timestamp: %+v", odd)
	}
	if goroutines.name != "go_goroutines" || len(goroutines.labels) != 0 || goroutines.value != 17 {
		t.Fatalf("a sample without labels: %+v", goroutines)
	}
	if !math.IsInf(must(t, samples[0].labels["le"]), 1) {
		t.Fatalf("+Inf must parse: %+v", samples[0])
	}
}

func must(t *testing.T, value string) float64 {
	t.Helper()
	s, err := parsePromLine("x " + value)
	if err != nil {
		t.Fatal(err)
	}
	return s.value
}

func TestParsePromTextRejectsBrokenLines(t *testing.T) {
	for _, line := range []string{`metric{a="1" 2`, `metric{a=1} 2`, `metric{a="1"}`, `metric`, `{a="1"} 2`, `metric{a="1"} many`, `metric{a="x`} {
		if _, err := parsePromText(strings.NewReader(line + "\n")); err == nil {
			t.Fatalf("%q must be rejected", line)
		}
	}
}

func TestHistogramSinceAndQuantile(t *testing.T) {
	route := map[string]string{"method": "GET", "route": "/feed"}
	before := findHistogram(parse(t, scrapedMetrics), durationMetric, route)
	if !slices.Equal(before.bounds, []float64{0.001, 0.0025, 0.005, math.Inf(1)}) || !slices.Equal(before.counts, []float64{4, 10, 18, 20}) || before.sum != 0.06 {
		t.Fatalf("only the /feed buckets, sorted by bound: %+v", before)
	}
	after := findHistogram(parse(t, strings.NewReplacer(
		`le="+Inf"} 20`, `le="+Inf"} 60`, `le="0.001"} 4`, `le="0.001"} 14`,
		`le="0.0025"} 10`, `le="0.0025"} 30`, `le="0.005"} 18`, `le="0.005"} 58`, `} 0.06`, `} 0.2`,
	).Replace(scrapedMetrics)), durationMetric, route)
	round := after.since(before)
	if !slices.Equal(round.counts, []float64{10, 20, 40, 40}) || round.total() != 40 || math.Abs(round.sum-0.14) > 1e-9 {
		t.Fatalf("the round made 40 observations: %+v", round)
	}
	for _, tc := range []struct{ q, want float64 }{
		{0.25, 0.001},   // the 10th observation is the last of the first bucket
		{0.5, 0.0025},   // the 20th is the last of the second
		{0.99, 0.00495}, // the 39.6th lies 19.6/20 of the way through the third
	} {
		if got := round.quantile(tc.q); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("quantile %v: want %v, got %v", tc.q, tc.want, got)
		}
	}
	// In the +Inf bucket the estimate is the highest finite bound, as in histogram_quantile.
	slow := histogram{bounds: before.bounds, counts: []float64{1, 1, 1, 10}}
	if got := slow.quantile(0.9); got != 0.005 {
		t.Fatalf("an observation above every bound: want 0.005, got %v", got)
	}
	if !math.IsNaN((histogram{}).quantile(0.5)) || (histogram{}).total() != 0 {
		t.Fatal("no observations, no estimate")
	}
	// A histogram that did not exist before the round counts as empty.
	if got := after.since(histogram{}); !slices.Equal(got.counts, after.counts) {
		t.Fatalf("since an empty histogram: %+v", got)
	}
}

func TestMetricSumAddsEverySeries(t *testing.T) {
	samples := parse(t, "go_sql_wait_count_total{db_name=\"a\"} 3\ngo_sql_wait_count_total{db_name=\"b\"} 4\ngo_sql_idle_connections{db_name=\"a\"} 9\n")
	if sum, ok := metricSum(samples, "go_sql_wait_count_total"); !ok || sum != 7 {
		t.Fatalf("3 + 4: %v %v", sum, ok)
	}
	if sum, ok := metricSum(samples, "go_sql_max_open_connections"); ok || sum != 0 {
		t.Fatalf("a metric that is not there: %v %v", sum, ok)
	}
}

func TestCounterValuesAndSubtract(t *testing.T) {
	before := counterValues(parse(t, scrapedMetrics), readsMetric, "result")
	if before["hit"] != 15 || before["rebuilt"] != 5 || len(before) != 2 {
		t.Fatalf("reads by result: %v", before)
	}
	after := map[string]float64{"hit": 40, "rebuilt": 5, "error": 1}
	if got := subtract(after, before); got["hit"] != 25 || got["rebuilt"] != 0 || got["error"] != 1 {
		t.Fatalf("after minus before, a new result counting from 0: %v", got)
	}
}
