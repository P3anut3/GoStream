package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// metricsClient reads the API's /metrics on its debug port.
type metricsClient struct {
	url    string
	client *http.Client
}

// snapshot is the API's metrics at one moment. A failed read keeps its error, and every value of it
// reads as 0.
type snapshot struct {
	at       time.Time
	families map[string]*dto.MetricFamily
	err      error
}

func (m *metricsClient) scrape(ctx context.Context) snapshot {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := snapshot{at: time.Now()}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		s.err = err
		return s
	}
	response, err := m.client.Do(request)
	if err != nil {
		s.err = err
		return s
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		s.err = fmt.Errorf("GET %s: status %d", m.url, response.StatusCode)
		return s
	}
	s.families, s.err = parseMetrics(response.Body)
	return s
}

// parseMetrics reads the Prometheus text format with the parser of the Prometheus libraries.
func parseMetrics(r io.Reader) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(r)
}

// series is one time series of a metric family: its labels and its value.
type series struct {
	labels map[string]string
	value  float64
}

// series lists the series of name. Counters, gauges and untyped values have a value; histograms and
// summaries are left out.
func (s snapshot) series(name string) []series {
	family := s.families[name]
	if family == nil {
		return nil
	}
	var list []series
	for _, metric := range family.GetMetric() {
		var value float64
		switch {
		case metric.Counter != nil:
			value = metric.GetCounter().GetValue()
		case metric.Gauge != nil:
			value = metric.GetGauge().GetValue()
		case metric.Untyped != nil:
			value = metric.GetUntyped().GetValue()
		default:
			continue
		}
		labels := make(map[string]string, len(metric.GetLabel()))
		for _, pair := range metric.GetLabel() {
			labels[pair.GetName()] = pair.GetValue()
		}
		list = append(list, series{labels: labels, value: value})
	}
	return list
}

// value sums the series of name whose labels include every name-value pair of match.
func (s snapshot) value(name string, match ...string) float64 {
	total := 0.0
	for _, one := range s.series(name) {
		if hasLabels(one.labels, match) {
			total += one.value
		}
	}
	return total
}

func hasLabels(labels map[string]string, match []string) bool {
	for i := 0; i+1 < len(match); i += 2 {
		if labels[match[i]] != match[i+1] {
			return false
		}
	}
	return true
}

const (
	metricRequests           = "gostream_http_requests_total"
	metricInFlight           = "gostream_http_requests_in_flight"
	metricTimelineReads      = "gostream_feed_timeline_reads_total"
	metricGoroutines         = "go_goroutines"
	metricBreakerState       = "gostream_redis_breaker_state"
	metricBreakerRejected    = "gostream_redis_breaker_rejected_total"
	metricBreakerTransitions = "gostream_redis_breaker_transitions_total"
	metricLikesAccepted      = "gostream_likes_accepted_total"
	metricLikeQueue          = "gostream_like_queue_connected"
	metricFollowingPages     = "gostream_feed_following_pages_total"
)

// likePaths says how many likes the API accepted between two snapshots, by the way they took.
func likePaths(a, b snapshot) (queued, direct float64) {
	return b.value(metricLikesAccepted, "path", "queue") - a.value(metricLikesAccepted, "path", "queue"),
		b.value(metricLikesAccepted, "path", "direct") - a.value(metricLikesAccepted, "path", "direct")
}

func likePathsState(a, b snapshot) string {
	if a.err != nil || b.err != nil {
		return "没读到指标"
	}
	queued, direct := likePaths(a, b)
	return fmt.Sprintf("存进 RabbitMQ %.0f 个，直接写 MySQL %.0f 个", queued, direct)
}

// breakerState says which state the API's Redis breaker is in ("closed", "open" or "half_open"), or
// "" when the snapshot has none.
func breakerState(s snapshot) string {
	for _, one := range s.series(metricBreakerState) {
		if one.value == 1 {
			return one.labels["state"]
		}
	}
	return ""
}

// hasBreaker says whether the API exports its Redis breaker; images from before it do not.
func hasBreaker(s snapshot) bool {
	return len(s.series(metricBreakerState)) > 0
}

// breakerChanges says how often the API's Redis breaker opened, went half open and closed between two
// snapshots, and how many calls it rejected.
func breakerChanges(a, b snapshot) string {
	if a.err != nil || b.err != nil {
		return "没读到指标"
	}
	if !hasBreaker(b) {
		return "API 没有熔断的指标"
	}
	delta := func(name string, match ...string) float64 { return b.value(name, match...) - a.value(name, match...) }
	return fmt.Sprintf("打开 %.0f 次、半开 %.0f 次、关闭 %.0f 次，拒绝 %.0f 次调用",
		delta(metricBreakerTransitions, "to", "open"), delta(metricBreakerTransitions, "to", "half_open"),
		delta(metricBreakerTransitions, "to", "closed"), delta(metricBreakerRejected))
}

// timelineResults are the labels of gostream_feed_timeline_reads_total: where each page came from.
var timelineResults = []string{"hit", "rebuilt", "fallback", "error"}

// timelineReads says where the latest feed's pages came from between two snapshots.
func timelineReads(a, b snapshot) string {
	if a.err != nil || b.err != nil {
		return "没读到指标"
	}
	parts := make([]string, 0, len(timelineResults))
	for _, result := range timelineResults {
		delta := b.value(metricTimelineReads, "result", result) - a.value(metricTimelineReads, "result", result)
		parts = append(parts, fmt.Sprintf("%s %.0f", result, delta))
	}
	return strings.Join(parts, "、")
}

// serverErrors lists the answers with a 5xx status between two snapshots, by method, route and status.
func serverErrors(a, b snapshot) string {
	if a.err != nil || b.err != nil {
		return "没读到指标"
	}
	var parts []string
	for _, one := range b.series(metricRequests) {
		status := one.labels["status"]
		if !strings.HasPrefix(status, "5") {
			continue
		}
		method, route := one.labels["method"], one.labels["route"]
		delta := one.value - a.value(metricRequests, "method", method, "route", route, "status", status)
		if delta > 0 {
			parts = append(parts, fmt.Sprintf("%s %s %s×%.0f", method, route, status, delta))
		}
	}
	if len(parts) == 0 {
		return "没有"
	}
	slices.Sort(parts)
	return strings.Join(parts, "、")
}
