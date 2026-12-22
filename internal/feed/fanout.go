package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gostream/internal/outbox"
)

const (
	// MostFans：粉丝超过这么多的作者不推。推一次的时间和粉丝数成正比，实测推给 1 万个收件箱约 64 毫秒；
	// 再多就让粉丝读的时候来取，否则一个 100 万粉丝的作者发一个视频，后面的都要等他推完 6 秒。
	MostFans = 10000
	// fanoutTimeout 是处理一个事件的上限。MySQL 或者 Redis 卡住了，到时间就放弃，由消费者重试，不会一直等下去。
	fanoutTimeout = 10 * time.Second
)

// FanoutRepository 是推送要用的查询，GORMRepository 实现了它。
type FanoutRepository interface {
	FindPublished(ctx context.Context, videoID uint64) (PublishedVideo, error)
	ListFans(ctx context.Context, authorID uint64, limit int) ([]uint64, error)
	MarkBigAuthor(ctx context.Context, authorID uint64) error
}

var _ FanoutRepository = (*GORMRepository)(nil)

// Fanout 在 worker 里处理收件箱队列的事件：视频发布了，推进粉丝的收件箱；关注了别人，删掉收件箱；
// 收到投递员的心跳，记下推送跟到了哪里。
//
// 同一个事件处理几遍，结果都一样，所以出错了可以放心重试。事件要一个一个按顺序处理完：心跳的意思就是
// "排在我前面的都处理完了"。
type Fanout struct {
	Repository FanoutRepository
	Inbox      *RedisInbox
	MostFans   int // 粉丝超过这么多就不推；为 0 时用 MostFans
}

// Handle 处理一个事件。事件本身有问题时返回 ErrInvalidEvent，其他错误可以重试。
func (f *Fanout) Handle(ctx context.Context, e outbox.Event) error {
	ctx, cancel := context.WithTimeout(ctx, fanoutTimeout)
	defer cancel()
	switch e.Type {
	case outbox.TypeVideoPublished:
		var event outbox.VideoPublished
		if err := json.Unmarshal(e.Payload, &event); err != nil || event.VideoID == 0 {
			return fmt.Errorf("%w: %s 的内容 %q", ErrInvalidEvent, e.Type, e.Payload)
		}
		return f.push(ctx, event.VideoID)
	case outbox.TypeFollowCreated:
		var event outbox.FollowCreated
		if err := json.Unmarshal(e.Payload, &event); err != nil || event.FollowerID == 0 {
			return fmt.Errorf("%w: %s 的内容 %q", ErrInvalidEvent, e.Type, e.Payload)
		}
		// API 在关注成功以后已经删过一次。这里再删一次，是因为它可能没删成（Redis 出错，或者刚提交就停了）。
		return f.Inbox.Drop(ctx, event.FollowerID)
	case outbox.TypeHeartbeat:
		var event outbox.Heartbeat
		if err := json.Unmarshal(e.Payload, &event); err != nil || event.Until <= 0 {
			return fmt.Errorf("%w: %s 的内容 %q", ErrInvalidEvent, e.Type, e.Payload)
		}
		return f.Inbox.MarkAlive(ctx, time.UnixMilli(event.Until))
	}
	return fmt.Errorf("%w: 不认识的类型 %q", ErrInvalidEvent, e.Type)
}

// push 把一个刚发布的视频放进作者每个粉丝的收件箱。
func (f *Fanout) push(ctx context.Context, videoID uint64) error {
	video, err := f.Repository.FindPublished(ctx, videoID)
	if errors.Is(err, ErrVideoNotFound) {
		return nil // 已经删掉了
	}
	if err != nil {
		return err
	}
	if video.Big {
		return nil // 粉丝读的时候自己来取
	}
	most := f.MostFans
	if most <= 0 {
		most = MostFans
	}
	// 多查一个，就知道是不是超过了。
	fans, err := f.Repository.ListFans(ctx, video.AuthorID, most+1)
	if err != nil {
		return err
	}
	if len(fans) > most {
		slog.InfoContext(ctx, "作者的粉丝太多，以后发布的视频不再推，由粉丝读的时候来取", "author_id", video.AuthorID, "more_than", most)
		return f.Repository.MarkBigAuthor(ctx, video.AuthorID)
	}
	_, err = f.Inbox.Push(ctx, fans, video.Position)
	return err
}
