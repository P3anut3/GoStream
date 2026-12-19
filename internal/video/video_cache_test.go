package video

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestVideoCache(t *testing.T) (*RedisVideoCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { client.Close() })
	return &RedisVideoCache{Client: client, TTL: 10 * time.Minute, Jitter: time.Minute, MissingTTL: 30 * time.Second}, server
}

func TestRedisVideoCacheRoundTripAndExpiry(t *testing.T) {
	cache, server := newTestVideoCache(t)
	ctx := context.Background()
	if video, hit, err := cache.Get(ctx, 42); err != nil || hit || video != nil {
		t.Fatalf("a missing key must be a miss, not an error: %v, hit %v, err %v", video, hit, err)
	}
	video := Video{ID: 42, AuthorID: 7, Title: "缓存 <测试>", PlayURL: "/media/videos/a.mp4", CoverURL: "/cover.svg", CreatedAt: time.Date(2026, 11, 3, 10, 0, 0, 123000000, time.UTC)}
	if stored, err := cache.Set(ctx, video); err != nil || !stored {
		t.Fatalf("an empty key must be filled: stored %v, err %v", stored, err)
	}
	key := "gostream:video:v1:42"
	if ttl := server.TTL(key); ttl < 10*time.Minute || ttl >= 11*time.Minute {
		t.Fatalf("TTL %v must be within [10m, 11m)", ttl)
	}
	got, hit, err := cache.Get(ctx, 42)
	if err != nil || !hit || got == nil || got.ID != 42 || got.AuthorID != 7 || got.Title != video.Title || got.PlayURL != video.PlayURL || got.CoverURL != video.CoverURL || !got.CreatedAt.Equal(video.CreatedAt) {
		t.Fatalf("round trip changed the video: %+v, hit %v, err %v", got, hit, err)
	}
	if err := cache.Delete(ctx, 42); err != nil || server.Exists(key) {
		t.Fatalf("delete must remove the key: %v", err)
	}
	if err := cache.Delete(ctx, 42); err != nil {
		t.Fatalf("deleting a missing key must succeed: %v", err)
	}
}

func TestRedisVideoCacheMissingMarker(t *testing.T) {
	cache, server := newTestVideoCache(t)
	ctx := context.Background()
	if err := cache.SetMissing(ctx, 7); err != nil {
		t.Fatal(err)
	}
	key := "gostream:video:v1:7"
	if value, err := server.Get(key); err != nil || value != "missing" {
		t.Fatalf("expected the missing marker, got %q, %v", value, err)
	}
	if ttl := server.TTL(key); ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("the marker must be short-lived, TTL %v", ttl)
	}
	// A marker is a hit without a video, so the service answers 404 without MySQL.
	if video, hit, err := cache.Get(ctx, 7); err != nil || !hit || video != nil {
		t.Fatalf("marker must read as (nil, true, nil): %v, %v, %v", video, hit, err)
	}
	if err := cache.Delete(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := cache.Get(ctx, 7); err != nil || hit {
		t.Fatal("deleting the marker must turn it back into a miss")
	}
	// Without a TTL the marker would never expire and would hide a video published later with this ID.
	cache.MissingTTL = 0
	if err := cache.SetMissing(ctx, 8); err != nil || server.Exists("gostream:video:v1:8") {
		t.Fatalf("a marker without a TTL must not be written: %v", err)
	}
	// Deleting a video goes through SetMissing, so without a marker the cached copy must still go.
	if _, err := cache.Set(ctx, Video{ID: 9}); err != nil || !server.Exists("gostream:video:v1:9") {
		t.Fatalf("setup: %v", err)
	}
	if err := cache.SetMissing(ctx, 9); err != nil || server.Exists("gostream:video:v1:9") {
		t.Fatalf("with no marker TTL the cached copy must be deleted: %v", err)
	}
}

// A write-back only fills an empty key (SET NX). It never overwrites another copy, and above all not
// the marker a delete leaves behind: a reader that loaded the row before the delete must not be able
// to put the deleted video back afterwards.
func TestRedisVideoCacheSetNeverOverwrites(t *testing.T) {
	cache, server := newTestVideoCache(t)
	ctx := context.Background()
	key := "gostream:video:v1:42"
	first := Video{ID: 42, Title: "first"}
	if stored, err := cache.Set(ctx, first); err != nil || !stored {
		t.Fatalf("an empty key must be filled: stored %v, err %v", stored, err)
	}
	ttl := server.TTL(key)
	if stored, err := cache.Set(ctx, Video{ID: 42, Title: "second"}); err != nil || stored {
		t.Fatalf("an existing copy must not be overwritten: stored %v, err %v", stored, err)
	}
	if got, _, err := cache.Get(ctx, 42); err != nil || got == nil || got.Title != "first" || server.TTL(key) != ttl {
		t.Fatalf("the first copy and its TTL must stay: %+v, %v, TTL %v (was %v)", got, err, server.TTL(key), ttl)
	}
	// Deleting the video writes the marker over the cached copy ...
	if err := cache.SetMissing(ctx, 42); err != nil {
		t.Fatal(err)
	}
	// ... and a late write-back of the old row cannot replace it.
	if stored, err := cache.Set(ctx, first); err != nil || stored {
		t.Fatalf("a late write-back must not overwrite the marker: stored %v, err %v", stored, err)
	}
	if value, err := server.Get(key); err != nil || value != "missing" {
		t.Fatalf("the marker must survive the write-back, got %q (%v)", value, err)
	}
	if ttl := server.TTL(key); ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("the marker must keep its short TTL, got %v", ttl)
	}
}

func TestRedisVideoCacheJitterSpreadsExpiry(t *testing.T) {
	cache, server := newTestVideoCache(t)
	ttls := map[time.Duration]bool{}
	for id := uint64(1); id <= 20; id++ {
		if _, err := cache.Set(context.Background(), Video{ID: id, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		ttls[server.TTL(fmt.Sprintf("gostream:video:v1:%d", id))] = true
	}
	if len(ttls) < 2 {
		t.Fatal("jitter must spread expirations so entries do not all expire together")
	}
}

func TestRedisVideoCacheErrors(t *testing.T) {
	cache, server := newTestVideoCache(t)
	ctx := context.Background()
	// A corrupted entry is reported as an error so the service falls back to MySQL.
	if err := server.Set("gostream:video:v1:7", "not-json"); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := cache.Get(ctx, 7); err == nil || hit {
		t.Fatal("a corrupted entry must be an error, not a hit")
	}
	// When Redis is down every operation returns an error instead of pretending to succeed.
	server.Close()
	if _, hit, err := cache.Get(ctx, 7); err == nil || hit {
		t.Fatal("Get must fail while Redis is down")
	}
	if _, err := cache.Set(ctx, Video{ID: 7}); err == nil {
		t.Fatal("Set must fail while Redis is down")
	}
	if err := cache.SetMissing(ctx, 7); err == nil {
		t.Fatal("SetMissing must fail while Redis is down")
	}
	if err := cache.Delete(ctx, 7); err == nil {
		t.Fatal("Delete must fail while Redis is down")
	}
}
