package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// TestHealthRoutesMySQLIntegration runs in a database of its own on the disposable MySQL server
// (GOSTREAM_TEST_MYSQL_DSN), which is dropped when the test ends.
func TestHealthRoutesMySQLIntegration(t *testing.T) {
	pool := mysqltest.New(t).DB
	router := newRouter(database.WrapSQL(pool), []byte("health-integration-test-jwt-secret-at-least-32-bytes"), newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, nil)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	client := &http.Client{Timeout: 3 * time.Second}
	probe := func(path string, wantCode int, status string) {
		t.Helper()
		response, err := client.Get(server.URL + path)
		if err != nil {
			t.Fatal("health HTTP request failed")
		}
		assertProbeResponse(t, response, wantCode, status, path != "/healthz")
	}
	probe("/healthz", 200, "ok")
	probe("/readyz", 200, "ok")
	probe("/healthz/mysql", 200, "ok")
	// Close only this test's pool: the MySQL probe must follow the database, the other two must not.
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	probe("/healthz/mysql", 503, "not_ready")
	probe("/readyz", 200, "ok")
	probe("/healthz", 200, "ok")
}
