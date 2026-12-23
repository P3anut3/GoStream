package main

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"gostream/internal/database"
	"gostream/internal/httpx"
	"gostream/internal/notification"
	"gostream/internal/observe"
)

// TestLongRequestsAreRealRoutes guards the list of routes without a deadline against typos: every entry
// must be a route of the full router (with Redis and the hub, so that the chunk and stream routes exist).
func TestLongRequestsAreRealRoutes(t *testing.T) {
	redisServer := miniredis.RunT(t)
	redisClient := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { redisClient.Close() })
	router := newRouter(nil, []byte("timeout-test-secret-at-least-32-bytes"), newTestFeedCursor(t), newTestStorage(t), redisClient, false, &instance{hub: notification.NewHub()}, nil, nil)
	routes := map[string]bool{}
	media := 0
	for _, route := range router.Routes() {
		routes[route.Path] = true
		if strings.HasPrefix(route.Path, "/media/") {
			media++
		}
	}
	for path := range longRequests {
		if !routes[path] {
			t.Errorf("%s is in longRequests but is no route", path)
		}
	}
	if media == 0 {
		t.Error("no /media/ route: the prefix rule of longRequest matches nothing")
	}
}

func TestLongRequestSkipsTheDeadline(t *testing.T) {
	router := gin.New()
	router.Use(httpx.Timeout(requestTimeout, longRequest))
	probe := func(c *gin.Context) {
		if _, ok := c.Request.Context().Deadline(); ok {
			c.String(http.StatusOK, "deadline")
			return
		}
		c.String(http.StatusOK, "none")
	}
	for path := range longRequests {
		router.GET(path, probe)
	}
	router.GET("/media/videos/*filepath", probe)
	router.GET("/feed", probe)
	router.GET("/videos/:id/like", probe)
	for target, want := range map[string]string{
		"/notifications/stream":              "none",
		"/uploads/videos":                    "none",
		"/uploads/covers":                    "none",
		"/uploads/sessions/abc/chunks/3":     "none",
		"/uploads/sessions/abc/complete":     "none",
		"/media/videos/0123456789abcdef.mp4": "none",
		"/feed":                              "deadline",
		"/videos/7/like":                     "deadline",
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if got := response.Body.String(); got != want {
			t.Errorf("%s: %s, want %s", target, got, want)
		}
	}
}

func TestRouterSetsTheDeadlineOnOrdinaryRequests(t *testing.T) {
	pool, err := sql.Open("mysql", "test:test@tcp(127.0.0.1:1)/unused")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	router := newRouter(database.WrapSQL(pool), []byte("timeout-test-secret-at-least-32-bytes"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, nil)
	// A route added afterwards gets the global middleware too.
	var deadline time.Time
	var ok bool
	router.GET("/probe", func(c *gin.Context) { deadline, ok = c.Request.Context().Deadline() })
	before := time.Now()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/probe", nil))
	if !ok || deadline.Before(before.Add(requestTimeout)) || deadline.After(time.Now().Add(requestTimeout)) {
		t.Fatalf("deadline %v (set: %v), want %v after the request", deadline, ok, requestTimeout)
	}
}

// TestRouterRecordsClosedRequestsAs499 sends a request whose client has already gone to the real
// router: the feed's query fails, the handler answers 500 and logs an error; the access log, the
// handler's log line and the request counter must all say that the client closed the request.
func TestRouterRecordsClosedRequestsAs499(t *testing.T) {
	var buf bytes.Buffer
	logger, err := observe.NewJSONLogger(&buf, "")
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	pool, err := sql.Open("mysql", "test:test@tcp(127.0.0.1:1)/unused")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	registry := prometheus.NewRegistry()
	router := newRouter(database.WrapSQL(pool), []byte("timeout-test-secret-at-least-32-bytes"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, newAppMetrics(registry, nil))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/feed?limit=2", nil).WithContext(ctx))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("the handler answered %d; the test expects the feed's 500 for a failed query", response.Code)
	}
	logs := buf.String()
	if strings.Contains(logs, `"level":"ERROR"`) {
		t.Fatalf("a request whose client had gone logged an ERROR:\n%s", logs)
	}
	for _, want := range []string{`"msg":"查询视频流失败"`, `"msg":"request"`, `"status":499`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the log lacks %s:\n%s", want, logs)
		}
	}
	if n := strings.Count(logs, `"client_closed":true`); n != 2 {
		t.Fatalf("want client_closed on the handler's line and the access line, got %d:\n%s", n, logs)
	}
	metrics := scrape(registry)
	if !strings.Contains(metrics, `gostream_http_requests_total{method="GET",route="/feed",status="499"} 1`) ||
		strings.Contains(metrics, `route="/feed",status="500"`) {
		t.Fatalf("want the request counted as 499, not 500:\n%s", metrics)
	}
}
