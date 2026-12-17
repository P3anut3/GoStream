package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// expectRemembered checks that a video published while there was no complete timeline waits in recent,
// for pendingKeep, encoded the way the timeline stores it.
func expectRemembered(t *testing.T, server *miniredis.Miniredis, video FeedItem) {
	t.Helper()
	member := timelineMember(video.ID)
	if score, err := server.ZScore(recentIDsKey, member); err != nil || score != float64(video.CreatedAt.UnixMilli()) {
		t.Fatalf("video %d must wait in recent at its publish time: %v (%v)", video.ID, score, err)
	}
	var row timelineVideo
	if err := json.Unmarshal([]byte(server.HGet(recentVideosKey, member)), &row); err != nil || row.ID != video.ID {
		t.Fatalf("video %d's row in recent: %+v (%v)", video.ID, row, err)
	}
	for _, key := range []string{recentIDsKey, recentVideosKey} {
		if ttl := server.TTL(key); ttl != pendingKeep {
			t.Fatalf("%s: expiry %v, want %v", key, ttl, pendingKeep)
		}
	}
}

// A rebuild reads MySQL, and only then writes Redis. Whatever was published or deleted in between is
// not in what it read; writing must still leave the timeline as MySQL has it now.
func TestRedisTimelineRebuildMergesWhatHappenedMeanwhile(t *testing.T) {
	ctx := context.Background()
	videos := func(ids ...int) []FeedItem {
		items := make([]FeedItem, len(ids))
		for i, id := range ids {
			items[i] = FeedItem{ID: uint64(id), Title: fmt.Sprintf("video %d", id), CreatedAt: publishedAt(id)}
		}
		return items
	}
	for _, tc := range []struct {
		name      string
		size      int
		read      []FeedItem // what the rebuild read from MySQL, newest first
		meanwhile func(*testing.T, *RedisTimeline, *miniredis.Miniredis)
		want      []string // the timeline's members afterwards, lowest score first
	}{
		{"a_publish", 10, videos(5, 4, 3, 2, 1), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustAdd(t, tl, videos(6)[0])
		}, members(sentinelEnd, 1, 2, 3, 4, 5, 6)},
		{"a_delete", 10, videos(5, 4, 3, 2, 1), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustRemove(t, tl, 3)
		}, members(sentinelEnd, 1, 2, 4, 5)},
		{"a_publish_deleted_again", 10, videos(5, 4, 3, 2, 1), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustAdd(t, tl, videos(6)[0])
			mustRemove(t, tl, 6)
		}, members(sentinelEnd, 1, 2, 3, 4, 5)},
		{"publishes_past_the_window", 3, videos(5, 4, 3, 2), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustAdd(t, tl, videos(6)[0])
		}, members(sentinelMore, 4, 5, 6)},
		{"publishes_filling_a_window_that_held_everything", 3, videos(2, 1), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustAdd(t, tl, videos(3)[0])
			mustAdd(t, tl, videos(4)[0])
		}, members(sentinelMore, 2, 3, 4)},
		{"older_than_a_window_with_more_below", 3, videos(5, 4, 3, 2), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			// Committed late: it lives in MySQL below the window, where reading past the bottom finds it.
			mustAdd(t, tl, FeedItem{ID: 7, CreatedAt: publishedAt(2)})
			mustAdd(t, tl, FeedItem{ID: 1, CreatedAt: publishedAt(3)}) // the bottom's second, a smaller ID
		}, members(sentinelMore, 3, 4, 5)},
		{"same_second_as_the_bottom_with_a_larger_id", 3, videos(5, 4, 3, 2), func(t *testing.T, tl *RedisTimeline, _ *miniredis.Miniredis) {
			mustAdd(t, tl, FeedItem{ID: 8, CreatedAt: publishedAt(3)})
		}, []string{sentinelMore, timelineMember(8), timelineMember(4), timelineMember(5)}},
		{"what_waited_too_long_is_gone", 10, videos(5, 4), func(t *testing.T, tl *RedisTimeline, server *miniredis.Miniredis) {
			// By then every rebuild that could have missed it has written; a new one reads it from MySQL.
			mustAdd(t, tl, videos(6)[0])
			mustRemove(t, tl, 4)
			server.FastForward(pendingKeep)
		}, members(sentinelEnd, 4, 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeline, server := newTestTimeline(t, tc.size)
			tc.meanwhile(t, timeline, server)
			if err := timeline.Rebuild(ctx, tc.read); err != nil {
				t.Fatal(err)
			}
			if got, _ := server.ZMembers(timelineIDsKey); !slices.Equal(got, tc.want) {
				t.Fatalf("members %v, want %v", got, tc.want)
			}
			// Every member has its row, and nothing else has one.
			rows, _ := server.HKeys(timelineVideosKey)
			slices.Sort(rows)
			wantRows := slices.DeleteFunc(slices.Clone(tc.want), func(m string) bool { return m == sentinelEnd || m == sentinelMore })
			slices.Sort(wantRows)
			if !slices.Equal(rows, wantRows) {
				t.Fatalf("rows %v, want %v", rows, wantRows)
			}
			for _, key := range []string{timelineIDsKey, timelineVideosKey} {
				if ttl := server.TTL(key); ttl != time.Minute {
					t.Fatalf("%s: expiry %v, want a minute", key, ttl)
				}
			}
		})
	}
}

// members lists the timeline members a test expects: a sentinel, then video IDs from the oldest up.
func members(sentinel string, ids ...int) []string {
	list := []string{sentinel}
	for _, id := range ids {
		list = append(list, timelineMember(uint64(id)))
	}
	return list
}

func mustAdd(t *testing.T, timeline *RedisTimeline, video FeedItem) {
	t.Helper()
	if err := timeline.Add(context.Background(), video); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, timeline *RedisTimeline, id uint64) {
	t.Helper()
	if err := timeline.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// Two processes rebuild at once: the one that read MySQL first may write last. By then the other one's
// timeline is complete and has taken the publishes since; the older list must not replace it.
func TestRedisTimelineRebuildKeepsACompleteTimeline(t *testing.T) {
	ctx := context.Background()
	timeline, server := newTestTimeline(t, 10)
	early := []FeedItem{{ID: 1, CreatedAt: publishedAt(1)}}
	late := []FeedItem{{ID: 2, CreatedAt: publishedAt(2)}, {ID: 1, CreatedAt: publishedAt(1)}}
	if err := timeline.Rebuild(ctx, late); err != nil {
		t.Fatal(err)
	}
	server.FastForward(20 * time.Second)
	mustAdd(t, timeline, FeedItem{ID: 3, CreatedAt: publishedAt(3)})
	if err := timeline.Rebuild(ctx, early); err != nil {
		t.Fatal(err)
	}
	if got, _ := server.ZMembers(timelineIDsKey); !slices.Equal(got, members(sentinelEnd, 1, 2, 3)) {
		t.Fatalf("the complete timeline must stay: %v", got)
	}
	// Nor does the late write push the expiry back: the timeline is still rebuilt a minute after it was.
	if ttl := server.TTL(timelineIDsKey); ttl != 40*time.Second {
		t.Fatalf("expiry %v, want the 40 seconds left", ttl)
	}
	// An incomplete one is replaced.
	server.Del(timelineVideosKey)
	if err := timeline.Rebuild(ctx, late); err != nil {
		t.Fatal(err)
	}
	if got, _ := server.ZMembers(timelineIDsKey); !slices.Equal(got, members(sentinelEnd, 1, 2)) || server.TTL(timelineIDsKey) != time.Minute {
		t.Fatalf("an incomplete timeline must be rebuilt: %v, expiry %v", got, server.TTL(timelineIDsKey))
	}
}

// recent holds only the newest Size videos: anything older would be trimmed from the window anyway.
func TestRedisTimelineRecentKeepsTheNewestWhileItWaits(t *testing.T) {
	// What waits must outlast any rebuild that may have missed it: a rebuild gives up after rebuildTimeout.
	if pendingKeep < 3*rebuildTimeout {
		t.Fatalf("pendingKeep %v must be well above rebuildTimeout %v", pendingKeep, rebuildTimeout)
	}
	timeline, server := newTestTimeline(t, 3)
	for id := range 5 {
		mustAdd(t, timeline, FeedItem{ID: uint64(id + 1), CreatedAt: publishedAt(id + 1)})
	}
	if got, _ := server.ZMembers(recentIDsKey); !slices.Equal(got, []string{timelineMember(3), timelineMember(4), timelineMember(5)}) {
		t.Fatalf("recent must keep the newest three: %v", got)
	}
	if rows, _ := server.HKeys(recentVideosKey); len(rows) != 3 || server.HGet(recentVideosKey, timelineMember(2)) != "" {
		t.Fatalf("the trimmed videos' rows must go as well: %v", rows)
	}
	expectRemembered(t, server, FeedItem{ID: 5, CreatedAt: publishedAt(5)})
	server.FastForward(pendingKeep)
	if server.Exists(recentIDsKey) || server.Exists(recentVideosKey) {
		t.Fatal("recent must expire")
	}
	// With a complete timeline, a publish goes straight in and nothing waits.
	if err := timeline.Rebuild(context.Background(), []FeedItem{{ID: 5, CreatedAt: publishedAt(5)}}); err != nil {
		t.Fatal(err)
	}
	mustAdd(t, timeline, FeedItem{ID: 6, CreatedAt: publishedAt(6)})
	if server.Exists(recentIDsKey) {
		t.Fatal("nothing waits in recent while the timeline is complete")
	}
}

func TestRedisTimelineRemoveRemembersDeletes(t *testing.T) {
	timeline, server := newTestTimeline(t, 10)
	mustAdd(t, timeline, FeedItem{ID: 7, CreatedAt: publishedAt(7)})
	mustAdd(t, timeline, FeedItem{ID: 8, CreatedAt: publishedAt(8)})
	before := time.Now()
	mustRemove(t, timeline, 7)
	if got, _ := server.ZMembers(recentIDsKey); !slices.Equal(got, []string{timelineMember(8)}) || server.HGet(recentVideosKey, timelineMember(7)) != "" {
		t.Fatalf("a deleted video must leave recent: %v", got)
	}
	score, err := server.ZScore(removedKey, timelineMember(7))
	if err != nil || score < float64(before.UnixMilli()) || score > float64(time.Now().UnixMilli()) {
		t.Fatalf("the delete must be noted with its time: %v (%v)", score, err)
	}
	if ttl := server.TTL(removedKey); ttl != pendingKeep {
		t.Fatalf("removed: expiry %v, want %v", ttl, pendingKeep)
	}
	if server.Exists(timelineIDsKey) || server.Exists(timelineVideosKey) {
		t.Fatal("removing must not create a timeline")
	}
	// Notes older than pendingKeep are dropped with the next delete.
	server.ZAdd(removedKey, float64(time.Now().Add(-pendingKeep-time.Second).UnixMilli()), timelineMember(1))
	mustRemove(t, timeline, 9)
	if got, _ := server.ZMembers(removedKey); !slices.Equal(got, []string{timelineMember(7), timelineMember(9)}) {
		t.Fatalf("removed: %v, want 7 and 9 only", got)
	}
}

// A publish's update can reach Redis late, after the video was deleted (Redis stalled, and the publish
// endpoint gave up waiting): it must not bring the video back, into recent or into the timeline.
func TestRedisTimelineAddRefusesARecentlyDeletedVideo(t *testing.T) {
	timeline, server := newTestTimeline(t, 10)
	late := FeedItem{ID: 6, CreatedAt: publishedAt(6)}
	mustRemove(t, timeline, 6)
	mustAdd(t, timeline, late)
	if server.Exists(recentIDsKey) || server.Exists(recentVideosKey) {
		t.Fatal("a deleted video must not wait in recent")
	}
	if err := timeline.Rebuild(context.Background(), []FeedItem{{ID: 5, CreatedAt: publishedAt(5)}}); err != nil {
		t.Fatal(err)
	}
	mustAdd(t, timeline, late)
	if got, _ := server.ZMembers(timelineIDsKey); !slices.Equal(got, members(sentinelEnd, 5)) {
		t.Fatalf("nor go into a complete timeline: %v", got)
	}
	// Once the note has expired, the same ID goes in: the note is what refused it. (IDs are never reused,
	// so in the service this happens only to a video that is long gone from MySQL anyway.)
	server.FastForward(pendingKeep)
	mustAdd(t, timeline, late)
	if got, _ := server.ZMembers(timelineIDsKey); !slices.Equal(got, members(sentinelEnd, 5, 6)) {
		t.Fatalf("after the note expired: %v", got)
	}
}

// TestLatestTimelineSurvivesRebuildRaces publishes and deletes at random through the service, and now and
// then lets the timeline expire while a rebuild is under way: the rebuild reads MySQL, publishes and
// deletes go on, and only then does it write. Sometimes two processes rebuild, and the one that read
// first writes last. After every step, paging through the whole feed must give exactly the MySQL order.
func TestLatestTimelineSurvivesRebuildRaces(t *testing.T) {
	ctx := context.Background()
	random := rand.New(rand.NewPCG(7, 8))
	repository := &memoryFeed{}
	var lastID uint64
	clock := 0
	publish := func() FeedItem {
		lastID++
		clock += random.IntN(2)
		video := FeedItem{ID: lastID, AuthorID: 1 + lastID%4, Title: fmt.Sprintf("video %d", lastID), CreatedAt: publishedAt(clock)}
		repository.add(video)
		return video
	}
	for range 30 {
		publish()
	}
	timeline, server := newTestTimeline(t, 8)
	metrics := &countingMetrics{}
	service := NewService(repository, testCursorCodec(t), timeline, metrics)
	change := func() {
		if existing := repository.snapshot(); len(existing) == 0 || random.IntN(3) > 0 {
			service.AddLatest(ctx, publish())
		} else {
			ordered := newestFirst(existing)
			victim := ordered[random.IntN(min(len(ordered), 1+random.IntN(12)))]
			repository.remove(victim.ID)
			service.RemoveLatest(ctx, victim.ID)
		}
	}
	read := func() []FeedItem {
		items, err := repository.ListLatest(ctx, nil, timeline.Window()+1)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	expire := func() {
		server.Del(timelineIDsKey)
		server.Del(timelineVideosKey)
	}
	rebuild := func(items []FeedItem) {
		if err := timeline.Rebuild(ctx, items); err != nil {
			t.Fatal(err)
		}
	}
	limits := func() int { return 1 + random.IntN(5) }
	races := 0
	for step := range 300 {
		switch random.IntN(4) {
		case 0:
			expire()
			stale := read()
			for range 1 + random.IntN(4) {
				change()
			}
			rebuild(stale)
			races++
		case 1:
			expire()
			early := read()
			change()
			rebuild(read())
			for range 1 + random.IntN(4) {
				change()
			}
			rebuild(early)
			races++
		default:
			change()
		}
		if got, want := walkLatest(t, service, limits), feedIDs(newestFirst(repository.snapshot())); !slices.Equal(got, want) {
			t.Fatalf("after step %d: paging gave %v, want the MySQL order %v", step, got, want)
		}
	}
	if reads, _ := metrics.snapshot(); reads[ReadError] != 0 || races < 100 {
		t.Fatalf("reads %v, %d races", reads, races)
	}
}
