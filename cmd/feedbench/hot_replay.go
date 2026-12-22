package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// replayResult is the replay: a minute's worth of likes, each by another fan and spread evenly over the
// minute, while guests read the latest feed at a fixed rate.
type replayResult struct {
	observation
	begin          time.Time      // when the first requests fell due
	likes, feeds   []timedSample  // every request, by when it fell due
	elapsed        time.Duration  // from begin until the last request came back
	stored, events int            // the hot video's likes and the outbox events afterwards
	settled        time.Duration  // how long after the last answer every accepted like was in MySQL
	counts         []countPoint   // with -worker: how the worker's like count kept up
	buckets        []replayBucket // the replay cut into slices of cfg.bucket
	cpu            map[string]cpuStat
}

// replayBucket is a slice of the replay: the requests that fell due in it and how they went.
type replayBucket struct {
	from, to          time.Duration // since the replay began
	likes, likeErrors int
	likeP50, likeP99  time.Duration
	feeds, feedErrors int
	feedP50, feedP99  time.Duration
	cpu               map[string]cpuStat
}

// countPoint is one look at the hot video: the likes it has, and how many of them its count in
// video_stats, which the worker writes, already includes.
type countPoint struct {
	at             time.Time
	likes, counted int
}

// How often the replay looks at the like count, and how long it waits for the count after the last like.
const (
	countInterval = 500 * time.Millisecond
	countTimeout  = 30 * time.Second
)

// watchCounts looks every interval until the likes are over (done is closed) and all of them are counted,
// or until timeout has passed after the last one.
func watchCounts(ctx context.Context, look func(context.Context) (countPoint, error), done <-chan struct{}, interval, timeout time.Duration) ([]countPoint, error) {
	var points []countPoint
	var over time.Time
	for {
		if over.IsZero() {
			select {
			case <-done:
				over = time.Now()
			default:
			}
		}
		point, err := look(ctx)
		if err != nil {
			return points, err
		}
		points = append(points, point)
		if !over.IsZero() && (point.counted == point.likes || time.Since(over) >= timeout) {
			return points, nil
		}
		select {
		case <-ctx.Done():
			return points, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// runReplay starts from a hot video without likes and sends cfg.replayLikes likes, every one by another
// fan, spread evenly over cfg.replayDuration, and the latest feed at cfg.replayFeedRate meanwhile. Both
// are open loops: a request goes out when it is due, whether or not the earlier ones have come back.
// The likes and their outbox events stay, for the drain that follows.
func runReplay(ctx context.Context, cfg *hotConfig, client *http.Client, hot hotVideo, tokens []string, progress io.Writer) (*replayResult, error) {
	if err := resetHot(ctx, cfg.data, hot.id); err != nil {
		return nil, err
	}
	like := request(client, http.MethodPut, fmt.Sprintf("%s/videos/%d/like", cfg.api, hot.id), tokens, http.StatusNoContent)
	feedSend := request(client, http.MethodGet, fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit), nil, http.StatusOK)
	r := &replayResult{}
	var watching sync.WaitGroup
	var watchErr error
	likesDone := make(chan struct{})
	if cfg.worker {
		watching.Go(func() {
			r.counts, watchErr = watchCounts(ctx, func(ctx context.Context) (countPoint, error) {
				point := countPoint{at: time.Now()}
				err := cfg.data.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM video_likes WHERE video_id = ? AND liked = 1),
					COALESCE((SELECT like_count FROM video_stats WHERE video_id = ?), 0)`, hot.id, hot.id).Scan(&point.likes, &point.counted)
				return point, err
			}, likesDone, countInterval, countTimeout)
		})
	}
	o, err := observe(ctx, &cfg.meter, client, func(ctx context.Context) error {
		r.begin = time.Now().Add(50 * time.Millisecond)
		var wg sync.WaitGroup
		wg.Go(func() { r.likes = openLoopN(ctx, like, cfg.replayLikes, cfg.replayDuration, cfg.maxInFlight, r.begin) })
		wg.Go(func() {
			r.feeds = openLoopN(ctx, feedSend, perSecond(cfg.replayFeedRate, cfg.replayDuration), cfg.replayDuration, cfg.maxInFlight, r.begin)
		})
		wg.Wait()
		r.elapsed = time.Since(r.begin)
		return nil
	})
	if err != nil {
		close(likesDone)
		watching.Wait()
		return nil, fmt.Errorf("replay: %w", err)
	}
	r.stored, r.settled, err = waitForLikes(ctx, cfg.data, hot.id, accepted(samplesOf(r.likes)), settleTimeout)
	close(likesDone) // the count is watched until it has every like that is stored
	watching.Wait()
	if err != nil {
		return nil, err
	}
	if watchErr != nil {
		return nil, fmt.Errorf("replay: watch the like count: %w", watchErr)
	}
	r.observation = o
	if r.events, err = countRows(ctx, cfg.data, "SELECT COUNT(*) FROM outbox_events"); err != nil {
		return nil, err
	}
	r.buckets = bucketize(r.likes, r.feeds, cfg.bucket, cfg.replayDuration)
	likes, feeds := summarize(samplesOf(r.likes)), summarize(samplesOf(r.feeds))
	fmt.Fprintf(progress, "%s-%s replay: %d likes, %d errors, p99 %s ms; %d feed requests, %d errors, p99 %s ms\n",
		r.begin.Format(time.TimeOnly), r.begin.Add(r.elapsed).Format(time.TimeOnly),
		likes.count, likes.errors, ms(likes.p99), feeds.count, feeds.errors, ms(feeds.p99))
	return r, nil
}

// bucketize cuts total into slices of width (the last one may be shorter) and sorts every request into
// the slice it fell due in.
func bucketize(likes, feeds []timedSample, width, total time.Duration) []replayBucket {
	n := int((total + width - 1) / width)
	group := func(timed []timedSample) [][]sample {
		groups := make([][]sample, n)
		for _, t := range timed {
			i := min(int(t.due/width), n-1)
			groups[i] = append(groups[i], t.sample)
		}
		return groups
	}
	likeGroups, feedGroups := group(likes), group(feeds)
	buckets := make([]replayBucket, n)
	for i := range buckets {
		l, f := summarize(likeGroups[i]), summarize(feedGroups[i])
		buckets[i] = replayBucket{
			from: time.Duration(i) * width, to: min(time.Duration(i+1)*width, total),
			likes: l.count, likeErrors: l.errors, likeP50: l.p50, likeP99: l.p99,
			feeds: f.count, feedErrors: f.errors, feedP50: f.p50, feedP99: f.p99,
		}
	}
	return buckets
}
