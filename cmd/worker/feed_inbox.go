package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
	"gostream/internal/config"
	"gostream/internal/feed"
	"gostream/internal/mq"
	"gostream/internal/outbox"
)

// 收件箱消费者一个一个地处理：推送要按顺序，心跳才能说明前面的都推完了。
// 出错时最多隔 5 秒就再试：停得越久，关注的人多的读者就越久要直接查 MySQL。
const inboxMaxBackoff = 5 * time.Second

// feedHeartbeat 是投递员隔多久发一次心跳。收件箱在最后一次心跳以后 feed.PushValid（10 秒）内有效，
// 所以偶尔慢一两次、worker 重启几秒，都不会让读者改去查 MySQL。
const feedHeartbeat = 2 * time.Second

// inboxHandler 处理收件箱队列的事件；feed.Fanout 实现了它，测试里换成假的。
type inboxHandler interface {
	Handle(ctx context.Context, e outbox.Event) error
}

// newFanout 返回推送收件箱的工具，和用完以后关闭它的函数。
// 没有配置 Redis 就没有收件箱，返回无类型的 nil 接口（原因见 newSignals）。
// 它不用熔断器：只有收件箱消费者一个地方用它，一次一个，出错以后本来就要隔一会儿才再试。
func newFanout(db *gorm.DB, cfg config.RedisConfig) (inboxHandler, func()) {
	if cfg.Addr == "" {
		log.Printf("未配置 Redis：没有关注流收件箱，关注流都从 MySQL 查")
		return nil, func() {}
	}
	client := newRedisClient(cfg)
	return &feed.Fanout{Repository: &feed.GORMRepository{DB: db}, Inbox: feed.NewRedisInbox(client)}, func() { client.Close() }
}

// updateInbox 把 inboxes 接到消费者上：事件本身有问题时让消费者拒绝它、移进死信队列，其他错误稍后重试。
// inboxes 为 nil 时收下就算处理完了：没有收件箱要改，但也不能让事件一直积在队列里。
func updateInbox(inboxes inboxHandler) mq.Handler {
	return func(ctx context.Context, e outbox.Event) error {
		if inboxes == nil {
			return nil
		}
		err := inboxes.Handle(ctx, e)
		if errors.Is(err, feed.ErrInvalidEvent) {
			return fmt.Errorf("%w: %w", mq.ErrReject, err)
		}
		return err
	}
}
