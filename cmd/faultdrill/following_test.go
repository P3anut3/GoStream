package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gostream/internal/feed"
	"gostream/internal/testutil/mysqltest"
)

// followingAPI plays the API for a watch: it publishes the author's uploads and answers the reader's following feed
// from MySQL, new videos some time late and the video in hidden never. Its /metrics count the pages as pages from the
// inbox or, while broken, as pages from MySQL.
type followingAPI struct {
	t              *testing.T
	store          *store
	author, reader uint64

	mu           sync.Mutex
	late         time.Duration
	refuses      bool // to publish
	broken       bool
	hidden       uint64
	publishedAt  map[uint64]time.Time
	inbox, stale int
}

func (f *followingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	who := r.Header.Get("Authorization")
	switch {
	case r.URL.Path == "/metrics":
		fmt.Fprintf(w, "# TYPE gostream_feed_following_pages_total counter\ngostream_feed_following_pages_total{source=\"inbox\"} %d\n"+
			"gostream_feed_following_pages_total{source=\"stale\"} %d\n", f.inbox, f.stale)
	case r.Method == http.MethodPost && r.URL.Path == "/videos" && f.refuses:
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == http.MethodPost && r.URL.Path == "/videos" && who == "Bearer author":
		f.publish(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/feed/following" && who == "Bearer reader":
		f.page(w, r)
	default:
		w.WriteHeader(http.StatusUnauthorized)
	}
}

func (f *followingAPI) publish(w http.ResponseWriter, r *http.Request) {
	var video struct {
		Title    string `json:"title"`
		PlayURL  string `json:"play_url"`
		CoverURL string `json:"cover_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&video); err != nil {
		f.t.Error(err)
	}
	uploads, err := f.store.ids(r.Context(), "SELECT id FROM uploads WHERE user_id = ? AND CONCAT('/media/videos/', saved_name) = ? AND file_type = 'video' AND status = 'pending'",
		f.author, video.PlayURL)
	if err != nil || len(uploads) != 1 || video.Title == "" || video.CoverURL != "/cover.svg" {
		f.t.Errorf("published %+v with %d uploads, %v", video, len(uploads), err)
	}
	result, err := f.store.db.ExecContext(r.Context(), "INSERT INTO videos (author_id, title, play_url, cover_url) VALUES (?, ?, ?, ?)",
		f.author, video.Title, video.PlayURL, video.CoverURL)
	if err != nil {
		f.t.Error(err)
		return
	}
	id, _ := result.LastInsertId()
	f.publishedAt[uint64(id)] = time.Now()
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"id": id})
}

func (f *followingAPI) page(w http.ResponseWriter, r *http.Request) {
	if f.broken {
		f.stale++
	} else {
		f.inbox++
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	newest, err := f.store.newestFollowed(r.Context(), f.reader, 1000)
	if err != nil {
		f.t.Error(err)
	}
	newest = slices.DeleteFunc(newest, func(id uint64) bool {
		at, published := f.publishedAt[id]
		return id == f.hidden || published && time.Since(at) < f.late
	})
	videos := []map[string]uint64{}
	for _, id := range newest[min(offset, len(newest)):min(offset+limit, len(newest))] {
		videos = append(videos, map[string]uint64{"id": id})
	}
	json.NewEncoder(w).Encode(map[string]any{"videos": videos, "next_cursor": strconv.Itoa(offset + limit)})
}

func (f *followingAPI) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// followingEnv returns an environment with an author, a reader and what setup writes for them, on a real MySQL.
func followingEnv(t *testing.T) (*drillEnv, *followingAPI) {
	t.Helper()
	ctx := context.Background()
	s := &store{db: mysqltest.New(t).DB}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO users (id, username, password_hash) VALUES (1, 'drill_author', '!'), (2, 'drill_reader', '!'), (3, 'drill_fan1', '!')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.seedVideos(ctx, 1, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.seedFollowing(ctx, 2, 1, followedAuthors); err != nil {
		t.Fatal(err)
	}
	api := &followingAPI{t: t, store: s, author: 1, reader: 2, late: 100 * time.Millisecond, publishedAt: map[uint64]time.Time{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return &drillEnv{api: newAPIClient(server.URL), metrics: &metricsClient{url: server.URL + "/metrics", client: server.Client()}, store: s,
		author: &account{id: 1, token: "author"}, reader: &account{id: 2, token: "reader"}}, api
}

func TestSeedFollowing(t *testing.T) {
	if followedAuthors <= feed.LightFollowees || showTimeout <= feed.PushValid || int64(comparedPages*followingPage) > int64(feed.NewRedisInbox(nil).Size) {
		t.Fatal("the reader has no inbox, or videos may show later than the drills allow, or the compared pages do not fit in the inbox")
	}
	if !strings.Contains(followingIntro, fmt.Sprintf("关注了 %d 个作者", followedAuthors)) {
		t.Errorf("the introduction names another number of authors: %s", followingIntro)
	}
	e, _ := followingEnv(t)
	ctx := context.Background()
	follows, err := e.store.ids(ctx, "SELECT followee_id FROM follows WHERE follower_id = 2 ORDER BY followee_id")
	if err != nil || len(follows) != followedAuthors || follows[0] != 1 || slices.Contains(follows, 3) {
		t.Fatalf("the reader follows the author and 119 others, not a fan: %d authors, %v", len(follows), err)
	}
	newest, err := e.store.newestFollowed(ctx, 2, 1000)
	if err != nil || len(newest) != 10+2*(followedAuthors-1) {
		t.Fatalf("%d videos of the followed authors, %v", len(newest), err)
	}
	authors, err := e.store.ids(ctx, "SELECT DISTINCT author_id FROM videos WHERE id IN (?, ?, ?)", newest[0], newest[5], newest[9])
	if err != nil || !slices.Equal(authors, []uint64{1}) {
		t.Fatalf("the author's videos must be the newest ones: %v, %v", authors, err)
	}
}

// A whole watch: the worker is gone for a while, the pages come from MySQL meanwhile, and in the end from the inbox.
func TestFollowingWatch(t *testing.T) {
	e, api := followingEnv(t)
	ctx := context.Background()
	r := drillResult{start: time.Now()}
	u := &drillRun{r: &r, p: newProber(maxInFlight)}
	u.load, u.stop = context.WithCancel(ctx)
	w := u.watchFollowing(e, 150*time.Millisecond)
	defer u.close()
	time.Sleep(700 * time.Millisecond)
	r.origin = time.Now()
	api.set(func() { api.broken = true })
	time.Sleep(1500 * time.Millisecond)
	mended := time.Now()
	api.set(func() { api.broken = false })
	time.Sleep(300 * time.Millisecond)
	// The last videos take longer to show than the inbox takes to be used again; settle waits for both.
	api.set(func() { api.late = 1300 * time.Millisecond })
	w.settle(ctx, e)
	u.finish()
	if published := outcomes(between(r.samples, kindPublish, r.start, r.end)); published["201"] < 10 {
		t.Fatalf("the author publishes every 150 ms for 2.5 seconds: %v", published)
	}
	for id, at := range w.published {
		if delay := w.shown[id].Sub(at); w.shown[id].IsZero() || delay < 50*time.Millisecond || delay > 5*time.Second {
			t.Errorf("video %d showed after %v", id, delay)
		}
	}
	e.expectFollowing(ctx, &r, w, mended, mended)
	if w.lag == 0 || w.lag > 5*time.Second {
		t.Errorf("new videos are missing for 100 to 1300 ms, got %v", w.lag)
	}
	if first, ok := grewAfter(w.mysql.finish(), r.start); !ok || first.Before(r.origin) {
		t.Errorf("no page came from MySQL before the worker was gone: %v, %v", first, ok)
	}
	if len(r.checks) != 6 || r.failed() {
		t.Fatalf("every check must hold: %+v", r.checks)
	}
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "故障中发布的：") {
		t.Errorf("notes %q", r.notes)
	}
	// After the watch nothing goes on: neither publishes nor pages.
	inbox, stale := api.inbox, api.stale
	time.Sleep(400 * time.Millisecond)
	if api.set(func() {}); api.inbox != inbox || api.stale != stale {
		t.Error("pages are still read after the end")
	}
}

// readings returns a finished sampler with one reading a second from at(0) on.
func readings(values ...int) *sampler {
	s := &sampler{cancel: func() {}, done: make(chan struct{})}
	close(s.done)
	for i, value := range values {
		s.points = append(s.points, point{at: at(float64(i)), value: value})
	}
	return s
}

// Each check must notice what it is for: the failure begins at 2, is undone at 6, and the service is back at 7.
func TestExpectFollowing(t *testing.T) {
	e, api := followingEnv(t)
	newest, err := e.store.newestFollowed(context.Background(), 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	const (
		publishes = "发布视频一直成功"
		pages     = "关注流一直是 200"
		switches  = "不再信收件箱"
		inTime    = "内出现在读者的关注流里"
		lacking   = "缺的都只是最近"
		again     = "恢复以后又从收件箱读"
	)
	toMySQL, back := []int{0, 0, 0, 0, 5, 10, 15, 20, 20, 20}, []int{5, 10, 15, 20, 20, 20, 20, 20, 25, 30}
	for name, tc := range map[string]struct {
		inbox, mysql []int
		change       func(w *followingWatch, r *drillResult)
		hidden       uint64
		broken       bool
		failed       string
	}{
		"all_well":                {inbox: back, mysql: toMySQL},
		"a_publish_failed":        {inbox: back, mysql: toMySQL, failed: publishes, change: func(_ *followingWatch, r *drillResult) { r.samples[0].outcome = "500" }},
		"a_page_failed":           {inbox: back, mysql: toMySQL, failed: pages, change: func(_ *followingWatch, r *drillResult) { r.samples[2].outcome = "500" }},
		"never_from_mysql":        {inbox: back, mysql: []int{3, 3, 3, 3, 3, 3, 3, 3, 3, 3}, failed: switches},
		"from_mysql_only_before":  {inbox: back, mysql: []int{0, 1, 2, 2, 2, 2, 2, 2, 2, 2}, failed: switches},
		"from_mysql_only_after":   {inbox: back, mysql: []int{0, 0, 0, 0, 0, 0, 0, 5, 9, 9}, failed: switches},
		"a_video_too_late":        {inbox: back, mysql: toMySQL, failed: inTime, change: func(w *followingWatch, _ *drillResult) { w.shown[101] = at(3).Add(showTimeout) }},
		"a_video_never_shown":     {inbox: back, mysql: toMySQL, failed: inTime, change: func(w *followingWatch, _ *drillResult) { delete(w.shown, 101) }},
		"no_video":                {inbox: back, mysql: toMySQL, failed: inTime, change: func(w *followingWatch, _ *drillResult) { clear(w.published) }},
		"old_videos_gone_again":   {inbox: back, mysql: toMySQL, failed: lacking, change: func(w *followingWatch, _ *drillResult) { w.lag, w.lagAt = showTimeout, at(7) }},
		"inbox_never_again":       {inbox: []int{5, 10, 15, 20, 20, 20, 21, 21, 21, 21}, mysql: toMySQL, failed: again},
		"another_feed_than_mysql": {inbox: back, mysql: toMySQL, hidden: newest[0], failed: again},
		"compared_with_itself":    {inbox: back, mysql: toMySQL, broken: true, failed: again},
	} {
		t.Run(name, func(t *testing.T) {
			api.set(func() { api.hidden, api.broken = tc.hidden, tc.broken })
			r := drillResult{start: at(0), origin: at(2), end: at(9), samples: []sample{
				{kind: kindPublish, start: at(1), outcome: "201"}, {kind: kindPublish, start: at(3), outcome: "201"}, {kind: kindFollowing, start: at(1), outcome: "200"}}}
			w := &followingWatch{inbox: readings(tc.inbox...), mysql: readings(tc.mysql...),
				published: map[uint64]time.Time{100: at(1), 101: at(3)}, shown: map[uint64]time.Time{100: at(1.5), 101: at(4)}}
			if tc.change != nil {
				tc.change(w, &r)
			}
			e.expectFollowing(context.Background(), &r, w, at(6), at(7))
			if tc.failed == "" && (len(r.notes) != 1 || !strings.Contains(r.notes[0], "故障中发布的：1 个") || !strings.Contains(r.notes[0], "全部：2 个")) {
				t.Errorf("one of two videos was published during the failure: %q", r.notes)
			}
			for _, c := range r.checks {
				if concerned := tc.failed != "" && strings.Contains(c.what, tc.failed); c.ok == concerned {
					t.Errorf("%s: %v (%s)", c.what, c.ok, c.seen)
				}
			}
		})
	}
}

// Even with every video shown, settle waits until the pages come from the inbox again: the check afterwards needs that.
func TestFollowingWatchWaitsForTheInbox(t *testing.T) {
	e, api := followingEnv(t)
	api.set(func() { api.broken = true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; ctx.Err() == nil; i++ {
			if i == 20 {
				api.set(func() { api.broken = false })
			}
			_, _, _ = e.followingPage(ctx, "")
			_ = sleep(ctx, 50*time.Millisecond)
		}
	}()
	stopped := false
	w := &followingWatch{stopPublishing: func() { stopped = true }}
	w.settle(ctx, e)
	api.set(func() {
		if !stopped || api.inbox == 0 {
			t.Errorf("settled with %d pages from the inbox and %d from MySQL, publishing stopped: %v", api.inbox, api.stale, stopped)
		}
	})
}

// A video that the API did not take is none that the reader could miss.
func TestFollowingWatchForgetsFailedPublishes(t *testing.T) {
	e, api := followingEnv(t)
	w := &followingWatch{published: map[uint64]time.Time{}, shown: map[uint64]time.Time{}}
	if status, err := w.publish(e); err != nil || status != http.StatusCreated || len(w.published) != 1 {
		t.Fatalf("published: status %d, %v, noted %v", status, err, w.published)
	}
	api.set(func() { api.refuses = true })
	if status, err := w.publish(e); err != nil || status != http.StatusInternalServerError || len(w.published) != 1 || w.publishing != 0 {
		t.Fatalf("refused: status %d, %v, noted %v, %d under way", status, err, w.published, w.publishing)
	}
}

func TestFollowingWatchNoticesWhatAPageLacks(t *testing.T) {
	// 101 to 103 were published at 1, 2 and 3; the page asked for at 10 shows older videos too, or only newer ones.
	for name, tc := range map[string]struct {
		page []uint64
		lag  time.Duration
	}{
		"everything":             {[]uint64{103, 102, 101, 9, 8}, 0},
		"without_the_newest":     {[]uint64{102, 101, 9, 8}, 7 * time.Second},
		"without_two_of_them":    {[]uint64{103, 9, 8}, 9 * time.Second},
		"full_of_newer_videos":   {[]uint64{105, 104, 103}, 0},
		"a_gap_among_the_newest": {[]uint64{103, 101}, 8 * time.Second},
		"failed_request":         {nil, 0},
	} {
		w := &followingWatch{published: map[uint64]time.Time{101: at(1), 102: at(2), 103: at(3)}, shown: map[uint64]time.Time{}}
		w.saw(tc.page, at(10), at(10.5))
		if w.lag != tc.lag || tc.lag > 0 && !w.lagAt.Equal(at(10)) {
			t.Errorf("%s: a video of %v before is missing on the page asked for at %v, want %v", name, w.lag, w.lagAt, tc.lag)
		}
		w.saw([]uint64{103, 102, 101, 9}, at(4), at(4.5))
		if w.lag != tc.lag || !w.shown[101].Equal(at(4.5)) {
			t.Errorf("%s: a page with everything changes nothing but when the videos showed: %v, %v", name, w.lag, w.shown[101])
		}
	}
	// A video that was published while the page was on its way is not missing.
	w := &followingWatch{published: map[uint64]time.Time{104: at(10.2)}, shown: map[uint64]time.Time{}}
	if w.saw([]uint64{9, 8}, at(10), at(10.5)); w.lag != 0 {
		t.Errorf("published after the page was asked for: %v", w.lag)
	}
}

func TestFollowingStates(t *testing.T) {
	shows := (&followingWatch{published: map[uint64]time.Time{1: at(1), 2: at(3), 3: at(5)}, shown: map[uint64]time.Time{1: at(1.5), 2: at(12), 3: at(4.9)}}).shows()
	if len(shows) != 3 || shows[0].delay != 0 || shows[1].delay != 500*time.Millisecond || shows[2].delay != 9*time.Second {
		t.Fatalf("delays from short to long, none below zero: %+v", shows)
	}
	for _, c := range []struct{ got, want string }{
		{showsState(shows, at(2)), "3 个，中位数 " + formatLatency(500*time.Millisecond) + "，最长 " + formatLatency(9*time.Second) + "（+1.0 s 发布的那个）"},
		{showsState(append(shows, show{at(6), neverShown}), at(2)), "4 个里有 1 个一直没出现"},
		{showsState(nil, at(2)), "没有发布视频"},
		{lagState(0, time.Time{}, at(2)), "没有缺过"},
		{lagState(32*time.Second, at(33), at(2)), "最多缺过 32 秒以前发布的（+31.0 s 打开的那一页）"},
		{sinceState(at(12), true, at(2), "故障开始"), "故障开始 10 秒后"},
		{sinceState(time.Time{}, false, at(2), "故障开始"), "没有等到"},
		{compareState(true, 4, nil), "比较的 4 页里有 4 页来自收件箱，内容一样"},
		{compareState(false, 4, nil), "内容不一样"},
		{compareState(false, 0, errors.New("status 500")), "没比成：status 500"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if _, ok := grewAfter(readings(1, 2, 3).points, at(2)); ok {
		t.Error("a reading that is higher than one from before says nothing of when it grew")
	}
	if when, ok := grewAfter(readings(1, 2, 2, 3).points, at(1)); !ok || !when.Equal(at(3)) {
		t.Errorf("grew at %v, %v", when, ok)
	}
}
