package video

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// putChunk sends chunk index of the session with the digest in X-Chunk-MD5, written in lower case
// as browsers send header names; an empty digest leaves the header out.
func putChunk(router http.Handler, id, index, digest string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPut, "/uploads/sessions/"+id+"/chunks/"+index, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/octet-stream")
	if digest != "" {
		request.Header.Set("x-chunk-md5", digest)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

// expectChunkError checks the status and that the error message contains want.
func expectChunkError(t *testing.T, response *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("got %d %s, want %d", response.Code, response.Body.String(), status)
	}
	if message := string(chunkJSON(t, response)["error"]); !strings.Contains(message, want) {
		t.Fatalf("error %s must contain %q", message, want)
	}
}

func TestChunkHandlerUploadChunk(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	session := putChunkSession(store, 1, 7)
	owner := newTestChunkRouter(service, 7)
	// The chunk is saved, and the same chunk again is the same success; 204 has no body.
	for range 2 {
		response := putChunk(owner, session.ID, "2", md5Hex(smallChunk(2)), smallChunk(2))
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Fatalf("got %d %q, want 204 without a body", response.Code, response.Body.String())
		}
	}
	expectFile(t, filepath.Join(dir, session.ID, "2.part"), smallChunk(2))
	for _, tc := range []struct {
		name, index, digest string
		body                []byte
		want                string
	}{
		{name: "index_not_a_number", index: "abc", digest: md5Hex(smallChunk(2)), body: smallChunk(2), want: ErrInvalidChunkIndex.Error()},
		{name: "index_past_the_end", index: "3", digest: md5Hex(smallChunk(2)), body: smallChunk(2), want: ErrInvalidChunkIndex.Error()},
		{name: "no_md5", index: "2", body: smallChunk(2), want: ErrInvalidMD5.Error()},
		{name: "wrong_size", index: "2", digest: md5Hex([]byte("8")), body: []byte("8"), want: "第 2 片应该正好是 2 字节"},
		{name: "wrong_md5", index: "2", digest: md5Hex([]byte("98")), body: smallChunk(2), want: ErrChunkMD5Mismatch.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectChunkError(t, putChunk(owner, session.ID, tc.index, tc.digest, tc.body), http.StatusBadRequest, tc.want)
		})
	}
	// Someone else's session reads like a missing one.
	expectChunkError(t, putChunk(newTestChunkRouter(service, 8), session.ID, "0", md5Hex(smallChunk(0)), smallChunk(0)), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	expectChunkError(t, putChunk(owner, testChunkID(404), "0", md5Hex(smallChunk(0)), smallChunk(0)), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	if _, err := os.Stat(filepath.Join(dir, session.ID, "0.part")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused chunk must not be saved")
	}
	// A session being merged takes no more chunks.
	store.setState(session.ID, "merging")
	expectChunkError(t, putChunk(owner, session.ID, "0", md5Hex(smallChunk(0)), smallChunk(0)), http.StatusConflict, ErrChunkSessionNotUploading.Error())
	// Redis' own error stays in the log.
	store.setState(session.ID, ChunkStateUploading)
	store.err = errors.New("redis: i/o timeout")
	response := putChunk(owner, session.ID, "0", md5Hex(smallChunk(0)), smallChunk(0))
	expectChunkError(t, response, http.StatusServiceUnavailable, "上传服务暂时不可用")
	if strings.Contains(response.Body.String(), "redis") {
		t.Fatalf("Redis' error must not reach the client: %s", response.Body.String())
	}
	store.err = nil
	if response := putChunk(newTestChunkRouter(service, 0), session.ID, "0", md5Hex(smallChunk(0)), smallChunk(0)); response.Code != http.StatusInternalServerError {
		t.Fatalf("without a user: got %d, want 500", response.Code)
	}
}

func TestChunkHandlerCancel(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	session := putChunkSession(store, 1, 7)
	if err := service.UploadChunk(context.Background(), 7, session.ID, 0, md5Hex(smallChunk(0)), bytes.NewReader(smallChunk(0))); err != nil {
		t.Fatal(err)
	}
	owner := newTestChunkRouter(service, 7)
	path := "/uploads/sessions/" + session.ID
	// Someone else cannot cancel it.
	expectChunkError(t, serveChunk(newTestChunkRouter(service, 8), http.MethodDelete, path, ""), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	expectFile(t, filepath.Join(dir, session.ID, "0.part"), smallChunk(0))
	// The owner can, once: 204 without a body, and the chunks are gone.
	response := serveChunk(owner, http.MethodDelete, path, "")
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
		t.Fatalf("got %d %q, want 204 without a body", response.Code, response.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, session.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelling must remove the chunks")
	}
	expectChunkError(t, serveChunk(owner, http.MethodDelete, path, ""), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	// A session being merged is not cancelled.
	merging := putChunkSession(store, 2, 7)
	store.setState(merging.ID, "merging")
	expectChunkError(t, serveChunk(owner, http.MethodDelete, "/uploads/sessions/"+merging.ID, ""), http.StatusConflict, ErrChunkSessionNotUploading.Error())
	// Redis' own error stays in the log.
	store.setState(merging.ID, ChunkStateUploading)
	store.deleteErr = errors.New("redis: i/o timeout")
	response = serveChunk(owner, http.MethodDelete, "/uploads/sessions/"+merging.ID, "")
	expectChunkError(t, response, http.StatusServiceUnavailable, "上传服务暂时不可用")
	if strings.Contains(response.Body.String(), "redis") {
		t.Fatalf("Redis' error must not reach the client: %s", response.Body.String())
	}
	if response := serveChunk(newTestChunkRouter(service, 0), http.MethodDelete, "/uploads/sessions/"+merging.ID, ""); response.Code != http.StatusInternalServerError {
		t.Fatalf("without a user: got %d, want 500", response.Code)
	}
}
