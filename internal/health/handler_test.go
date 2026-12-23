package health

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The gateway asks /readyz every second and sends new requests only to instances that answer 200.
func TestGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ask := func(gate *Gate) *httptest.ResponseRecorder {
		router := gin.New()
		router.GET("/readyz", gate.Ready)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("the answer must not be cached")
		}
		return response
	}
	if response := ask(nil); response.Code != http.StatusOK {
		t.Fatalf("a nil gate is always open, got %d", response.Code)
	}
	gate := &Gate{}
	if response := ask(gate); response.Code != http.StatusOK || response.Body.String() != `{"status":"ok"}` {
		t.Fatalf("a new gate is open, got %d %s", response.Code, response.Body)
	}
	gate.Close()
	gate.Close() // closing twice changes nothing
	if response := ask(gate); response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"status":"draining"}` {
		t.Fatalf("a closed gate must say so, got %d %s", response.Code, response.Body)
	}
}
