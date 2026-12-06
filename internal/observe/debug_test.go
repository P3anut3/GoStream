package observe

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestDebugHandlerServesMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "gostream_test_events_total", Help: "Events counted by the test."})
	registry.MustRegister(counter)
	counter.Add(3)
	response := serve(NewDebugHandler(registry), "GET", "/metrics")
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("/metrics must answer 200 in the text format, got %d %q", response.Code, response.Header().Get("Content-Type"))
	}
	if !strings.Contains(response.Body.String(), "gostream_test_events_total 3\n") {
		t.Fatalf("/metrics must show the registry's metrics: %s", response.Body)
	}
}

func TestDebugHandlerServesPprof(t *testing.T) {
	handler := NewDebugHandler(prometheus.NewRegistry())
	gzipped := func(body string) bool { return len(body) > 2 && body[0] == 0x1f && body[1] == 0x8b }
	for _, tc := range []struct {
		target string
		check  func(body string) bool
	}{
		{"/debug/pprof/", func(b string) bool { return strings.Contains(b, "goroutine") && strings.Contains(b, "heap") }},
		{"/debug/pprof/heap", gzipped},
		{"/debug/pprof/goroutine?debug=1", func(b string) bool { return strings.HasPrefix(b, "goroutine profile:") }},
		{"/debug/pprof/cmdline", func(b string) bool { return strings.Contains(b, filepath.Base(os.Args[0])) }},
		{"/debug/pprof/symbol", func(b string) bool { return strings.Contains(b, "num_symbols") }},
		{"/debug/pprof/profile?seconds=1", gzipped},
		{"/debug/pprof/trace?seconds=1", func(b string) bool { return strings.HasPrefix(b, "go 1.") }},
	} {
		response := serve(handler, "GET", tc.target)
		if response.Code != http.StatusOK || !tc.check(response.Body.String()) {
			t.Fatalf("GET %s: want 200 with the profile, got %d %.80q", tc.target, response.Code, response.Body.String())
		}
	}
}

func TestDebugHandlerAnswersOnlyItsPaths(t *testing.T) {
	handler := NewDebugHandler(prometheus.NewRegistry())
	for _, target := range []string{"/", "/healthz", "/videos", "/debug", "/metrics/x"} {
		if response := serve(handler, "GET", target); response.Code != http.StatusNotFound {
			t.Fatalf("GET %s on the debug port: want 404, got %d", target, response.Code)
		}
	}
}

// Importing net/http/pprof registers its routes on the global http.DefaultServeMux. The debug handler
// is a mux of its own: it can be built more than once and puts nothing on the global one.
func TestDebugHandlerKeepsOffTheDefaultServeMux(t *testing.T) {
	first, second := NewDebugHandler(prometheus.NewRegistry()), NewDebugHandler(prometheus.NewRegistry())
	if first == http.Handler(http.DefaultServeMux) || second == http.Handler(http.DefaultServeMux) {
		t.Fatal("the debug handler must not be the global DefaultServeMux")
	}
	if _, pattern := http.DefaultServeMux.Handler(httptest.NewRequest("GET", "/metrics", nil)); pattern != "" {
		t.Fatalf("/metrics must not be registered on the DefaultServeMux, found %q", pattern)
	}
}
