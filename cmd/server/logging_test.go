package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gostream/internal/database"
	"gostream/internal/httpx"
	"gostream/internal/observe"

	"github.com/gin-gonic/gin"
)

// The real router gives every request an ID, logs every request as one JSON line, and the error a
// handler logs on the way carries the same ID, so the two lines can be found together.
func TestRouterLogsEachRequestWithItsID(t *testing.T) {
	var buf bytes.Buffer
	logger, err := observe.NewJSONLogger(&buf, "")
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	// A closed pool: every query fails, so the video list logs its error and answers 500.
	pool, err := sql.Open("mysql", "test:test@tcp(127.0.0.1:1)/unused")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	router := newRouter(database.WrapSQL(pool), []byte("router-logging-test-secret-at-least-32b"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, nil)

	// The chain starts with the request ID, then the access log, then Recovery: each layer needs the
	// ones outside it (gin.Default would put its own text logger and recovery first instead). The
	// deadline comes before the body limit, which removes multipart files through the request it saw.
	// Handlers are compared by name: when the compiler inlines a small constructor such as BodyLimit,
	// each call site gets its own copy of the closure, with the same name but another address.
	if len(router.Handlers) < 5 {
		t.Fatalf("the router has %d global middleware", len(router.Handlers))
	}
	for i, want := range []gin.HandlerFunc{observe.RequestID(), observe.AccessLog(logger), observe.Recovery(logger),
		httpx.Timeout(requestTimeout, longRequest), httpx.BodyLimit(1)} {
		if got, want := funcName(router.Handlers[i]), funcName(want); got != want {
			t.Fatalf("global middleware %d is %s, want %s", i, got, want)
		}
	}

	// Handlers of three packages fail on the closed pool; each error line has its request's ID.
	for i, tc := range []struct {
		method, target, body, route, message string
	}{
		{http.MethodGet, "/videos?page=1", "", "/videos", "视频列表查询失败"},
		{http.MethodGet, "/feed?limit=2", "", "/feed", "查询视频流失败"},
		{http.MethodPost, "/login", `{"username":"someone","password":"some-password"}`, "/login", "登录失败"},
	} {
		buf.Reset()
		id := "router-test-" + string(rune('a'+i))
		request := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(observe.HeaderRequestID, id)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != 500 || response.Header().Get(observe.HeaderRequestID) != id {
			t.Fatalf("%s %s: expected 500 with the request's own ID, got %d %q", tc.method, tc.target, response.Code, response.Header().Get(observe.HeaderRequestID))
		}
		lines := decodeLogLines(t, &buf)
		if len(lines) != 2 {
			t.Fatalf("%s %s: expected the handler's error and the access line, got %v", tc.method, tc.target, lines)
		}
		failure, access := lines[0], lines[1]
		if failure["level"] != "ERROR" || failure["msg"] != tc.message || failure["request_id"] != id || !strings.Contains(failure["error"].(string), "database is closed") {
			t.Fatalf("%s %s: the handler's error must be a JSON line with the request ID: %v", tc.method, tc.target, failure)
		}
		if access["msg"] != "request" || access["route"] != tc.route || access["status"] != float64(500) || access["request_id"] != id {
			t.Fatalf("%s %s: the access line must carry the same request ID: %v", tc.method, tc.target, access)
		}
	}

	// A healthy probe leaves nothing; a request without an ID gets a generated one in both places.
	buf.Reset()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if buf.Len() != 0 {
		t.Fatalf("a healthy probe must not be logged: %s", &buf)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/me", nil))
	generated := response.Header().Get(observe.HeaderRequestID)
	lines := decodeLogLines(t, &buf)
	if response.Code != 401 || len(generated) != 32 || len(lines) != 1 || lines[0]["request_id"] != generated || lines[0]["level"] != "INFO" {
		t.Fatalf("expected a 401 logged with its generated ID %q, got %d and %v", generated, response.Code, lines)
	}
}

func decodeLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		lines = append(lines, fields)
	}
	return lines
}

// funcName names a handler, for failure messages.
func funcName(handler gin.HandlerFunc) string {
	return runtime.FuncForPC(reflect.ValueOf(handler).Pointer()).Name()
}
