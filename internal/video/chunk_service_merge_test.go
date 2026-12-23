package video

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeUploads records the merged videos it is asked to record; err, when set, fails every call, and
// onAdd runs in every call before it returns. It is safe for concurrent use.
type fakeUploads struct {
	mu      sync.Mutex
	added   []string // "userID savedName" of every call, in order
	removed []string // the same for RemoveMergedVideo
	onAdd   func(ctx context.Context, savedName string)
	err     error
}

func (f *fakeUploads) RemoveMergedVideo(_ context.Context, userID uint64, savedName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, fmt.Sprintf("%d %s", userID, savedName))
	return nil
}

func (f *fakeUploads) AddMergedVideo(ctx context.Context, userID uint64, savedName string) error {
	f.mu.Lock()
	f.added = append(f.added, fmt.Sprintf("%d %s", userID, savedName))
	onAdd, err := f.onAdd, f.err
	f.mu.Unlock()
	if onAdd != nil {
		onAdd(ctx, savedName)
	}
	return err
}

func (f *fakeUploads) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.added)
}

// newMergeService returns a service over store and uploads, with chunk and video directories of its
// own and its clock at chunkTestNow.
func newMergeService(t *testing.T, store ChunkStore, uploads UploadRecorder) *ChunkService {
	t.Helper()
	root := t.TempDir()
	service := NewChunkService(store, uploads, filepath.Join(root, "chunks"), filepath.Join(root, "videos"))
	service.now = func() time.Time { return chunkTestNow }
	return service
}

// putMergeSession stores a session of userID for mergeFile with every chunk received, and saves its
// chunks into the service's chunk directory.
func putMergeSession(t *testing.T, store *fakeChunkStore, service *ChunkService, n int, userID uint64) ChunkSession {
	t.Helper()
	session := mergeSession(n, userID)
	if store.sessions == nil {
		store.sessions = map[string]ChunkSession{}
	}
	store.sessions[session.ID] = session
	writeMergeChunks(t, service.sessionDir(session.ID))
	return session
}

// expectChunksKept checks that the session's chunks are still there, without a merged file next to them.
func expectChunksKept(t *testing.T, service *ChunkService, id string) {
	t.Helper()
	if names := dirNames(t, service.sessionDir(id)); !slices.Equal(names, []string{"0.part", "1.part", "2.part"}) {
		t.Fatalf("the chunks must stay for another try, without a merged file, found %v", names)
	}
}

func TestChunkServiceComplete(t *testing.T) {
	store, uploads := &fakeChunkStore{}, &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putMergeSession(t, store, service, 1, 7)
	ctx := context.Background()
	got, err := service.Complete(ctx, 7, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := MergedVideo{Filename: "合并.mp4", SavedName: session.ID + ".mp4", Size: 70}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// The video sits in the video directory under the session's ID, recorded as the user's upload.
	expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
	if calls := uploads.calls(); !slices.Equal(calls, []string{"7 " + session.ID + ".mp4"}) {
		t.Fatalf("the video must be recorded once for its owner, got %v", calls)
	}
	// The lock was taken at the service's now for two minutes, with a random token, which finishing used.
	if len(store.begins) != 1 || !store.begins[0].now.Equal(chunkTestNow) || !store.begins[0].lockUntil.Equal(chunkTestNow.Add(2*time.Minute)) || !isLowerHex32(store.begins[0].token) {
		t.Fatalf("unexpected lock %+v", store.begins)
	}
	if len(store.finishes) != 1 || store.finishes[0].token != store.begins[0].token || len(store.releases) != 0 {
		t.Fatalf("the merge must finish with its own token and release nothing, finished %+v, released %+v", store.finishes, store.releases)
	}
	if store.sessions[session.ID].State != ChunkStateCompleted {
		t.Fatalf("the session must be completed, got %q", store.sessions[session.ID].State)
	}
	// The chunks are no longer needed.
	if _, err := os.Stat(service.sessionDir(session.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the chunks must be removed after the merge")
	}
	// Completing again returns the same video without merging again.
	again, err := service.Complete(ctx, 7, session.ID)
	if err != nil || again != want {
		t.Fatalf("completing again: got %+v (%v), want %+v", again, err, want)
	}
	if len(store.begins) != 1 || len(uploads.calls()) != 1 {
		t.Fatal("a completed upload must not be merged again")
	}
	if names := dirNames(t, service.videoDir); !slices.Equal(names, []string{session.ID + ".mp4"}) {
		t.Fatalf("only the video may be in the video directory, found %v", names)
	}
	// Every merge takes the lock with a token of its own: one whose lock ran out cannot pass for
	// the request that took it over.
	other := putMergeSession(t, store, service, 2, 7)
	if _, err := service.Complete(ctx, 7, other.ID); err != nil {
		t.Fatal(err)
	}
	if len(store.begins) != 2 || store.begins[1].token == store.begins[0].token || !isLowerHex32(store.begins[1].token) {
		t.Fatalf("every merge needs a token of its own, got %+v", store.begins)
	}
}

// TestChunkServiceCompleteWritesInOrder: the record first, then the file, then the mark. Whatever
// a crash leaves between two steps, nothing is left that nobody can clean up.
func TestChunkServiceCompleteWritesInOrder(t *testing.T) {
	store, uploads := &fakeChunkStore{}, &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putMergeSession(t, store, service, 1, 7)
	video := filepath.Join(service.videoDir, session.ID+".mp4")
	recorded := false
	uploads.onAdd = func(context.Context, string) {
		recorded = true
		// The file is merged and checked, but not yet in the public video directory.
		if _, err := os.Stat(video); !errors.Is(err, os.ErrNotExist) {
			t.Error("the record must be written before the file is moved into the video directory")
		}
		var merged []string
		for _, name := range dirNames(t, service.sessionDir(session.ID)) {
			if strings.HasPrefix(name, "merge-") {
				merged = append(merged, name)
			}
		}
		if len(merged) != 1 {
			t.Errorf("one merged file must wait in the session's directory, found %v", merged)
			return
		}
		if data, err := os.ReadFile(filepath.Join(service.sessionDir(session.ID), merged[0])); err != nil || !bytes.Equal(data, mergeFile) {
			t.Errorf("the merged file must be complete before it is recorded (%v)", err)
		}
	}
	store.onFinish = func(ChunkSession) {
		if !recorded {
			t.Error("the session must be marked completed after the record")
		}
		if data, err := os.ReadFile(video); err != nil || !bytes.Equal(data, mergeFile) {
			t.Errorf("the session must be marked completed after the file is in place (%v)", err)
		}
	}
	if _, err := service.Complete(context.Background(), 7, session.ID); err != nil {
		t.Fatal(err)
	}
}

func TestChunkServiceCompleteRefusesBeforeMerging(t *testing.T) {
	store, uploads := &fakeChunkStore{}, &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putMergeSession(t, store, service, 1, 7)
	ctx := context.Background()
	// Someone else's session, a missing one and malformed IDs read alike, and nothing is locked.
	for _, tc := range []struct {
		user uint64
		id   string
	}{{8, session.ID}, {7, testChunkID(404)}, {7, ""}, {7, "../" + session.ID[3:]}} {
		if _, err := service.Complete(ctx, tc.user, tc.id); !errors.Is(err, ErrChunkSessionNotFound) {
			t.Fatalf("user %d completing %q: got %v, want ErrChunkSessionNotFound", tc.user, tc.id, err)
		}
	}
	// A chunk still missing.
	missing := putMergeSession(t, store, service, 2, 7)
	stored := store.sessions[missing.ID]
	stored.Received = []int{0, 2}
	store.sessions[missing.ID] = stored
	if _, err := service.Complete(ctx, 7, missing.ID); !errors.Is(err, ErrChunksMissing) {
		t.Fatalf("got %v, want ErrChunksMissing", err)
	}
	if len(store.begins) != 0 {
		t.Fatalf("nothing may be locked, got %+v", store.begins)
	}
	// Another request is merging, and its lock still holds.
	store.lock(session.ID, "another-request", chunkTestNow.Add(time.Minute))
	if _, err := service.Complete(ctx, 7, session.ID); !errors.Is(err, ErrChunkSessionMerging) {
		t.Fatalf("got %v, want ErrChunkSessionMerging", err)
	}
	if len(store.releases) != 0 || store.tokens[session.ID] != "another-request" {
		t.Fatal("a refused merge must leave the other request's lock alone")
	}
	// A failing store is passed on, and is not one of the answers above.
	store.sessions[session.ID] = session
	boom := errors.New("redis: i/o timeout")
	store.beginErr = boom
	if _, err := service.Complete(ctx, 7, session.ID); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the store's error", err)
	}
	store.beginErr, store.err = nil, boom
	if _, err := service.Complete(ctx, 7, session.ID); !errors.Is(err, boom) || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want the store's error", err)
	}
	// Nothing was merged or recorded, and the chunks are where they were.
	if len(uploads.calls()) != 0 || len(dirNames(t, service.videoDir)) != 0 {
		t.Fatal("a refused merge must not write anything")
	}
	expectChunksKept(t, service, session.ID)
	expectChunksKept(t, service, missing.ID)
}

// TestChunkServiceCompleteDeletesBadUploads: a file that fails its checks would fail them again, so
// the upload is deleted like a cancelled one and its slot freed.
func TestChunkServiceCompleteDeletesBadUploads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, service *ChunkService, store *fakeChunkStore, id string)
		want   error
	}{
		{name: "not_an_mp4", want: ErrNotMP4, damage: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, id string) {
			writeFile(t, filepath.Join(service.sessionDir(id), "0.part"), bytes.Repeat([]byte("x"), 32))
		}},
		{name: "a_chunk_of_the_wrong_length", want: ErrMergedFileMismatch, damage: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, id string) {
			writeFile(t, filepath.Join(service.sessionDir(id), "1.part"), mergeChunk(1)[:31])
		}},
		{name: "another_md5", want: ErrMergedFileMismatch, damage: func(_ *testing.T, _ *ChunkService, store *fakeChunkStore, id string) {
			session := store.sessions[id]
			session.MD5 = md5Hex([]byte("the file the browser claimed"))
			store.sessions[id] = session
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, uploads := &fakeChunkStore{}, &fakeUploads{}
			service := newMergeService(t, store, uploads)
			session := putMergeSession(t, store, service, 1, 7)
			tc.damage(t, service, store, session.ID)
			if _, err := service.Complete(context.Background(), 7, session.ID); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			// The lock is released first, so that the session can be deleted like a cancelled one.
			if len(store.releases) != 1 || store.releases[0].token != store.begins[0].token {
				t.Fatalf("the merge must release its own lock, released %+v", store.releases)
			}
			if !slices.Equal(store.deleted, []string{session.ID}) {
				t.Fatalf("the upload must be deleted, deleted %v", store.deleted)
			}
			for name, ctx := range map[string]context.Context{"releasing": store.releaseCtx, "deleting": store.deleteCtx} {
				if _, ok := ctx.Deadline(); ok || ctx.Err() != nil {
					t.Fatalf("%s must not end with the merge's minute", name)
				}
			}
			if _, err := os.Stat(service.sessionDir(session.ID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("its chunks must be removed")
			}
			if len(uploads.calls()) != 0 || len(dirNames(t, service.videoDir)) != 0 {
				t.Fatal("a file that fails its checks must be neither recorded nor moved into the video directory")
			}
		})
	}
}

// TestChunkServiceCompleteKeepsTheUploadOnOtherErrors: a disk, Redis or MySQL error may pass, so the
// lock is released, the chunks stay and the next try merges again.
func TestChunkServiceCompleteKeepsTheUploadOnOtherErrors(t *testing.T) {
	boom := errors.New("database is down")
	for _, tc := range []struct {
		name  string
		fail  func(t *testing.T, service *ChunkService, store *fakeChunkStore, uploads *fakeUploads, id string)
		mend  func(t *testing.T, service *ChunkService, store *fakeChunkStore, uploads *fakeUploads, id string)
		tried bool // whether the failed try got as far as recording the video
		moved bool // whether the failed try moved the file into the video directory
	}{
		{name: "the_record_cannot_be_written", tried: true,
			fail: func(_ *testing.T, _ *ChunkService, _ *fakeChunkStore, uploads *fakeUploads, _ string) {
				uploads.err = boom
			},
			mend: func(_ *testing.T, _ *ChunkService, _ *fakeChunkStore, uploads *fakeUploads, _ string) {
				uploads.err = nil
			},
		},
		{name: "a_chunk_cannot_be_read",
			fail: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, id string) {
				if err := os.Rename(filepath.Join(service.sessionDir(id), "1.part"), filepath.Join(service.sessionDir(id), "1.away")); err != nil {
					t.Fatal(err)
				}
			},
			mend: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, id string) {
				if err := os.Rename(filepath.Join(service.sessionDir(id), "1.away"), filepath.Join(service.sessionDir(id), "1.part")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "the_video_directory_cannot_be_made", tried: true,
			fail: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, _ string) {
				writeFile(t, service.videoDir, nil) // a file where the directory belongs
			},
			mend: func(t *testing.T, service *ChunkService, _ *fakeChunkStore, _ *fakeUploads, _ string) {
				if err := os.Remove(service.videoDir); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "the_session_cannot_be_marked", tried: true, moved: true,
			fail: func(_ *testing.T, _ *ChunkService, store *fakeChunkStore, _ *fakeUploads, _ string) {
				store.finishErr = boom
			},
			mend: func(_ *testing.T, _ *ChunkService, store *fakeChunkStore, _ *fakeUploads, _ string) {
				store.finishErr = nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, uploads := &fakeChunkStore{}, &fakeUploads{}
			service := newMergeService(t, store, uploads)
			session := putMergeSession(t, store, service, 1, 7)
			ctx := context.Background()
			tc.fail(t, service, store, uploads, session.ID)
			_, err := service.Complete(ctx, 7, session.ID)
			if err == nil || errors.Is(err, ErrMergedFileMismatch) || errors.Is(err, ErrNotMP4) || errors.Is(err, ErrChunkSessionMerging) {
				t.Fatalf("got %v, want an error that is neither the file's fault nor a lock", err)
			}
			// The session takes chunks again and keeps its slot and its chunks; nothing is deleted.
			if store.sessions[session.ID].State != ChunkStateUploading || len(store.deleted) != 0 {
				t.Fatalf("the upload must be back to uploading, got %q, deleted %v", store.sessions[session.ID].State, store.deleted)
			}
			if len(store.releases) != 1 || store.releases[0].token != store.begins[0].token {
				t.Fatalf("the merge must release its own lock, released %+v", store.releases)
			}
			if _, ok := store.releaseCtx.Deadline(); ok {
				t.Fatal("releasing the lock must not end with the merge's minute")
			}
			if tried := len(uploads.calls()) == 1; tried != tc.tried {
				t.Fatalf("records tried %v, want a try: %v", uploads.calls(), tc.tried)
			}
			_, statErr := os.Stat(filepath.Join(service.videoDir, session.ID+".mp4"))
			if moved := statErr == nil; moved != tc.moved {
				t.Fatalf("the file was moved: %v, want %v", moved, tc.moved)
			}
			if tc.name != "a_chunk_cannot_be_read" {
				expectChunksKept(t, service, session.ID)
			}
			// Once the trouble passes, the next try merges again and gets the same video.
			tc.mend(t, service, store, uploads, session.ID)
			got, err := service.Complete(ctx, 7, session.ID)
			if err != nil || got.SavedName != session.ID+".mp4" {
				t.Fatalf("the next try must merge: got %+v (%v)", got, err)
			}
			expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
			if store.sessions[session.ID].State != ChunkStateCompleted {
				t.Fatalf("got state %q, want completed", store.sessions[session.ID].State)
			}
		})
	}
}

// TestChunkServiceCompleteAfterTheLockWasTakenOver: a merge so slow that its lock ran out finds
// another request holding the lock, or already done, when it wants to mark the session.
func TestChunkServiceCompleteAfterTheLockWasTakenOver(t *testing.T) {
	ctx := context.Background()
	t.Run("still_merging", func(t *testing.T) {
		store, uploads := &fakeChunkStore{}, &fakeUploads{}
		service := newMergeService(t, store, uploads)
		session := putMergeSession(t, store, service, 1, 7)
		uploads.onAdd = func(context.Context, string) {
			store.lock(session.ID, "another-request", chunkTestNow.Add(3*time.Minute))
		}
		if _, err := service.Complete(ctx, 7, session.ID); !errors.Is(err, ErrChunkSessionMerging) {
			t.Fatalf("got %v, want ErrChunkSessionMerging", err)
		}
		// The other request keeps its lock; the file and record this one left are the same it writes.
		if store.sessions[session.ID].State != ChunkStateMerging || store.tokens[session.ID] != "another-request" {
			t.Fatal("the request that lost its lock must leave the new holder alone")
		}
		expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
		expectChunksKept(t, service, session.ID)
	})
	t.Run("already_done", func(t *testing.T) {
		store, uploads := &fakeChunkStore{}, &fakeUploads{}
		service := newMergeService(t, store, uploads)
		session := putMergeSession(t, store, service, 1, 7)
		uploads.onAdd = func(context.Context, string) { store.setState(session.ID, ChunkStateCompleted) }
		got, err := service.Complete(ctx, 7, session.ID)
		if err != nil || got.SavedName != session.ID+".mp4" {
			t.Fatalf("an upload another request completed is a success, got %+v (%v)", got, err)
		}
		if _, err := os.Stat(service.sessionDir(session.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the chunks must be removed")
		}
	})
	t.Run("completed_before_the_lock", func(t *testing.T) {
		// Completed between reading the session and taking the lock.
		store, uploads := &fakeChunkStore{}, &fakeUploads{}
		service := newMergeService(t, store, uploads)
		session := putMergeSession(t, store, service, 1, 7)
		store.beginErr = errChunkSessionCompleted
		got, err := service.Complete(ctx, 7, session.ID)
		if err != nil || got.SavedName != session.ID+".mp4" || len(uploads.calls()) != 0 {
			t.Fatalf("got %+v (%v) with records %v, want the video without merging", got, err, uploads.calls())
		}
	})
}

// TestChunkServiceCompleteOutlivesTheRequest: a browser that goes away while its upload is being
// merged does not stop the merge, which has a minute of its own.
func TestChunkServiceCompleteOutlivesTheRequest(t *testing.T) {
	store, uploads := &fakeChunkStore{}, &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putMergeSession(t, store, service, 1, 7)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	var mergeErr error
	var deadline time.Time
	var hasDeadline bool
	// The browser goes away halfway through: the request's context ends, the merge's does not.
	uploads.onAdd = func(merging context.Context, _ string) {
		cancel()
		mergeErr = merging.Err()
		deadline, hasDeadline = merging.Deadline()
	}
	if _, err := service.Complete(ctx, 7, session.ID); err != nil {
		t.Fatalf("the merge must go on after the request ends: %v", err)
	}
	expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
	if mergeErr != nil {
		t.Fatalf("the merge must not end with the request, got %v", mergeErr)
	}
	if !hasDeadline || deadline.Before(started.Add(ChunkMergeTimeout-10*time.Second)) || deadline.After(time.Now().Add(ChunkMergeTimeout)) {
		t.Fatalf("the merge must have a deadline a minute away, got %v (%v)", deadline, hasDeadline)
	}
	if ChunkMergeTimeout != time.Minute || ChunkMergeLock != 2*time.Minute {
		t.Fatal("a merge lasts at most a minute and its lock two, so a live merge gives up before its lock runs out")
	}
}

// putRedisMergeSession creates a session for mergeFile in a real store, saves its chunks and marks them.
func putRedisMergeSession(t *testing.T, store *RedisChunkStore, service *ChunkService, n int, userID uint64) ChunkSession {
	t.Helper()
	ctx := context.Background()
	session := mergeSession(n, userID)
	session.Received = nil
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	writeMergeChunks(t, service.sessionDir(session.ID))
	for index := range 3 {
		if err := store.MarkReceived(ctx, session.ID, index); err != nil {
			t.Fatal(err)
		}
	}
	return session
}

// TestChunkServiceCompleteConcurrently: many requests complete one upload at once against Redis.
// Exactly one merges; the others are told to wait or, once it is done, get the same video.
func TestChunkServiceCompleteConcurrently(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	uploads := &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putRedisMergeSession(t, store, service, 1, 7)
	ctx := context.Background()
	var completed, merging atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, err := service.Complete(ctx, 7, session.ID)
			switch {
			case err == nil && got.SavedName == session.ID+".mp4":
				completed.Add(1)
			case errors.Is(err, ErrChunkSessionMerging):
				merging.Add(1)
			default:
				t.Error(got, err)
			}
		})
	}
	wg.Wait()
	if calls := uploads.calls(); len(calls) != 1 || completed.Load() == 0 || completed.Load()+merging.Load() != 16 {
		t.Fatalf("one request must merge: %d recorded, %d completed, %d told to wait", len(calls), completed.Load(), merging.Load())
	}
	expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
	if got, err := store.Get(ctx, session.ID); err != nil || got.State != ChunkStateCompleted {
		t.Fatalf("got %+v (%v), want a completed session", got, err)
	}
	if members, _ := server.ZMembers("gostream:upload:v1:user:7:sessions"); len(members) != 0 {
		t.Fatalf("the completed upload must give up its slot, the set holds %v", members)
	}
	// Afterwards every request gets the video at once.
	if got, err := service.Complete(ctx, 7, session.ID); err != nil || got.SavedName != session.ID+".mp4" || len(uploads.calls()) != 1 {
		t.Fatalf("got %+v (%v)", got, err)
	}
}

// TestChunkServiceCompleteTakesOverAnExpiredLock: the request that merged died without letting go of
// its lock. Until the lock runs out the upload waits; then the next request merges it.
func TestChunkServiceCompleteTakesOverAnExpiredLock(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	uploads := &fakeUploads{}
	service := newMergeService(t, store, uploads)
	session := putRedisMergeSession(t, store, service, 1, 7)
	ctx := context.Background()
	if err := store.BeginMerge(ctx, session.ID, "crashed", chunkTestNow, chunkTestNow.Add(ChunkMergeLock)); err != nil {
		t.Fatal(err)
	}
	// The dead request left half a merged file behind.
	writeFile(t, filepath.Join(service.sessionDir(session.ID), "merge-123.tmp"), mergeFile[:40])
	service.now = func() time.Time { return chunkTestNow.Add(ChunkMergeLock - time.Second) }
	if _, err := service.Complete(ctx, 7, session.ID); !errors.Is(err, ErrChunkSessionMerging) {
		t.Fatalf("while the lock holds: got %v, want ErrChunkSessionMerging", err)
	}
	service.now = func() time.Time { return chunkTestNow.Add(ChunkMergeLock) }
	got, err := service.Complete(ctx, 7, session.ID)
	if err != nil || got.SavedName != session.ID+".mp4" {
		t.Fatalf("an expired lock must be taken over: got %+v (%v)", got, err)
	}
	expectFile(t, filepath.Join(service.videoDir, session.ID+".mp4"), mergeFile)
	if _, err := os.Stat(service.sessionDir(session.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the chunks and the dead request's leftovers must be removed")
	}
	if got, _ := store.Get(ctx, session.ID); got.State != ChunkStateCompleted {
		t.Fatalf("got state %q, want completed", got.State)
	}
}

// TestChunkServiceCompleteDeletesBadUploadsFromRedis: releasing the lock and then deleting the
// session, as a cancel does, works against the real scripts and frees the slot.
func TestChunkServiceCompleteDeletesBadUploadsFromRedis(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	service := newMergeService(t, store, &fakeUploads{})
	session := putRedisMergeSession(t, store, service, 1, 7)
	server.HSet("gostream:upload:v1:session:"+session.ID, "md5", md5Hex([]byte("another file")))
	if _, err := service.Complete(context.Background(), 7, session.ID); !errors.Is(err, ErrMergedFileMismatch) {
		t.Fatalf("got %v, want ErrMergedFileMismatch", err)
	}
	key := "gostream:upload:v1:session:" + session.ID
	if server.Exists(key) || server.Exists(key+":chunks") {
		t.Fatal("the session and its bitmap must be deleted")
	}
	if members, _ := server.ZMembers("gostream:upload:v1:user:7:sessions"); len(members) != 0 {
		t.Fatalf("the slot must be free, the set holds %v", members)
	}
	if _, err := os.Stat(service.sessionDir(session.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the chunks must be removed")
	}
}
