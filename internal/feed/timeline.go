package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// timelineIDsKey 是有序集合：成员是补零的视频 ID，分数是发布时间（毫秒），Redis 按分数排好序。
	timelineIDsKey = "gostream:feed:latest:v1:ids"
	// timelineVideosKey 是哈希：字段是补零的视频 ID，值是这个视频公开字段的 JSON。
	timelineVideosKey = "gostream:feed:latest:v1:videos"
	// 两个哨兵的分数都是 0，比任何视频都小，所以永远排在时间线最底部。
	sentinelEnd  = "end"  // 窗口里已经是全部视频：读到它就没有更多了
	sentinelMore = "more" // 窗口只到这里：更早的视频要回 MySQL 查

	// 时间线不在（或者不完整）的时候发布的视频，先记在这一对 key 里，结构和上面两个一样：
	// 正在进行的重建读 MySQL 时可能还看不到它们，写回 Redis 时要把它们合并进去。
	recentIDsKey    = "gostream:feed:latest:v1:recent:ids"
	recentVideosKey = "gostream:feed:latest:v1:recent:videos"
	// removedKey 是有序集合：最近删掉的视频，分数是删除的时刻（毫秒）。重建写回时把它们剔掉，
	// 免得重建读 MySQL 时它们还在，写回以后又出现。
	removedKey = "gostream:feed:latest:v1:removed"
	// pendingKeep 是上面三个 key 留多久。它要比一次重建的上限（rebuildTimeout，3 秒）长得多：
	// 重建从读 MySQL 到写回 Redis 之间发生的发布和删除，写回时都必须还在。
	pendingKeep = 10 * time.Second
)

// PageState 说明 Redis 能不能回答这一页。
type PageState int

const (
	PageMissing PageState = iota // 时间线不存在或不完整，需要重建
	PageHit                      // Redis 能完整回答这一页
	PageBeyond                   // 这一页超出了窗口，要回 MySQL 查
)

// RedisTimeline 把最新的一批视频放进 Redis：有序集合管顺序，哈希管内容。
// 它只是加速层：作品发布时把它加进来（Add），删除时把它删掉（Remove），不用整条重建；
// 过期以后下一次读取时从 MySQL 整条重建，顺便纠正增量更新可能漏掉的偏差。
//
// 重建要先读 MySQL、再写 Redis，中间有几毫秒。这几毫秒里发布或删除的视频，重建读到的列表里没有
// （或者还有），所以：时间线不在时发布的视频先记下来（recent），删除都记下来（removed），
// 重建写回时合并进去、剔出去；写回时如果别人已经写好了一份完整的时间线，就不覆盖它。
type RedisTimeline struct {
	Client *redis.Client
	Size   int           // 窗口大小：最多缓存最新的多少条视频
	TTL    time.Duration // 整条时间线的过期时间：到点整条重建一次，纠正增量更新的偏差
}

// timelineVideo 是缓存的公开字段；作者名、点赞数和"我是否点过赞"每次都查 MySQL。
type timelineVideo struct {
	ID        uint64    `json:"id"`
	AuthorID  uint64    `json:"author_id"`
	Title     string    `json:"title"`
	PlayURL   string    `json:"play_url"`
	CoverURL  string    `json:"cover_url"`
	CreatedAt time.Time `json:"created_at"`
}

// timelineMember 把 ID 补零到 20 位。同一毫秒发布的视频按成员的字典序排，
// 不补零的话 "9" 比 "10" 大，倒序时 9 会排在 10 前面，和 MySQL 的 id DESC 对不上，翻页会漏或重复。
func timelineMember(id uint64) string { return fmt.Sprintf("%020d", id) }

// timelineEntry 把一个视频变成时间线里的成员、分数（发布时间，毫秒）和内容的 JSON。
// Rebuild 和 Add 用同一套编码，增量加进来的和整条重建出来的一模一样。
func timelineEntry(item FeedItem) (member string, score int64, data []byte, err error) {
	data, err = json.Marshal(timelineVideo{
		ID: item.ID, AuthorID: item.AuthorID, Title: item.Title,
		PlayURL: item.PlayURL, CoverURL: item.CoverURL, CreatedAt: item.CreatedAt,
	})
	if err != nil {
		return "", 0, nil, fmt.Errorf("编码时间线视频失败: %w", err)
	}
	return timelineMember(item.ID), item.CreatedAt.UnixMilli(), data, nil
}

// addScript 把一个刚发布的视频加进时间线。整段脚本在 Redis 里一次执行完，中间不会插进别的命令，
// 所以"检查、加入、修剪"不会被别人打断。哨兵 'end'、'more' 和上面的 sentinelEnd、sentinelMore 一致。
// KEYS[1] 是有序集合，KEYS[2] 是哈希，KEYS[3]、KEYS[4] 是 recent 的有序集合和哈希，KEYS[5] 是 removed；
// ARGV[1] 是分数，ARGV[2] 是成员，ARGV[3] 是内容的 JSON，ARGV[4] 是窗口大小，ARGV[5] 是 recent 留多久（毫秒）。
// 返回 1 表示加进时间线了，2 表示时间线不完整、先记进 recent，0 表示没加。
var addScript = redis.NewScript(`
if redis.call('ZSCORE', KEYS[5], ARGV[2]) then
  -- 刚被删掉：这次加入来晚了（比如 Redis 卡住，发布接口已经放弃等它），不能把删掉的视频加回来
  return 0
end
-- 没有完整的时间线时：先记进 recent，等重建写回时合并。recent 只留最新的"窗口大小"个，
-- 更旧的合并进去也会被修剪掉
local function remember()
  redis.call('ZADD', KEYS[3], ARGV[1], ARGV[2])
  redis.call('HSET', KEYS[4], ARGV[2], ARGV[3])
  local extra = redis.call('ZCARD', KEYS[3]) - tonumber(ARGV[4])
  if extra > 0 then
    local old = redis.call('ZRANGE', KEYS[3], 0, extra - 1)
    redis.call('ZREM', KEYS[3], unpack(old))
    redis.call('HDEL', KEYS[4], unpack(old))
  end
  redis.call('PEXPIRE', KEYS[3], ARGV[5])
  redis.call('PEXPIRE', KEYS[4], ARGV[5])
  return 2
end
local present = redis.call('EXISTS', KEYS[1], KEYS[2])
if present == 0 then
  -- 没有时间线：下一次读取会从 MySQL 重建。但重建可能已经读完 MySQL、正要写回，它读到的列表里
  -- 没有这个视频，所以记下来
  return remember()
end
-- 按分数从小到大，第 0 名是哨兵（分数 0），第 1 名是窗口里最旧的视频
local bottom = redis.call('ZRANGE', KEYS[1], 0, 1, 'WITHSCORES')
if present == 1 or (bottom[1] ~= 'end' and bottom[1] ~= 'more') then
  -- 只剩一半（比如还没有任何视频时哈希本来就不存在），或者底部没有哨兵：
  -- 不在残缺的时间线上修修补补，整条删掉，让下一次读取重建；这个视频同样先记下来
  redis.call('DEL', KEYS[1], KEYS[2])
  return remember()
end
local score, member = tonumber(ARGV[1]), ARGV[2]
if bottom[1] == 'more' then
  -- 窗口外还有更早的视频：只收比窗口里最旧的那个更新的视频；
  -- 不然它会夹在窗口和 MySQL 之间，读到窗口底部回 MySQL 时，中间的视频就漏了
  if bottom[3] == nil then
    return 0
  end
  local oldest = tonumber(bottom[4])
  if score < oldest or (score == oldest and member < bottom[3]) then
    return 0
  end
end
redis.call('ZADD', KEYS[1], ARGV[1], member)
redis.call('HSET', KEYS[2], member, ARGV[3])
-- 超出窗口就修剪：删掉最旧的几个（第 1 名起，第 0 名是哨兵），哈希里的内容一起删
local extra = redis.call('ZCARD', KEYS[1]) - 1 - tonumber(ARGV[4])
if extra > 0 then
  local old = redis.call('ZRANGE', KEYS[1], 1, extra)
  redis.call('ZREM', KEYS[1], unpack(old))
  redis.call('HDEL', KEYS[2], unpack(old))
  if bottom[1] == 'end' then
    -- 窗口装不下全部视频了，底部改成"更早的还有，去 MySQL 查"
    redis.call('ZREM', KEYS[1], 'end')
    redis.call('ZADD', KEYS[1], 0, 'more')
  end
end
return 1
`)

// rebuildScript 把重建读到的列表写进 Redis，一次执行完。KEYS 依次是时间线的有序集合和哈希、recent 的
// 有序集合和哈希、removed；ARGV[1] 是窗口大小，ARGV[2] 是过期时间（毫秒），ARGV[3] 是底部的哨兵，
// 后面每三个一组：分数、成员、内容的 JSON（从新到旧，最多窗口大小个）。
// 返回 1 表示写好了，0 表示已经有一份完整的时间线、没有覆盖。
var rebuildScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1], KEYS[2]) == 2 then
  local first = redis.call('ZRANGE', KEYS[1], 0, 0)
  if first[1] == 'end' or first[1] == 'more' then
    -- 别人（另一个进程）已经重建好了，之后的发布也都加进去了；这份列表读得更早，不能盖掉它
    return 0
  end
end
local function removed(member)
  return redis.call('ZSCORE', KEYS[5], member) ~= false
end
redis.call('DEL', KEYS[1], KEYS[2])
for i = 4, #ARGV, 3 do
  if not removed(ARGV[i + 1]) then
    redis.call('ZADD', KEYS[1], ARGV[i], ARGV[i + 1])
    redis.call('HSET', KEYS[2], ARGV[i + 1], ARGV[i + 2])
  end
end
local bottom = ARGV[3]
redis.call('ZADD', KEYS[1], 0, bottom)
-- 合并读 MySQL 之后才发布的视频（删掉的视频不会在 recent 里：Remove 会把它拿掉，addScript 也不收）。
-- 窗口外还有更早的视频时，比窗口里最旧的那个还旧的不收，理由和 addScript 一样：它在 MySQL 里，
-- 读到窗口底部时会查到
local oldest = redis.call('ZRANGE', KEYS[1], 1, 1, 'WITHSCORES')
local recent = redis.call('ZRANGE', KEYS[3], 0, -1, 'WITHSCORES')
for i = 1, #recent, 2 do
  local member, score = recent[i], tonumber(recent[i + 1])
  local below = bottom == 'more' and oldest[1] ~= nil and
    (score < tonumber(oldest[2]) or (score == tonumber(oldest[2]) and member < oldest[1]))
  local data = redis.call('HGET', KEYS[4], member)
  if data and not below then
    redis.call('ZADD', KEYS[1], score, member)
    redis.call('HSET', KEYS[2], member, data)
  end
end
-- 合并以后超出窗口就修剪，和 addScript 一样
local extra = redis.call('ZCARD', KEYS[1]) - 1 - tonumber(ARGV[1])
if extra > 0 then
  local old = redis.call('ZRANGE', KEYS[1], 1, extra)
  redis.call('ZREM', KEYS[1], unpack(old))
  redis.call('HDEL', KEYS[2], unpack(old))
  if bottom == 'end' then
    redis.call('ZREM', KEYS[1], 'end')
    redis.call('ZADD', KEYS[1], 0, 'more')
  end
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
redis.call('PEXPIRE', KEYS[2], ARGV[2])
return 1
`)

// Window 返回窗口大小；重建时要从 MySQL 多读一条，判断窗口外还有没有更早的视频。
func (t *RedisTimeline) Window() int { return t.Size }

// Page 返回 position 之后最多 n 条视频，顺序和 MySQL 的 ORDER BY created_at DESC, id DESC 一致。
func (t *RedisTimeline) Page(ctx context.Context, position *Position, n int) ([]FeedItem, PageState, error) {
	members, err := t.pageMembers(ctx, position, n)
	if err != nil {
		return nil, PageMissing, fmt.Errorf("读取时间线失败: %w", err)
	}
	ids := make([]string, 0, len(members))
	state := PageMissing // 既没读满一页、也没碰到哨兵：时间线不存在或不完整
	for _, member := range members {
		if member == sentinelEnd {
			state = PageHit
			break
		}
		if member == sentinelMore {
			state = PageBeyond
			break
		}
		ids = append(ids, member)
	}
	if len(ids) == n {
		state = PageHit // 读满了一页，后面还有什么都不影响这一页
	}
	if state != PageHit {
		return nil, state, nil
	}
	if len(ids) == 0 {
		return []FeedItem{}, PageHit, nil // 已经到底了
	}
	values, err := t.Client.HMGet(ctx, timelineVideosKey, ids...).Result()
	if err != nil {
		return nil, PageMissing, fmt.Errorf("读取时间线视频失败: %w", err)
	}
	items := make([]FeedItem, 0, len(values))
	for _, value := range values {
		data, ok := value.(string)
		if !ok {
			return nil, PageMissing, nil // 内容缺了（比如哈希刚好过期）：当作不完整，重建一次
		}
		var video timelineVideo
		if err := json.Unmarshal([]byte(data), &video); err != nil {
			return nil, PageMissing, fmt.Errorf("解析时间线视频失败: %w", err)
		}
		items = append(items, FeedItem{
			ID: video.ID, AuthorID: video.AuthorID, Title: video.Title,
			PlayURL: video.PlayURL, CoverURL: video.CoverURL, CreatedAt: video.CreatedAt,
		})
	}
	return items, PageHit, nil
}

// pageMembers 取出这一页的成员，末尾可能带着哨兵。
func (t *RedisTimeline) pageMembers(ctx context.Context, position *Position, n int) ([]string, error) {
	if position == nil {
		// 第一页：按排名从最新的开始取 n 个。
		return t.Client.ZRangeArgs(ctx, redis.ZRangeArgs{Key: timelineIDsKey, Start: 0, Stop: n - 1, Rev: true}).Result()
	}
	score := strconv.FormatInt(position.CreatedAt.UnixMilli(), 10)
	var same, older *redis.StringSliceCmd
	// 两次查询放进同一个 MULTI，看到的是同一时刻的时间线。
	_, err := t.Client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		// 和游标同一毫秒发布的视频，通常只有一两个。
		same = pipe.ZRangeArgs(ctx, redis.ZRangeArgs{Key: timelineIDsKey, Start: score, Stop: score, ByScore: true, Rev: true})
		// 比游标更早发布的：带 Rev 时 Start 写较大的分数，"(" 表示不包含这个分数本身。
		older = pipe.ZRangeArgs(ctx, redis.ZRangeArgs{Key: timelineIDsKey, Start: "(" + score, Stop: "-inf", ByScore: true, Rev: true, Count: int64(n)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	cursor := timelineMember(position.ID)
	members := make([]string, 0, n)
	// 同一毫秒里只要 ID 比游标小的；成员都补了零，直接比较字符串就是比较 ID 大小。
	for _, member := range same.Val() {
		if member < cursor {
			members = append(members, member)
		}
	}
	members = append(members, older.Val()...)
	if len(members) > n {
		members = members[:n]
	}
	return members, nil
}

// Rebuild 用 MySQL 最新的视频重建时间线。newest 按时间从新到旧，最多 Size+1 条：
// 多出来的那 1 条只用来判断窗口外还有没有更早的视频，本身不放进时间线。
// 写回在一个脚本里完成：读 MySQL 之后才发布的合并进去，删掉的剔出去；已经有一份完整的时间线就不写。
func (t *RedisTimeline) Rebuild(ctx context.Context, newest []FeedItem) error {
	// TTL 为 0 时 EXPIRE 会立刻删掉 key，而时间线靠过期兜底，所以配置不对就不写。
	if t.Size <= 0 || t.TTL <= 0 {
		return errors.New("时间线的窗口大小和过期时间必须大于 0")
	}
	bottom := sentinelEnd
	if len(newest) > t.Size {
		newest, bottom = newest[:t.Size], sentinelMore
	}
	args := make([]any, 0, 3+3*len(newest))
	args = append(args, t.Size, t.TTL.Milliseconds(), bottom)
	for _, item := range newest {
		member, score, data, err := timelineEntry(item)
		if err != nil {
			return err
		}
		args = append(args, score, member, data)
	}
	keys := []string{timelineIDsKey, timelineVideosKey, recentIDsKey, recentVideosKey, removedKey}
	if err := rebuildScript.Run(ctx, t.Client, keys, args...).Err(); err != nil {
		return fmt.Errorf("重建时间线失败: %w", err)
	}
	return nil
}

// Add 把一个刚发布的视频加进时间线，不用整条重建。时间线不在时先把它记进 recent；只剩一半时把它删掉，
// 同样记进 recent；窗口外还有更早的视频、而它又不比窗口里最旧的新时不加。这几种情况都由下一次读取兜底：
// 重建时它在 MySQL 里（或者在 recent 里），读到窗口底部时也会回 MySQL 查到它。刚被删掉的视频不加（来晚的更新）。
// 返回错误时，调用方要整条删掉时间线。
func (t *RedisTimeline) Add(ctx context.Context, item FeedItem) error {
	if t.Size <= 0 {
		return errors.New("时间线的窗口大小必须大于 0")
	}
	// 没有发布时间就不知道它该排在哪，不能乱放。
	if item.ID == 0 || item.CreatedAt.IsZero() {
		return errors.New("加进时间线的视频必须有 ID 和发布时间")
	}
	member, score, data, err := timelineEntry(item)
	if err != nil {
		return err
	}
	keys := []string{timelineIDsKey, timelineVideosKey, recentIDsKey, recentVideosKey, removedKey}
	if err := addScript.Run(ctx, t.Client, keys, score, member, data, t.Size, pendingKeep.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("把视频加进时间线失败: %w", err)
	}
	return nil
}

// Remove 从时间线里删掉一个视频。它不在时间线里、或者时间线不在，都不算错：ZREM、HDEL 不会凭空建出 key。
// 它同时从 recent 里删掉，并记进 removed（只留 pendingKeep）：正在进行的重建写回时会把它剔掉，
// 来晚的 Add 也不会把它加回来。
// 这些命令放进同一个 MULTI，不会出现顺序里没有了、内容却还在的中间状态。
func (t *RedisTimeline) Remove(ctx context.Context, id uint64) error {
	member := timelineMember(id)
	now := time.Now()
	_, err := t.Client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.ZRem(ctx, timelineIDsKey, member)
		pipe.HDel(ctx, timelineVideosKey, member)
		pipe.ZRem(ctx, recentIDsKey, member)
		pipe.HDel(ctx, recentVideosKey, member)
		pipe.ZAdd(ctx, removedKey, redis.Z{Score: float64(now.UnixMilli()), Member: member})
		// 早于 pendingKeep 的删除记录已经没用了：那时候开始的重建早就写回了。
		pipe.ZRemRangeByScore(ctx, removedKey, "-inf", strconv.FormatInt(now.Add(-pendingKeep).UnixMilli(), 10))
		pipe.PExpire(ctx, removedKey, pendingKeep)
		return nil
	})
	if err != nil {
		return fmt.Errorf("从时间线删除视频失败: %w", err)
	}
	return nil
}

// Invalidate 删掉整条时间线；下一次读取时会从 MySQL 重建。Add、Remove 出错时用它兜底。
func (t *RedisTimeline) Invalidate(ctx context.Context) error {
	if err := t.Client.Del(ctx, timelineIDsKey, timelineVideosKey).Err(); err != nil {
		return fmt.Errorf("删除时间线失败: %w", err)
	}
	return nil
}
