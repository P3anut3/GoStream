package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"gostream/internal/auth"
	"gostream/internal/video"
)

func chunkMD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// TestChunkedUploadThroughTheRouter runs a chunked upload against the real router, miniredis and a
// temporary chunk directory: starting it, its chunks out of order and one of them twice, a chunk
// that does not match its digest, the progress, the chunks on disk, cancelling, and the slot that
// cancelling frees.
func TestChunkedUploadThroughTheRouter(t *testing.T) {
	secret := []byte("test-only-jwt-secret-at-least-32-bytes")
	redisServer := miniredis.RunT(t)
	redisClient := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { redisClient.Close() })
	storage := newTestStorage(t)
	router := newRouter(nil, secret, newTestFeedCursor(t), storage, redisClient, false, nil, nil, nil)
	sessionID, _, err := (&auth.RedisSessionStore{Client: redisClient}).Create(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.GenerateToken(7, sessionID, secret)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(method, path string, body []byte, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		for name, value := range header {
			request.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	start := func(want int) string {
		t.Helper()
		response := serve(http.MethodPost, "/uploads/sessions", fmt.Appendf(nil, `{"filename":"flow.mp4","size":%d,"md5":"%s"}`, 2*video.ChunkSize+10, chunkMD5([]byte("whole file"))), map[string]string{"Content-Type": "application/json"})
		if response.Code != want {
			t.Fatalf("starting an upload: got %d %s, want %d", response.Code, response.Body.String(), want)
		}
		var created struct {
			SessionID string `json:"session_id"`
		}
		json.Unmarshal(response.Body.Bytes(), &created)
		return created.SessionID
	}
	// A file of two full chunks and 10 bytes.
	file := make([]byte, 2*video.ChunkSize+10)
	for i := range file {
		file[i] = byte(i % 251)
	}
	chunk := func(index int) []byte { return file[index*video.ChunkSize : min((index+1)*video.ChunkSize, len(file))] }
	id := start(http.StatusCreated)
	put := func(index int, body []byte, digest string) int {
		t.Helper()
		return serve(http.MethodPut, fmt.Sprintf("/uploads/sessions/%s/chunks/%d", id, index), body, map[string]string{"X-Chunk-MD5": digest, "Content-Type": "application/octet-stream"}).Code
	}
	for _, index := range []int{2, 0, 2, 1} {
		if code := put(index, chunk(index), chunkMD5(chunk(index))); code != http.StatusNoContent {
			t.Fatalf("chunk %d: got %d, want 204", index, code)
		}
	}
	if code := put(1, chunk(1), chunkMD5(chunk(0))); code != http.StatusBadRequest {
		t.Fatalf("a chunk that does not match its digest must be refused, got %d", code)
	}
	response := serve(http.MethodGet, "/uploads/sessions/"+id, nil, nil)
	var progress struct {
		Received []int `json:"received"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &progress); response.Code != http.StatusOK || err != nil || !slices.Equal(progress.Received, []int{0, 1, 2}) {
		t.Fatalf("the progress must show every chunk, got %d %s", response.Code, response.Body.String())
	}
	// The chunks on disk, in order, are the file.
	var joined []byte
	for index := range 3 {
		data, err := os.ReadFile(filepath.Join(storage.ChunkDir, id, fmt.Sprintf("%d.part", index)))
		if err != nil {
			t.Fatal(err)
		}
		joined = append(joined, data...)
	}
	if !bytes.Equal(joined, file) {
		t.Fatal("the saved chunks must add up to the file")
	}
	// Cancelling removes the session and its chunks.
	if response := serve(http.MethodDelete, "/uploads/sessions/"+id, nil, nil); response.Code != http.StatusNoContent {
		t.Fatalf("cancelling: got %d %s, want 204", response.Code, response.Body.String())
	}
	if response := serve(http.MethodGet, "/uploads/sessions/"+id, nil, nil); response.Code != http.StatusNotFound {
		t.Fatalf("a cancelled upload must be gone, got %d", response.Code)
	}
	if code := put(0, chunk(0), chunkMD5(chunk(0))); code != http.StatusNotFound {
		t.Fatalf("a cancelled upload takes no chunks, got %d", code)
	}
	if _, err := os.Stat(filepath.Join(storage.ChunkDir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelling must remove the chunks")
	}
	// The cancelled upload freed its slot: three can start again, a fourth cannot.
	for range 3 {
		start(http.StatusCreated)
	}
	start(http.StatusTooManyRequests)
}
