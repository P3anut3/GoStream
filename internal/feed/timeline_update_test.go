package feed

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"
)

// publishedAt is a publish time: 2026-11-05 12:00:00 UTC plus the given seconds.
func publishedAt(seconds int) time.Time {
	return time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC).Add(time.Duration(seconds) * time.Second)
}

func TestRedisTimelineAddKeepsMySQLOrder(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	var videos []FeedItem
	for id := uint64(1); id <= 20; id++ {
		videos = append(videos, FeedItem{ID: id, AuthorID: id % 3, Title: "video", CreatedAt: publishedAt(random.IntN(5))})
	}
	timeline, _ := newTestTimeline(t, 100)
	if err := timeline.Rebuild(context.Background(), newestFirst(videos)); err != nil {
		t.Fatal(err)
	}
	// New videos arrive in the newest second or later, several within one second, the way publishes do.
	for id := uint64(21); id <= 40; id++ {
		video := FeedItem{ID: id, AuthorID: id % 3, Title: fmt.Sprintf("new %d", id), PlayURL: "/media/videos/new.mp4",
			CoverURL: "/cover.svg", CreatedAt: publishedAt(4 + random.IntN(3))}
		if err := timeline.Add(context.Background(), video); err != nil {
			t.Fatal(err)
		}
		videos = append(videos, video)
		for _, limit := range []int{1, 3, 7} {
			if got, want := readTimeline(t, timeline, limit), feedIDs(newestFirst(videos)); !slices.Equal(got, want) {
				t.Fatalf("after adding %d, limit %d: %v, want the MySQL order %v", id, limit, got, want)
			}
		}
	}
	// An added row reads back exactly like a rebuilt one.
	newest := newestFirst(videos)[0]
	items, state, err := timeline.Page(context.Background(), nil, 1)
	if err != nil || state != PageHit || len(items) != 1 {
		t.Fatalf("first page: %v %v %v", items, state, err)
	}
	if got := items[0]; got.ID != newest.ID || got.AuthorID != newest.AuthorID || got.Title != newest.Title ||
		got.PlayURL != newest.PlayURL || got.CoverURL != newest.CoverURL || !got.CreatedAt.Equal(newest.CreatedAt) {
		t.Fatalf("added row %+v, want %+v", got, newest)
	}
}

func TestRedisTimelineAddTrimsTheWindow(t *testing.T) {
	timeline, server := newTestTimeline(t, 3)
	videos := []FeedItem{{ID: 3, CreatedAt: publishedAt(3)}, {ID: 2, CreatedAt: publishedAt(2)}, {ID: 1, CreatedAt: publishedAt(1)}}
	if err := timeline.Rebuild(context.Background(), videos); err != nil {
		t.Fatal(err)
	}
	if members, _ := server.ZMembers(timelineIDsKey); members[0] != sentinelEnd {
		t.Fatalf("all three videos fit, so the bottom must be the end marker: %v", members)
	}
	if err := timeline.Add(context.Background(), FeedItem{ID: 4, CreatedAt: publishedAt(4)}); err != nil {
		t.Fatal(err)
	}
	want := []string{sentinelMore, timelineMember(2), timelineMember(3), timelineMember(4)}
	if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, want) {
		t.Fatalf("the window must keep the newest three above a more marker: %v, want %v", members, want)
	}
	fields, _ := server.HKeys(timelineVideosKey)
	slices.Sort(fields)
	if !slices.Equal(fields, want[1:]) {
		t.Fatalf("the trimmed video's row must go as well: %v", fields)
	}
	// The oldest video now lives only in MySQL: the window answers what it holds and sends the rest there.
	if items, state, err := timeline.Page(context.Background(), nil, 3); err != nil || state != PageHit || !slices.Equal(feedIDs(items), []uint64{4, 3, 2}) {
		t.Fatalf("first page: %v %v %v", feedIDs(items), state, err)
	}
	if _, state, err := timeline.Page(context.Background(), nil, 4); err != nil || state != PageBeyond {
		t.Fatalf("a page reaching past the window must go to MySQL: %v %v", state, err)
	}
}

func TestRedisTimelineAddLeavesWhatItCannotPlace(t *testing.T) {
	ctx := context.Background()
	video := FeedItem{ID: 9, CreatedAt: publishedAt(9)}
	t.Run("no_timeline", func(t *testing.T) {
		timeline, server := newTestTimeline(t, 10)
		if err := timeline.Add(ctx, video); err != nil {
			t.Fatal(err)
		}
		if server.Exists(timelineIDsKey) || server.Exists(timelineVideosKey) {
			t.Fatal("without a timeline nothing is written: a lone video would look like the whole feed")
		}
		expectRemembered(t, server, video)
	})
	// Half a timeline: the next read must rebuild it rather than trust a patched copy.
	for _, tc := range []struct {
		name   string
		damage func(*testing.T, *RedisTimeline)
	}{
		{"empty_feed_has_no_rows", func(t *testing.T, tl *RedisTimeline) {
			if err := tl.Rebuild(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"rows_expired", func(t *testing.T, tl *RedisTimeline) {
			if err := tl.Rebuild(ctx, []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}); err != nil {
				t.Fatal(err)
			}
			tl.Client.Del(ctx, timelineVideosKey)
		}},
		{"order_expired", func(t *testing.T, tl *RedisTimeline) {
			if err := tl.Rebuild(ctx, []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}); err != nil {
				t.Fatal(err)
			}
			tl.Client.Del(ctx, timelineIDsKey)
		}},
		{"no_marker", func(t *testing.T, tl *RedisTimeline) {
			if err := tl.Rebuild(ctx, []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}); err != nil {
				t.Fatal(err)
			}
			tl.Client.ZRem(ctx, timelineIDsKey, sentinelEnd)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeline, server := newTestTimeline(t, 10)
			tc.damage(t, timeline)
			if err := timeline.Add(ctx, video); err != nil {
				t.Fatal(err)
			}
			if server.Exists(timelineIDsKey) || server.Exists(timelineVideosKey) {
				t.Fatal("an incomplete timeline must be dropped, so the next read rebuilds it")
			}
			expectRemembered(t, server, video)
		})
	}
	t.Run("older_than_a_window_with_more_below", func(t *testing.T) {
		// Window 3 over videos 40, 30, 20 and 10: the window holds 40, 30 and 20, video 10 lives only in
		// MySQL. Deleting 40 leaves room in the window, so nothing gets trimmed back out below.
		timeline, server := newTestTimeline(t, 3)
		newest := []FeedItem{{ID: 40, CreatedAt: publishedAt(4)}, {ID: 30, CreatedAt: publishedAt(3)},
			{ID: 20, CreatedAt: publishedAt(2)}, {ID: 10, CreatedAt: publishedAt(1)}}
		if err := timeline.Rebuild(ctx, newest); err != nil {
			t.Fatal(err)
		}
		if err := timeline.Remove(ctx, 40); err != nil {
			t.Fatal(err)
		}
		before, _ := server.ZMembers(timelineIDsKey)
		// Older than the window's bottom (20): by second, and within the same second by ID. Putting the
		// first in would skip video 10, which sits between it and the window: reading past it, MySQL is
		// asked only for what is older still.
		for _, older := range []FeedItem{{ID: 5, CreatedAt: publishedAt(0)}, {ID: 15, CreatedAt: publishedAt(2)}} {
			if err := timeline.Add(ctx, older); err != nil {
				t.Fatal(err)
			}
		}
		if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, before) {
			t.Fatalf("videos below the window must stay out: %v, was %v", members, before)
		}
		// Newer than the bottom, within the same second: it goes in.
		if err := timeline.Add(ctx, FeedItem{ID: 25, CreatedAt: publishedAt(2)}); err != nil {
			t.Fatal(err)
		}
		want := []string{sentinelMore, timelineMember(20), timelineMember(25), timelineMember(30)}
		if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, want) {
			t.Fatalf("got %v, want %v", members, want)
		}
		// One more fills the window past its size: the oldest (20) is trimmed.
		if err := timeline.Add(ctx, FeedItem{ID: 50, CreatedAt: publishedAt(5)}); err != nil {
			t.Fatal(err)
		}
		want = []string{sentinelMore, timelineMember(25), timelineMember(30), timelineMember(50)}
		if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, want) {
			t.Fatalf("got %v, want %v", members, want)
		}
	})
	t.Run("window_without_videos_and_more_below", func(t *testing.T) {
		timeline, server := newTestTimeline(t, 10)
		server.ZAdd(timelineIDsKey, 0, sentinelMore)
		server.HSet(timelineVideosKey, "stale", "{}")
		if err := timeline.Add(ctx, video); err != nil {
			t.Fatal(err)
		}
		if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, []string{sentinelMore}) {
			t.Fatalf("with nothing to compare against, the video must stay out: %v", members)
		}
	})
}

func TestRedisTimelineAddIsIdempotentAndKeepsTheExpiry(t *testing.T) {
	timeline, server := newTestTimeline(t, 10)
	if err := timeline.Rebuild(context.Background(), []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}); err != nil {
		t.Fatal(err)
	}
	server.FastForward(20 * time.Second)
	video := FeedItem{ID: 2, Title: "twice", CreatedAt: publishedAt(2)}
	for range 2 {
		if err := timeline.Add(context.Background(), video); err != nil {
			t.Fatal(err)
		}
	}
	if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, []string{sentinelEnd, timelineMember(1), timelineMember(2)}) {
		t.Fatalf("adding the same video twice must leave one copy: %v", members)
	}
	// Adding must not push the expiry back: the timeline is still rebuilt from MySQL a minute after the last rebuild.
	for _, key := range []string{timelineIDsKey, timelineVideosKey} {
		if ttl := server.TTL(key); ttl != 40*time.Second {
			t.Fatalf("%s: expiry %v, want the 40 seconds left from the rebuild", key, ttl)
		}
	}
}

func TestRedisTimelineAddRejectsWhatItCannotPlace(t *testing.T) {
	timeline, server := newTestTimeline(t, 10)
	if err := timeline.Rebuild(context.Background(), []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}); err != nil {
		t.Fatal(err)
	}
	before, _ := server.ZMembers(timelineIDsKey)
	for _, video := range []FeedItem{{ID: 2}, {CreatedAt: publishedAt(2)}} {
		if err := timeline.Add(context.Background(), video); err == nil {
			t.Fatalf("%+v: a video without an ID or a publish time must be refused", video)
		}
	}
	timeline.Size = 0
	if err := timeline.Add(context.Background(), FeedItem{ID: 2, CreatedAt: publishedAt(2)}); err == nil {
		t.Fatal("a timeline without a window must refuse to add")
	}
	if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, before) {
		t.Fatalf("a refused add must change nothing: %v", members)
	}
}

func TestRedisTimelineRemove(t *testing.T) {
	ctx := context.Background()
	timeline, server := newTestTimeline(t, 2)
	newest := []FeedItem{{ID: 3, CreatedAt: publishedAt(3)}, {ID: 2, CreatedAt: publishedAt(2)}, {ID: 1, CreatedAt: publishedAt(1)}}
	if err := timeline.Rebuild(ctx, newest); err != nil {
		t.Fatal(err)
	}
	if err := timeline.Remove(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if members, _ := server.ZMembers(timelineIDsKey); !slices.Equal(members, []string{sentinelMore, timelineMember(2)}) {
		t.Fatalf("the removed video must leave the order: %v", members)
	}
	if server.HGet(timelineVideosKey, timelineMember(3)) != "" {
		t.Fatal("the removed video's row must go as well")
	}
	// The window shrinks; past what it still holds, pages go to MySQL.
	if items, state, err := timeline.Page(ctx, nil, 1); err != nil || state != PageHit || !slices.Equal(feedIDs(items), []uint64{2}) {
		t.Fatalf("first page: %v %v %v", feedIDs(items), state, err)
	}
	if _, state, err := timeline.Page(ctx, nil, 2); err != nil || state != PageBeyond {
		t.Fatalf("past the shrunken window: %v %v", state, err)
	}
	// A video outside the window, or one that was never there, is not an error.
	for _, id := range []uint64{1, 99} {
		if err := timeline.Remove(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Removing from a missing timeline must not create one.
	empty, emptyServer := newTestTimeline(t, 2)
	if err := empty.Remove(ctx, 3); err != nil || emptyServer.Exists(timelineIDsKey) || emptyServer.Exists(timelineVideosKey) {
		t.Fatalf("removing from no timeline must write nothing: %v", err)
	}
}

func TestRedisTimelineUpdatesReportRedisFailures(t *testing.T) {
	timeline, server := newTestTimeline(t, 10)
	server.Close()
	if err := timeline.Add(context.Background(), FeedItem{ID: 1, CreatedAt: publishedAt(1)}); err == nil {
		t.Fatal("Add must report that Redis is unreachable, so the service can drop the timeline")
	}
	if err := timeline.Remove(context.Background(), 1); err == nil {
		t.Fatal("Remove must report that Redis is unreachable")
	}
}

// memoryFeed is a Repository over a slice of videos, with the order and cursor condition of the SQL in
// repository.go: created_at DESC, id DESC, after (created_at < ?) OR (created_at = ? AND id < ?).
type memoryFeed struct {
	mu     sync.Mutex
	videos []FeedItem
}

func (r *memoryFeed) ListLatest(_ context.Context, position *Position, limit int) ([]FeedItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := make([]FeedItem, 0, limit)
	for _, video := range newestFirst(r.videos) {
		if position != nil && !video.CreatedAt.Before(position.CreatedAt) && !(video.CreatedAt.Equal(position.CreatedAt) && video.ID < position.ID) {
			continue
		}
		if items = append(items, video); len(items) == limit {
			break
		}
	}
	return items, nil
}

func (r *memoryFeed) ListFollowing(context.Context, uint64, *Position, int) ([]FeedItem, error) {
	return nil, fmt.Errorf("the latest feed must not query the following feed")
}

func (r *memoryFeed) LoadMetadata(context.Context, []uint64, []uint64, uint64) (Metadata, error) {
	return Metadata{}, nil
}

func (r *memoryFeed) snapshot() []FeedItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.videos)
}

func (r *memoryFeed) add(video FeedItem) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.videos = append(r.videos, video)
}

func (r *memoryFeed) remove(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.videos = slices.DeleteFunc(r.videos, func(video FeedItem) bool { return video.ID == id })
}

// countingMetrics counts the service's timeline reads by result and the rebuilds it ran.
type countingMetrics struct {
	mu       sync.Mutex
	reads    map[string]int
	rebuilds int
}

func (m *countingMetrics) Read(result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reads == nil {
		m.reads = make(map[string]int)
	}
	m.reads[result]++
}

func (m *countingMetrics) Rebuild(error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rebuilds++
}

func (m *countingMetrics) snapshot() (map[string]int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reads := make(map[string]int, len(m.reads))
	for result, n := range m.reads {
		reads[result] = n
	}
	return reads, m.rebuilds
}

// walkLatest pages through the service's latest feed to the end and returns the video IDs in order.
func walkLatest(t *testing.T, service *Service, limits func() int) []uint64 {
	t.Helper()
	var ids []uint64
	token := ""
	for range 1000 {
		page, err := service.ListLatest(context.Background(), limits(), token)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, feedIDs(page.Videos)...)
		if !page.HasMore {
			return ids
		}
		token = page.NextCursor
	}
	t.Fatal("pagination did not finish")
	return nil
}

func TestLatestFeedServesPublishedVideosWithoutRebuilding(t *testing.T) {
	ctx := context.Background()
	repository := &memoryFeed{}
	for id := uint64(1); id <= 5; id++ {
		repository.add(FeedItem{ID: id, AuthorID: 1, CreatedAt: publishedAt(int(id))})
	}
	timeline, _ := newTestTimeline(t, 500)
	metrics := &countingMetrics{}
	service := NewService(repository, testCursorCodec(t), timeline, metrics)
	first := func() []uint64 {
		t.Helper()
		page, err := service.ListLatest(ctx, 3, "")
		if err != nil {
			t.Fatal(err)
		}
		return feedIDs(page.Videos)
	}
	if got := first(); !slices.Equal(got, []uint64{5, 4, 3}) {
		t.Fatalf("first read: %v", got)
	}
	for id := uint64(6); id <= 8; id++ {
		video := FeedItem{ID: id, AuthorID: 1, CreatedAt: publishedAt(10)}
		repository.add(video)
		service.AddLatest(ctx, video)
	}
	if got := first(); !slices.Equal(got, []uint64{8, 7, 6}) {
		t.Fatalf("after three publishes the newest must be on top: %v", got)
	}
	repository.remove(8)
	service.RemoveLatest(ctx, 8)
	if got := first(); !slices.Equal(got, []uint64{7, 6, 5}) {
		t.Fatalf("after deleting 8: %v", got)
	}
	reads, rebuilds := metrics.snapshot()
	if rebuilds != 1 || reads[ReadRebuilt] != 1 || reads[ReadHit] != 2 {
		t.Fatalf("only the first read may rebuild; publishes and deletes update the timeline in place: reads %v, rebuilds %d", reads, rebuilds)
	}
}

// TestLatestTimelineFollowsPublishesAndDeletes publishes and deletes at random, through the service, with
// a small window so the window trims, runs out of videos and falls back to MySQL. After every change,
// paging through the whole feed must give exactly the MySQL order: nothing skipped, nothing repeated,
// nothing deleted.
func TestLatestTimelineFollowsPublishesAndDeletes(t *testing.T) {
	ctx := context.Background()
	random := rand.New(rand.NewPCG(5, 6))
	repository := &memoryFeed{}
	var lastID uint64
	clock := 0
	publish := func() FeedItem {
		lastID++
		clock += random.IntN(2) // half the time in the same second as the previous video
		video := FeedItem{ID: lastID, AuthorID: 1 + lastID%4, Title: fmt.Sprintf("video %d", lastID), CreatedAt: publishedAt(clock)}
		repository.add(video)
		return video
	}
	for range 30 {
		publish()
	}
	timeline, _ := newTestTimeline(t, 8)
	metrics := &countingMetrics{}
	service := NewService(repository, testCursorCodec(t), timeline, metrics)
	limits := func() int { return 1 + random.IntN(5) }
	check := func(step string) {
		t.Helper()
		if got, want := walkLatest(t, service, limits), feedIDs(newestFirst(repository.snapshot())); !slices.Equal(got, want) {
			t.Fatalf("%s: paging gave %v, want the MySQL order %v", step, got, want)
		}
	}
	check("first walk")
	for step := range 300 {
		existing := repository.snapshot()
		if len(existing) == 0 || random.IntN(3) > 0 {
			service.AddLatest(ctx, publish())
		} else {
			// Deletes hit the newest videos more often, so the window really empties now and then.
			ordered := newestFirst(existing)
			victim := ordered[random.IntN(min(len(ordered), 1+random.IntN(12)))]
			repository.remove(victim.ID)
			service.RemoveLatest(ctx, victim.ID)
		}
		check(fmt.Sprintf("after step %d", step))
	}
	reads, rebuilds := metrics.snapshot()
	t.Logf("timeline reads %v, rebuilds %d", reads, rebuilds)
	if reads[ReadError] != 0 {
		t.Fatalf("no read may fail: %v", reads)
	}
}
