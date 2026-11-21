package video

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// chunkTestNow is the time the chunk tests run at.
var chunkTestNow = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

func newTestChunkStore(t *testing.T) (*RedisChunkStore, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { client.Close() })
	return &RedisChunkStore{Client: client}, server
}

// testChunkID returns the n-th test session ID, in the format of a real one.
func testChunkID(n int) string { return fmt.Sprintf("%032x", n) }

// testChunkSession returns a session of userID for a file of three chunks, created at now.
func testChunkSession(n int, userID uint64, now time.Time) ChunkSession {
	return ChunkSession{ID: testChunkID(n), UserID: userID, Filename: "我的 demo.mp4", Size: 2*ChunkSize + 1,
		ChunkSize: ChunkSize, Chunks: 3, MD5: "0123456789abcdef0123456789abcdef",
		ExpiresAt: now.Add(ChunkSessionTTL), State: ChunkStateUploading}
}

func TestRedisChunkStoreCreateAndGet(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := testChunkSession(1, 7, chunkTestNow)
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	expires := chunkTestNow.Add(24 * time.Hour).Unix()
	key := "gostream:upload:v1:session:" + session.ID
	want := map[string]string{
		"user": "7", "name": "我的 demo.mp4", "size": "10485761", "chunk_size": "5242880", "chunks": "3",
		"md5": session.MD5, "expires": strconv.FormatInt(expires, 10), "state": "uploading",
	}
	for field, value := range want {
		if got := server.HGet(key, field); got != value {
			t.Errorf("field %s is %q, want %q", field, got, value)
		}
	}
	if fields, err := server.HKeys(key); err != nil || len(fields) != len(want) {
		t.Errorf("the session must have exactly the fields %v, got %v (%v)", want, fields, err)
	}
	// The session disappears by itself 24 hours after it was created.
	if ttl := server.TTL(key); ttl != 24*time.Hour {
		t.Errorf("the session must expire in 24 hours, TTL %v", ttl)
	}
	// The user's set counts the session until it expires, and disappears with its newest session.
	userKey := "gostream:upload:v1:user:7:sessions"
	if members, err := server.ZMembers(userKey); err != nil || !slices.Equal(members, []string{session.ID}) {
		t.Errorf("the user's set must hold the session, got %v (%v)", members, err)
	}
	if score, err := server.ZScore(userKey, session.ID); err != nil || score != float64(expires) {
		t.Errorf("the session's score must be its expiry %d, got %v (%v)", expires, score, err)
	}
	if ttl := server.TTL(userKey); ttl != 24*time.Hour {
		t.Errorf("the user's set must expire with its newest session, TTL %v", ttl)
	}
	if server.Exists(key + ":chunks") {
		t.Error("no chunk has arrived, so there must be no bitmap yet")
	}

	got, err := store.Get(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != session.ID || got.UserID != 7 || got.Filename != session.Filename || got.Size != session.Size ||
		got.ChunkSize != ChunkSize || got.Chunks != 3 || got.MD5 != session.MD5 || got.ExpiresAt.Unix() != expires ||
		got.State != ChunkStateUploading || len(got.Received) != 0 {
		t.Fatalf("Get must read back the session as created: %+v", got)
	}
}

func TestRedisChunkStoreGetMissingSession(t *testing.T) {
	store, _ := newTestChunkStore(t)
	if _, err := store.Get(context.Background(), testChunkID(404)); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("a missing session must be ErrChunkSessionNotFound, got %v", err)
	}
}

func TestRedisChunkStoreLimitsUnfinishedSessionsPerUser(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	for n := 1; n <= 3; n++ {
		if err := store.Create(ctx, testChunkSession(n, 7, chunkTestNow), chunkTestNow); err != nil {
			t.Fatalf("session %d: %v", n, err)
		}
	}
	if err := store.Create(ctx, testChunkSession(4, 7, chunkTestNow), chunkTestNow); !errors.Is(err, ErrTooManyChunkSessions) {
		t.Fatalf("a fourth unfinished session must be refused, got %v", err)
	}
	// The refused session left nothing behind.
	if server.Exists("gostream:upload:v1:session:" + testChunkID(4)) {
		t.Fatal("a refused session must not be stored")
	}
	if members, _ := server.ZMembers("gostream:upload:v1:user:7:sessions"); len(members) != 3 {
		t.Fatalf("the user's set must still hold three sessions, got %v", members)
	}
	// Other users have their own slots.
	if err := store.Create(ctx, testChunkSession(5, 8, chunkTestNow), chunkTestNow); err != nil {
		t.Fatalf("another user must still be able to start an upload: %v", err)
	}
}

// TestRedisChunkStoreExpiredSessionsFreeTheirSlots moves both clocks: the now the store gets and
// the clock Redis expires keys by.
func TestRedisChunkStoreExpiredSessionsFreeTheirSlots(t *testing.T) {
	store, server := newTestChunkStore(t)
	ctx := context.Background()
	create := func(n int, now time.Time) error {
		return store.Create(ctx, testChunkSession(n, 7, now), now)
	}
	server.SetTime(chunkTestNow)
	if err := create(1, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	// Twelve hours later two more: three unfinished uploads, so a fourth is refused.
	later := chunkTestNow.Add(12 * time.Hour)
	server.SetTime(later)
	server.FastForward(12 * time.Hour)
	for n := 2; n <= 3; n++ {
		if err := create(n, later); err != nil {
			t.Fatal(err)
		}
	}
	if err := create(4, later); !errors.Is(err, ErrTooManyChunkSessions) {
		t.Fatalf("a fourth unfinished session must be refused, got %v", err)
	}
	// The moment the first one expires, Redis deletes it and its slot is free again: the next start
	// drops it from the user's set by its score.
	expiry := chunkTestNow.Add(24 * time.Hour)
	server.SetTime(expiry)
	server.FastForward(12 * time.Hour)
	if server.Exists("gostream:upload:v1:session:" + testChunkID(1)) {
		t.Fatal("Redis must have deleted the expired session")
	}
	if err := create(4, expiry); err != nil {
		t.Fatalf("an expired session must not hold a slot: %v", err)
	}
	if err := create(5, expiry); !errors.Is(err, ErrTooManyChunkSessions) {
		t.Fatalf("the three live sessions must still count, got %v", err)
	}
	userKey := "gostream:upload:v1:user:7:sessions"
	if members, _ := server.ZMembers(userKey); !slices.Equal(members, []string{testChunkID(2), testChunkID(3), testChunkID(4)}) {
		t.Fatalf("the user's set must hold the live sessions only, got %v", members)
	}
	if ttl := server.TTL(userKey); ttl != 24*time.Hour {
		t.Fatalf("the user's set must now expire with the newest session, TTL %v", ttl)
	}
}

// TestRedisChunkStoreConcurrentStartsKeepTheLimit starts many uploads of one user at once: as the
// script checks and creates in one step, exactly three get through, for every user.
func TestRedisChunkStoreConcurrentStartsKeepTheLimit(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	for user := uint64(1); user <= 5; user++ {
		var created, refused atomic.Int32
		var wg sync.WaitGroup
		for n := range 20 {
			wg.Go(func() {
				err := store.Create(ctx, testChunkSession(int(user)*100+n, user, chunkTestNow), chunkTestNow)
				switch {
				case err == nil:
					created.Add(1)
				case errors.Is(err, ErrTooManyChunkSessions):
					refused.Add(1)
				default:
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if created.Load() != 3 || refused.Load() != 17 {
			t.Fatalf("user %d: %d starts got through and %d were refused, want 3 and 17", user, created.Load(), refused.Load())
		}
		members, _ := server.ZMembers(fmt.Sprintf("gostream:upload:v1:user:%d:sessions", user))
		if len(members) != 3 {
			t.Fatalf("user %d: the set must hold three sessions, got %v", user, members)
		}
		for _, id := range members {
			if !server.Exists("gostream:upload:v1:session:" + id) {
				t.Fatalf("user %d: counted session %s must exist", user, id)
			}
		}
	}
	sessions := 0
	for _, key := range server.Keys() {
		if strings.HasPrefix(key, "gostream:upload:v1:session:") {
			sessions++
		}
	}
	if sessions != 15 {
		t.Fatalf("only the 15 counted sessions may be stored, found %d", sessions)
	}
}

func TestRedisChunkStoreReadsReceivedChunks(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := testChunkSession(1, 7, chunkTestNow)
	session.Size, session.Chunks = 49*ChunkSize+1, 50
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	// Step 2 marks a chunk with SETBIT; bits 50 and 55 lie past the last chunk.
	bitmap := "gostream:upload:v1:session:" + session.ID + ":chunks"
	for _, bit := range []int64{0, 7, 8, 13, 49, 50, 55} {
		if err := store.Client.SetBit(ctx, bitmap, bit, 1).Err(); err != nil {
			t.Fatal(err)
		}
	}
	// Redis numbers the bits of each byte from the highest: chunk 0 is 0x80 of the first byte.
	if raw, err := store.Client.Get(ctx, bitmap).Bytes(); err != nil || raw[0] != 0x81 || raw[1] != 0x84 {
		t.Fatalf("unexpected bitmap % x (%v)", raw, err)
	}
	got, err := store.Get(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Received, []int{0, 7, 8, 13, 49}) {
		t.Fatalf("received chunks %v, want [0 7 8 13 49]", got.Received)
	}
}

func TestReceivedChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bitmap []byte
		chunks int
		want   []int
	}{
		{name: "no_bitmap_yet", chunks: 3},
		{name: "chunk_0_is_the_highest_bit", bitmap: []byte{0x80}, chunks: 8, want: []int{0}},
		{name: "chunk_7_is_the_lowest_bit", bitmap: []byte{0x01}, chunks: 8, want: []int{7}},
		{name: "chunk_9_is_in_the_second_byte", bitmap: []byte{0x00, 0x40}, chunks: 16, want: []int{9}},
		{name: "bits_past_the_last_chunk_are_ignored", bitmap: []byte{0xff}, chunks: 3, want: []int{0, 1, 2}},
		{name: "a_bitmap_shorter_than_the_file", bitmap: []byte{0xc0}, chunks: 205, want: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := receivedChunks(tc.bitmap, tc.chunks); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRedisChunkStoreErrors(t *testing.T) {
	store, server := newTestChunkStore(t)
	server.SetTime(chunkTestNow)
	ctx := context.Background()
	session := testChunkSession(1, 7, chunkTestNow)
	if err := store.Create(ctx, session, chunkTestNow); err != nil {
		t.Fatal(err)
	}
	// Damaged data is an error, not a missing session.
	key := "gostream:upload:v1:session:" + session.ID
	for _, field := range []string{"user", "size", "chunk_size", "chunks", "expires"} {
		value := server.HGet(key, field)
		server.HSet(key, field, "seven")
		if _, err := store.Get(ctx, session.ID); err == nil || errors.Is(err, ErrChunkSessionNotFound) {
			t.Fatalf("a damaged %s must be an error, got %v", field, err)
		}
		server.HSet(key, field, value)
	}
	if _, err := store.Get(ctx, session.ID); err != nil {
		t.Fatalf("the repaired session must read again: %v", err)
	}
	// A bitmap that cannot be read is an error too, not "no chunk yet".
	server.Lpush(key+":chunks", "not a bitmap")
	if _, err := store.Get(ctx, session.ID); err == nil || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("an unreadable bitmap must be an error, got %v", err)
	}
	server.Del(key + ":chunks")
	// With Redis gone nothing reads as missing or full, so the handler answers 503.
	server.Close()
	if err := store.Create(ctx, testChunkSession(2, 7, chunkTestNow), chunkTestNow); err == nil || errors.Is(err, ErrTooManyChunkSessions) {
		t.Fatalf("Create without Redis must fail with Redis' error, got %v", err)
	}
	if _, err := store.Get(ctx, session.ID); err == nil || errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("Get without Redis must fail with Redis' error, got %v", err)
	}
}
