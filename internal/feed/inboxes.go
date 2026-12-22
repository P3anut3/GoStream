package feed

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	gocache "github.com/patrickmn/go-cache"
)

const (
	// LightFollowees：关注不超过这么多人，就不用收件箱，每次直接从 MySQL 取。实测关注 50 个人时两种办法差不多快，
	// 100 个人开始收件箱更快；而收件箱要占内存，关注的人每次发布都要写它，所以只给直接取太慢的人用。
	LightFollowees = 100
	// lightFor 是记住"这个人关注得少"多久。这段时间里他关注的人变多了也不要紧，只是还按直接取的办法来。
	lightFor = 10 * time.Minute
	// maxBuilds 是一个进程同时最多建几个收件箱。Redis 重启以后，大家的收件箱可能一起没了，一起建会把 MySQL 压垮。
	maxBuilds = 4
	// buildTimeout 是建一个收件箱（数关注的人、读 MySQL、写 Redis）的上限，要比占位留的时间（inboxClaimTTL）短。
	buildTimeout = 3 * time.Second
)

// InboxRepository 是读关注流要用的查询，GORMRepository 实现了它。
type InboxRepository interface {
	ListFollowing(ctx context.Context, viewerID uint64, position *Position, limit int) ([]FeedItem, error)
	ListFollowingBig(ctx context.Context, viewerID uint64, position *Position, limit int) ([]FeedItem, error)
	ListStillFollowed(ctx context.Context, viewerID uint64, videoIDs []uint64) ([]FeedItem, error)
	CountFollowees(ctx context.Context, userID uint64, most int) (int, error)
	ListForInbox(ctx context.Context, userID uint64, limit int) ([]Position, error)
}

var _ InboxRepository = (*GORMRepository)(nil)

// InboxMetrics 记录关注流的每一页从哪里来，以及后台建收件箱的结果；实现在 observe 包。
type InboxMetrics interface {
	Page(source string)
	Build(result string)
}

// 关注流的一页从哪里来，也是指标的标签值。除了 inbox，别的都是从 MySQL 取的，分开记是为了看出原因。
const (
	SourceInbox   = "inbox"   // 收件箱
	SourceLight   = "light"   // 关注得少，不用收件箱
	SourceMissing = "missing" // 还没有收件箱，后台去建
	SourceBeyond  = "beyond"  // 翻到收件箱以外了
	SourceStale   = "stale"   // 推送没跟上，收件箱不能用
	SourceError   = "error"   // 读收件箱出错
)

// 后台建收件箱的结果，也是指标的标签值。
const (
	BuildOK    = "ok"
	BuildLight = "light" // 数了一下，关注得少，不用建
	BuildLost  = "lost"  // 建好之前又关注了别人，或者别的进程先建好了，这一份没有用
	BuildError = "error"
)

// Inboxes 决定关注流的一页从哪里来：关注的人多，就读收件箱（推）；其余情况都从 MySQL 取（拉）。
// 收件箱只是让读变快：它没有、不全、可能不够新或者读不出来的时候，都从 MySQL 取，内容一样，只是慢一点。
type Inboxes struct {
	repository InboxRepository
	store      *RedisInbox
	metrics    InboxMetrics   // nil 表示不记录
	light      *gocache.Cache // 最近数过、关注得少的人

	mu       sync.Mutex
	building map[uint64]bool // 正在后台给谁建收件箱
	builds   sync.WaitGroup
}

func NewInboxes(repository InboxRepository, store *RedisInbox, metrics InboxMetrics) *Inboxes {
	return &Inboxes{
		repository: repository,
		store:      store,
		metrics:    metrics,
		light:      gocache.New(lightFor, time.Minute),
		building:   make(map[uint64]bool),
	}
}

// Page 返回 viewerID 的关注流里 position 之后的 n 个视频，不够 n 个说明后面没有了。
func (b *Inboxes) Page(ctx context.Context, viewerID uint64, position *Position, n int) ([]FeedItem, error) {
	items, source, err := b.fromInbox(ctx, viewerID, position, n)
	if err != nil {
		source = SourceError
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "读取关注流收件箱失败，改为查询数据库", "error", err)
		}
	}
	if b.metrics != nil {
		b.metrics.Page(source)
	}
	switch source {
	case SourceInbox:
		return items, nil
	case SourceMissing:
		b.buildLater(viewerID)
	}
	return b.repository.ListFollowing(ctx, viewerID, position, n)
}

// fromInbox 用收件箱回答这一页；source 不是 SourceInbox，就说明答不了，和为什么答不了。
func (b *Inboxes) fromInbox(ctx context.Context, viewerID uint64, position *Position, n int) (items []FeedItem, source string, err error) {
	if _, light := b.light.Get(strconv.FormatUint(viewerID, 10)); light {
		return nil, SourceLight, nil
	}
	for want, from := n, position; ; want = b.store.Size {
		entries, state, err := b.store.Entries(ctx, viewerID, from, want)
		if err != nil {
			return nil, SourceError, err
		}
		if state == InboxStale {
			return nil, SourceStale, nil
		}
		if state == InboxMissing {
			return nil, SourceMissing, nil
		}
		if len(entries) > 0 {
			ids := make([]uint64, len(entries))
			for i, entry := range entries {
				ids[i] = entry.ID
			}
			found, err := b.repository.ListStillFollowed(ctx, viewerID, ids)
			if err != nil {
				return nil, SourceError, err
			}
			items, from = append(items, found...), &entries[len(entries)-1]
		}
		if len(items) >= n || state == InboxEnd {
			break
		}
		if state == InboxMore {
			return nil, SourceBeyond, nil
		}
		// 有的视频删了，或者作者已经取消关注，剩下的不够一页：下一趟把收件箱里剩的全取出来，所以最多再来一趟。
	}
	// 粉丝太多的作者，发布时没有推，在这里现取；关注的人里这样的作者只有几个，取得很快。
	big, err := b.repository.ListFollowingBig(ctx, viewerID, position, n)
	if err != nil {
		return nil, SourceError, err
	}
	return mergeNewest(items, big, n), SourceInbox, nil
}

// buildLater 在后台给 userID 建收件箱，这一次读不等它。已经在建，或者同时在建的够多了，就算了：他下次读的时候再说。
func (b *Inboxes) buildLater(userID uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.building[userID] || len(b.building) >= maxBuilds {
		return
	}
	b.building[userID] = true
	b.builds.Go(func() {
		defer func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			delete(b.building, userID)
		}()
		// 不跟随那个请求取消：它早就回复完了。
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		result, err := b.build(ctx, userID)
		if err != nil {
			result = BuildError
			slog.Warn("建关注流收件箱失败，下次读的时候再建", "error", err, "user_id", userID)
		}
		if b.metrics != nil {
			b.metrics.Build(result)
		}
	})
}

// build 给 userID 建收件箱；关注得少就不建，记住他一段时间。
func (b *Inboxes) build(ctx context.Context, userID uint64) (result string, err error) {
	followees, err := b.repository.CountFollowees(ctx, userID, LightFollowees+1)
	if err != nil {
		return "", err
	}
	if followees <= LightFollowees {
		b.light.SetDefault(strconv.FormatUint(userID, 10), true)
		return BuildLight, nil
	}
	// 必须先占位再读 MySQL：反过来的话，读完到占位之间发布的视频，两边都没有。
	token, err := b.store.Claim(ctx, userID)
	if err != nil {
		return "", err
	}
	if token == "" {
		return BuildLost, nil
	}
	newest, err := b.repository.ListForInbox(ctx, userID, b.store.Size+1)
	if err != nil {
		return "", err
	}
	filled, err := b.store.Fill(ctx, userID, token, newest)
	if err != nil {
		return "", err
	}
	if !filled {
		return BuildLost, nil
	}
	return BuildOK, nil
}

// Followed 在关注成功以后调用：收件箱里没有对方以前的视频，删掉它，下次读的时候重建。
// 删不掉只记日志，不影响关注：关注的事件会让 worker 再删一次。
func (b *Inboxes) Followed(ctx context.Context, followerID uint64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), updateTimeout)
	defer cancel()
	if err := b.store.Drop(ctx, followerID); err != nil {
		slog.WarnContext(ctx, "关注以后没能删掉收件箱，等 worker 再删一次", "error", err, "user_id", followerID)
	}
}

// mergeNewest 把两份列表合成一份，去掉重复的，从新到旧取前 n 个；同一时间发布的，ID 大的在前。
func mergeNewest(a, b []FeedItem, n int) []FeedItem {
	items := slices.Concat(a, b)
	slices.SortFunc(items, func(a, b FeedItem) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	items = slices.CompactFunc(items, func(a, b FeedItem) bool { return a.ID == b.ID })
	return items[:min(n, len(items))]
}
