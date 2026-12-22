package main

import (
	"database/sql"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gostream/internal/database"
	"gostream/internal/feed"
	"gostream/internal/observe"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// scrape returns the debug port's /metrics text for registry.
func scrape(registry *prometheus.Registry) string {
	response := httptest.NewRecorder()
	observe.NewDebugHandler(registry).ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	return response.Body.String()
}

// The real router counts every request by its route template, outside Recovery, and serves neither
// /metrics nor pprof: those are on the debug port only.
func TestRouterCountsRequestsAndKeepsTheDebugRoutesOff(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newAppMetrics(registry, nil)
	router := newRouter(nil, []byte("router-metrics-test-secret-at-least-32b"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, metrics)
	logger := slog.Default()
	want := []gin.HandlerFunc{observe.RequestID(), observe.AccessLog(logger), observe.Metrics(metrics.http), observe.Recovery(logger)}
	if len(router.Handlers) < len(want) {
		t.Fatalf("the router has %d global middleware", len(router.Handlers))
	}
	for i, handler := range want {
		if reflect.ValueOf(router.Handlers[i]).Pointer() != reflect.ValueOf(handler).Pointer() {
			t.Fatalf("global middleware %d is not the expected one: request ID, access log, metrics, then Recovery", i)
		}
	}
	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{"GET", "/healthz", 200},
		{"GET", "/me", 401},
		{"GET", "/metrics", 404},
		{"GET", "/debug/pprof/", 404},
		{"GET", "/debug/pprof/heap", 404},
		{"PROPFIND", "/healthz", 404},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(tc.method, tc.target, nil))
		if response.Code != tc.want {
			t.Fatalf("%s %s: want %d, got %d", tc.method, tc.target, tc.want, response.Code)
		}
	}
	body := scrape(registry)
	for _, line := range []string{
		`gostream_http_requests_total{method="GET",route="/healthz",status="200"} 1`,
		`gostream_http_requests_total{method="GET",route="/me",status="401"} 1`,
		`gostream_http_requests_total{method="GET",route="unmatched",status="404"} 3`,
		`gostream_http_requests_total{method="OTHER",route="unmatched",status="404"} 1`,
		`gostream_http_request_duration_seconds_count{method="GET",route="/me"} 1`,
		`gostream_http_requests_in_flight 0`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Fatalf("the debug port's /metrics must show %q:\n%s", line, body)
		}
	}
}

// The timeline counters are created with exactly the read results the feed package records, so a
// result added on one side and not the other shows up here.
func TestTimelineMetricsCoverEveryReadResult(t *testing.T) {
	registry := prometheus.NewRegistry()
	newAppMetrics(registry, nil)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	results := map[string][]string{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == "result" {
					results[family.GetName()] = append(results[family.GetName()], pair.GetValue())
				}
			}
		}
	}
	reads, rebuilds := results["gostream_feed_timeline_reads_total"], results["gostream_feed_timeline_rebuilds_total"]
	slices.Sort(reads)
	slices.Sort(rebuilds)
	want := []string{feed.ReadError, feed.ReadFallback, feed.ReadHit, feed.ReadRebuilt}
	slices.Sort(want)
	if !slices.Equal(reads, want) || !slices.Equal(rebuilds, []string{"error", "ok"}) {
		t.Fatalf("read results %v (want %v), rebuild results %v", reads, want, rebuilds)
	}
}

// The real router hands the timeline counters to the feed service. With the database gone, the
// first /feed finds no timeline, the rebuild query fails, so does the MySQL fallback: one read
// recorded as error and one failed rebuild.
func TestRouterRecordsTheTimelineMetrics(t *testing.T) {
	pool, err := sql.Open("mysql", "test:test@tcp(127.0.0.1:1)/unused")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	redisServer := miniredis.RunT(t)
	redisClient := newRedisClient(redisServer.Addr(), "")
	defer redisClient.Close()
	registry := prometheus.NewRegistry()
	router := newRouter(database.WrapSQL(pool), []byte("router-metrics-test-secret-at-least-32b"), newTestFeedCursor(t), newTestStorage(t), redisClient, false, nil, nil, newAppMetrics(registry, nil))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest("GET", "/feed?limit=2", nil))
	if response.Code != 500 {
		t.Fatalf("with the database gone /feed must fail, got %d", response.Code)
	}
	body := scrape(registry)
	for _, line := range []string{
		`gostream_feed_timeline_reads_total{result="error"} 1`,
		`gostream_feed_timeline_reads_total{result="hit"} 0`,
		`gostream_feed_timeline_rebuilds_total{result="error"} 1`,
		`gostream_feed_timeline_rebuilds_total{result="ok"} 0`,
	} {
		if !strings.Contains(body, line+"\n") {
			t.Fatalf("the debug port's /metrics must show %q:\n%s", line, body)
		}
	}
}
