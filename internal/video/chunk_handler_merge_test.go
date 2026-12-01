package video

import (
	"bytes"
	"errors"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChunkHandlerComplete(t *testing.T) {
	store, uploads := &fakeChunkStore{}, &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putMergeSession(t, store, service, 1, 7)
	owner := newTestChunkRouter(service, 7)
	path := "/uploads/sessions/" + session.ID + "/complete"
	// The same answer as a plain upload, so publishing works the same afterwards; again the same.
	response := serveChunk(owner, http.MethodPost, path, "")
	if response.Code != http.StatusOK {
		t.Fatalf("got %d %s, want 200", response.Code, response.Body.String())
	}
	fields := chunkJSON(t, response)
	want := map[string]string{
		"filename": `"合并.mp4"`, "saved_name": `"` + session.ID + `.mp4"`, "size": "70",
		"play_url": `"/media/videos/` + session.ID + `.mp4"`,
	}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Fatalf("the answer must have exactly the fields %v, got %v", slices.Sorted(maps.Keys(want)), got)
	}
	for name, value := range want {
		if string(fields[name]) != value {
			t.Errorf("%s is %s, want %s", name, fields[name], value)
		}
	}
	first := response.Body.String()
	if again := serveChunk(owner, http.MethodPost, path, ""); again.Code != http.StatusOK || again.Body.String() != first {
		t.Fatalf("completing again: got %d %s, want the same answer", again.Code, again.Body.String())
	}
	expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
	// Someone else's upload reads like a missing one.
	expectChunkError(t, serveChunk(newTestChunkRouter(service, 8), http.MethodPost, path, ""), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	expectChunkError(t, serveChunk(owner, http.MethodPost, "/uploads/sessions/"+testChunkID(404)+"/complete", ""), http.StatusNotFound, ErrChunkSessionNotFound.Error())
	// A chunk missing, and another request merging: both 409, each with its own message.
	missing := putMergeSession(t, store, service, 2, 7)
	stored := store.sessions[missing.ID]
	stored.Received = []int{0, 1}
	store.sessions[missing.ID] = stored
	expectChunkError(t, serveChunk(owner, http.MethodPost, "/uploads/sessions/"+missing.ID+"/complete", ""), http.StatusConflict, ErrChunksMissing.Error())
	merging := putMergeSession(t, store, service, 3, 7)
	store.lock(merging.ID, "another-request", chunkTestNow.Add(time.Minute))
	expectChunkError(t, serveChunk(owner, http.MethodPost, "/uploads/sessions/"+merging.ID+"/complete", ""), http.StatusConflict, ErrChunkSessionMerging.Error())
	if response := serveChunk(newTestChunkRouter(service, 0), http.MethodPost, "/uploads/sessions/"+merging.ID+"/complete", ""); response.Code != http.StatusInternalServerError {
		t.Fatalf("without a user: got %d, want 500", response.Code)
	}
}

func TestChunkHandlerCompleteErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		damage  func(t *testing.T, service *ChunkService, store *fakeChunkStore, uploads *fakeUploads, id string)
		status  int
		message string
	}{
		// Which chunk and how many bytes stay in the log: the browser can only upload again.
		{name: "wrong_md5", status: http.StatusBadRequest, message: ErrMergedFileMismatch.Error(),
			damage: func(_ *testing.T, _ *ChunkService, store *fakeChunkStore, _ *fakeUploads, id string) {
				session := store.sessions[id]
				session.MD5 = md5Hex([]byte("another file"))
				store.sessions[id] = session
			}},
		{name: "wrong_length", status: http.StatusBadRequest, message: ErrMergedFileMismatch.Error(),
			damage: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, id string) {
				writeFile(t, filepath.Join(service.sessionDir(id), "2.part"), []byte("12345"))
			}},
		{name: "not_an_mp4", status: http.StatusUnsupportedMediaType, message: ErrNotMP4.Error(),
			damage: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, id string) {
				writeFile(t, filepath.Join(service.sessionDir(id), "0.part"), bytes.Repeat([]byte("<"), 32))
			}},
		// MySQL's and Redis' own errors stay in the log too.
		{name: "mysql_down", status: http.StatusServiceUnavailable, message: "上传服务暂时不可用，请稍后再试",
			damage: func(_ *testing.T, _ *ChunkService, _ *fakeChunkStore, uploads *fakeUploads, _ string) {
				uploads.err = errors.New("Error 1045: Access denied for user 'gostream'")
			}},
		{name: "redis_down", status: http.StatusServiceUnavailable, message: "上传服务暂时不可用，请稍后再试",
			damage: func(_ *testing.T, _ *ChunkService, store *fakeChunkStore, _ *fakeUploads, _ string) {
				store.beginErr = errors.New("redis: connection refused")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, uploads := &fakeChunkStore{}, &fakeUploads{}
			service := newMergeService(t, store, uploads)
			session := putMergeSession(t, store, service, 1, 7)
			tc.damage(t, service, store, uploads, session.ID)
			response := serveChunk(newTestChunkRouter(service, 7), http.MethodPost, "/uploads/sessions/"+session.ID+"/complete", "")
			if response.Code != tc.status {
				t.Fatalf("got %d %s, want %d", response.Code, response.Body.String(), tc.status)
			}
			if got := string(chunkJSON(t, response)["error"]); got != `"`+tc.message+`"` {
				t.Fatalf("error %s, want %q", got, tc.message)
			}
			for _, leak := range []string{".part", "字节", "1045", "redis"} {
				if strings.Contains(response.Body.String(), leak) {
					t.Fatalf("%q must stay in the log: %s", leak, response.Body.String())
				}
			}
		})
	}
}
