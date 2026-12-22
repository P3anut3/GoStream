package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gostream/internal/mq"
	"gostream/internal/outbox"
	"gostream/internal/video"
)

// 点赞消费者攒一批，一个事务写进 MySQL：一次提交要等一次落盘，500 个赞只等一次。
// 拿到第一个以后最多再等 5 毫秒：用户刷新页面就想看到自己点过，不能像计数那样等 1 秒。
// 同样的原因，RabbitMQ 或 MySQL 恢复以后，最多隔 5 秒就再试，不像别的消费者最长隔 30 秒。
const (
	likeBatch      = 500
	likeWait       = 5 * time.Millisecond
	likeMaxBackoff = 5 * time.Second
)

// likeSaver 是写点赞需要的能力；video.SQLLikeRepository 实现了它，测试里换成假的。
type likeSaver interface {
	SaveLikes(ctx context.Context, ops []video.LikeOp) error
}

// saveLikes 处理一批点赞操作，一起写进 MySQL。出错时一个都没有写进去，消费者会把这一批拆开再试。
func saveLikes(likes likeSaver) mq.BatchHandler {
	return func(ctx context.Context, messages []outbox.Event) error {
		ops := make([]video.LikeOp, len(messages))
		for i, message := range messages {
			op, err := video.LikeOpFromMessage(message)
			if err != nil {
				return err
			}
			ops[i] = op
		}
		return likes.SaveLikes(ctx, ops)
	}
}

// saveLike 处理单独一个：操作本身有问题时让消费者拒绝它、移进死信队列，其他错误稍后重试。
func saveLike(likes likeSaver) mq.Handler {
	batch := saveLikes(likes)
	return func(ctx context.Context, message outbox.Event) error {
		err := batch(ctx, []outbox.Event{message})
		if errors.Is(err, video.ErrInvalidLikeOp) {
			return fmt.Errorf("%w: %w", mq.ErrReject, err)
		}
		return err
	}
}
