package video

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestRedisChunkStoreMarkReceived(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := testChunkSession(1, 7, chunkTestNow)
	session.Size, session.Chunks = 49*ChunkSize+1, 50
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	// An hour later: the bitmap must expire with the session, not 24 hours after its first chunk.
	server.SetTime(chunkTestNow.Add(time.Hour))
	server.FastForward(time.Hour)
	for _, index := range []int{0, 7, 8, 49, 8} {
		if err := store.MarkReceived(ctx, session.ID, index); err != nil {
			t.Fatalf("chunk %d: %v", index, err)
		}
	}
	bitmap := "gostream:upload:v1:session:" + session.ID + ":chunks"
	if raw, err := store.Client.Get(ctx, bitmap).Bytes(); err != nil || len(raw) != 7 || raw[0] != 0x81 || raw[1] != 0x80 || raw[6] != 0x40 {
		t.Fatalf("chunk i must be bit i of the bitmap, got % x (%v)", raw, err)
	}
	if ttl := server.TTL(bitmap); ttl != 23*time.Hour {
		t.Fatalf("the bitmap must expire with the session, TTL %v", ttl)
	}
	got, err := store.Get(ctx, session.ID)
	if err != nil || !slices.Equal(got.Received, []int{0, 7, 8, 49}) {
		t.Fatalf("received %v (%v), want [0 7 8 49]", got.Received, err)
	}
	// A session that no longer takes chunks keeps its bitmap as it is.
	server.HSet("gostream:upload:v1:session:"+session.ID, "state", "merging")
	if err := store.MarkReceived(ctx, session.ID, 1); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("got %v, want ErrChunkSessionNotUploading", err)
	}
	if got, _ := store.Get(ctx, session.ID); !slices.Equal(got.Received, []int{0, 7, 8, 49}) {
		t.Fatalf("a refused chunk must not be marked, received %v", got.Received)
	}
	// A missing session gets no bitmap either.
	if err := store.MarkReceived(ctx, testChunkID(404), 0); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
	if server.Exists("gostream:upload:v1:session:" + testChunkID(404) + ":chunks") {
		t.Fatal("marking a missing session must not create a bitmap")
	}
}

func TestRedisChunkStoreDelete(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	var sessions []ChunkSession
	for n := 1; n <= 3; n++ {
		session := testChunkSession(n, 7, chunkTestNow)
		if err := store.Create(ctx, session, chunkTestNow); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
	}
	if err := store.MarkReceived(ctx, sessions[0].ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, sessions[0]); err != nil {
		t.Fatal(err)
	}
	key := "gostream:upload:v1:session:" + sessions[0].ID
	if server.Exists(key) || server.Exists(key+":chunks") {
		t.Fatal("the session and its bitmap must be deleted")
	}
	userKey := "gostream:upload:v1:user:7:sessions"
	if members, _ := server.ZMembers(userKey); !slices.Equal(members, []string{sessions[1].ID, sessions[2].ID}) {
		t.Fatalf("the session must give up its slot, the set holds %v", members)
	}
	// The freed slot takes a new upload.
	if err := store.Create(ctx, testChunkSession(4, 7, chunkTestNow), chunkTestNow); err != nil {
		t.Fatalf("a cancelled upload must free its slot: %v", err)
	}
	// Deleting again: the session is gone.
	if err := store.Delete(ctx, sessions[0]); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("got %v, want ErrChunkSessionNotFound", err)
	}
	// A session being merged stays, with its slot.
	server.HSet("gostream:upload:v1:session:"+sessions[1].ID, "state", "merging")
	if err := store.Delete(ctx, sessions[1]); !errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("got %v, want ErrChunkSessionNotUploading", err)
	}
	if members, _ := server.ZMembers(userKey); !server.Exists("gostream:upload:v1:session:"+sessions[1].ID) || !slices.Contains(members, sessions[1].ID) {
		t.Fatalf("a session being merged must stay, the set holds %v", members)
	}
}

func TestChunkScriptResult(t *testing.T) {
	for result, want := range map[int]error{1: nil, 0: ErrChunkSessionNotUploading, -1: ErrChunkSessionNotFound} {
		if err := chunkScriptResult(result); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("result %d: got %v, want %v", result, err, want)
		}
	}
	if err := chunkScriptResult(2); err == nil || errors.Is(err, ErrChunkSessionNotFound) || errors.Is(err, ErrChunkSessionNotUploading) {
		t.Fatalf("an unexpected result must be an error of its own, got %v", err)
	}
}

func TestRedisChunkStoreMarkAndDeleteWithoutRedis(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := testChunkSession(1, 7, chunkTestNow)
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	server.Close()
	for name, err := range map[string]error{"MarkReceived": store.MarkReceived(ctx, session.ID, 0), "Delete": store.Delete(ctx, session)} {
		if err == nil || errors.Is(err, ErrChunkSessionNotFound) || errors.Is(err, ErrChunkSessionNotUploading) {
			t.Fatalf("%s without Redis must fail with Redis' error, got %v", name, err)
		}
	}
}
