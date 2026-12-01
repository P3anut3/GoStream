package video

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// createMergeTestSessions stores three sessions of user 7 created at chunkTestNow.
func createMergeTestSessions(t *testing.T, store *RedisChunkStore) []ChunkSession {
	t.Helper()
	var sessions []ChunkSession
	for n := 1; n <= 3; n++ {
		session := testChunkSession(n, 7, chunkTestNow)
		if err := store.Create(context.Background(), session, chunkTestNow); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
	}
	return sessions
}

// expectLock checks the state of session id and the lock fields it carries.
func expectLock(t *testing.T, server *miniredis.Miniredis, id, state, token string, until time.Time) {
	t.Helper()
	key := "gostream:upload:v1:session:" + id
	if got := server.HGet(key, "state"); got != state {
		t.Fatalf("state %q, want %q", got, state)
	}
	wantUntil := ""
	if token != "" {
		wantUntil = strconv.FormatInt(until.Unix(), 10)
	}
	if got := server.HGet(key, "merge_token"); got != token {
		t.Fatalf("merge_token %q, want %q", got, token)
	}
	if got := server.HGet(key, "merge_until"); got != wantUntil {
		t.Fatalf("merge_until %q, want %q", got, wantUntil)
	}
}

func TestRedisChunkStoreBeginMerge(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := createMergeTestSessions(t, store)[0]
	if err := store.MarkReceived(ctx, session.ID, 0); err != nil {
		t.Fatal(err)
	}
	until := chunkTestNow.Add(ChunkMergeLock)
	if err := store.BeginMerge(ctx, session.ID, "token-a", chunkTestNow, until); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "merging", "token-a", until)
	// Taking the lock changes neither the expiry nor the chunks, and the session still holds its slot.
	key := "gostream:upload:v1:session:" + session.ID
	if ttl := server.TTL(key); ttl != 24*time.Hour {
		t.Fatalf("the session must still expire 24 hours after it was created, TTL %v", ttl)
	}
	if got, err := store.Get(ctx, session.ID); err != nil || got.State != ChunkStateMerging || !slices.Equal(got.Received, []int{0}) {
		t.Fatalf("got %+v (%v)", got, err)
	}
	if members, _ := server.ZMembers("gostream:upload:v1:user:7:sessions"); !slices.Contains(members, session.ID) {
		t.Fatal("a session being merged still holds its slot")
	}
	// While the lock holds, nobody else merges, and chunks and cancelling are refused.
	if err := store.BeginMerge(ctx, session.ID, "token-b", until.Add(-time.Second), until.Add(time.Minute)); !errors.Is(err, ErrChunkSessionMerging) {
		t.Fatalf("got %v, want ErrChunkSessionMerging", err)
	}
	expectLock(t, server, session.ID, "merging", "token-a", until)
	if err := store.MarkReceived(ctx, session.ID, 1); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("a chunk during the merge: got %v, want ErrChunkSessionNotUploading", err)
	}
	if err := store.Delete(ctx, session); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("cancelling during the merge: got %v, want ErrChunkSessionNotUploading", err)
	}
	// The moment the lock runs out (the merging process died), the next request takes over.
	later := until.Add(ChunkMergeLock)
	if err := store.BeginMerge(ctx, session.ID, "token-c", until, later); err != nil {
		t.Fatalf("an expired lock must be taken over: %v", err)
	}
	expectLock(t, server, session.ID, "merging", "token-c", later)
	// A lock whose expiry cannot be read counts as expired rather than holding the session forever.
	server.HDel(key, "merge_until")
	if err := store.BeginMerge(ctx, session.ID, "token-d", chunkTestNow, until); err != nil {
		t.Fatalf("a lock without an expiry must be taken over: %v", err)
	}
	expectLock(t, server, session.ID, "merging", "token-d", until)
	// A completed session is not merged again, and a missing one is not created.
	server.HSet(key, "state", "completed")
	if err := store.BeginMerge(ctx, session.ID, "token-e", later, later.Add(time.Minute)); !errors.Is(err, errChunkSessionCompleted) {
		t.Fatalf("got %v, want errChunkSessionCompleted", err)
	}
	if err := store.BeginMerge(ctx, testChunkID(404), "token-f", chunkTestNow, until); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
	if server.Exists("gostream:upload:v1:session:" + testChunkID(404)) {
		t.Fatal("beginning to merge a missing session must not create it")
	}
}

func TestRedisChunkStoreFinishMerge(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	sessions := createMergeTestSessions(t, store)
	session := sessions[0]
	for index := range 3 {
		if err := store.MarkReceived(ctx, session.ID, index); err != nil {
			t.Fatal(err)
		}
	}
	userKey := "gostream:upload:v1:user:7:sessions"
	// A session that was never locked cannot be finished.
	if err := store.FinishMerge(ctx, session, "token-a"); !errors.Is(err, ErrChunkSessionMerging) {
		t.Fatalf("got %v, want ErrChunkSessionMerging", err)
	}
	until := chunkTestNow.Add(ChunkMergeLock)
	if err := store.BeginMerge(ctx, session.ID, "token-a", chunkTestNow, until); err != nil {
		t.Fatal(err)
	}
	// Another token (the lock was taken over) does not count.
	if err := store.FinishMerge(ctx, session, "token-b"); !errors.Is(err, ErrChunkSessionMerging) {
		t.Fatalf("got %v, want ErrChunkSessionMerging", err)
	}
	expectLock(t, server, session.ID, "merging", "token-a", until)
	if members, _ := server.ZMembers(userKey); len(members) != 3 {
		t.Fatalf("an unfinished merge keeps the slot, the set holds %v", members)
	}
	// The holder finishes: completed, without the lock, and the slot is free; the session and its
	// bitmap stay until they expire, so completing again returns the same video.
	if err := store.FinishMerge(ctx, session, "token-a"); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "completed", "", time.Time{})
	if members, _ := server.ZMembers(userKey); !slices.Equal(members, []string{sessions[1].ID, sessions[2].ID}) {
		t.Fatalf("a completed upload must give up its slot, the set holds %v", members)
	}
	key := "gostream:upload:v1:session:" + session.ID
	if ttl, bitmapTTL := server.TTL(key), server.TTL(key+":chunks"); ttl != 24*time.Hour || bitmapTTL != 24*time.Hour {
		t.Fatalf("the session and its bitmap must keep their expiry, TTL %v and %v", ttl, bitmapTTL)
	}
	if got, err := store.Get(ctx, session.ID); err != nil || got.State != ChunkStateCompleted || !slices.Equal(got.Received, []int{0, 1, 2}) {
		t.Fatalf("got %+v (%v)", got, err)
	}
	if err := store.Create(ctx, testChunkSession(4, 7, chunkTestNow), chunkTestNow); err != nil {
		t.Fatalf("the freed slot must take a new upload: %v", err)
	}
	// Finishing again, by anyone, finds it completed; a completed upload takes no chunks.
	if err := store.FinishMerge(ctx, session, "token-b"); !errors.Is(err, errChunkSessionCompleted) {
		t.Fatalf("got %v, want errChunkSessionCompleted", err)
	}
	if err := store.MarkReceived(ctx, session.ID, 0); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("got %v, want ErrChunkSessionNotUploading", err)
	}
	if err := store.Delete(ctx, session); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("a completed upload is not cancelled, got %v", err)
	}
	if err := store.FinishMerge(ctx, testChunkSession(404, 7, chunkTestNow), "token-a"); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
}

func TestRedisChunkStoreReleaseMerge(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := createMergeTestSessions(t, store)[0]
	until := chunkTestNow.Add(ChunkMergeLock)
	if err := store.BeginMerge(ctx, session.ID, "token-a", chunkTestNow, until); err != nil {
		t.Fatal(err)
	}
	// Someone whose lock was taken over leaves the new holder alone.
	if err := store.ReleaseMerge(ctx, session.ID, "token-b"); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "merging", "token-a", until)
	// The holder puts the session back: it takes chunks and can be cancelled again.
	if err := store.ReleaseMerge(ctx, session.ID, "token-a"); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "uploading", "", time.Time{})
	if err := store.MarkReceived(ctx, session.ID, 0); err != nil {
		t.Fatalf("a released session takes chunks again: %v", err)
	}
	// Releasing again, or after the merge finished, changes nothing.
	if err := store.ReleaseMerge(ctx, session.ID, "token-a"); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "uploading", "", time.Time{})
	if err := store.BeginMerge(ctx, session.ID, "token-c", chunkTestNow, until); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishMerge(ctx, session, "token-c"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseMerge(ctx, session.ID, "token-c"); err != nil {
		t.Fatal(err)
	}
	expectLock(t, server, session.ID, "completed", "", time.Time{})
	// Nor does it create a missing session.
	if err := store.ReleaseMerge(ctx, testChunkID(404), "token-a"); err != nil {
		t.Fatal(err)
	}
	if server.Exists("gostream:upload:v1:session:" + testChunkID(404)) {
		t.Fatal("releasing a missing session must not create it")
	}
}

// TestRedisChunkStoreConcurrentMergesTakeOneLock: many requests try to merge one session at once,
// and the script lets exactly one of them in.
func TestRedisChunkStoreConcurrentMergesTakeOneLock(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := createMergeTestSessions(t, store)[0]
	var won, refused atomic.Int32
	var winner atomic.Value
	var wg sync.WaitGroup
	for n := range 20 {
		wg.Go(func() {
			token := "token-" + strconv.Itoa(n)
			err := store.BeginMerge(ctx, session.ID, token, chunkTestNow, chunkTestNow.Add(ChunkMergeLock))
			switch {
			case err == nil:
				won.Add(1)
				winner.Store(token)
			case errors.Is(err, ErrChunkSessionMerging):
				refused.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || refused.Load() != 19 {
		t.Fatalf("%d requests took the lock and %d were refused, want 1 and 19", won.Load(), refused.Load())
	}
	expectLock(t, server, session.ID, "merging", winner.Load().(string), chunkTestNow.Add(ChunkMergeLock))
}

func TestMergeScriptResult(t *testing.T) {
	for result, want := range map[int]error{1: nil, 0: ErrChunkSessionMerging, 2: errChunkSessionCompleted, -1: ErrChunkSessionNotFound} {
		if err := mergeScriptResult(result); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("result %d: got %v, want %v", result, err, want)
		}
	}
	err := mergeScriptResult(3)
	if err == nil || errors.Is(err, ErrChunkSessionMerging) || errors.Is(err, errChunkSessionCompleted) || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("an unexpected result must be an error of its own, got %v", err)
	}
}

func TestRedisChunkStoreMergeWithoutRedis(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := createMergeTestSessions(t, store)[0]
	server.Close()
	for name, err := range map[string]error{
		"BeginMerge":   store.BeginMerge(ctx, session.ID, "token-a", chunkTestNow, chunkTestNow.Add(ChunkMergeLock)),
		"FinishMerge":  store.FinishMerge(ctx, session, "token-a"),
		"ReleaseMerge": store.ReleaseMerge(ctx, session.ID, "token-a"),
	} {
		if err == nil || errors.Is(err, ErrChunkSessionNotFound) || errors.Is(err, ErrChunkSessionMerging) || errors.Is(err, errChunkSessionCompleted) {
			t.Fatalf("%s without Redis must fail with Redis' error, got %v", name, err)
		}
	}
}
