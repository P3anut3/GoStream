package video

import (
	"context"
	"strconv"
	"sync"
	"time"

	gocache "github.com/patrickmn/go-cache"
)

// LocalVideoCache 在另一层缓存（通常是 Redis）前面加一层几秒钟的进程内缓存，挡住热点视频的重复读取。
// 每个 API 实例有自己的一份：某个实例删除视频后，靠 RedisNotices 通知其他实例 Forget；
// 通知丢了的话，其他实例最多再展示 TTL 这么久。
type LocalVideoCache struct {
	local *gocache.Cache
	next  VideoCache

	mu      sync.Mutex
	forgets uint64 // Forget 和 ForgetAll 一共执行过几次，见 keep
}

func NewLocalVideoCache(next VideoCache, ttl time.Duration) *LocalVideoCache {
	return &LocalVideoCache{local: gocache.New(ttl, 2*ttl), next: next}
}

func localKey(id uint64) string { return strconv.FormatUint(id, 10) }

// Get 先查进程内缓存，没有再查下一层；下一层命中的结果（包括"不存在"标记）也记到本地。
// 返回的指针只读：调用方需要修改时先复制一份。
func (c *LocalVideoCache) Get(ctx context.Context, id uint64) (*Video, bool, error) {
	if value, ok := c.local.Get(localKey(id)); ok {
		return value.(*Video), true, nil
	}
	before := c.forgetCount()
	video, hit, err := c.next.Get(ctx, id)
	if err == nil && hit {
		c.keep(id, video, before)
	}
	return video, hit, err
}

// Set 先写下一层，再按结果决定本地记不记：
//   - 下一层写进去了：本地也记一份。
//   - 下一层已经有这个 key（比如删除时留下的墓碑），没有写：本地也不记，下次读会从下一层拿到它现在的内容。
//   - 下一层出错（比如 Redis 不可用）：本地照样记一份，几秒内挡住重复回源。
func (c *LocalVideoCache) Set(ctx context.Context, video Video) (bool, error) {
	before := c.forgetCount()
	stored, err := c.next.Set(ctx, video)
	if stored || err != nil {
		c.keep(video.ID, &video, before)
	}
	return stored, err
}

// SetMissing 在两层都记住"不存在"；本地用 nil 指针表示这个标记。
func (c *LocalVideoCache) SetMissing(ctx context.Context, id uint64) error {
	c.local.SetDefault(localKey(id), (*Video)(nil))
	return c.next.SetMissing(ctx, id)
}

// Delete 两层都删除；别的实例的本地缓存要靠通知（RedisNotices）来清。
func (c *LocalVideoCache) Delete(ctx context.Context, id uint64) error {
	c.Forget(id)
	return c.next.Delete(ctx, id)
}

// Forget 只清掉本地的这一份，下次读会从下一层拿到它现在的内容。听到别的实例说这个视频变了时调用。
func (c *LocalVideoCache) Forget(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgets++
	c.local.Delete(localKey(id))
}

// ForgetAll 清空本地缓存。重新订阅通知以后调用：断开期间的通知收不到了，不知道哪些变过。
func (c *LocalVideoCache) ForgetAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgets++
	c.local.Flush()
}

func (c *LocalVideoCache) forgetCount() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.forgets
}

// keep 把从下一层读到的内容记到本地；before 是开始读之前的 forgetCount。读的这段时间里执行过 Forget 就不记：
// 手里这份可能是变化之前读到的，而通知已经来过了，不会再来一次。不管清的是不是这个视频，少记一次没有关系。
func (c *LocalVideoCache) keep(id uint64, video *Video, before uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forgets == before {
		c.local.SetDefault(localKey(id), video)
	}
}
