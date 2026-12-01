package video

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeChunkStore keeps sessions in a map. err, when set, is what every call returns; markErr,
// deleteErr, beginErr, finishErr and releaseErr fail only those calls, as when the session changes
// between the check and the write. It is not safe for concurrent use; the concurrent merge tests use
// the Redis store.
type fakeChunkStore struct {
	sessions  map[string]ChunkSession
	nows      []time.Time // the now each Create got
	gets      int
	marks     []int // the index of every MarkReceived, in order
	onMark    func(id string, index int)
	deleted   []string // the sessions Delete removed
	err       error
	markErr   error
	deleteErr error
	// Merging: the lock of every session being merged, every call in order, and a hook that runs
	// when FinishMerge is called, before it does anything.
	tokens     map[string]string
	lockUntil  map[string]time.Time
	begins     []mergeCall
	finishes   []mergeCall // the FinishMerge calls that marked a session completed
	releases   []mergeCall
	onFinish   func(session ChunkSession)
	beginErr   error
	finishErr  error
	releaseErr error
	// The contexts of the last ReleaseMerge and Delete: cleaning up after a failed merge must not
	// share the merge's deadline, which may have passed.
	releaseCtx, deleteCtx context.Context
}

// mergeCall is one call of BeginMerge, FinishMerge or ReleaseMerge.
type mergeCall struct {
	id, token      string
	now, lockUntil time.Time
}

func (f *fakeChunkStore) Create(_ context.Context, session ChunkSession, now time.Time) error {
	if f.err != nil {
		return f.err
	}
	if f.sessions == nil {
		f.sessions = map[string]ChunkSession{}
	}
	f.sessions[session.ID] = session
	f.nows = append(f.nows, now)
	return nil
}

func (f *fakeChunkStore) Get(_ context.Context, id string) (ChunkSession, error) {
	f.gets++
	if f.err != nil {
		return ChunkSession{}, f.err
	}
	session, ok := f.sessions[id]
	if !ok {
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	return session, nil
}

func (f *fakeChunkStore) MarkReceived(_ context.Context, id string, index int) error {
	f.marks = append(f.marks, index)
	if f.onMark != nil {
		f.onMark(id, index)
	}
	if f.err != nil {
		return f.err
	}
	if f.markErr != nil {
		return f.markErr
	}
	session, ok := f.sessions[id]
	if !ok {
		return ErrChunkSessionNotFound
	}
	if session.State != ChunkStateUploading {
		return ErrChunkSessionNotUploading
	}
	if !slices.Contains(session.Received, index) {
		session.Received = append(session.Received, index)
		slices.Sort(session.Received)
	}
	f.sessions[id] = session
	return nil
}

func (f *fakeChunkStore) Delete(ctx context.Context, session ChunkSession) error {
	f.deleteCtx = ctx
	if f.err != nil {
		return f.err
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	stored, ok := f.sessions[session.ID]
	if !ok {
		return ErrChunkSessionNotFound
	}
	if stored.State != ChunkStateUploading {
		return ErrChunkSessionNotUploading
	}
	delete(f.sessions, session.ID)
	f.deleted = append(f.deleted, session.ID)
	return nil
}

// BeginMerge locks a session like beginMergeScript: one that takes chunks, or whose lock has run out.
func (f *fakeChunkStore) BeginMerge(_ context.Context, id, token string, now, lockUntil time.Time) error {
	f.begins = append(f.begins, mergeCall{id: id, token: token, now: now, lockUntil: lockUntil})
	if f.err != nil {
		return f.err
	}
	if f.beginErr != nil {
		return f.beginErr
	}
	session, ok := f.sessions[id]
	switch {
	case !ok:
		return ErrChunkSessionNotFound
	case session.State == ChunkStateCompleted:
		return errChunkSessionCompleted
	case session.State == ChunkStateMerging && f.lockUntil[id].After(now):
		return ErrChunkSessionMerging
	}
	f.lock(id, token, lockUntil)
	return nil
}

// FinishMerge marks a session completed like finishMergeScript, when the token still holds its lock.
func (f *fakeChunkStore) FinishMerge(_ context.Context, session ChunkSession, token string) error {
	if f.onFinish != nil {
		f.onFinish(session)
	}
	if f.err != nil {
		return f.err
	}
	if f.finishErr != nil {
		return f.finishErr
	}
	stored, ok := f.sessions[session.ID]
	switch {
	case !ok:
		return ErrChunkSessionNotFound
	case stored.State == ChunkStateCompleted:
		return errChunkSessionCompleted
	case stored.State != ChunkStateMerging || f.tokens[session.ID] != token:
		return ErrChunkSessionMerging
	}
	delete(f.tokens, session.ID)
	delete(f.lockUntil, session.ID)
	f.setState(session.ID, ChunkStateCompleted)
	f.finishes = append(f.finishes, mergeCall{id: session.ID, token: token})
	return nil
}

// ReleaseMerge puts a session back to uploading like releaseMergeScript, when the token still holds its lock.
func (f *fakeChunkStore) ReleaseMerge(ctx context.Context, id, token string) error {
	f.releaseCtx = ctx
	f.releases = append(f.releases, mergeCall{id: id, token: token})
	if f.err != nil {
		return f.err
	}
	if f.releaseErr != nil {
		return f.releaseErr
	}
	if token == "" || f.tokens[id] != token {
		return nil
	}
	delete(f.tokens, id)
	delete(f.lockUntil, id)
	f.setState(id, ChunkStateUploading)
	return nil
}

// lock marks session id as being merged under token until lockUntil, as another request would.
func (f *fakeChunkStore) lock(id, token string, lockUntil time.Time) {
	if f.tokens == nil {
		f.tokens, f.lockUntil = map[string]string{}, map[string]time.Time{}
	}
	f.tokens[id], f.lockUntil[id] = token, lockUntil
	f.setState(id, ChunkStateMerging)
}

func (f *fakeChunkStore) setState(id, state string) {
	session := f.sessions[id]
	session.State = state
	f.sessions[id] = session
}

// putChunkSession stores a session of userID for the 10-byte file "0123456789" in chunks of 4
// bytes: "0123", "4567" and "89". The chunk size is the session's, not the 5 MiB constant.
func putChunkSession(store *fakeChunkStore, n int, userID uint64) ChunkSession {
	session := ChunkSession{ID: testChunkID(n), UserID: userID, Filename: "small.mp4", Size: 10, ChunkSize: 4, Chunks: 3,
		MD5: testMD5, ExpiresAt: chunkTestNow.Add(ChunkSessionTTL), State: ChunkStateUploading}
	if store.sessions == nil {
		store.sessions = map[string]ChunkSession{}
	}
	store.sessions[session.ID] = session
	return session
}

// smallChunk returns chunk index of the file "0123456789" in chunks of 4 bytes.
func smallChunk(index int) []byte {
	return []byte("0123456789")[index*4 : min(index*4+4, 10)]
}

// newTestChunkService returns a service whose clock stands at chunkTestNow, whose chunks go to dir
// and whose merged videos go next to it, recorded by a fakeUploads.
func newTestChunkService(store ChunkStore, dir string) *ChunkService {
	service := NewChunkService(store, &fakeUploads{}, dir, dir+"-videos")
	service.now = func() time.Time { return chunkTestNow }
	return service
}

const testMD5 = "0123456789abcdef0123456789abcdef"

func TestChunkUploadRules(t *testing.T) {
	if ChunkSize != 5*1024*1024 || MaxChunkedUploadSize != 1024*1024*1024 || ChunkSessionTTL != 24*time.Hour || MaxChunkSessionsPerUser != 3 {
		t.Fatal("chunks are 5 MiB, files at most 1 GiB, sessions last 24 hours and a user has at most three")
	}
	for size, want := range map[int64]int{1: 1, ChunkSize - 1: 1, ChunkSize: 1, ChunkSize + 1: 2, 10 * ChunkSize: 10, MaxChunkedUploadSize: 205} {
		if got := chunkCount(size); got != want {
			t.Errorf("a file of %d bytes has %d chunks, got %d", size, want, got)
		}
	}
}

func TestChunkServiceStartRejectsInvalidUploads(t *testing.T) {
	for _, tc := range []struct {
		name, filename string
		size           int64
		digest         string
		want           error
	}{
		{name: "not_an_mp4", filename: "demo.mov", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "no_extension", filename: "demo", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "mp4_inside_the_name", filename: "demo.mp4.exe", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "empty_name", filename: "", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "blank_name", filename: "   ", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "name_of_256_characters", filename: strings.Repeat("长", 252) + ".mp4", size: 100, digest: testMD5, want: ErrInvalidFilename},
		{name: "empty_file", filename: "demo.mp4", size: 0, digest: testMD5, want: ErrInvalidFileSize},
		{name: "negative_size", filename: "demo.mp4", size: -1, digest: testMD5, want: ErrInvalidFileSize},
		{name: "one_byte_over_1_GiB", filename: "demo.mp4", size: MaxChunkedUploadSize + 1, digest: testMD5, want: ErrInvalidFileSize},
		{name: "no_md5", filename: "demo.mp4", size: 100, digest: "", want: ErrInvalidMD5},
		{name: "md5_too_short", filename: "demo.mp4", size: 100, digest: testMD5[:31], want: ErrInvalidMD5},
		{name: "md5_too_long", filename: "demo.mp4", size: 100, digest: testMD5 + "0", want: ErrInvalidMD5},
		{name: "md5_not_hex", filename: "demo.mp4", size: 100, digest: strings.Repeat("g", 32), want: ErrInvalidMD5},
		{name: "md5_with_a_space", filename: "demo.mp4", size: 100, digest: " " + testMD5[1:], want: ErrInvalidMD5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeChunkStore{}
			if _, err := newTestChunkService(store, t.TempDir()).Start(context.Background(), 7, tc.filename, tc.size, tc.digest); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if len(store.sessions) != 0 {
				t.Fatal("an invalid upload must not create a session")
			}
		})
	}
}

func TestChunkServiceStartCreatesASession(t *testing.T) {
	store := &fakeChunkStore{}
	service := newTestChunkService(store, t.TempDir())
	ctx := context.Background()
	// The name is trimmed and its extension may be upper case; the digest is stored in lower case.
	session, err := service.Start(ctx, 7, "  我的 Demo.MP4 ", 2*ChunkSize+1, "0123456789ABCDEF0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !isLowerHex32(session.ID) {
		t.Fatalf("the session ID must be 32 lower-case hex characters, got %q", session.ID)
	}
	if session.UserID != 7 || session.Filename != "我的 Demo.MP4" || session.Size != 2*ChunkSize+1 || session.ChunkSize != ChunkSize ||
		session.Chunks != 3 || session.MD5 != testMD5 || !session.ExpiresAt.Equal(chunkTestNow.Add(24*time.Hour)) ||
		session.State != ChunkStateUploading || len(session.Received) != 0 {
		t.Fatalf("unexpected session %+v", session)
	}
	if !reflect.DeepEqual(store.sessions[session.ID], session) {
		t.Fatalf("the store must get the session that is returned, got %+v", store.sessions[session.ID])
	}
	if len(store.nows) != 1 || !store.nows[0].Equal(chunkTestNow) {
		t.Fatalf("the store must get the service's now to drop expired sessions, got %v", store.nows)
	}
	// The limits are inclusive: a name of 255 characters, one byte, exactly 1 GiB.
	for _, tc := range []struct {
		filename string
		size     int64
		chunks   int
	}{{strings.Repeat("长", 251) + ".mp4", 1, 1}, {"a.mp4", MaxChunkedUploadSize, 205}} {
		got, err := service.Start(ctx, 7, tc.filename, tc.size, testMD5)
		if err != nil || got.Chunks != tc.chunks {
			t.Fatalf("%q of %d bytes must start with %d chunks, got %+v (%v)", tc.filename, tc.size, tc.chunks, got, err)
		}
		if got.ID == session.ID {
			t.Fatal("every session needs its own ID")
		}
	}
}

func TestChunkServiceStartPassesOnStoreErrors(t *testing.T) {
	for _, storeErr := range []error{ErrTooManyChunkSessions, errors.New("redis: connection refused")} {
		_, err := newTestChunkService(&fakeChunkStore{err: storeErr}, t.TempDir()).Start(context.Background(), 7, "demo.mp4", 100, testMD5)
		if !errors.Is(err, storeErr) {
			t.Fatalf("got %v, want %v", err, storeErr)
		}
	}
}

func TestChunkServiceStatusOnlyForTheOwner(t *testing.T) {
	store := &fakeChunkStore{}
	service := newTestChunkService(store, t.TempDir())
	ctx := context.Background()
	session, err := service.Start(ctx, 7, "demo.mp4", 100, testMD5)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.Status(ctx, 7, session.ID); err != nil || !reflect.DeepEqual(got, session) {
		t.Fatalf("the owner must read the session, got %+v (%v)", got, err)
	}
	// Someone else's session reads exactly like a missing one.
	for _, tc := range []struct {
		user uint64
		id   string
	}{{8, session.ID}, {7, testChunkID(404)}} {
		if _, err := service.Status(ctx, tc.user, tc.id); !errors.Is(err, ErrChunkSessionNotFound) {
			t.Fatalf("user %d reading %s: got %v, want ErrChunkSessionNotFound", tc.user, tc.id, err)
		}
	}
	// A malformed ID never reaches the store, so it cannot name another key.
	gets := store.gets
	for _, id := range []string{"", "abc", strings.Repeat("A", 32), session.ID + ":chunks", session.ID[:31], session.ID + "0", "../" + session.ID[3:]} {
		if _, err := service.Status(ctx, 7, id); !errors.Is(err, ErrChunkSessionNotFound) {
			t.Fatalf("ID %q: got %v, want ErrChunkSessionNotFound", id, err)
		}
	}
	if store.gets != gets {
		t.Fatal("a malformed ID must not be looked up")
	}
	// A failing store is not a missing session.
	boom := errors.New("redis: i/o timeout")
	store.err = boom
	if _, err := service.Status(ctx, 7, session.ID); !errors.Is(err, boom) || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want the store's error", err)
	}
}
