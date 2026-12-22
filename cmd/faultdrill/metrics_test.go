package main

import (
	"errors"
	"strings"
	"testing"
)

const metricsBefore = `# HELP gostream_http_requests_total HTTP 请求数。
# TYPE gostream_http_requests_total counter
gostream_http_requests_total{method="GET",route="/feed",status="200"} 100
gostream_http_requests_total{method="GET",route="/feed",status="500"} 1
gostream_http_requests_total{method="POST",route="/login",status="200"} 6
# TYPE gostream_http_requests_in_flight gauge
gostream_http_requests_in_flight 2
# TYPE gostream_feed_timeline_reads_total counter
gostream_feed_timeline_reads_total{result="error"} 0
gostream_feed_timeline_reads_total{result="fallback"} 0
gostream_feed_timeline_reads_total{result="hit"} 90
gostream_feed_timeline_reads_total{result="rebuilt"} 1
# TYPE gostream_http_request_duration_seconds histogram
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="0.005"} 100
gostream_http_request_duration_seconds_bucket{method="GET",route="/feed",le="+Inf"} 101
gostream_http_request_duration_seconds_sum{method="GET",route="/feed"} 0.3
gostream_http_request_duration_seconds_count{method="GET",route="/feed"} 101
`

const metricsAfter = `# TYPE gostream_http_requests_total counter
gostream_http_requests_total{method="GET",route="/feed",status="200"} 400
gostream_http_requests_total{method="GET",route="/feed",status="500"} 4
gostream_http_requests_total{method="POST",route="/login",status="200"} 6
gostream_http_requests_total{method="POST",route="/login",status="503"} 1
gostream_http_requests_total{method="POST",route="/uploads/sessions",status="503"} 1
# TYPE gostream_feed_timeline_reads_total counter
gostream_feed_timeline_reads_total{result="error"} 250
gostream_feed_timeline_reads_total{result="fallback"} 0
gostream_feed_timeline_reads_total{result="hit"} 140
gostream_feed_timeline_reads_total{result="rebuilt"} 2
`

func mustSnapshot(t *testing.T, text string) snapshot {
	t.Helper()
	families, err := parseMetrics(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return snapshot{families: families}
}

func TestSnapshotValueMatchesLabels(t *testing.T) {
	s := mustSnapshot(t, metricsBefore)
	cases := []struct {
		name  string
		match []string
		want  float64
	}{
		{metricRequests, nil, 107},
		{metricRequests, []string{"route", "/feed"}, 101},
		{metricRequests, []string{"route", "/feed", "status", "500"}, 1},
		{metricRequests, []string{"route", "/nothing"}, 0},
		{metricInFlight, nil, 2},
		{metricTimelineReads, []string{"result", "hit"}, 90},
		{"gostream_http_request_duration_seconds", nil, 0}, // histograms have no single value
		{"no_such_metric", nil, 0},
	}
	for _, c := range cases {
		if got := s.value(c.name, c.match...); got != c.want {
			t.Errorf("value(%s, %v) = %v, want %v", c.name, c.match, got, c.want)
		}
	}
}

func TestBreakerMetrics(t *testing.T) {
	before := mustSnapshot(t, breakerMetrics("closed")+`# TYPE gostream_redis_breaker_rejected_total counter
gostream_redis_breaker_rejected_total 10
# TYPE gostream_redis_breaker_transitions_total counter
gostream_redis_breaker_transitions_total{to="closed"} 1
gostream_redis_breaker_transitions_total{to="half_open"} 1
gostream_redis_breaker_transitions_total{to="open"} 1
`)
	after := mustSnapshot(t, breakerMetrics("open")+`# TYPE gostream_redis_breaker_rejected_total counter
gostream_redis_breaker_rejected_total 250
# TYPE gostream_redis_breaker_transitions_total counter
gostream_redis_breaker_transitions_total{to="closed"} 1
gostream_redis_breaker_transitions_total{to="half_open"} 6
gostream_redis_breaker_transitions_total{to="open"} 7
`)
	if breakerState(before) != "closed" || breakerState(after) != "open" || !hasBreaker(after) {
		t.Fatalf("states %q, %q", breakerState(before), breakerState(after))
	}
	if got, want := breakerChanges(before, after), "打开 6 次、半开 5 次、关闭 0 次，拒绝 240 次调用"; got != want {
		t.Errorf("breakerChanges = %q, want %q", got, want)
	}
	old := mustSnapshot(t, metricsBefore)
	if hasBreaker(old) || breakerState(old) != "" {
		t.Error("an API without a breaker has no breaker state")
	}
	if got := breakerChanges(old, old); got != "API 没有熔断的指标" {
		t.Errorf("without a breaker: %q", got)
	}
	if got := breakerChanges(snapshot{err: errors.New("refused")}, after); got != "没读到指标" {
		t.Errorf("failed read: %q", got)
	}
}

func TestDeltasBetweenSnapshots(t *testing.T) {
	a, b := mustSnapshot(t, metricsBefore), mustSnapshot(t, metricsAfter)
	if got, want := timelineReads(a, b), "hit 50、rebuilt 1、fallback 0、error 250"; got != want {
		t.Errorf("timelineReads = %q, want %q", got, want)
	}
	if got, want := serverErrors(a, b), "GET /feed 500×3、POST /login 503×1、POST /uploads/sessions 503×1"; got != want {
		t.Errorf("serverErrors = %q, want %q", got, want)
	}
	if got := serverErrors(a, a); got != "没有" {
		t.Errorf("no change: %q", got)
	}
	failed := snapshot{err: errors.New("connection refused")}
	if got := timelineReads(a, failed); got != "没读到指标" {
		t.Errorf("failed read: %q", got)
	}
	if got := serverErrors(failed, b); got != "没读到指标" {
		t.Errorf("failed read: %q", got)
	}
	if got := failed.value(metricRequests); got != 0 {
		t.Errorf("failed snapshot value = %v", got)
	}
}

func TestLikePaths(t *testing.T) {
	a := mustSnapshot(t, "# TYPE gostream_likes_accepted_total counter\n"+
		"gostream_likes_accepted_total{path=\"direct\"} 1\ngostream_likes_accepted_total{path=\"queue\"} 10\n")
	b := mustSnapshot(t, "# TYPE gostream_likes_accepted_total counter\n"+
		"gostream_likes_accepted_total{path=\"direct\"} 4\ngostream_likes_accepted_total{path=\"queue\"} 12\n")
	if queued, direct := likePaths(a, b); queued != 2 || direct != 3 {
		t.Errorf("likePaths = %v queued, %v direct", queued, direct)
	}
	if got := likePathsState(a, b); got != "存进 RabbitMQ 2 个，直接写 MySQL 3 个" {
		t.Errorf("likePathsState = %q", got)
	}
	if got := likePathsState(a, snapshot{err: errors.New("no answer")}); got != "没读到指标" {
		t.Errorf("likePathsState without metrics = %q", got)
	}
}
