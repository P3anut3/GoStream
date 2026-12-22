package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

const (
	// followedAuthors is how many authors the reader of the following feed follows: more than the 100 from which
	// on a reader has an inbox (feed.LightFollowees).
	followedAuthors   = 120
	publishInterval   = 2 * time.Second // 30 a minute: the API lets a user write 60 times
	followingInterval = 200 * time.Millisecond
	followingPage     = 20 // videos of a page: a video that shows only after 12 seconds is still on the first one
	comparedPages     = 4
	// showTimeout is how long a new video may take to show. An inbox is believed for 10 seconds after the worker's
	// last sign of life (feed.PushValid); from then on the pages come from MySQL.
	showTimeout = 12 * time.Second
	// inboxTimeout is how long a drill waits for the pages to come from the inbox again: the worker tries to reach
	// RabbitMQ every 30 seconds at the longest.
	inboxTimeout = 45 * time.Second
)

// followingWatch follows one reader's following feed through a failure. The author publishes a video every 2 seconds
// and the reader, who has an inbox, opens the first page 5 times a second; the watch notes when each video was
// published and when it first showed, what the pages lacked, and how many of them came from the inbox and from MySQL.
type followingWatch struct {
	stopPublishing context.CancelFunc
	inbox, mysql   *sampler // how many pages came from there so far

	mu         sync.Mutex
	publishing int                  // publishes under way
	published  map[uint64]time.Time // by video: when the API had answered 201
	shown      map[uint64]time.Time // by video: when the reader first got it
	lag        time.Duration        // the longest that a video missing on a page had been published
	lagAt      time.Time            // when that page was asked for
}

// watchFollowing starts a watch that ends with the drill's background requests. The author publishes every interval.
func (u *drillRun) watchFollowing(e *drillEnv, interval time.Duration) *followingWatch {
	ctx, stop := context.WithCancel(u.load)
	w := &followingWatch{stopPublishing: stop, published: map[uint64]time.Time{}, shown: map[uint64]time.Time{}}
	pages := func(count func(snapshot) float64) *sampler {
		return startSampler(500*time.Millisecond, func(ctx context.Context) (int, error) {
			s := e.metrics.scrape(ctx)
			return int(count(s)), s.err
		})
	}
	w.inbox = pages(fromInbox)
	w.mysql = pages(func(s snapshot) float64 { return s.value(metricFollowingPages) - fromInbox(s) })
	u.p.every(ctx, kindPublish, interval, func() (int, error) { return w.publish(e) })
	u.p.every(u.load, kindFollowing, followingInterval, func() (int, error) {
		asked := time.Now()
		page, status, err := e.followingPage(context.Background(), "")
		w.saw(page.ids(), asked, time.Now())
		return status, err
	})
	u.following = w
	return w
}

func fromInbox(s snapshot) float64 { return s.value(metricFollowingPages, "source", "inbox") }

// publish has the author publish a video through the API, the way the upload page does; only the file is missing.
func (w *followingWatch) publish(e *drillEnv) (int, error) {
	w.mu.Lock()
	w.publishing++
	w.mu.Unlock()
	file := "drill-" + randomHex(8) + ".mp4"
	var video struct {
		ID uint64 `json:"id"`
	}
	var status int
	err := e.store.addUpload(context.Background(), e.author.id, file)
	if err == nil {
		status, err = e.api.do(context.Background(), call{method: http.MethodPost, path: "/videos", token: e.author.bearer(), out: &video,
			body: map[string]string{"title": "演练中发布的视频", "play_url": "/media/videos/" + file, "cover_url": "/cover.svg"}})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.publishing--
	if err == nil && status == http.StatusCreated {
		w.published[video.ID] = time.Now()
	}
	return status, err
}

// saw notes the first page that the reader asked for at asked and had at got, and which videos it lacked: those
// published before, unless every video on the page is newer. IDs grow, and the videos from the setup are the oldest.
func (w *followingWatch) saw(videos []uint64, asked, got time.Time) {
	if len(videos) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range videos {
		if first, found := w.shown[id]; !found || got.Before(first) {
			w.shown[id] = got
		}
	}
	oldest := slices.Min(videos)
	for id, published := range w.published {
		if lag := asked.Sub(published); id > oldest && lag > w.lag && !slices.Contains(videos, id) {
			w.lag, w.lagAt = lag, asked
		}
	}
}

// settle ends the publishing and waits until the reader has got every video and the pages come from the inbox again.
// What does not happen in time shows in the checks.
func (w *followingWatch) settle(ctx context.Context, e *drillEnv) {
	w.stopPublishing()
	_ = sleep(ctx, followingInterval) // a publish that was just due has begun by now
	_, _ = waitFor(ctx, showTimeout, 100*time.Millisecond, func(context.Context) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for id := range w.published {
			if w.shown[id].IsZero() {
				return false
			}
		}
		return w.publishing == 0
	})
	before := fromInbox(e.metrics.scrape(ctx))
	_, _ = waitFor(ctx, inboxTimeout, 500*time.Millisecond, func(ctx context.Context) bool {
		return fromInbox(e.metrics.scrape(ctx)) > before
	})
}

// close ends what the watch runs by itself.
func (w *followingWatch) close() {
	w.stopPublishing()
	w.inbox.finish()
	w.mysql.finish()
}

// expectFollowing checks what the reader saw: from the failure on (r.origin) the pages come from MySQL, no video shows
// late or is gone again, and once the service is back the inbox is used again and has every video. mended is when the drill undid the
// failure, back when the service answered again. The background requests have ended.
func (e *drillEnv) expectFollowing(ctx context.Context, r *drillResult, w *followingWatch, mended, back time.Time) {
	r.expectAll(kindPublish, r.start, r.end, "201", "发布视频一直成功（201）")
	r.expectAll(kindFollowing, r.start, r.end, "200", "关注流一直是 200")
	switched, ok := grewAfter(w.mysql.finish(), r.origin)
	r.expect(ok && switched.Before(mended), "故障中关注流不再信收件箱，改查 MySQL", sinceState(switched, ok, r.origin, "故障开始"))
	shows := w.shows()
	r.expect(len(shows) > 0 && shows[len(shows)-1].delay < showTimeout, "每个新视频都在 "+formatSeconds(showTimeout)+"内出现在读者的关注流里",
		showsState(shows, r.origin))
	r.expect(w.lag < showTimeout, "不管什么时候打开关注流，缺的都只是最近 "+formatSeconds(showTimeout)+"内发布的视频（出现过的也不能又没了）",
		lagState(w.lag, w.lagAt, r.origin))
	again, ok := grewAfter(w.inbox.finish(), back)
	before := fromInbox(e.metrics.scrape(ctx))
	same, err := e.compareFollowing(ctx)
	compared := fromInbox(e.metrics.scrape(ctx)) - before
	r.expect(ok && same && compared == comparedPages, fmt.Sprintf("恢复以后又从收件箱读，最新的 %d 个视频和 MySQL 里的一样", comparedPages*followingPage),
		sinceState(again, ok, back, "恢复")+"；"+compareState(same, compared, err))
	during := slices.DeleteFunc(slices.Clone(shows), func(s show) bool { return s.published.Before(r.origin) || s.published.After(mended) })
	r.note("关注流里的新视频，故障中发布的：%s；全部：%s。", showsState(during, r.origin), showsState(shows, r.origin))
}

// show is a published video and how long it took to show; one that never did has the longest delay.
type show struct {
	published time.Time
	delay     time.Duration
}

const neverShown = time.Duration(1<<63 - 1)

// shows returns every published video, sorted by delay.
func (w *followingWatch) shows() []show {
	w.mu.Lock()
	defer w.mu.Unlock()
	shows := make([]show, 0, len(w.published))
	for id, published := range w.published {
		delay := neverShown
		if shown, found := w.shown[id]; found {
			delay = max(shown.Sub(published), 0) // a page can show it before the publisher has the answer
		}
		shows = append(shows, show{published: published, delay: delay})
	}
	slices.SortFunc(shows, func(a, b show) int { return cmp.Compare(a.delay, b.delay) })
	return shows
}

func showsState(shows []show, origin time.Time) string {
	if len(shows) == 0 {
		return "没有发布视频"
	}
	slowest := shows[len(shows)-1]
	if slowest.delay == neverShown {
		n := 0
		for _, s := range shows {
			if s.delay == neverShown {
				n++
			}
		}
		return fmt.Sprintf("%d 个里有 %d 个一直没出现", len(shows), n)
	}
	return fmt.Sprintf("%d 个，中位数 %s，最长 %s（%s 发布的那个）", len(shows), formatLatency(shows[(len(shows)-1)/2].delay),
		formatLatency(slowest.delay), offset(slowest.published, origin))
}

func lagState(lag time.Duration, at, origin time.Time) string {
	if lag == 0 {
		return "没有缺过"
	}
	return fmt.Sprintf("最多缺过 %s以前发布的（%s 打开的那一页）", formatSeconds(lag), offset(at, origin))
}

func sinceState(at time.Time, ok bool, since time.Time, what string) string {
	if !ok {
		return "没有等到"
	}
	return what + " " + formatSeconds(at.Sub(since)) + "后"
}

func compareState(same bool, fromInbox float64, err error) string {
	switch {
	case err != nil:
		return "没比成：" + err.Error()
	case !same:
		return "内容不一样"
	}
	return fmt.Sprintf("比较的 %d 页里有 %.0f 页来自收件箱，内容一样", comparedPages, fromInbox)
}

// grewAfter returns the first reading that is higher than the one before it, both taken at t or later.
func grewAfter(points []point, t time.Time) (time.Time, bool) {
	for i := 1; i < len(points); i++ {
		if !points[i-1].at.Before(t) && points[i].value > points[i-1].value {
			return points[i].at, true
		}
	}
	return time.Time{}, false
}

// feedPage is a page of a feed: the videos' IDs and where the next page begins.
type feedPage struct {
	Videos []struct {
		ID uint64 `json:"id"`
	} `json:"videos"`
	NextCursor string `json:"next_cursor"`
}

func (p feedPage) ids() []uint64 {
	ids := make([]uint64, 0, len(p.Videos))
	for _, video := range p.Videos {
		ids = append(ids, video.ID)
	}
	return ids
}

// followingPage opens the reader's following feed at cursor ("" is the first page).
func (e *drillEnv) followingPage(ctx context.Context, cursor string) (page feedPage, status int, err error) {
	path := fmt.Sprintf("/feed/following?limit=%d", followingPage)
	if cursor != "" {
		path += "&cursor=" + url.QueryEscape(cursor)
	}
	status, err = e.api.do(ctx, call{method: http.MethodGet, path: path, token: e.reader.bearer(), out: &page})
	return page, status, err
}

// compareFollowing says whether the first pages of the reader's following feed are the newest videos in MySQL of
// the authors the reader follows.
func (e *drillEnv) compareFollowing(ctx context.Context) (bool, error) {
	want, err := e.store.newestFollowed(ctx, e.reader.id, comparedPages*followingPage)
	if err != nil {
		return false, err
	}
	var got []uint64
	cursor := ""
	for range comparedPages {
		page, status, err := e.followingPage(ctx, cursor)
		if err != nil || status != http.StatusOK {
			return false, fmt.Errorf("status %d, %v", status, err)
		}
		got, cursor = append(got, page.ids()...), page.NextCursor
		if cursor == "" {
			break
		}
	}
	return slices.Equal(got, want), nil
}
