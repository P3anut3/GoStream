package video

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// cleanupClock returns the "now" of a cleanup test: two days after the real clock, so that every
// entry a test creates without setting its time is already past the grace period. It is rounded
// to the second, so that times set from it survive the file system's precision.
func cleanupClock() time.Time { return time.Now().Add(48 * time.Hour).Truncate(time.Second) }

// fakeCleanupSessions answers Get with the session or the error set for an ID; any other ID does
// not exist. It records the IDs it was asked for, and calls onGet (if set) on every call.
type fakeCleanupSessions struct {
	sessions map[string]ChunkSession
	errs     map[string]error
	asked    []string
	onGet    func(id string)
}

func (f *fakeCleanupSessions) Get(_ context.Context, id string) (ChunkSession, error) {
	f.asked = append(f.asked, id)
	if f.onGet != nil {
		f.onGet(id)
	}
	if err, ok := f.errs[id]; ok {
		return ChunkSession{}, err
	}
	if session, ok := f.sessions[id]; ok {
		return session, nil
	}
	return ChunkSession{}, ErrChunkSessionNotFound
}

// sessionsInStates returns a fake that knows the sessions of the given IDs, in the given states.
func sessionsInStates(states map[string]string) *fakeCleanupSessions {
	sessions := make(map[string]ChunkSession, len(states))
	for id, state := range states {
		sessions[id] = ChunkSession{ID: id, State: state}
	}
	return &fakeCleanupSessions{sessions: sessions}
}

// putLeftoverDir creates the chunk directory of session id in root, with two chunks and a
// temporary file in it, and sets the directory's modification time to modified.
func putLeftoverDir(t *testing.T, root, id string, modified time.Time) {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0.part", "1.part", "1.123.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("chunk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(dir, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func dirExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func checkLeftovers(t *testing.T, got, want []ChunkLeftover) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d leftovers %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Reason != want[i].Reason || !got[i].ModTime.Equal(want[i].ModTime) {
			t.Fatalf("leftover %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestChunkCleanupFindsSessionsThatEnded(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	gone, completed, uploading, merging, unknown := testChunkID(1), testChunkID(2), testChunkID(3), testChunkID(4), testChunkID(5)
	old := now.Add(-time.Hour)
	for _, id := range []string{gone, completed, uploading, merging, unknown} {
		putLeftoverDir(t, root, id, old)
	}
	sessions := sessionsInStates(map[string]string{completed: ChunkStateCompleted, uploading: ChunkStateUploading, merging: ChunkStateMerging, unknown: ""})
	leftovers, err := NewChunkCleanupService(sessions, root).FindLeftovers(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Only the sessions known to have ended count; a state the cleanup does not know is kept.
	checkLeftovers(t, leftovers, []ChunkLeftover{
		{ID: gone, Reason: ChunkLeftoverGone, ModTime: old},
		{ID: completed, Reason: ChunkLeftoverCompleted, ModTime: old},
	})
	if !slices.Equal(sessions.asked, []string{gone, completed, uploading, merging, unknown}) {
		t.Fatalf("every session directory must be looked up once, in name order; asked %v", sessions.asked)
	}
	for _, id := range []string{gone, completed, uploading, merging, unknown} {
		if !dirExists(t, filepath.Join(root, id, "0.part")) {
			t.Fatal("finding leftovers must not delete anything")
		}
	}
	if ChunkLeftoverGone != "过期或已取消" || ChunkLeftoverCompleted != "已经合并好" {
		t.Fatal("the command prints these reasons and the documentation quotes them")
	}
}

func TestChunkCleanupRunOnceRemovesWholeDirectories(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	gone, completed, uploading := testChunkID(1), testChunkID(2), testChunkID(3)
	for _, id := range []string{gone, completed, uploading} {
		putLeftoverDir(t, root, id, now.Add(-time.Hour))
	}
	service := NewChunkCleanupService(sessionsInStates(map[string]string{completed: ChunkStateCompleted, uploading: ChunkStateUploading}), root)
	report, err := service.RunOnce(context.Background(), now, 100)
	if err != nil || report != (CleanupReport{Succeeded: 2}) {
		t.Fatalf("RunOnce = %+v, %v; want two directories removed", report, err)
	}
	if dirExists(t, filepath.Join(root, gone)) || dirExists(t, filepath.Join(root, completed)) {
		t.Fatal("the directories of ended sessions must be removed with everything in them")
	}
	if !dirExists(t, filepath.Join(root, uploading, "1.part")) || !dirExists(t, root) {
		t.Fatal("a live session's chunks and the chunk directory itself must stay")
	}
	report, err = service.RunOnce(context.Background(), now, 100)
	if err != nil || report != (CleanupReport{}) {
		t.Fatalf("a second run = %+v, %v; want nothing left to do", report, err)
	}
}

func TestChunkCleanupWaitsForQuietDirectories(t *testing.T) {
	if ChunkCleanupGrace != 10*time.Minute {
		t.Fatalf("the grace period is %v; the documentation and the command's output say 10 minutes", ChunkCleanupGrace)
	}
	root, now := t.TempDir(), cleanupClock()
	// Changed in the future (a clock that went back), just now, just inside the grace period, exactly
	// at its end and just after it.
	ages := []time.Duration{-time.Hour, 0, ChunkCleanupGrace - time.Second, ChunkCleanupGrace, ChunkCleanupGrace + time.Second}
	for i, age := range ages {
		putLeftoverDir(t, root, testChunkID(i+1), now.Add(-age))
	}
	sessions := &fakeCleanupSessions{}
	service := NewChunkCleanupService(sessions, root)
	leftovers, err := service.FindLeftovers(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	checkLeftovers(t, leftovers, []ChunkLeftover{
		{ID: testChunkID(4), Reason: ChunkLeftoverGone, ModTime: now.Add(-ChunkCleanupGrace)},
		{ID: testChunkID(5), Reason: ChunkLeftoverGone, ModTime: now.Add(-ChunkCleanupGrace - time.Second)},
	})
	if !slices.Equal(sessions.asked, []string{testChunkID(4), testChunkID(5)}) {
		t.Fatalf("directories changed within the grace period must not even be looked up; asked %v", sessions.asked)
	}
	if report, err := service.RunOnce(context.Background(), now, 100); err != nil || report != (CleanupReport{Succeeded: 2}) {
		t.Fatalf("RunOnce = %+v, %v", report, err)
	}
	for i := range 3 {
		if !dirExists(t, filepath.Join(root, testChunkID(i+1))) {
			t.Fatal("a directory changed within the grace period, or in the future, must stay")
		}
	}
}

func TestChunkCleanupOnlyTouchesSessionDirectories(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	old := now.Add(-time.Hour)
	// None of these is a session's chunk directory. None has a session in Redis and all are older
	// than the grace period, so only their names and types keep them.
	for _, name := range []string{"videos", strings.Repeat("A", 32), testChunkID(11)[1:], testChunkID(12) + "0", testChunkID(13) + ".old"} {
		putLeftoverDir(t, root, name, old)
	}
	for _, name := range []string{testChunkID(14), "1.123.tmp"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// A link named like a session, to a directory outside the chunk directory (where the host
	// allows symlinks).
	target := filepath.Join(t.TempDir(), "elsewhere")
	putLeftoverDir(t, filepath.Dir(target), filepath.Base(target), old)
	linked := os.Symlink(target, filepath.Join(root, testChunkID(15))) == nil
	sessions := &fakeCleanupSessions{}
	service := NewChunkCleanupService(sessions, root)
	if leftovers, err := service.FindLeftovers(context.Background(), now, 100); err != nil || len(leftovers) != 0 {
		t.Fatalf("FindLeftovers = %+v, %v; want nothing", leftovers, err)
	}
	if report, err := service.RunOnce(context.Background(), now, 100); err != nil || report != (CleanupReport{}) {
		t.Fatalf("RunOnce = %+v, %v; want nothing removed", report, err)
	}
	if len(sessions.asked) != 0 {
		t.Fatalf("entries that are not session directories must not be looked up; asked %v", sessions.asked)
	}
	for _, name := range []string{"videos", strings.Repeat("A", 32), testChunkID(11)[1:], testChunkID(12) + "0", testChunkID(13) + ".old", testChunkID(14), "1.123.tmp"} {
		if !dirExists(t, filepath.Join(root, name)) {
			t.Fatalf("%s must stay", name)
		}
	}
	if !dirExists(t, filepath.Join(target, "0.part")) || (linked && !dirExists(t, filepath.Join(root, testChunkID(15)))) {
		t.Fatal("a symlink and what it points to must stay")
	}
	if !linked {
		t.Log("symlink creation unavailable on this host; the symlink case was not checked")
	}
}

func TestChunkCleanupStopsWhenSessionsCannotBeRead(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	for i := 1; i <= 3; i++ {
		putLeftoverDir(t, root, testChunkID(i), now.Add(-time.Hour))
	}
	redisDown := errors.New("redis is down")
	newSessions := func() *fakeCleanupSessions {
		return &fakeCleanupSessions{errs: map[string]error{testChunkID(2): redisDown}}
	}
	sessions := newSessions()
	leftovers, err := NewChunkCleanupService(sessions, root).FindLeftovers(context.Background(), now, 100)
	if !errors.Is(err, redisDown) || !strings.Contains(err.Error(), testChunkID(2)) {
		t.Fatalf("the error must wrap Redis' error and name the session, got %v", err)
	}
	checkLeftovers(t, leftovers, []ChunkLeftover{{ID: testChunkID(1), Reason: ChunkLeftoverGone, ModTime: now.Add(-time.Hour)}})
	if !slices.Equal(sessions.asked, []string{testChunkID(1), testChunkID(2)}) {
		t.Fatalf("after an error no other directory may be judged; asked %v", sessions.asked)
	}
	report, err := NewChunkCleanupService(newSessions(), root).RunOnce(context.Background(), now, 100)
	if !errors.Is(err, redisDown) || report != (CleanupReport{Succeeded: 1}) {
		t.Fatalf("RunOnce = %+v, %v; want the leftover found before the error removed, and the error", report, err)
	}
	if dirExists(t, filepath.Join(root, testChunkID(1))) || !dirExists(t, filepath.Join(root, testChunkID(2))) || !dirExists(t, filepath.Join(root, testChunkID(3))) {
		t.Fatal("only the directory known to be a leftover may be removed")
	}
}

func TestChunkCleanupRespectsTheLimit(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	for i := 0; i <= 3; i++ {
		putLeftoverDir(t, root, testChunkID(i), now.Add(-time.Hour))
	}
	// The first directory by name belongs to a live upload: it is looked up but does not count.
	newService := func() (*ChunkCleanupService, *fakeCleanupSessions) {
		sessions := sessionsInStates(map[string]string{testChunkID(0): ChunkStateUploading})
		return NewChunkCleanupService(sessions, root), sessions
	}
	service, sessions := newService()
	leftovers, err := service.FindLeftovers(context.Background(), now, 2)
	if err != nil || len(leftovers) != 2 || leftovers[0].ID != testChunkID(1) || leftovers[1].ID != testChunkID(2) {
		t.Fatalf("FindLeftovers with limit 2 = %+v, %v", leftovers, err)
	}
	if !slices.Equal(sessions.asked, []string{testChunkID(0), testChunkID(1), testChunkID(2)}) {
		t.Fatalf("once the limit is reached no other session may be looked up; asked %v", sessions.asked)
	}
	for _, want := range []int{2, 1, 0} {
		service, _ := newService()
		if report, err := service.RunOnce(context.Background(), now, 2); err != nil || report != (CleanupReport{Succeeded: want}) {
			t.Fatalf("RunOnce = %+v, %v; want %d removed", report, err, want)
		}
	}
	if !dirExists(t, filepath.Join(root, testChunkID(0))) {
		t.Fatal("the live upload must stay")
	}
	for _, limit := range []int{0, 1001} {
		service, sessions := newService()
		if _, err := service.FindLeftovers(context.Background(), now, limit); err == nil {
			t.Fatalf("limit %d must be refused", limit)
		}
		if report, err := service.RunOnce(context.Background(), now, limit); err == nil || report != (CleanupReport{}) {
			t.Fatalf("RunOnce with limit %d = %+v, %v", limit, report, err)
		}
		if len(sessions.asked) != 0 {
			t.Fatal("an invalid limit must be refused before anything is looked up")
		}
	}
	for _, limit := range []int{1, 1000} {
		service, _ := newService()
		if _, err := service.FindLeftovers(context.Background(), now, limit); err != nil {
			t.Fatalf("limit %d must be accepted, got %v", limit, err)
		}
	}
}

func TestChunkCleanupKeepsGoingWhenADirectoryCannotBeRemoved(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	for i := 1; i <= 3; i++ {
		putLeftoverDir(t, root, testChunkID(i), now.Add(-time.Hour))
	}
	busy := errors.New("directory is busy")
	service := NewChunkCleanupService(&fakeCleanupSessions{}, root)
	var removed []string
	service.removeAll = func(path string) error {
		removed = append(removed, path)
		if filepath.Base(path) == testChunkID(2) {
			return busy
		}
		return os.RemoveAll(path)
	}
	report, err := service.RunOnce(context.Background(), now, 100)
	if !errors.Is(err, busy) || !strings.Contains(err.Error(), testChunkID(2)) || report != (CleanupReport{Succeeded: 2, Failed: 1}) {
		t.Fatalf("RunOnce = %+v, %v; want two removed and the failure reported", report, err)
	}
	want := []string{filepath.Join(root, testChunkID(1)), filepath.Join(root, testChunkID(2)), filepath.Join(root, testChunkID(3))}
	if !slices.Equal(removed, want) {
		t.Fatalf("each leftover must be removed by its own directory; removed %v", removed)
	}
	if dirExists(t, filepath.Join(root, testChunkID(1))) || !dirExists(t, filepath.Join(root, testChunkID(2))) || dirExists(t, filepath.Join(root, testChunkID(3))) {
		t.Fatal("one failure must not stop the other removals")
	}
	if report, err := NewChunkCleanupService(&fakeCleanupSessions{}, root).RunOnce(context.Background(), now, 100); err != nil || report != (CleanupReport{Succeeded: 1}) {
		t.Fatalf("the next run must remove what was left, got %+v, %v", report, err)
	}
}

func TestChunkCleanupWithoutTheChunkDirectory(t *testing.T) {
	now := cleanupClock()
	sessions := &fakeCleanupSessions{}
	service := NewChunkCleanupService(sessions, filepath.Join(t.TempDir(), "chunks"))
	if leftovers, err := service.FindLeftovers(context.Background(), now, 100); err != nil || len(leftovers) != 0 {
		t.Fatalf("no chunk directory yet means nothing to clean, got %+v, %v", leftovers, err)
	}
	if report, err := service.RunOnce(context.Background(), now, 100); err != nil || report != (CleanupReport{}) {
		t.Fatalf("RunOnce = %+v, %v", report, err)
	}
	// A file where the chunk directory should be cannot be read as one. Linux says so, and the cleanup
	// reports it; Windows answers "path not found", which looks like a chunk directory not made yet.
	// Either way nothing is looked up or removed.
	file := filepath.Join(t.TempDir(), "chunks")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	leftovers, err := NewChunkCleanupService(sessions, file).FindLeftovers(context.Background(), now, 100)
	if (runtime.GOOS != "windows") != (err != nil) || len(leftovers) != 0 {
		t.Fatalf("FindLeftovers on a file = %+v, %v", leftovers, err)
	}
	report, err := NewChunkCleanupService(sessions, file).RunOnce(context.Background(), now, 100)
	if (runtime.GOOS != "windows") != (err != nil) || report != (CleanupReport{}) {
		t.Fatalf("RunOnce on a file = %+v, %v", report, err)
	}
	if len(sessions.asked) != 0 || !dirExists(t, file) {
		t.Fatal("nothing may be looked up or removed")
	}
}

func TestChunkCleanupStopsWhenTheContextIsDone(t *testing.T) {
	root, now := t.TempDir(), cleanupClock()
	for i := 1; i <= 3; i++ {
		putLeftoverDir(t, root, testChunkID(i), now.Add(-time.Hour))
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	sessions := &fakeCleanupSessions{}
	service := NewChunkCleanupService(sessions, root)
	if _, err := service.FindLeftovers(cancelled, now, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled scan must say so, got %v", err)
	}
	if report, err := service.RunOnce(cancelled, now, 100); !errors.Is(err, context.Canceled) || report != (CleanupReport{}) {
		t.Fatalf("RunOnce = %+v, %v", report, err)
	}
	if len(sessions.asked) != 0 {
		t.Fatal("a cancelled scan must not look anything up")
	}
	// Cancelled while the first session is looked up: the leftover found then is not removed either.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sessions = &fakeCleanupSessions{onGet: func(string) { cancel() }}
	report, err := NewChunkCleanupService(sessions, root).RunOnce(ctx, now, 100)
	if !errors.Is(err, context.Canceled) || report != (CleanupReport{}) || len(sessions.asked) != 1 {
		t.Fatalf("RunOnce = %+v, %v after asking %v", report, err, sessions.asked)
	}
	for i := 1; i <= 3; i++ {
		if !dirExists(t, filepath.Join(root, testChunkID(i))) {
			t.Fatal("nothing may be removed once the context is done")
		}
	}
}

// The cleanup reads sessions with RedisChunkStore.Get, the same store the API uses: a cancelled or
// missing session and a completed one are leftovers, a live one is not, and once the sessions
// expire in Redis all are. Without Redis nothing is removed.
func TestChunkCleanupWithRedis(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	root, now := t.TempDir(), cleanupClock()
	uploading, completed, cancelled := testChunkSession(1, 7, chunkTestNow), testChunkSession(2, 7, chunkTestNow), testChunkSession(3, 7, chunkTestNow)
	for _, session := range []ChunkSession{uploading, completed, cancelled} {
		if err := store.Create(ctx, session, chunkTestNow); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.BeginMerge(ctx, completed.ID, "token", chunkTestNow, chunkTestNow.Add(ChunkMergeLock)); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishMerge(ctx, completed, "token"); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	ids := []string{uploading.ID, completed.ID, cancelled.ID, testChunkID(4)} // the last never had a session
	old := now.Add(-time.Hour)
	for _, id := range ids {
		putLeftoverDir(t, root, id, old)
	}
	service := NewChunkCleanupService(store, root)
	leftovers, err := service.FindLeftovers(ctx, now, 100)
	if err != nil {
		t.Fatal(err)
	}
	checkLeftovers(t, leftovers, []ChunkLeftover{
		{ID: completed.ID, Reason: ChunkLeftoverCompleted, ModTime: old},
		{ID: cancelled.ID, Reason: ChunkLeftoverGone, ModTime: old},
		{ID: testChunkID(4), Reason: ChunkLeftoverGone, ModTime: old},
	})
	server.FastForward(ChunkSessionTTL)
	if leftovers, err := service.FindLeftovers(ctx, now, 100); err != nil || len(leftovers) != len(ids) || leftovers[0].Reason != ChunkLeftoverGone {
		t.Fatalf("once the sessions expire every directory is a leftover, got %+v, %v", leftovers, err)
	}
	server.Close()
	report, err := service.RunOnce(ctx, now, 100)
	if err == nil || errors.Is(err, ErrChunkSessionNotFound) || report != (CleanupReport{}) {
		t.Fatalf("without Redis nothing may be removed; got %+v, %v", report, err)
	}
	for _, id := range ids {
		if !dirExists(t, filepath.Join(root, id)) {
			t.Fatal("without Redis every directory must stay")
		}
	}
}
