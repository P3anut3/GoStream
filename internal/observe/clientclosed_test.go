package observe

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// Ways a request's context can be when its handler answers.
const (
	ctxLive     = "live"     // the client is still there
	ctxClosed   = "closed"   // the client went away: the server cancelled the context
	ctxDeadline = "deadline" // a deadline of the server passed
)

// requestContext returns a context in the given state.
func requestContext(state string) context.Context {
	switch state {
	case ctxClosed:
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	case ctxDeadline:
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		_ = cancel // the deadline has passed already; cancelling would turn DeadlineExceeded into nothing new
		return ctx
	}
	return context.Background()
}

func TestClientClosed(t *testing.T) {
	cases := map[string]bool{ctxLive: false, ctxClosed: true, ctxDeadline: false}
	for state, want := range cases {
		if got := ClientClosed(requestContext(state)); got != want {
			t.Errorf("ClientClosed(%s) = %v, want %v", state, got, want)
		}
	}
	var none context.Context
	if ClientClosed(none) {
		t.Error("a nil context is not a closed client")
	}
}

// newClosingRouter answers /x with the status of the query (?status=500) and logs an error on the way,
// like a handler whose database call failed.
func newClosingRouter(logger *slog.Logger, metrics *HTTPMetrics) *gin.Engine {
	router := gin.New()
	router.Use(RequestID(), AccessLog(logger))
	if metrics != nil {
		router.Use(Metrics(metrics))
	}
	router.GET("/x", func(c *gin.Context) {
		status := http.StatusOK
		if c.Query("status") == "500" {
			status = http.StatusInternalServerError
			slog.New(logger.Handler()).ErrorContext(c.Request.Context(), "查询失败", "error", c.Request.Context().Err())
		}
		c.Status(status)
	})
	return router
}

func serveIn(router http.Handler, state, target string) {
	request := httptest.NewRequest(http.MethodGet, target, nil).WithContext(requestContext(state))
	router.ServeHTTP(httptest.NewRecorder(), request)
}

func TestAccessLogTellsClosedRequestsApart(t *testing.T) {
	for _, tc := range []struct {
		state, target string
		status        float64
		level         string
		closed        bool
	}{
		{ctxClosed, "/x?status=500", 499, "WARN", true},
		{ctxClosed, "/x", 200, "INFO", true},
		{ctxLive, "/x?status=500", 500, "ERROR", false},
		{ctxDeadline, "/x?status=500", 500, "ERROR", false},
	} {
		t.Run(tc.state+tc.target, func(t *testing.T) {
			logger, buf := newTestLogger()
			serveIn(newClosingRouter(logger, nil), tc.state, tc.target)
			var access map[string]any
			for _, line := range logLines(t, buf) {
				if line["msg"] == "request" {
					access = line
				}
			}
			if access == nil || access["status"] != tc.status || access["level"] != tc.level {
				t.Fatalf("access line %v, want status %v at %s", access, tc.status, tc.level)
			}
			if _, closed := access["client_closed"]; closed != tc.closed {
				t.Fatalf("client_closed in %v, want it %v", access, tc.closed)
			}
		})
	}
}

func TestContextHandlerDowngradesErrorsOfClosedRequests(t *testing.T) {
	for _, tc := range []struct {
		state  string
		level  slog.Level
		want   string
		closed bool
	}{
		{ctxClosed, slog.LevelError, "WARN", true},
		{ctxClosed, slog.LevelWarn, "WARN", false},
		{ctxClosed, slog.LevelInfo, "INFO", false},
		{ctxLive, slog.LevelError, "ERROR", false},
		{ctxDeadline, slog.LevelError, "ERROR", false},
	} {
		t.Run(tc.state+tc.level.String(), func(t *testing.T) {
			logger, buf := newTestLogger()
			ctx := WithRequestID(requestContext(tc.state), "req-1")
			logger.Log(ctx, tc.level, "查询失败")
			lines := logLines(t, buf)
			if len(lines) != 1 || lines[0]["level"] != tc.want || lines[0]["request_id"] != "req-1" {
				t.Fatalf("got %v, want one line at %s with its request ID", lines, tc.want)
			}
			if _, closed := lines[0]["client_closed"]; closed != tc.closed {
				t.Fatalf("client_closed in %v, want it %v", lines[0], tc.closed)
			}
		})
	}
}

func TestClosedRequestIsMarkedOnce(t *testing.T) {
	logger, buf := newTestLogger()
	serveIn(newClosingRouter(logger, nil), ctxClosed, "/x?status=500")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want the handler's line and the access line, got %q", lines)
	}
	for _, line := range lines {
		if n := strings.Count(line, `"client_closed"`); n != 1 {
			t.Fatalf("client_closed appears %d times in %s", n, line)
		}
		if strings.Contains(line, `"level":"ERROR"`) {
			t.Fatalf("a closed request logged an ERROR: %s", line)
		}
	}
}

func TestMetricsCountClosedRequestsAs499(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewHTTPMetrics(registry)
	logger := slog.New(NewContextHandler(slog.NewJSONHandler(&bytes.Buffer{}, nil)))
	router := newClosingRouter(logger, metrics)
	serveIn(router, ctxClosed, "/x?status=500")
	serveIn(router, ctxClosed, "/x")
	serveIn(router, ctxLive, "/x?status=500")
	serveIn(router, ctxDeadline, "/x?status=500")
	checkRequestCounts(t, registry, []requestCount{
		{"GET", "/x", "499", 1},
		{"GET", "/x", "200", 1},
		{"GET", "/x", "500", 2},
	})
}
