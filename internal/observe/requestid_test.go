package observe

import (
	"context"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// newIDRouter returns a router with RequestID and a route that records the ID its handler sees.
func newIDRouter(seen *string) *gin.Engine {
	router := gin.New()
	router.Use(RequestID())
	router.GET("/", func(c *gin.Context) {
		*seen = RequestIDFrom(c.Request.Context())
		c.Status(204)
	})
	return router
}

func TestRequestIDGeneratesOneWhenThereIsNone(t *testing.T) {
	var seen string
	router := newIDRouter(&seen)
	first := serve(router, "GET", "/").Header().Get(HeaderRequestID)
	if !isGeneratedID(first) || seen != first {
		t.Fatalf("the response must carry a generated ID and the handler must see it: header %q, handler %q", first, seen)
	}
	if second := serve(router, "GET", "/").Header().Get(HeaderRequestID); !isGeneratedID(second) || second == first {
		t.Fatalf("every request needs an ID of its own, got %q twice", first)
	}
}

func TestRequestIDKeepsAValidIncomingID(t *testing.T) {
	for _, id := range []string{"a", "abc-123_X.y", "550e8400-e29b-41d4-a716-446655440000", strings.Repeat("z", 64)} {
		var seen string
		response := serve(newIDRouter(&seen), "GET", "/", HeaderRequestID, id)
		if got := response.Header().Get(HeaderRequestID); got != id || seen != id {
			t.Fatalf("a valid incoming ID %q must be kept, got header %q and handler %q", id, got, seen)
		}
	}
}

// An ID that could break a log line or flood it is replaced, not repeated.
func TestRequestIDReplacesAnInvalidIncomingID(t *testing.T) {
	for _, id := range []string{"", strings.Repeat("z", 65), "has space", "line\nbreak", `quote"`, "请求", "semi;colon", "tab\there", "slash/x", "colon:x"} {
		var seen string
		response := serve(newIDRouter(&seen), "GET", "/", HeaderRequestID, id)
		got := response.Header().Get(HeaderRequestID)
		if !isGeneratedID(got) || got == id || seen != got {
			t.Fatalf("an invalid incoming ID %q must be replaced by a generated one, got header %q and handler %q", id, got, seen)
		}
	}
}

func TestRequestIDFromContext(t *testing.T) {
	if RequestIDFrom(context.Background()) != "" {
		t.Fatal("a context without a request ID must give an empty ID")
	}
	ctx := WithRequestID(context.Background(), "req-1")
	type otherKey struct{}
	ctx = context.WithValue(ctx, otherKey{}, "other")
	if RequestIDFrom(ctx) != "req-1" {
		t.Fatal("the ID must survive other values put in the context after it")
	}
}
