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
		return nil, fmt.Errorf("replay: %w", err)
	}
	r.observation = o
	if r.stored, err = countRows(ctx, cfg.data, "SELECT COUNT(*) FROM video_likes WHERE video_id = ?", hot.id); err != nil {
		return nil, err
	}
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
