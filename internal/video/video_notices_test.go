package video

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// waitUntil polls until ok is true.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// noticeInstance is an API instance as far as this package is concerned: its own cache in the process,
// Redis and the videos table shared with the others.
type noticeInstance struct {
	service *VideoService
	local   *LocalVideoCache
}

// newNoticeInstances starts n instances that listen to each other. The local copies live for a minute,
// so whatever disappears earlier was cleared by a notice.
func newNoticeInstances(t *testing.T, server *miniredis.Miniredis, repo VideoRepository, n int) []noticeInstance {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var listeners sync.WaitGroup
	instances := make([]noticeInstance, n)
	for i := range instances {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), DialTimeout: time.Second, ReadTimeout: 300 * time.Millisecond,
			WriteTimeout: 300 * time.Millisecond, MaxRetries: -1, DialerRetries: 1})
		t.Cleanup(func() { client.Close() })
		local := NewLocalVideoCache(&RedisVideoCache{Client: client, TTL: 10 * time.Minute, Jitter: time.Minute, MissingTTL: 30 * time.Second}, time.Minute)
		notices := &RedisNotices{Client: client}
		instances[i] = noticeInstance{service: NewVideoService(repo, local), local: local}
		instances[i].service.UseNotices(notices)
		listeners.Go(func() { notices.Listen(ctx, local) })
	}
	t.Cleanup(func() {
		cancel()
		listeners.Wait() // Listen must return once its context ends
	})
	waitUntil(t, "every instance listens", func() bool { return server.PubSubNumSub(NoticeChannel)[NoticeChannel] == n })
	return instances
}

func silenceLogs(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
}

// TestDeletingOnOneInstanceClearsTheOthers: without notices the other instance kept showing a deleted
// video for as long as its own copy lived (measured: 5 seconds), so refreshing the page could show it,
// hide it and show it again, depending on which instance answered.
func TestDeletingOnOneInstanceClearsTheOthers(t *testing.T) {
	server := miniredis.RunT(t)
	stored := storedTestVideo()
	repo := &heldVideoRepository{videos: map[uint64]Video{42: stored}}
	instances := newNoticeInstances(t, server, repo, 3)
	ctx := context.Background()
	for i, instance := range instances {
		if video, err := instance.service.GetVideo(ctx, 42); err != nil || video != stored {
			t.Fatalf("instance %d before the delete: %+v, %v", i, video, err)
		}
	}
	if err := instances[0].service.DeleteVideo(ctx, 42, stored.AuthorID); err != nil {
		t.Fatal(err)
	}
	finds := repo.findCount()
	for i, instance := range instances {
		waitUntil(t, "every instance answers 404", func() bool {
			_, err := instance.service.GetVideo(ctx, 42)
			return errors.Is(err, ErrVideoNotFound)
		})
		// The marker is kept in the process too: reading it again asks neither Redis nor MySQL.
		if video, hit := instance.local.local.Get("42"); !hit || video.(*Video) != nil {
			t.Fatalf("instance %d must remember that the video is gone: %v, %v", i, video, hit)
		}
	}
	if extra := repo.findCount() - finds; extra != 0 {
		t.Fatalf("the marker in Redis answers, %d extra queries", extra)
	}
}

// TestPublishingClearsTheMarkerOnEveryInstance: someone opened the address of a video that does not exist
// yet, so an instance remembers "missing". Publishing it on another instance must clear that too.
func TestPublishingClearsTheMarkerOnEveryInstance(t *testing.T) {
	server := miniredis.RunT(t)
	repo := &heldVideoRepository{videos: map[uint64]Video{}}
	instances := newNoticeInstances(t, server, repo, 2)
	ctx := context.Background()
	for i, instance := range instances {
		if _, err := instance.service.GetVideo(ctx, 42); !errors.Is(err, ErrVideoNotFound) {
			t.Fatalf("instance %d before publishing: %v", i, err)
		}
	}
	stored := storedTestVideo()
	repo.mu.Lock()
	repo.videos[42] = stored
	repo.mu.Unlock()
	instances[1].service.Forget(ctx, 42)
	for _, instance := range instances {
		waitUntil(t, "every instance shows the new video", func() bool {
			video, err := instance.service.GetVideo(ctx, 42)
			return err == nil && video == stored
		})
	}
}

// TestNoticesAfterAnInterruption: notices sent while an instance was not connected are lost, so once it
// is subscribed again it forgets everything it holds.
func TestNoticesAfterAnInterruption(t *testing.T) {
	silenceLogs(t)
	server := miniredis.RunT(t)
	stored := storedTestVideo()
	repo := &heldVideoRepository{videos: map[uint64]Video{42: stored}}
	instance := newNoticeInstances(t, server, repo, 1)[0]
	ctx := context.Background()
	held := func() bool { _, ok := instance.local.local.Get("42"); return ok }
	// The subscription clears the cache as well, a moment after the server counts it.
	waitUntil(t, "a read is kept in the process", func() bool {
		_, err := instance.service.GetVideo(ctx, 42)
		return err == nil && held()
	})
	server.Close()
	if err := instance.service.DeleteVideo(ctx, 42, stored.AuthorID); err != nil {
		t.Fatalf("a delete succeeds without Redis: %v", err)
	}
	instance.local.local.SetDefault("42", &stored) // the copy of an instance that did not hear about it
	if err := server.Restart(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the cache is empty after subscribing again", func() bool { return !held() })
}

// TestMalformedNoticesAreIgnored: messages arrive in order, so the last one proves that the ones before
// it were dropped, not just slow.
func TestMalformedNoticesAreIgnored(t *testing.T) {
	silenceLogs(t)
	server := miniredis.RunT(t)
	repo := &heldVideoRepository{videos: map[uint64]Video{42: storedTestVideo()}}
	instance := newNoticeInstances(t, server, repo, 1)[0]
	cache := instance.local.local
	waitUntil(t, "the subscription has cleared the cache", func() bool { return instance.local.forgetCount() > 0 })
	stored := storedTestVideo()
	cache.SetDefault("42", &stored)
	cache.SetDefault("43", &stored)
	for _, payload := range []string{"", "abc", "-42", "42 ", "42,43", `{"id":42}`} {
		server.Publish(NoticeChannel, payload)
	}
	server.Publish(NoticeChannel, "43")
	waitUntil(t, "the well-formed notice is handled", func() bool { _, ok := cache.Get("43"); return !ok })
	if _, ok := cache.Get("42"); !ok {
		t.Fatal("a malformed notice must not clear anything")
	}
}

// slowCache is Redis with a read that can be held after it has got its answer (a GC pause, a slow network).
type slowCache struct {
	VideoCache
	read, resume chan struct{}
}

func (c *slowCache) Get(ctx context.Context, id uint64) (*Video, bool, error) {
	video, hit, err := c.VideoCache.Get(ctx, id)
	c.read <- struct{}{}
	<-c.resume
	return video, hit, err
}

func (c *slowCache) Set(ctx context.Context, video Video) (bool, error) {
	stored, err := c.VideoCache.Set(ctx, video)
	c.read <- struct{}{}
	<-c.resume
	return stored, err
}

// TestANoticeDuringAReadIsNotLost: a read has got the video from Redis and stalls; meanwhile it is deleted
// and the notice arrives, with nothing to clear yet. The read must not put its old copy into the process
// cache afterwards: no second notice comes, so it would stay for the whole TTL.
func TestANoticeDuringAReadIsNotLost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		read   func(*LocalVideoCache)
		forget func(*LocalVideoCache)
	}{
		{"get_then_this_video", func(c *LocalVideoCache) { c.Get(context.Background(), 42) }, func(c *LocalVideoCache) { c.Forget(42) }},
		{"get_then_everything", func(c *LocalVideoCache) { c.Get(context.Background(), 42) }, (*LocalVideoCache).ForgetAll},
		{"write_back_then_this_video", func(c *LocalVideoCache) { c.Set(context.Background(), storedTestVideo()) }, func(c *LocalVideoCache) { c.Forget(42) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := newFakeVideoCache()
			if tc.name != "write_back_then_this_video" {
				stored := storedTestVideo()
				next.items[42] = &stored
			}
			slow := &slowCache{VideoCache: next, read: make(chan struct{}), resume: make(chan struct{})}
			local := NewLocalVideoCache(slow, time.Minute)
			done := make(chan struct{})
			go func() { defer close(done); tc.read(local) }()
			<-slow.read
			tc.forget(local)
			slow.resume <- struct{}{}
			<-done
			if video, ok := local.local.Get("42"); ok {
				t.Fatalf("the process kept what it read before the notice: %v", video)
			}
			// Without a notice in between, the next read is kept as usual.
			go func() { <-slow.read; slow.resume <- struct{}{} }()
			local.Get(context.Background(), 42)
			if _, ok := local.local.Get("42"); !ok {
				t.Fatal("a read with no notice in between must be kept")
			}
		})
	}
}

// failingNotices is Redis refusing to publish.
type failingNotices struct{ calls []uint64 }

func (n *failingNotices) VideoChanged(_ context.Context, id uint64) error {
	n.calls = append(n.calls, id)
	return errors.New("redis down")
}

// TestNoticesAreBestEffort: the change is in MySQL already; not reaching the others must not turn it into
// an error. A delete that did not happen is not announced.
func TestNoticesAreBestEffort(t *testing.T) {
	silenceLogs(t)
	stored := storedTestVideo()
	repo := &heldVideoRepository{videos: map[uint64]Video{42: stored}}
	notices := &failingNotices{}
	service := NewVideoService(repo, newFakeVideoCache())
	service.UseNotices(notices)
	ctx := context.Background()
	if err := service.DeleteVideo(ctx, 42, stored.AuthorID+1); !errors.Is(err, ErrVideoNotFound) || len(notices.calls) != 0 {
		t.Fatalf("somebody else's delete: %v, announced %v", err, notices.calls)
	}
	if err := service.DeleteVideo(ctx, 42, stored.AuthorID); err != nil {
		t.Fatal(err)
	}
	service.Forget(ctx, 43)
	if len(notices.calls) != 2 || notices.calls[0] != 42 || notices.calls[1] != 43 {
		t.Fatalf("both changes are announced: %v", notices.calls)
	}
}
