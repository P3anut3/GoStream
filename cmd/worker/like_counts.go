package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"gostream/internal/mq"
	"gostream/internal/outbox"
	"gostream/internal/video"
)

// 计数消费者攒 1 秒，最多 2000 条：一个热门视频 1 秒来了 1600 个赞，也只重新数一遍。
// 再短的话数得更勤，赞越多的视频数一遍越贵；再长的话页面上的点赞数更旧。
const (
	likeCountBatch = 2000
	likeCountWait  = time.Second
)

// reconcileInterval 是多久对一次账：把点赞数和点赞记录对不上的视频重新数一遍。启动时也对一次。
const reconcileInterval = time.Hour

// likeRecounter 是计数需要的能力；video.LikeCounts 实现了它，测试里换成假的。
type likeRecounter interface {
	Recount(ctx context.Context, videoIDs []uint64) error
	Reconcile(ctx context.Context) (int, error)
}

// recountLikes 处理一批点赞事件：取出视频 ID、去掉重复的，每个视频只重新数一遍。
func recountLikes(counts likeRecounter) mq.BatchHandler {
	return func(ctx context.Context, events []outbox.Event) error {
		videoIDs := make([]uint64, len(events))
		for i, e := range events {
			id, err := video.LikedVideoID(e)
			if err != nil {
				return err
			}
			videoIDs[i] = id
		}
		slices.Sort(videoIDs)
		return counts.Recount(ctx, slices.Compact(videoIDs))
	}
}

// recountLike 处理单独一条：事件本身有问题时让消费者拒绝它、移进死信队列，其他错误稍后重试。
func recountLike(counts likeRecounter) mq.Handler {
	batch := recountLikes(counts)
	return func(ctx context.Context, e outbox.Event) error {
		err := batch(ctx, []outbox.Event{e})
		if errors.Is(err, video.ErrInvalidLikeEvent) {
			return fmt.Errorf("%w: %w", mq.ErrReject, err)
		}
		return err
	}
}

// reconcileLikes 启动时、以后每隔 interval 对一次账，直到 ctx 结束。出错只记日志，下一次再对。
func reconcileLikes(ctx context.Context, counts likeRecounter, interval time.Duration) {
	for {
		fixed, err := counts.Reconcile(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Printf("点赞数对账失败，%v 后再对: %v", interval, err)
		case fixed > 0:
			log.Printf("点赞数对账：%d 个视频对不上，已经重新数过", fixed)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
