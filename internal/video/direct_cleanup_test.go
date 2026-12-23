package video

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"gostream/internal/objectstore/objecttest"
)

// unfinished puts uploads into a storage: by session number, started so long before now.
func unfinished(now time.Time, ages map[int]time.Duration) *fakeObjects {
	objects := &fakeObjects{uploads: map[string]*fakeObjectUpload{}}
	for n, age := range ages {
		objects.uploads["upload-of-"+testChunkID(n)] = &fakeObjectUpload{key: "videos/" + testChunkID(n) + ".mp4", started: now.Add(-age), parts: map[int]string{1: "data"}}
	}
	return objects
}

func TestDirectCleanup(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	// 1 expired, 2 is finished, 3 is still being sent, 4 is being put together, 5 has just begun and its
	// session may not be stored yet, 6 is exactly as old as an upload must be.
	objects := unfinished(now, map[int]time.Duration{1: 25 * time.Hour, 2: 2 * time.Hour, 3: 3 * time.Hour, 4: time.Hour, 5: ChunkCleanupGrace - time.Second, 6: ChunkCleanupGrace})
	// None of these is one of ours.
	for id, key := range map[string]string{
		"cover": "covers/" + testChunkID(7) + ".mp4", "name": "videos/holiday.mp4", "extension": "videos/" + testChunkID(8) + ".jpg",
		"bare": "videos/" + testChunkID(9), "deeper": "videos/x/" + testChunkID(10) + ".mp4",
	} {
		objects.uploads[id] = &fakeObjectUpload{key: key, started: now.Add(-48 * time.Hour)}
	}
	sessions := sessionsInStates(map[string]string{testChunkID(2): ChunkStateCompleted, testChunkID(3): ChunkStateUploading, testChunkID(4): ChunkStateMerging})
	service := NewDirectCleanupService(sessions, objects)

	leftovers, err := service.FindLeftovers(t.Context(), now, 100)
	want := []ChunkLeftover{
		{ID: testChunkID(1), Reason: ChunkLeftoverGone, ModTime: now.Add(-25 * time.Hour), ObjectUpload: "upload-of-" + testChunkID(1)},
		{ID: testChunkID(2), Reason: ChunkLeftoverCompleted, ModTime: now.Add(-2 * time.Hour), ObjectUpload: "upload-of-" + testChunkID(2)},
		{ID: testChunkID(6), Reason: ChunkLeftoverGone, ModTime: now.Add(-ChunkCleanupGrace), ObjectUpload: "upload-of-" + testChunkID(6)},
	}
	if err != nil || !slices.Equal(leftovers, want) {
		t.Fatalf("got %+v, %v\nwant %+v", leftovers, err, want)
	}
	if objects.counted("abort") != 0 || slices.Contains(sessions.asked, testChunkID(5)) {
		t.Fatalf("looking must change nothing, and an upload that has just begun is not asked about: %v", sessions.asked)
	}
	if two, err := service.FindLeftovers(t.Context(), now, 2); err != nil || !slices.Equal(two, want[:2]) {
		t.Fatalf("at most two: %+v, %v", two, err)
	}
	report, err := service.RunOnce(t.Context(), now, 100)
	if err != nil || report != (CleanupReport{Succeeded: 3}) {
		t.Fatalf("%+v, %v", report, err)
	}
	for _, n := range []int{3, 4, 5} {
		if _, there := objects.uploads["upload-of-"+testChunkID(n)]; !there {
			t.Errorf("upload %d must stay", n)
		}
	}
	if len(objects.uploads) != 8 {
		t.Errorf("three uploads and the five foreign ones must stay, got %d", len(objects.uploads))
	}
}

func TestDirectCleanupWhenSomethingFails(t *testing.T) {
	now, down := time.Now(), errors.New("connection refused")
	for _, limit := range []int{0, -1, 1001} {
		objects := unfinished(now, map[int]time.Duration{1: time.Hour})
		service := NewDirectCleanupService(&fakeCleanupSessions{}, objects)
		if _, err := service.FindLeftovers(t.Context(), now, limit); err == nil || len(objects.calls) != 0 {
			t.Errorf("limit %d must be refused before anything is asked: %v", limit, err)
		}
	}
	// Redis fails at the second session: it must not be taken for a missing one. The first is cancelled all the same.
	objects := unfinished(now, map[int]time.Duration{1: time.Hour, 2: time.Hour, 3: time.Hour})
	sessions := &fakeCleanupSessions{errs: map[string]error{testChunkID(2): down}}
	report, err := NewDirectCleanupService(sessions, objects).RunOnce(t.Context(), now, 100)
	if !errors.Is(err, down) || !strings.Contains(err.Error(), testChunkID(2)) || report != (CleanupReport{Succeeded: 1}) || len(objects.uploads) != 2 {
		t.Fatalf("%+v, %v, %d uploads left", report, err, len(objects.uploads))
	}
	// The storage does not list, or does not cancel: the next one is tried too.
	objects = unfinished(now, map[int]time.Duration{1: time.Hour, 2: time.Hour})
	objects.fail = map[string]error{"list": down}
	if report, err := NewDirectCleanupService(&fakeCleanupSessions{}, objects).RunOnce(t.Context(), now, 100); !errors.Is(err, down) || report != (CleanupReport{}) {
		t.Fatalf("no list: %+v, %v", report, err)
	}
	objects.fail = map[string]error{"abort": down}
	if report, err := NewDirectCleanupService(&fakeCleanupSessions{}, objects).RunOnce(t.Context(), now, 100); !errors.Is(err, down) || report != (CleanupReport{Failed: 2}) {
		t.Fatalf("no abort: %+v, %v", report, err)
	}
	// Ctrl+C after the first.
	ctx, cancel := context.WithCancel(t.Context())
	objects = unfinished(now, map[int]time.Duration{1: time.Hour, 2: time.Hour})
	objects.onCall = func(name string) {
		if name == "abort" {
			cancel()
		}
	}
	if report, err := NewDirectCleanupService(&fakeCleanupSessions{}, objects).RunOnce(ctx, now, 100); !errors.Is(err, context.Canceled) || report != (CleanupReport{Succeeded: 1}) || len(objects.uploads) != 1 {
		t.Fatalf("stopped: %+v, %v, %d uploads left", report, err, len(objects.uploads))
	}
}

// The same against a real server, one hour later than it is.
func TestDirectCleanupInARealStorage(t *testing.T) {
	store := objecttest.Open(t)
	sessions, _ := newTestChunkStore(t)
	service := NewDirectUploadService(sessions, &fakeUploads{}, store)
	var ids []string
	for range 2 {
		session, err := service.Start(t.Context(), 7, "a.mp4", 100, testMD5)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, session.ID)
	}
	// The second one's session is gone without anybody telling the storage, as when it runs out.
	session, err := sessions.Get(t.Context(), ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.Delete(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	cleanup := NewDirectCleanupService(sessions, store)
	if leftovers, err := cleanup.FindLeftovers(t.Context(), time.Now(), 100); err != nil || len(leftovers) != 0 {
		t.Fatalf("both have just begun: %+v, %v", leftovers, err)
	}
	report, err := cleanup.RunOnce(t.Context(), time.Now().Add(time.Hour), 100)
	if err != nil || report != (CleanupReport{Succeeded: 1}) {
		t.Fatalf("%+v, %v", report, err)
	}
	if left, err := store.Uploads(t.Context(), "videos/", 10); err != nil || len(left) != 1 || left[0].Key != sessionKey(ids[0]) {
		t.Fatalf("only the live upload may be left: %+v, %v", left, err)
	}
}
