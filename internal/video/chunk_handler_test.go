package video

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// newTestChunkRouter serves the chunk routes of service as userID, as the JWT middleware would;
// userID 0 stands for a route that forgot the middleware.
func newTestChunkRouter(service *ChunkService, userID uint64) *gin.Engine {
	return newTestChunkRouterWith(NewChunkHandler(service), userID)
}

func newTestChunkRouterWith(handler *ChunkHandler, userID uint64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if userID != 0 {
			c.Set("userID", userID)
		}
	})
	router.POST("/uploads/sessions", handler.Start)
	router.GET("/uploads/sessions/:id", handler.Status)
	router.POST("/uploads/sessions/:id/parts/:index", handler.SignChunk)
	router.PUT("/uploads/sessions/:id/chunks/:index", handler.UploadChunk)
	router.DELETE("/uploads/sessions/:id", handler.Cancel)
	router.POST("/uploads/sessions/:id/complete", handler.Complete)
	return router
}

func serveChunk(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

// chunkJSON decodes a response body into its fields.
func chunkJSON(t *testing.T, response *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatalf("the body must be a JSON object, got %q", response.Body.String())
	}
	return fields
}

// expectChunkSession checks that a response describes session: exactly these fields, and no user ID.
func expectChunkSession(t *testing.T, response *httptest.ResponseRecorder, session ChunkSession, received string) {
	t.Helper()
	fields := chunkJSON(t, response)
	want := map[string]string{
		"session_id": `"` + session.ID + `"`, "filename": `"` + session.Filename + `"`, "size": "10485761",
		"chunk_size": "5242880", "chunks": "3", "md5": `"` + testMD5 + `"`, "received": received,
		"state": `"uploading"`, "expires_at": `"2026-11-17T09:00:00Z"`, "direct": strconv.FormatBool(session.ObjectUpload != ""),
	}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Fatalf("the session must have exactly the fields %v, got %v", slices.Sorted(maps.Keys(want)), got)
	}
	for name, value := range want {
		if string(fields[name]) != value {
			t.Errorf("%s is %s, want %s", name, fields[name], value)
		}
	}
}

func TestChunkHandlerStart(t *testing.T) {
	store := &fakeChunkStore{}
	response := serveChunk(newTestChunkRouter(newTestChunkService(store, t.TempDir()), 7), http.MethodPost, "/uploads/sessions",
		`{"filename":"我的 demo.mp4","size":10485761,"md5":"`+testMD5+`"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("got %d %s, want 201", response.Code, response.Body.String())
	}
	if len(store.sessions) != 1 {
		t.Fatalf("one session must be stored, got %d", len(store.sessions))
	}
	for _, session := range store.sessions {
		if session.UserID != 7 {
			t.Fatalf("the session must belong to the signed-in user, got %d", session.UserID)
		}
		expectChunkSession(t, response, session, "[]")
	}
}

func TestChunkHandlerStartErrors(t *testing.T) {
	body := func(filename, size, digest string) string {
		return `{"filename":"` + filename + `","size":` + size + `,"md5":"` + digest + `"}`
	}
	for _, tc := range []struct {
		name     string
		storeErr error
		body     string
		want     int
		message  string
	}{
		{name: "not_json", body: "not json", want: 400, message: "请求体格式错误"},
		{name: "size_as_a_string", body: body("a.mp4", `"100"`, testMD5), want: 400, message: "请求体格式错误"},
		{name: "fractional_size", body: body("a.mp4", "1.5", testMD5), want: 400, message: "请求体格式错误"},
		{name: "not_an_mp4", body: body("a.mov", "100", testMD5), want: 400, message: ErrInvalidFilename.Error()},
		{name: "over_1_GiB", body: body("a.mp4", "1073741825", testMD5), want: 400, message: ErrInvalidFileSize.Error()},
		{name: "bad_md5", body: body("a.mp4", "100", "xyz"), want: 400, message: ErrInvalidMD5.Error()},
		{name: "three_unfinished_uploads", storeErr: ErrTooManyChunkSessions, body: body("a.mp4", "100", testMD5), want: 429, message: ErrTooManyChunkSessions.Error()},
		// Redis' own error stays in the log.
		{name: "redis_down", storeErr: errors.New("dial tcp redis:6379: connection refused"), body: body("a.mp4", "100", testMD5), want: 503, message: "上传服务暂时不可用，请稍后再试"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := serveChunk(newTestChunkRouter(newTestChunkService(&fakeChunkStore{err: tc.storeErr}, t.TempDir()), 7), http.MethodPost, "/uploads/sessions", tc.body)
			if response.Code != tc.want {
				t.Fatalf("got %d %s, want %d", response.Code, response.Body.String(), tc.want)
			}
			if got := string(chunkJSON(t, response)["error"]); got != `"`+tc.message+`"` {
				t.Fatalf("error %s, want %q", got, tc.message)
			}
		})
	}
	// Without a user the route forgot the JWT middleware: a server error, and nothing is stored.
	store := &fakeChunkStore{}
	if response := serveChunk(newTestChunkRouter(newTestChunkService(store, t.TempDir()), 0), http.MethodPost, "/uploads/sessions", body("a.mp4", "100", testMD5)); response.Code != http.StatusInternalServerError || len(store.sessions) != 0 {
		t.Fatalf("without a user: got %d and %d sessions, want 500 and none", response.Code, len(store.sessions))
	}
}

func TestChunkHandlerStatus(t *testing.T) {
	store := &fakeChunkStore{}
	session, err := newTestChunkService(store, t.TempDir()).Start(context.Background(), 7, "我的 demo.mp4", 2*ChunkSize+1, testMD5)
	if err != nil {
		t.Fatal(err)
	}
	expectNoStore := func(response *httptest.ResponseRecorder) {
		t.Helper()
		if response.Header().Get("Cache-Control") != "private, no-store" || response.Header().Get("Vary") != "Authorization" {
			t.Fatalf("a user's upload must not be cached, got Cache-Control %q and Vary %q", response.Header().Get("Cache-Control"), response.Header().Get("Vary"))
		}
	}
	owner := newTestChunkRouter(newTestChunkService(store, t.TempDir()), 7)
	path := "/uploads/sessions/" + session.ID
	// No chunk yet: an empty list, not null.
	response := serveChunk(owner, http.MethodGet, path, "")
	if response.Code != http.StatusOK {
		t.Fatalf("got %d %s, want 200", response.Code, response.Body.String())
	}
	expectNoStore(response)
	expectChunkSession(t, response, session, "[]")
	// The received chunks are passed on, so the page uploads only the missing ones.
	stored := store.sessions[session.ID]
	stored.Received = []int{0, 2}
	store.sessions[session.ID] = stored
	expectChunkSession(t, serveChunk(owner, http.MethodGet, path, ""), session, "[0,2]")

	// Someone else's session, a missing one and a malformed ID give the same 404.
	var bodies []string
	for _, response := range []*httptest.ResponseRecorder{
		serveChunk(newTestChunkRouter(newTestChunkService(store, t.TempDir()), 8), http.MethodGet, path, ""),
		serveChunk(owner, http.MethodGet, "/uploads/sessions/"+testChunkID(404), ""),
		serveChunk(owner, http.MethodGet, "/uploads/sessions/not-a-session", ""),
	} {
		if response.Code != http.StatusNotFound {
			t.Fatalf("got %d %s, want 404", response.Code, response.Body.String())
		}
		expectNoStore(response)
		bodies = append(bodies, response.Body.String())
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] || !strings.Contains(bodies[0], ErrChunkSessionNotFound.Error()) {
		t.Fatalf("every 404 must read the same, got %q", bodies)
	}
	// Redis' own error stays in the log.
	store.err = errors.New("redis: i/o timeout")
	response = serveChunk(owner, http.MethodGet, path, "")
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "redis") {
		t.Fatalf("got %d %s, want 503 without Redis' error", response.Code, response.Body.String())
	}
	store.err = nil
	if response := serveChunk(newTestChunkRouter(newTestChunkService(store, t.TempDir()), 0), http.MethodGet, path, ""); response.Code != http.StatusInternalServerError {
		t.Fatalf("without a user: got %d, want 500", response.Code)
	}
}

func TestChunkSessionJSON(t *testing.T) {
	// The expiry is written in UTC, in whole seconds, whatever the server's time zone.
	session := ChunkSession{ExpiresAt: time.Date(2026, 11, 17, 17, 0, 0, 750_000_000, time.FixedZone("UTC+8", 8*60*60)), UserID: 7}
	fields := chunkSessionJSON(session)
	if fields["expires_at"] != "2026-11-17T09:00:00Z" {
		t.Fatalf("expires_at %v, want 2026-11-17T09:00:00Z", fields["expires_at"])
	}
	if received, ok := fields["received"].([]int); !ok || received == nil || len(received) != 0 {
		t.Fatalf("received must be an empty list, got %#v", fields["received"])
	}
	for name := range fields {
		if strings.Contains(name, "user") {
			t.Fatalf("the response must not carry the user ID, found %s", name)
		}
	}
}
