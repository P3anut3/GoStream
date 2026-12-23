package observe

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newAccessRouter() (*gin.Engine, *bytes.Buffer) {
	logger, buf := newTestLogger()
	router := gin.New()
	router.Use(RequestID(), AccessLog(logger))
	router.GET("/videos/:id", func(c *gin.Context) {
		c.Set("userID", uint64(7)) // what the JWT middleware sets
		c.String(http.StatusCreated, "hello")
	})
	router.GET("/guest", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.GET("/fail", func(c *gin.Context) { c.JSON(http.StatusInternalServerError, gin.H{"error": "x"}) })
	router.GET("/slow", func(c *gin.Context) { time.Sleep(20 * time.Millisecond); c.Status(http.StatusNoContent) })
	probe := func(c *gin.Context) {
		if c.Query("down") != "" {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusOK)
	}
	for _, path := range []string{"/healthz", "/healthz/mysql", "/readyz"} {
		router.GET(path, probe)
	}
	return router, buf
}

func TestAccessLogWritesOneLinePerRequest(t *testing.T) {
	router, buf := newAccessRouter()
	response := serve(router, "GET", "/videos/42?token=secret-query",
		"Authorization", "Bearer secret-token", "Cookie", "gostream_refresh=secret-cookie")
	lines := logLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("expected one access line, got %v", lines)
	}
	line := lines[0]
	want := map[string]any{
		"level": "INFO", "msg": "request", "method": "GET", "route": "/videos/:id", "path": "/videos/42",
		"status": float64(201), "bytes": float64(5), "client_ip": "192.0.2.1", "user_id": float64(7),
		"request_id": response.Header().Get(HeaderRequestID),
	}
	for key, value := range want {
		if line[key] != value {
			t.Fatalf("%s = %v, want %v, in %v", key, line[key], value, line)
		}
	}
	if duration, ok := line["duration_ms"].(float64); !ok || duration < 0 {
		t.Fatalf("duration_ms must be a number of milliseconds: %v", line)
	}
	// Neither the query string nor the headers may reach the log: they can carry tokens and cookies.
	if strings.Contains(buf.String(), "secret") || strings.Contains(buf.String(), "token=") {
		t.Fatalf("the access log leaked a secret: %s", buf)
	}
}

func TestAccessLogLevelsAndMissingFields(t *testing.T) {
	router, buf := newAccessRouter()
	serve(router, "GET", "/fail")
	serve(router, "GET", "/nowhere")
	serve(router, "GET", "/guest")
	lines := logLines(t, buf)
	if len(lines) != 3 {
		t.Fatalf("expected three access lines, got %v", lines)
	}
	if lines[0]["level"] != "ERROR" || lines[0]["status"] != float64(500) {
		t.Fatalf("a 5xx answer must be logged as ERROR: %v", lines[0])
	}
	if lines[1]["level"] != "INFO" || lines[1]["status"] != float64(404) || lines[1]["route"] != "" || lines[1]["path"] != "/nowhere" {
		t.Fatalf("a 404 is the client's business (INFO) and has no route: %v", lines[1])
	}
	if lines[2]["bytes"] != float64(0) || lines[2]["status"] != float64(204) {
		t.Fatalf("an answer without a body has 0 bytes, not -1: %v", lines[2])
	}
	for _, line := range lines {
		if _, ok := line["user_id"]; ok {
			t.Fatalf("a guest's request has no user_id: %v", line)
		}
	}
}

func TestAccessLogSkipsHealthyProbes(t *testing.T) {
	router, buf := newAccessRouter()
	for _, path := range []string{"/healthz", "/healthz/mysql", "/readyz"} {
		serve(router, "GET", path)
	}
	if buf.Len() != 0 {
		t.Fatalf("healthy probes must not be logged: %s", buf)
	}
	// A 503 from /readyz only says that the instance is stopping; the gateway asks every second.
	serve(router, "GET", "/readyz?down=1")
	if buf.Len() != 0 {
		t.Fatalf("an instance that is stopping is not an error: %s", buf)
	}
	serve(router, "GET", "/healthz/mysql?down=1")
	lines := logLines(t, buf)
	if len(lines) != 1 || lines[0]["path"] != "/healthz/mysql" || lines[0]["status"] != float64(503) || lines[0]["level"] != "ERROR" {
		t.Fatalf("a failing probe must be logged: %v", lines)
	}
}

func TestAccessLogMeasuresTheWholeRequest(t *testing.T) {
	router, buf := newAccessRouter()
	serve(router, "GET", "/slow")
	lines := logLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("expected one access line, got %v", lines)
	}
	if duration, _ := lines[0]["duration_ms"].(float64); duration < 20 {
		t.Fatalf("the handler slept 20 ms, duration_ms is %v", lines[0]["duration_ms"])
	}
}
