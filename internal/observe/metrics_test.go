package observe

import (
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// newMetricsRouter returns a router with Metrics outside Recovery, as in the API, a few routes, and
// the registry its metrics are in.
func newMetricsRouter() (*gin.Engine, *prometheus.Registry, *HTTPMetrics) {
	registry := prometheus.NewRegistry()
	metrics := NewHTTPMetrics(registry)
	router := gin.New()
	router.Use(Metrics(metrics), Recovery(slog.New(slog.DiscardHandler)))
	router.GET("/videos/:id", func(c *gin.Context) { c.String(http.StatusOK, "video") })
	router.POST("/videos", func(c *gin.Context) { c.Status(http.StatusCreated) })
	router.GET("/fail", func(c *gin.Context) { c.Status(http.StatusInternalServerError) })
	router.GET("/panic", func(c *gin.Context) { panic("boom") })
	router.GET("/slow", func(c *gin.Context) {
		time.Sleep(20 * time.Millisecond)
		c.Status(http.StatusNoContent)
	})
	return router, registry, metrics
}

// series is one time series of a gathered metric: its labels and value (a counter's or gauge's value,
// or a histogram's sample count), and for a histogram its sum and cumulative buckets.
type series struct {
	labels  map[string]string
	value   float64
	sum     float64
	bounds  []float64
	buckets []uint64
}

// gather returns every series of the named metric in g.
func gather(t *testing.T, g prometheus.Gatherer, name string) []series {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var all []series
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			s := series{labels: map[string]string{}}
			for _, pair := range metric.GetLabel() {
				s.labels[pair.GetName()] = pair.GetValue()
			}
			switch {
			case metric.GetCounter() != nil:
				s.value = metric.GetCounter().GetValue()
			case metric.GetGauge() != nil:
				s.value = metric.GetGauge().GetValue()
			case metric.GetHistogram() != nil:
				histogram := metric.GetHistogram()
				s.value, s.sum = float64(histogram.GetSampleCount()), histogram.GetSampleSum()
				for _, bucket := range histogram.GetBucket() {
					s.bounds = append(s.bounds, bucket.GetUpperBound())
					s.buckets = append(s.buckets, bucket.GetCumulativeCount())
				}
			}
			all = append(all, s)
		}
	}
	return all
}

// find returns the series of the named metric with exactly these labels (pairs of name and value).
func find(t *testing.T, g prometheus.Gatherer, name string, pairs ...string) (series, bool) {
	t.Helper()
	want := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		want[pairs[i]] = pairs[i+1]
	}
	for _, s := range gather(t, g, name) {
		if maps.Equal(s.labels, want) {
			return s, true
		}
	}
	return series{}, false
}

type requestCount struct {
	method, route, status string
	want                  float64
}

func checkRequestCounts(t *testing.T, g prometheus.Gatherer, counts []requestCount) {
	t.Helper()
	for _, tc := range counts {
		got, ok := find(t, g, "gostream_http_requests_total", "method", tc.method, "route", tc.route, "status", tc.status)
		if !ok || got.value != tc.want {
			t.Fatalf("%s %s %s: want %v requests, got %v (series found: %v)", tc.method, tc.route, tc.status, tc.want, got.value, ok)
		}
	}
	if n := len(gather(t, g, "gostream_http_requests_total")); n != len(counts) {
		t.Fatalf("expected %d series of requests, got %d: %+v", len(counts), n, gather(t, g, "gostream_http_requests_total"))
	}
}

func TestMetricsCountsRequestsByRouteTemplate(t *testing.T) {
	router, registry, _ := newMetricsRouter()
	for _, target := range []string{"/videos/1", "/videos/2", "/videos/3"} {
		serve(router, "GET", target)
	}
	serve(router, "POST", "/videos")
	serve(router, "GET", "/fail")
	// Three IDs are one series: the label is the route template, never the path.
	checkRequestCounts(t, registry, []requestCount{
		{"GET", "/videos/:id", "200", 3},
		{"POST", "/videos", "201", 1},
		{"GET", "/fail", "500", 1},
	})
	// The histogram has no status label, so the 500 does not split its route.
	duration, ok := find(t, registry, "gostream_http_request_duration_seconds", "method", "GET", "route", "/videos/:id")
	if !ok || duration.value != 3 {
		t.Fatalf("the histogram must hold the route's 3 requests: %+v", duration)
	}
	if n := len(gather(t, registry, "gostream_http_request_duration_seconds")); n != 3 {
		t.Fatalf("expected one histogram per method and route, got %d", n)
	}
}

// Every label value comes from a small set, whatever the clients send.
func TestMetricsBoundsItsLabels(t *testing.T) {
	router, registry, _ := newMetricsRouter()
	for i := range 50 {
		serve(router, "GET", "/nowhere/"+strconv.Itoa(i))
	}
	for _, method := range []string{"FOO", "BAR", "PROPFIND", "get"} {
		serve(router, method, "/videos/1")
	}
	serve(router, "DELETE", "/videos/1")
	serve(router, "HEAD", "/videos/1")
	checkRequestCounts(t, registry, []requestCount{
		{"GET", "unmatched", "404", 50},
		{"OTHER", "unmatched", "404", 4},
		{"DELETE", "unmatched", "404", 1},
		{"HEAD", "unmatched", "404", 1},
	})
}

func TestMetricsCountsAPanicAs500(t *testing.T) {
	router, registry, metrics := newMetricsRouter()
	if response := serve(router, "GET", "/panic"); response.Code != http.StatusInternalServerError {
		t.Fatalf("expected Recovery's 500, got %d", response.Code)
	}
	checkRequestCounts(t, registry, []requestCount{{"GET", "/panic", "500", 1}})
	if v := testutil.ToFloat64(metrics.inFlight); v != 0 {
		t.Fatalf("a request that panicked is no longer in flight, the gauge says %v", v)
	}
}

func TestMetricsCountsRequestsInFlight(t *testing.T) {
	router, _, metrics := newMetricsRouter()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	router.GET("/block", func(c *gin.Context) {
		close(entered)
		<-release
		c.Status(http.StatusNoContent)
	})
	go func() {
		defer close(done)
		serve(router, "GET", "/block")
	}()
	<-entered
	if v := testutil.ToFloat64(metrics.inFlight); v != 1 {
		t.Fatalf("one request is being handled, the gauge says %v", v)
	}
	close(release)
	<-done
	if v := testutil.ToFloat64(metrics.inFlight); v != 0 {
		t.Fatalf("no request is being handled, the gauge says %v", v)
	}
}

func TestMetricsTimesTheWholeRequest(t *testing.T) {
	router, registry, _ := newMetricsRouter()
	serve(router, "GET", "/slow")
	got, ok := find(t, registry, "gostream_http_request_duration_seconds", "method", "GET", "route", "/slow")
	if !ok || got.value != 1 || got.sum < 0.02 {
		t.Fatalf("the handler slept 20 ms: want one sample of at least 0.02 s, got %+v", got)
	}
	// Fine buckets where the requests are, between 1 and 10 ms: a quarter of a millisecond up to 2.5 ms,
	// so that a cache hit and a request without the cache fall into different buckets.
	want := []float64{0.0005, 0.001, 0.00125, 0.0015, 0.00175, 0.002, 0.0025, 0.003, 0.004, 0.005, 0.0075, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	if !slices.Equal(got.bounds, want) {
		t.Fatalf("buckets are %v, want %v", got.bounds, want)
	}
	if got.buckets[slices.Index(want, 0.01)] != 0 || got.buckets[len(got.buckets)-1] != 1 {
		t.Fatalf("a 20 ms request is above the 10 ms bucket and within 10 s: %v", got.buckets)
	}
}

func TestNewHTTPMetricsUsesTheGivenRegistry(t *testing.T) {
	router, registry, _ := newMetricsRouter()
	_, other, _ := newMetricsRouter()
	serve(router, "GET", "/videos/1")
	if _, ok := find(t, registry, "gostream_http_requests_total", "method", "GET", "route", "/videos/:id", "status", "200"); !ok {
		t.Fatal("the request must be counted in the router's registry")
	}
	if n := len(gather(t, other, "gostream_http_requests_total")); n != 0 {
		t.Fatalf("another registry must not see the request, it has %d series", n)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registering the metrics twice in one registry is a wiring mistake and must panic")
		}
	}()
	NewHTTPMetrics(registry)
}

func TestMetricsFollowTheNamingConventions(t *testing.T) {
	router, registry, _ := newMetricsRouter()
	serve(router, "GET", "/videos/1")
	for _, name := range []string{"gostream_http_requests_total", "gostream_http_request_duration_seconds", "gostream_http_requests_in_flight"} {
		if len(gather(t, registry, name)) != 1 {
			t.Fatalf("%s is missing", name)
		}
	}
	problems, err := testutil.GatherAndLint(registry)
	if err != nil || len(problems) != 0 {
		t.Fatalf("names, units and help texts must pass promlint: %v %v", problems, err)
	}
}
