package video

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
)

type LikeRepository interface {
	// SaveLikes 把一批操作写进 MySQL。同一个操作写几遍、先后乱了，结果都一样。
	SaveLikes(ctx context.Context, ops []LikeOp) error
	GetLikeStatus(ctx context.Context, userID, videoID uint64) (LikeStatus, error)
}

// LikeQueue 把点赞操作存进消息队列，由 worker 写进 MySQL；main.go 用 RabbitMQ 实现它。
// 返回 nil 表示已经存好、不会丢。返回错误时不一定没存（比如等确认超时），再直接写一遍 MySQL 也没有关系。
type LikeQueue interface {
	Enqueue(ctx context.Context, op LikeOp) error
}

// VideoFinder 按 ID 查视频，不存在时返回 ErrVideoNotFound；VideoService 实现了它，多数时候读的是缓存。
type VideoFinder interface {
	GetVideo(ctx context.Context, id uint64) (Video, error)
}

// LikeMetrics 记下收了多少个点赞和取消点赞，各走的哪条路；observe.LikeMetrics 实现了它。
type LikeMetrics interface {
	Accepted(path string)
}

// 点赞的两条路，也是指标的标签值。
const (
	LikePathQueue  = "queue"  // 存进队列就回复，worker 写库
	LikePathDirect = "direct" // 没有队列、或者队列用不了，API 自己写库
)

// likeCheckTimeout 是点赞前查视频在不在，最多等多久。平时读缓存，不到 1 毫秒；
// 只有缓存里没有、MySQL 又卡住时才会等满，点赞不能跟着它一直等。
const likeCheckTimeout = 300 * time.Millisecond

type LikeService struct {
	repository  LikeRepository
	videos      VideoFinder
	queue       LikeQueue   // nil 表示没有配置队列，直接写库
	metrics     LikeMetrics // nil 表示不记指标
	lastVersion atomic.Uint64
}

type LikeStatus struct { //查询点赞数量和当前用户的点赞状态
	LikeCount uint64
	Liked     bool
}

// NewLikeService 的 queue 和 metrics 可以是 nil（要传无类型的 nil，不能把 nil 指针装进接口）。
func NewLikeService(repository LikeRepository, videos VideoFinder, queue LikeQueue, metrics LikeMetrics) *LikeService {
	return &LikeService{repository: repository, videos: videos, queue: queue, metrics: metrics}
}

// LikeVideo 点赞。重复点赞也算成功；视频不存在返回 ErrLikeVideoNotFound。
func (s *LikeService) LikeVideo(ctx context.Context, userID, videoID uint64) error {
	// 只有明确查到“不存在”才拒绝。查不出来就当它在，继续点赞：真的写库时还会再查一次，视频不在的不会写进去。
	checkCtx, cancel := context.WithTimeout(ctx, likeCheckTimeout)
	defer cancel()
	if _, err := s.videos.GetVideo(checkCtx, videoID); errors.Is(err, ErrVideoNotFound) {
		return ErrLikeVideoNotFound
	}
	return s.save(ctx, LikeOp{UserID: userID, VideoID: videoID, Liked: true, Version: s.nextVersion()})
}

// UnLikeVideo 取消点赞。没点过、视频不存在都算成功。
func (s *LikeService) UnLikeVideo(ctx context.Context, userID, videoID uint64) error {
	return s.save(ctx, LikeOp{UserID: userID, VideoID: videoID, Liked: false, Version: s.nextVersion()})
}

// save 先把操作存进队列，存好就算成功；队列用不了，就自己直接写进 MySQL。
// 两条路用的是同一个 op，连 Version 都一样：就算队列里其实也存了一份，worker 写到它时会发现已经写过，直接跳过。
func (s *LikeService) save(ctx context.Context, op LikeOp) error {
	if s.queue != nil {
		err := s.queue.Enqueue(ctx, op)
		if err == nil {
			s.accepted(LikePathQueue)
			return nil
		}
		if ctx.Err() != nil {
			return err // 请求已经取消或超时，直接写库也写不了
		}
		// 队列断开、恢复都有专门的日志；这里每个请求一条，平时不打印。
		slog.DebugContext(ctx, "点赞没能存进队列，改为直接写库", "error", err)
	}
	if err := s.repository.SaveLikes(ctx, []LikeOp{op}); err != nil {
		return err
	}
	s.accepted(LikePathDirect)
	return nil
}

func (s *LikeService) accepted(path string) {
	if s.metrics != nil {
		s.metrics.Accepted(path)
	}
}

// nextVersion 返回这次操作的版本：现在的时间（微秒），并且一定比上一次返回的大。
// 光用时间不够：有的系统时钟一格有几百微秒，连着点两下可能读到同一个时间；自动校时的时候，时钟还可能往回拨。
func (s *LikeService) nextVersion() uint64 {
	for {
		last := s.lastVersion.Load()
		version := max(uint64(time.Now().UnixMicro()), last+1)
		if s.lastVersion.CompareAndSwap(last, version) {
			return version
		}
	}
}

func (s *LikeService) GetLikeStatus(ctx context.Context, userID, videoID uint64) (LikeStatus, error) {
	return s.repository.GetLikeStatus(ctx, userID, videoID)
}
