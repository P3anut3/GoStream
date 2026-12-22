package main

import (
	"context"
	"log"
	"time"

	"gostream/internal/config"
	"gostream/internal/mq"
	"gostream/internal/video"

	"github.com/prometheus/client_golang/prometheus"
)

// likeQueue 把点赞操作发进 RabbitMQ 的点赞队列，实现 video.LikeQueue。
// 这样 video 包不需要知道 RabbitMQ，mq 包也不需要知道点赞。
type likeQueue struct{ sender *mq.Sender }

func (q likeQueue) Enqueue(ctx context.Context, op video.LikeOp) error {
	message, err := op.Message()
	if err != nil {
		return err
	}
	return q.sender.Send(ctx, message)
}

// 等 RabbitMQ 确认最多 1 秒：平时十几毫秒，等满就说明它卡住了，这个赞改为直接写 MySQL，加起来也还在 2 秒以内。
// 断开以后最长每 5 秒重连一次：RabbitMQ 恢复以后，几秒内点赞就又走队列。
const (
	likeQueueTimeout    = time.Second
	likeQueueMaxBackoff = 5 * time.Second
	// likeQueueCloseWait 是关闭 API 时，最多等连接关好多久。
	likeQueueCloseWait = 3 * time.Second
)

// newLikeQueue 开始在后台连接 RabbitMQ，返回点赞队列，和 API 停下时关掉它的函数。
// 连不上也不影响启动：连上以前，点赞由 API 直接写 MySQL。
// 没配置地址时返回无类型的 nil 接口，点赞一直直接写 MySQL；把 nil 指针装进接口的话，queue != nil 也会成立。
func newLikeQueue(cfg config.AMQPConfig, reg prometheus.Registerer) (video.LikeQueue, func()) {
	if cfg.URL == "" {
		log.Printf("未配置 RabbitMQ：点赞不进队列，由 API 直接写进 MySQL")
		return nil, func() {}
	}
	sender := &mq.Sender{URL: cfg.URL, Queue: mq.LikesQueue, Timeout: likeQueueTimeout, MaxBackoff: likeQueueMaxBackoff}
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "gostream_like_queue_connected",
		Help: "点赞现在能不能存进 RabbitMQ：1 能，0 不能（点赞改为直接写 MySQL）。",
	}, func() float64 {
		if sender.Connected() {
			return 1
		}
		return 0
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.Run(ctx)
	}()
	return likeQueue{sender: sender}, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(likeQueueCloseWait):
		}
	}
}
