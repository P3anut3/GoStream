package observe

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func newRecoveryRouter() (*gin.Engine, *bytes.Buffer) {
	logger, buf := newTestLogger()
	router := gin.New()
	router.Use(RequestID(), AccessLog(logger), Recovery(logger))
	router.GET("/panic", func(c *gin.Context) { panic("boom") })
	router.GET("/panic-after-write", func(c *gin.Context) {
		c.String(http.StatusOK, "partial")
		panic("late boom")
	})
	router.GET("/abort", func(c *gin.Context) { panic(http.ErrAbortHandler) })
	router.GET("/ok", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	return router, buf
}

func TestRecoveryTurnsAPanicInto500(t *testing.T) {
	router, buf := newRecoveryRouter()
	response := serve(router, "GET", "/panic")
	if response.Code != 500 || strings.TrimSpace(response.Body.String()) != `{"error":"服务器内部错误"}` {
		t.Fatalf("a panic must become a 500 with a fixed message, got %d %q", response.Code, response.Body)
	}
	id := response.Header().Get(HeaderRequestID)
	lines := logLines(t, buf)
	if len(lines) != 2 {
		t.Fatalf("expected the panic and then the access line, got %v", lines)
	}
	panicLine, access := lines[0], lines[1]
	stack, _ := panicLine["stack"].(string)
	if panicLine["level"] != "ERROR" || panicLine["msg"] != "panic" || panicLine["panic"] != "boom" || panicLine["request_id"] != id || !strings.Contains(stack, "recovery_test.go") {
		t.Fatalf("the panic must be logged with its value, its stack and the request ID: %v", panicLine)
	}
	if access["msg"] != "request" || access["status"] != float64(500) || access["level"] != "ERROR" || access["request_id"] != id {
		t.Fatalf("the access log sits outside Recovery and must record the 500: %v", access)
	}
}

func TestRecoveryAfterTheResponseStarted(t *testing.T) {
	router, buf := newRecoveryRouter()
	response := serve(router, "GET", "/panic-after-write")
	if response.Code != 200 || response.Body.String() != "partial" {
		t.Fatalf("once the response started nothing may be added to it, got %d %q", response.Code, response.Body)
	}
	lines := logLines(t, buf)
	if len(lines) != 2 || lines[0]["panic"] != "late boom" || lines[1]["status"] != float64(200) {
		t.Fatalf("the late panic must still be logged: %v", lines)
	}
}

// http.ErrAbortHandler asks net/http to drop the connection quietly; Recovery passes it on unlogged.
func TestRecoveryLetsAbortHandlerThrough(t *testing.T) {
	router, buf := newRecoveryRouter()
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler {
			t.Fatalf("http.ErrAbortHandler must reach net/http, got %v", recovered)
		}
		if strings.Contains(buf.String(), `"msg":"panic"`) {
			t.Fatalf("an intended abort is not a crash to log: %s", buf)
		}
	}()
	serve(router, "GET", "/abort")
	t.Fatal("the abort must not be swallowed")
}

func TestRecoveryLeavesNormalRequestsAlone(t *testing.T) {
	router, buf := newRecoveryRouter()
	if response := serve(router, "GET", "/ok"); response.Code != 204 {
		t.Fatalf("expected 204, got %d", response.Code)
	}
	if lines := logLines(t, buf); len(lines) != 1 || lines[0]["msg"] != "request" {
		t.Fatalf("a normal request has only its access line: %v", lines)
	}
}
