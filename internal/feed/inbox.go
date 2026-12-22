package feed

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// inboxPrefix 后面接用户 ID，是这个人的收件箱。
	inboxPrefix = "gostream:feed:inbox:v1:"
	// inboxBuilding 后面接令牌，是正在建的收件箱最底下的标记；建好的收件箱底下是 sentinelEnd 或 sentinelMore。
	inboxBuilding = "building:"
	// inboxClaimTTL 是占位最长留多久。建一个收件箱最多 buildTimeout（3 秒），建的进程中途没了，占位到时间自己消失。
	inboxClaimTTL = 10 * time.Second
	// inboxPushBatch 是一段脚本一次推多少个收件箱。Redis 一次只执行一段脚本，一段太长，别的请求都要等它。
	inboxPushBatch = 100

	// pushAliveKey 在，就说明推送跟得上，收件箱可以用；不在（worker 停了，或者推送落后太多），就都去 MySQL 查。
	pushAliveKey = "gostream:feed:push:alive"
	// PushValid：处理到投递员在 T 时刻发的心跳，收件箱在 T + PushValid 以前都可以用。
	// 也就是说，不管哪一环停了，关注流最多少看到这么久以内的新视频，然后就改从 MySQL 查。
	PushValid = 10 * time.Second
)

// RedisInbox 是关注流的收件箱，一人一个：关注的作者发布视频以后，worker 把视频推进来（Push），
// 读的时候直接从这里取，不用再到几百个作者那里去找。
//
// 每个收件箱是一个有序集合，成员是补零的视频 ID，分数是发布时间（毫秒），顺序和首页时间线一样。
// 最底下有一个分数为 0 的标记，说明里面全不全：
//   - end：关注的作者的视频全在里面了；
//   - more：只有最新的 Size 个，更早的要去 MySQL 查；
//   - building:<令牌>：正在建，还不全，不能用来读。
//
// 收件箱只说"可能有哪些视频"。视频后来删了，或者作者后来取消关注了，都不改收件箱，读的时候在 MySQL 里核对。
// 所以它不怕多，只怕少，下面的办法都是为了不少：
//
// 建一个收件箱分三步，中间隔着一次 MySQL 查询：占位（Claim）、读 MySQL、填进去（Fill）。
//   - 这中间有人发布视频：推到占好的位置上，Fill 的时候合并，不会漏；
//   - 这中间又关注了别人：收件箱连占位一起删掉（Drop），Fill 找不到自己的令牌就不填，读得太早的列表不会盖上去。
type RedisInbox struct {
	Client *redis.Client
	Size   int           // 最多放最新的多少个视频
	TTL    time.Duration // 建好以后留多久；读了也不延长，到时间重建一次，纠正可能漏掉的
}

// NewRedisInbox 返回默认设置的收件箱：最多 100 个视频，留一天。API 建、worker 推，两边要用一样的大小，所以写在这里。
// 100 是有意选的：Redis 对不超过 128 个成员的有序集合用紧凑的编码，100 个只占约 3.3 KB，200 个就要约 19 KB。
func NewRedisInbox(client *redis.Client) *RedisInbox {
	return &RedisInbox{Client: client, Size: 100, TTL: 24 * time.Hour}
}

func inboxKey(userID uint64) string { return inboxPrefix + strconv.FormatUint(userID, 10) }

// InboxState 说明收件箱能不能用，读到了哪里。
type InboxState int

const (
	InboxStale   InboxState = iota // 推送没跟上，里面可能少了新视频，不能用
	InboxMissing                   // 没有收件箱，或者正在建
	InboxFull                      // 读满了要的个数，后面可能还有
	InboxEnd                       // 读到底了，后面没有了
	InboxMore                      // 读到收件箱的底了，更早的要去 MySQL 查
)

// Entries 从 position 之后读最多 n 个视频，从新到旧，只有 ID 和发布时间。
func (b *RedisInbox) Entries(ctx context.Context, userID uint64, position *Position, n int) ([]Position, InboxState, error) {
	key := inboxKey(userID)
	var alive *redis.IntCmd
	var bottom *redis.StringSliceCmd
	var same, older *redis.ZSliceCmd
	// 放进同一个 MULTI：看到的是同一时刻的收件箱，而且只要一次来回。
	_, err := b.Client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		alive = pipe.Exists(ctx, pushAliveKey)
		bottom = pipe.ZRange(ctx, key, 0, 0)
		if position == nil {
			older = pipe.ZRangeArgsWithScores(ctx, redis.ZRangeArgs{Key: key, Start: 0, Stop: n - 1, Rev: true})
			return nil
		}
		// 和 RedisTimeline.pageMembers 一样：先取和游标同一毫秒的，再取更早的。
		score := strconv.FormatInt(position.CreatedAt.UnixMilli(), 10)
		same = pipe.ZRangeArgsWithScores(ctx, redis.ZRangeArgs{Key: key, Start: score, Stop: score, ByScore: true, Rev: true})
		older = pipe.ZRangeArgsWithScores(ctx, redis.ZRangeArgs{Key: key, Start: "(" + score, Stop: "-inf", ByScore: true, Rev: true, Count: int64(n)})
		return nil
	})
	if err != nil {
		return nil, InboxMissing, fmt.Errorf("读取收件箱失败: %w", err)
	}
	if alive.Val() == 0 {
		return nil, InboxStale, nil
	}
	// 每次都看最底下的标记：正在建的收件箱里可能已经推进来了一页那么多的新视频，但是中间还缺着。
	if len(bottom.Val()) == 0 || bottom.Val()[0] != sentinelEnd && bottom.Val()[0] != sentinelMore {
		return nil, InboxMissing, nil
	}
	var members []redis.Z
	if position != nil {
		cursor := timelineMember(position.ID)
		for _, z := range same.Val() {
			if z.Member.(string) < cursor { // 同一毫秒里只要 ID 比游标小的
				members = append(members, z)
			}
		}
	}
	members = append(members, older.Val()...)
	entries := make([]Position, 0, n)
	for _, z := range members {
		member := z.Member.(string)
		switch {
		case member == sentinelEnd:
			return entries, InboxEnd, nil
		case member == sentinelMore:
			return entries, InboxMore, nil
		case len(entries) == n:
			return entries, InboxFull, nil
		}
		id, err := strconv.ParseUint(member, 10, 64)
		if err != nil {
			return nil, InboxMissing, fmt.Errorf("收件箱里有不认识的成员 %q", member)
		}
		entries = append(entries, Position{CreatedAt: time.UnixMilli(int64(z.Score)), ID: id})
	}
	return entries, InboxFull, nil
}

// claimScript 占位。KEYS[1] 是收件箱，ARGV[1] 是新令牌，ARGV[2] 是占位留多久（毫秒）。返回该用的令牌。
var claimScript = redis.NewScript(`
local bottom = redis.call('ZRANGE', KEYS[1], 0, 0)[1]
if not bottom then
  redis.call('ZADD', KEYS[1], 0, 'building:' .. ARGV[1])
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return ARGV[1]
end
if string.sub(bottom, 1, 9) == 'building:' then
  return string.sub(bottom, 10)
end
return ''
`)

// Claim 在读 MySQL 之前占好 userID 的收件箱，返回 Fill 要用的令牌。
// 别的请求或者别的进程已经在建，就用它的令牌一起建，谁先读完谁填；已经建好了，返回空字符串，不用再建。
func (b *RedisInbox) Claim(ctx context.Context, userID uint64) (string, error) {
	token, err := claimScript.Run(ctx, b.Client, []string{inboxKey(userID)}, rand.Text(), inboxClaimTTL.Milliseconds()).Text()
	if err != nil {
		return "", fmt.Errorf("占用收件箱失败: %w", err)
	}
	return token, nil
}

// fillScript 把读到的列表填进占好的收件箱。KEYS[1] 是收件箱；ARGV[1] 是令牌，ARGV[2] 是最多放几个，
// ARGV[3] 是建好以后留多久（毫秒），ARGV[4] 是底下的标记（是 more 的时候，列表正好 ARGV[2] 个），
// 后面每两个一组：分数、成员。
// 返回 1 表示填好了，0 表示占位已经不在了，什么也没做。
var fillScript = redis.NewScript(`
local mark = 'building:' .. ARGV[1]
if not redis.call('ZSCORE', KEYS[1], mark) then
  -- 占位以后又关注了别人，收件箱删掉了；或者一起建的那个先填好了。这份列表读得更早，不能盖上去
  return 0
end
if #ARGV > 4 then
  redis.call('ZADD', KEYS[1], unpack(ARGV, 5))
end
redis.call('ZREM', KEYS[1], mark)
-- 只留最新的 ARGV[2] 个。占位以后推进来的视频，如果比一份 more 的列表还旧，正好在这里去掉：列表自己就占满了。
-- 它不能留：它和列表之间还隔着别的视频，翻页会跳过那些
local bottom = ARGV[4]
local extra = redis.call('ZCARD', KEYS[1]) - tonumber(ARGV[2])
if extra > 0 then
  redis.call('ZREMRANGEBYRANK', KEYS[1], 0, extra - 1)
  bottom = 'more'
end
redis.call('ZADD', KEYS[1], 0, bottom)
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return 1
`)

// Fill 把 MySQL 里读到的视频填进占好的收件箱，返回有没有填。newest 从新到旧，要多读一个，也就是最多 Size+1 个：
// 多出来的那一个只说明还有更早的，不放进去。
func (b *RedisInbox) Fill(ctx context.Context, userID uint64, token string, newest []Position) (bool, error) {
	bottom := sentinelEnd
	if len(newest) > b.Size {
		newest, bottom = newest[:b.Size], sentinelMore
	}
	args := make([]any, 0, 4+2*len(newest))
	args = append(args, token, b.Size, b.TTL.Milliseconds(), bottom)
	for _, video := range newest {
		args = append(args, video.CreatedAt.UnixMilli(), timelineMember(video.ID))
	}
	filled, err := fillScript.Run(ctx, b.Client, []string{inboxKey(userID)}, args...).Int()
	if err != nil {
		return false, fmt.Errorf("填写收件箱失败: %w", err)
	}
	return filled == 1, nil
}

// pushScript 把一个视频放进很多个收件箱。KEYS 是收件箱，ARGV[1] 是分数，ARGV[2] 是成员，ARGV[3] 是最多放几个。
// 返回放进了几个。
var pushScript = redis.NewScript(`
local score, member, size, pushed = tonumber(ARGV[1]), ARGV[2], tonumber(ARGV[3]), 0
for i = 1, #KEYS do
  local key = KEYS[i]
  -- 第 0 名是底下的标记，第 1 名是里面最旧的视频，后面跟着各自的分数
  local low = redis.call('ZRANGE', key, 0, 1, 'WITHSCORES')
  local bottom = low[1]
  if bottom then
    -- 底下是 more：更早的在 MySQL 里。比里面最旧的还旧就不放，否则它和里面的视频之间会隔着没放进来的
    local newer = true
    if bottom == 'more' then
      local oldest = tonumber(low[4])
      newer = low[3] ~= nil and (score > oldest or (score == oldest and member > low[3]))
    end
    if newer and redis.call('ZADD', key, score, member) == 1 then
      pushed = pushed + 1
      -- 正在建的不修剪，Fill 会修剪
      local extra = redis.call('ZCARD', key) - 1 - size
      if extra > 0 and (bottom == 'more' or bottom == 'end') then
        redis.call('ZREMRANGEBYRANK', key, 1, extra)
        if bottom == 'end' then
          redis.call('ZREM', key, 'end')
          redis.call('ZADD', key, 0, 'more')
        end
      end
    end
  end
end
return pushed
`)

// Push 把一个视频放进 userIDs 的收件箱，返回放进了几个。没有收件箱的人跳过：他们下次来读的时候再建，建的时候会读到它。
// 重复推同一个视频没有影响，所以中途失败了可以从头再推。
func (b *RedisInbox) Push(ctx context.Context, userIDs []uint64, video Position) (int, error) {
	pushed := 0
	for batch := range slices.Chunk(userIDs, inboxPushBatch) {
		keys := make([]string, len(batch))
		for i, userID := range batch {
			keys[i] = inboxKey(userID)
		}
		n, err := pushScript.Run(ctx, b.Client, keys, video.CreatedAt.UnixMilli(), timelineMember(video.ID), b.Size).Int()
		if err != nil {
			return pushed, fmt.Errorf("推进收件箱失败: %w", err)
		}
		pushed += n
	}
	return pushed, nil
}

// Drop 删掉一个人的收件箱，正在建的也一起作废；下次读的时候重建。
func (b *RedisInbox) Drop(ctx context.Context, userID uint64) error {
	if err := b.Client.Del(ctx, inboxKey(userID)).Err(); err != nil {
		return fmt.Errorf("删除收件箱失败: %w", err)
	}
	return nil
}

// MarkAlive 记下 until 以前发布的视频都已经推完了，收件箱在 until + PushValid 以前可以用。
//
// 标记的过期时间要写成"到几点几分为止"，不能写成"再过几秒"。Redis 卡住的时候，命令会堆在它的缓冲区里，等它恢复了
// 才执行：写成"再过 10 秒"，卡了半分钟以后标记又会活过来 10 秒，可是这半分钟里发布的视频一个都还没推。
func (b *RedisInbox) MarkAlive(ctx context.Context, until time.Time) error {
	now := time.Now()
	if until.After(now) {
		until = now // 发心跳的机器时钟快了，不能因此多活一会儿
	}
	validUntil := until.Add(PushValid)
	if !validUntil.After(now) {
		return nil // 队列里积压的旧心跳：处理到这里还落后很多，不能说明推送跟上了
	}
	if err := b.Client.SetArgs(ctx, pushAliveKey, until.UnixMilli(), redis.SetArgs{ExpireAt: validUntil}).Err(); err != nil {
		return fmt.Errorf("记录推送进度失败: %w", err)
	}
	return nil
}
