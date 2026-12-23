package video

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// VideoNotices 告诉每个 API 实例：这个视频刚发布或刚删除，你进程内缓存里的那一份不能用了。
// RedisNotices 实现了它；nil 表示不通知，别的实例最多再用旧的那一份 5 秒。
type VideoNotices interface {
	VideoChanged(ctx context.Context, id uint64) error
}

// NoticeChannel 是实例之间传"哪个视频变了"的 Redis 频道，消息就是视频 ID。
const NoticeChannel = "gostream:videos:changed:v1"

// RedisNotices 用 Redis 发布订阅传通知：改了视频的实例 VideoChanged，每个实例（包括它自己）都 Listen。
// 发布订阅不保存消息，断开期间的就丢了；所以每次重新订阅成功都把本地缓存整个清空，
// 而且本地缓存本来就只活 5 秒，什么都没收到也不会错更久。
type RedisNotices struct {
	Client *redis.Client
}

func (n *RedisNotices) VideoChanged(ctx context.Context, id uint64) error {
	if err := n.Client.Publish(ctx, NoticeChannel, strconv.FormatUint(id, 10)).Err(); err != nil {
		return fmt.Errorf("通知其他实例失败: %w", err)
	}
	return nil
}

// Listen 订阅频道，听到哪个视频变了就清掉 cache 里的那一份，直到 ctx 结束。连接断开后 go-redis 会自己重连、重新订阅。
func (n *RedisNotices) Listen(ctx context.Context, cache *LocalVideoCache) {
	pubsub := n.Client.Subscribe(ctx, NoticeChannel)
	defer pubsub.Close()
	messages := pubsub.ChannelWithSubscriptions()
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-messages:
			if !ok {
				return
			}
			switch m := message.(type) {
			case *redis.Subscription:
				if m.Kind == "subscribe" {
					cache.ForgetAll()
				}
			case *redis.Message:
				id, err := strconv.ParseUint(m.Payload, 10, 64)
				if err != nil {
					slog.WarnContext(ctx, "忽略格式不对的视频通知", "bytes", len(m.Payload))
					continue
				}
				cache.Forget(id)
			}
		}
	}
}
