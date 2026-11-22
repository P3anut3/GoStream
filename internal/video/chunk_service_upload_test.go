package video

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestChunkLength(t *testing.T) {
	for _, tc := range []struct {
		session ChunkSession
		want    []int64
	}{
		{ChunkSession{Size: 10, ChunkSize: 4, Chunks: 3}, []int64{4, 4, 2}},
		{ChunkSession{Size: 8, ChunkSize: 4, Chunks: 2}, []int64{4, 4}},
		{ChunkSession{Size: 1, ChunkSize: ChunkSize, Chunks: 1}, []int64{1}},
	} {
		for index, want := range tc.want {
			if got := chunkLength(tc.session, index); got != want {
				t.Errorf("chunk %d of %+v has %d bytes, want %d", index, tc.session, got, want)
			}
		}
	}
	// A 1 GiB file: 204 chunks of 5 MiB and a last one of 4 MiB.
	big := ChunkSession{Size: MaxChunkedUploadSize, ChunkSize: ChunkSize, Chunks: 205}
	if chunkLength(big, 0) != ChunkSize || chunkLength(big, 203) != ChunkSize || chunkLength(big, 204) != 4<<20 {
		t.Fatal("a 1 GiB file ends with a chunk of 4 MiB")
	}
}

// untouchedReader records whether it was read: a refused chunk must not be read at all.
type untouchedReader struct{ read bool }

func (r *untouchedReader) Read([]byte) (int, error) {
	r.read = true
	return 0, os.ErrClosed
}

func TestChunkServiceUploadChunk(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	session := putChunkSession(store, 1, 7)
	ctx := context.Background()
	// Out of order, the last chunk with only the rest of the file, and a digest in upper case.
	for _, index := range []int{2, 0, 1} {
		digest := md5Hex(smallChunk(index))
		if index == 0 {
			digest = strings.ToUpper(digest)
		}
		if err := service.UploadChunk(ctx, 7, session.ID, index, digest, bytes.NewReader(smallChunk(index))); err != nil {
			t.Fatalf("chunk %d: %v", index, err)
		}
	}
	for index := range 3 {
		expectFile(t, filepath.Join(dir, session.ID, chunkFileName(index)), smallChunk(index))
	}
	if !slices.Equal(store.marks, []int{2, 0, 1}) {
		t.Fatalf("every saved chunk must be marked, got %v", store.marks)
	}
	// The same chunk again is saved and marked again, without an error.
	if err := service.UploadChunk(ctx, 7, session.ID, 1, md5Hex(smallChunk(1)), bytes.NewReader(smallChunk(1))); err != nil {
		t.Fatalf("uploading a chunk again must succeed: %v", err)
	}
	if !slices.Equal(store.marks, []int{2, 0, 1, 1}) {
		t.Fatalf("got marks %v", store.marks)
	}
	// Every chunk must have its own length: a full chunk where the last belongs, or the last where a
	// full one belongs, is refused.
	for _, tc := range []struct {
		index int
		body  []byte
	}{{2, smallChunk(1)}, {1, smallChunk(2)}} {
		err := service.UploadChunk(ctx, 7, session.ID, tc.index, md5Hex(tc.body), bytes.NewReader(tc.body))
		if !errors.Is(err, ErrInvalidChunkSize) {
			t.Fatalf("chunk %d with %d bytes: got %v, want ErrInvalidChunkSize", tc.index, len(tc.body), err)
		}
	}
	expectFile(t, filepath.Join(dir, session.ID, chunkFileName(2)), smallChunk(2))
	if !slices.Equal(store.marks, []int{2, 0, 1, 1}) {
		t.Fatalf("a refused chunk must not be marked, got %v", store.marks)
	}
}

func TestChunkServiceUploadChunkRefusesBeforeReading(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	session := putChunkSession(store, 1, 7)
	merging := putChunkSession(store, 2, 7)
	store.setState(merging.ID, "merging")
	digest := md5Hex(smallChunk(0))
	for _, tc := range []struct {
		name   string
		user   uint64
		id     string
		index  int
		digest string
		want   error
	}{
		{name: "someone_elses_session", user: 8, id: session.ID, digest: digest, want: ErrChunkSessionNotFound},
		{name: "missing_session", user: 7, id: testChunkID(404), digest: digest, want: ErrChunkSessionNotFound},
		{name: "malformed_id", user: 7, id: "../" + session.ID[3:], digest: digest, want: ErrChunkSessionNotFound},
		{name: "empty_id", user: 7, id: "", digest: digest, want: ErrChunkSessionNotFound},
		{name: "negative_index", user: 7, id: session.ID, index: -1, digest: digest, want: ErrInvalidChunkIndex},
		{name: "index_past_the_last_chunk", user: 7, id: session.ID, index: 3, digest: digest, want: ErrInvalidChunkIndex},
		{name: "no_md5", user: 7, id: session.ID, digest: "", want: ErrInvalidMD5},
		{name: "md5_not_hex", user: 7, id: session.ID, digest: strings.Repeat("g", 32), want: ErrInvalidMD5},
		{name: "md5_too_short", user: 7, id: session.ID, digest: digest[:31], want: ErrInvalidMD5},
		{name: "no_longer_uploading", user: 7, id: merging.ID, digest: digest, want: ErrChunkSessionNotUploading},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &untouchedReader{}
			if err := service.UploadChunk(context.Background(), tc.user, tc.id, tc.index, tc.digest, body); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if body.read {
				t.Fatal("a refused chunk must not be read")
			}
		})
	}
	if names := dirNames(t, dir); len(names) != 0 || len(store.marks) != 0 {
		t.Fatalf("nothing may be written or marked, found %v and marks %v", names, store.marks)
	}
}

func TestChunkServiceUploadChunkSavesBeforeMarking(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	session := putChunkSession(store, 1, 7)
	ctx := context.Background()
	// When a chunk is marked, its file is already complete.
	store.onMark = func(id string, index int) {
		data, err := os.ReadFile(filepath.Join(dir, id, chunkFileName(index)))
		if err != nil || !bytes.Equal(data, smallChunk(index)) {
			t.Errorf("chunk %d must be saved before it is marked, found %q (%v)", index, data, err)
		}
	}
	if err := service.UploadChunk(ctx, 7, session.ID, 0, md5Hex(smallChunk(0)), bytes.NewReader(smallChunk(0))); err != nil {
		t.Fatal(err)
	}
	// A chunk that fails its check is not marked.
	if err := service.UploadChunk(ctx, 7, session.ID, 1, md5Hex(smallChunk(0)), bytes.NewReader(smallChunk(1))); !errors.Is(err, ErrChunkMD5Mismatch) {
		t.Fatalf("got %v, want ErrChunkMD5Mismatch", err)
	}
	if !slices.Equal(store.marks, []int{0}) {
		t.Fatalf("only the good chunk may be marked, got %v", store.marks)
	}
	// The session ends between the check and the mark (cancelled meanwhile): the store's answer is
	// returned, and the saved file is left for the cleanup.
	store.onMark = nil
	store.markErr = ErrChunkSessionNotFound
	if err := service.UploadChunk(ctx, 7, session.ID, 1, md5Hex(smallChunk(1)), bytes.NewReader(smallChunk(1))); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
	expectFile(t, filepath.Join(dir, session.ID, chunkFileName(1)), smallChunk(1))
	// A failing store is passed on.
	boom := errors.New("redis: i/o timeout")
	store.markErr = boom
	if err := service.UploadChunk(ctx, 7, session.ID, 1, md5Hex(smallChunk(1)), bytes.NewReader(smallChunk(1))); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the store's error", err)
	}
}

func TestChunkServiceCancel(t *testing.T) {
	store := &fakeChunkStore{}
	dir := t.TempDir()
	service := newTestChunkService(store, dir)
	ctx := context.Background()
	session := putChunkSession(store, 1, 7)
	other := putChunkSession(store, 2, 8)
	for _, s := range []ChunkSession{session, other} {
		if err := service.UploadChunk(ctx, s.UserID, s.ID, 0, md5Hex(smallChunk(0)), bytes.NewReader(smallChunk(0))); err != nil {
			t.Fatal(err)
		}
	}
	// Someone else's session, a missing one and malformed IDs: nothing is touched, above all not the
	// whole chunk directory, which an empty ID would name.
	for _, tc := range []struct {
		user uint64
		id   string
	}{{8, session.ID}, {7, testChunkID(404)}, {7, ""}, {7, "."}, {7, ".."}, {7, "../" + session.ID[3:]}} {
		if err := service.Cancel(ctx, tc.user, tc.id); !errors.Is(err, ErrChunkSessionNotFound) {
			t.Fatalf("user %d cancelling %q: got %v, want ErrChunkSessionNotFound", tc.user, tc.id, err)
		}
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{session.ID, other.ID}) || len(store.deleted) != 0 {
		t.Fatalf("nothing may be removed, found %v and deleted %v", names, store.deleted)
	}
	// The owner cancels: the session is deleted, then its chunks; the other upload keeps its own.
	if err := service.Cancel(ctx, 7, session.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.deleted, []string{session.ID}) || !slices.Equal(dirNames(t, dir), []string{other.ID}) {
		t.Fatalf("got deleted %v and directories %v", store.deleted, dirNames(t, dir))
	}
	expectFile(t, filepath.Join(dir, other.ID, chunkFileName(0)), smallChunk(0))
	// Cancelling again: the session is gone.
	if err := service.Cancel(ctx, 7, session.ID); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
	// A session being merged is not cancelled, and its chunks stay.
	store.setState(other.ID, "merging")
	if err := service.Cancel(ctx, 8, other.ID); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("got %v, want ErrChunkSessionNotUploading", err)
	}
	// A failing store is not a missing session, and nothing is removed either.
	store.setState(other.ID, ChunkStateUploading)
	boom := errors.New("redis: i/o timeout")
	store.deleteErr = boom
	if err := service.Cancel(ctx, 8, other.ID); !errors.Is(err, boom) || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want the store's error", err)
	}
	expectFile(t, filepath.Join(dir, other.ID, chunkFileName(0)), smallChunk(0))
}

// blockRemoval makes removing the session's directory fail. Windows cannot delete a file that is
// open; elsewhere the chunk directory is swapped for a regular file, under which no directory can
// be looked up. It checks that removing really fails.
func blockRemoval(t *testing.T, service *ChunkService, id string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		held, err := os.Open(filepath.Join(service.sessionDir(id), chunkFileName(0)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Close() })
	} else {
		file := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		service.dir = file
	}
	if err := os.RemoveAll(service.sessionDir(id)); err == nil {
		t.Fatal("the setup must make removing the chunks fail")
	}
}

// TestChunkServiceCancelWhenTheChunksStay: once the session is deleted the slot is free and the
// cancel has taken effect, so chunks that cannot be removed are only logged, for the cleanup.
func TestChunkServiceCancelWhenTheChunksStay(t *testing.T) {
	store := &fakeChunkStore{}
	service := newTestChunkService(store, t.TempDir())
	session := putChunkSession(store, 1, 7)
	ctx := context.Background()
	if err := service.UploadChunk(ctx, 7, session.ID, 0, md5Hex(smallChunk(0)), bytes.NewReader(smallChunk(0))); err != nil {
		t.Fatal(err)
	}
	blockRemoval(t, service, session.ID)
	if err := service.Cancel(ctx, 7, session.ID); err != nil {
		t.Fatalf("the cancel has taken effect, got %v", err)
	}
	if !slices.Equal(store.deleted, []string{session.ID}) {
		t.Fatalf("the session must be deleted, got %v", store.deleted)
	}
}
