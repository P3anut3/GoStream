package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

// deadlineOf serves one request through Timeout and returns the deadline its handler saw.
func deadlineOf(t *testing.T, d time.Duration, skip func(*gin.Context) bool, path string) (time.Time, bool) {
	t.Helper()
	router := gin.New()
	router.Use(Timeout(d, skip))
	var deadline time.Time
	var ok bool
	router.GET(path, func(c *gin.Context) { deadline, ok = c.Request.Context().Deadline() })
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	return deadline, ok
}

func TestTimeoutSetsADeadline(t *testing.T) {
	before := time.Now()
	deadline, ok := deadlineOf(t, time.Minute, nil, "/feed")
	after := time.Now()
	if !ok || deadline.Before(before.Add(time.Minute)) || deadline.After(after.Add(time.Minute)) {
		t.Fatalf("deadline %v (set: %v), want a minute after the request", deadline, ok)
	}
}

func TestTimeoutSkipsSomeRequests(t *testing.T) {
	skip := func(c *gin.Context) bool { return c.FullPath() == "/notifications/stream" }
	if _, ok := deadlineOf(t, time.Minute, skip, "/notifications/stream"); ok {
		t.Error("a skipped route got a deadline")
	}
	if _, ok := deadlineOf(t, time.Minute, skip, "/feed"); !ok {
		t.Error("a route that is not skipped got no deadline")
	}
	for _, d := range []time.Duration{0, -time.Second} {
		if _, ok := deadlineOf(t, d, nil, "/feed"); ok {
			t.Errorf("Timeout(%v) set a deadline", d)
		}
	}
}

func TestTimeoutEndsWorkThatWaits(t *testing.T) {
	router := gin.New()
	router.Use(Timeout(30*time.Millisecond, nil))
	var err error
	router.GET("/slow", func(c *gin.Context) {
		select {
		case <-c.Request.Context().Done():
			err = c.Request.Context().Err()
		case <-time.After(5 * time.Second):
		}
		c.Status(http.StatusGatewayTimeout)
	})
	start := time.Now()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/slow", nil))
	if elapsed := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || elapsed < 30*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("the handler saw %v after %v, want the deadline after about 30ms", err, elapsed)
	}
}

// outer is a middleware like the access log: it notes the request and its context's error before and
// after the rest of the chain.
type outer struct {
	before, after *http.Request
	errAfter      error
}

func (o *outer) handler(c *gin.Context) {
	o.before = c.Request
	defer func() {
		o.after = c.Request
		o.errAfter = c.Request.Context().Err()
		if v := recover(); v != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
		}
	}()
	c.Next()
}

func TestTimeoutGivesTheOuterMiddlewareItsRequestBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler gin.HandlerFunc
	}{
		{"normal", func(c *gin.Context) { c.Status(http.StatusOK) }},
		{"panic", func(c *gin.Context) { panic("boom") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o outer
			var inner context.Context
			router := gin.New()
			router.Use(o.handler, Timeout(time.Minute, nil))
			router.GET("/x", func(c *gin.Context) {
				inner = c.Request.Context()
				tc.handler(c)
			})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
			if o.after != o.before {
				t.Fatal("the outer middleware got a different request back")
			}
			// The outer middleware must not see the cancel of Timeout as if the client had gone.
			if o.errAfter != nil {
				t.Fatalf("the outer middleware's context ended: %v", o.errAfter)
			}
			// The inner context is released when the request is done.
			if inner == nil || !errors.Is(inner.Err(), context.Canceled) {
				t.Fatalf("the handler's context was not cancelled at the end: %v", inner)
			}
		})
	}
}

func TestTimeoutKeepsTheClientsCancellation(t *testing.T) {
	router := gin.New()
	router.Use(Timeout(time.Minute, nil))
	var err error
	router.GET("/x", func(c *gin.Context) { err = c.Request.Context().Err() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client has gone
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the handler saw %v, want the client's cancellation", err)
	}
}
