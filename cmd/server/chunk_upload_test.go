package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"gostream/internal/auth"
)

// chunkRoutes are the five chunked upload routes, with a session ID in their path.
var chunkRoutes = []struct{ method, path string }{
	{http.MethodPost, "/uploads/sessions"},
	{http.MethodGet, "/uploads/sessions/" + strings.Repeat("a", 32)},
	{http.MethodPut, "/uploads/sessions/" + strings.Repeat("a", 32) + "/chunks/0"},
	{http.MethodDelete, "/uploads/sessions/" + strings.Repeat("a", 32)},
	{http.MethodPost, "/uploads/sessions/" + strings.Repeat("a", 32) + "/complete"},
}

// TestChunkUploadRoutes: chunked uploads exist only with Redis, where their sessions live; every
// route needs a login, and a session is visible to its creator only.
func TestChunkUploadRoutes(t *testing.T) {
	secret := []byte("test-only-jwt-secret-at-least-32-bytes")
	body := `{"filename":"demo.mp4","size":10485761,"md5":"0123456789abcdef0123456789abcdef"}`
	serve := func(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	// Without Redis there are no chunked uploads: the page keeps uploading in one request.
	withoutRedis := newRouter(nil, secret, newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, nil)
	for _, route := range chunkRoutes {
		if response := serve(withoutRedis, route.method, route.path, "", body); response.Code != http.StatusNotFound {
			t.Fatalf("without Redis %s %s must not exist, got %d", route.method, route.path, response.Code)
		}
	}

	redisServer := miniredis.RunT(t)
	redisClient := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { redisClient.Close() })
	router := newRouter(nil, secret, newTestFeedCursor(t), newTestStorage(t), redisClient, false, nil, nil, nil)
	sessions := &auth.RedisSessionStore{Client: redisClient}
	tokenFor := func(userID uint64) string {
		t.Helper()
		sessionID, _, err := sessions.Create(context.Background(), userID)
		if err != nil {
			t.Fatal(err)
		}
		token, err := auth.GenerateToken(userID, sessionID, secret)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	for _, route := range chunkRoutes {
		if response := serve(router, route.method, route.path, "", body); response.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s needs a login, got %d", route.method, route.path, response.Code)
		}
	}
	owner, other := tokenFor(7), tokenFor(8)
	response := serve(router, http.MethodPost, "/uploads/sessions", owner, body)
	if response.Code != http.StatusCreated {
		t.Fatalf("got %d %s, want 201", response.Code, response.Body.String())
	}
	var created struct {
		SessionID string    `json:"session_id"`
		Chunks    int       `json:"chunks"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || len(created.SessionID) != 32 || created.Chunks != 3 {
		t.Fatalf("unexpected session %s (%v)", response.Body.String(), err)
	}
	if left := time.Until(created.ExpiresAt); left < 24*time.Hour-time.Minute || left > 24*time.Hour {
		t.Fatalf("the session must expire 24 hours from now, at %v", created.ExpiresAt)
	}
	// The session is in Redis and expires there by itself, by the API's real clock.
	if ttl := redisServer.TTL("gostream:upload:v1:session:" + created.SessionID); ttl < 24*time.Hour-time.Minute || ttl > 24*time.Hour {
		t.Fatalf("the session must expire in Redis in 24 hours, TTL %v", ttl)
	}
	path := "/uploads/sessions/" + created.SessionID
	if response := serve(router, http.MethodGet, path, "", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("reading an upload needs a login, got %d", response.Code)
	}
	if response := serve(router, http.MethodGet, path, owner, ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"received":[]`) {
		t.Fatalf("the owner must read the session, got %d %s", response.Code, response.Body.String())
	}
	if response := serve(router, http.MethodGet, path, other, ""); response.Code != http.StatusNotFound {
		t.Fatalf("another user must not see the session, got %d", response.Code)
	}
	// Someone else's upload cannot be completed, and the owner's only once every chunk is in.
	if response := serve(router, http.MethodPost, path+"/complete", other, ""); response.Code != http.StatusNotFound {
		t.Fatalf("another user must not complete the upload, got %d", response.Code)
	}
	if response := serve(router, http.MethodPost, path+"/complete", owner, ""); response.Code != http.StatusConflict {
		t.Fatalf("an upload without its chunks cannot be completed, got %d %s", response.Code, response.Body.String())
	}
}
