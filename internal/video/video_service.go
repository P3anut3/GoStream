package video

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"golang.org/x/sync/singleflight"
)

// VideoRepository 是 VideoService 需要的数据访问能力；GORMVideoRepository 是它的 MySQL 实现。
type VideoRepository interface {
	FindByID(ctx context.Context, id uint64) (Video, error)
	DeleteOwned(ctx context.Context, id, authorID uint64) error
}

// VideoCache 是可选的缓存；RedisVideoCache 和 LocalVideoCache 都实现它。
type VideoCache interface {
	// Get 有三种结果：未命中 (nil, false, nil)；命中视频 (&video, true, nil)；命中"不存在"标记 (nil, true, nil)。
	Get(ctx context.Context, id uint64) (*Video, bool, error)
	// Set 只在缓存里还没有这个视频时写入，返回是否写进去了；已经有了就不写，比如删除时留下的墓碑。
	Set(ctx context.Context, video Video) (bool, error)
	// SetMissing 写"不存在"标记，会盖掉原来的内容：查不到的 ID 用它防穿透，删除视频时用它当墓碑。
	SetMissing(ctx context.Context, id uint64) error
	// Delete 删掉缓存，连"不存在"标记一起删；发布新视频以后用它，让新视频立刻可见。
	Delete(ctx context.Context, id uint64) error
}

// loadTimeout 是合并后那一次数据库查询的上限；它不跟随某一个调用方取消。
const loadTimeout = 3 * time.Second

type VideoService struct {
	repository VideoRepository
	cache      VideoCache         // nil 表示没有启用缓存
	notices    VideoNotices       // nil 表示不通知别的实例
	loads      singleflight.Group // 合并同一个 ID 的并发回源（只在本进程内有效）
}

func NewVideoService(repository VideoRepository, cache VideoCache) *VideoService {
	return &VideoService{repository: repository, cache: cache}
}

// UseNotices 让视频发布、删除以后通知所有 API 实例，清掉它们进程内缓存里的旧内容。
func (s *VideoService) UseNotices(notices VideoNotices) { s.notices = notices }

// GetVideo 先查缓存（可能命中"不存在"标记）；未命中时同一个 ID 只回源一次，其余并发请求共享结果。
func (s *VideoService) GetVideo(ctx context.Context, id uint64) (Video, error) {
	if s.cache != nil {
		video, hit, err := s.cache.Get(ctx, id)
		if err != nil {
			slog.WarnContext(ctx, "读取视频缓存失败，改为查询数据库", "error", err)
		} else if hit {
			if video == nil {
				return Video{}, ErrVideoNotFound // 命中"不存在"标记，不再查库
			}
			return *video, nil
		}
	}
	result := s.loads.DoChan(strconv.FormatUint(id, 10), func() (any, error) {
		// 这次查询由所有等待者共享：不能因为第一个调用方断开，就让其他人一起失败。
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
		defer cancel()
		return s.load(loadCtx, id)
	})
	select {
	case r := <-result:
		if r.Err != nil {
			return Video{}, r.Err
		}
		return r.Val.(Video), nil
	case <-ctx.Done():
		return Video{}, ctx.Err() // 只有当前调用方放弃等待，共享查询继续进行
	}
}

// load 查询 MySQL 并写回缓存；"不存在"也写一个短期标记，防止缓存穿透。
func (s *VideoService) load(ctx context.Context, id uint64) (Video, error) {
	video, err := s.repository.FindByID(ctx, id)
	if s.cache != nil {
		switch {
		case err == nil:
			// 缓存里已经有了（比如删除时留下的墓碑）就不写，这不算失败；
			// 回写失败也不影响本次返回，下次请求会再回源。
			if _, err := s.cache.Set(ctx, video); err != nil {
				slog.WarnContext(ctx, "写入视频缓存失败", "error", err)
			}
		case errors.Is(err, ErrVideoNotFound):
			if err := s.cache.SetMissing(ctx, id); err != nil {
				slog.WarnContext(ctx, "写入不存在标记失败", "error", err)
			}
		}
	}
	return video, err
}

// DeleteVideo 先删数据库记录，成功后在缓存里写一个"不存在"标记当墓碑，而不是直接删掉缓存：
// 删除之前已经读到旧数据、删除之后才回写的请求，回写时盖不掉墓碑。写墓碑失败时，旧数据最多保留到过期。
func (s *VideoService) DeleteVideo(ctx context.Context, id, authorID uint64) error {
	if err := s.repository.DeleteOwned(ctx, id, authorID); err != nil {
		return err
	}
	if s.cache != nil {
		if err := s.cache.SetMissing(ctx, id); err != nil {
			slog.WarnContext(ctx, "写入视频删除标记失败，旧缓存会在过期后消失", "error", err)
		}
	}
	s.notify(ctx, id)
	return nil
}

// Forget 清掉某个 ID 的缓存（包括"不存在"标记）；发布新视频后调用，让它立刻可见。
func (s *VideoService) Forget(ctx context.Context, id uint64) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Delete(ctx, id); err != nil {
		slog.WarnContext(ctx, "清除视频缓存失败，过期后会自动恢复", "error", err)
	}
	s.notify(ctx, id)
}

// notify 要在 Redis 里的内容改好以后才调用：别的实例清掉本地缓存，马上就会去读 Redis。
func (s *VideoService) notify(ctx context.Context, id uint64) {
	if s.notices == nil {
		return
	}
	if err := s.notices.VideoChanged(ctx, id); err != nil {
		slog.WarnContext(ctx, "没能通知其他实例，它们的进程内缓存几秒后过期", "error", err, "video_id", id)
	}
}
