package main

import (
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gostream/internal/observe"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// The real router counts every request by its route template, outside Recovery, and serves neither
// /metrics nor pprof: those are on the debug port only.
func TestRouterCountsRequestsAndKeepsTheDebugRoutesOff(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := observe.NewHTTPMetrics(registry)
	router := newRouter(nil, []byte("router-metrics-test-secret-at-least-32b"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, metrics)
	logger := slog.Default()
	want := []gin.HandlerFunc{observe.RequestID(), observe.AccessLog(logger), observe.Metrics(metrics), observe.Recovery(logger)}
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
	response := httptest.NewRecorder()
	observe.NewDebugHandler(registry).ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()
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
