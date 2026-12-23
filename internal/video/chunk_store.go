package video

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisChunkStore 把分片上传的会话存在 Redis 里：所有 API 实例共用，到期自动删除。每个会话用到三个键：
//   - 会话哈希 session:{id}：用户、文件名、大小、分片规则、MD5、过期时间和状态；合并时还有令牌和锁的过期时间；
//     分片直接传给对象存储时，还有存储给的上传编号；
//   - 分片位图 session:{id}:chunks：第 i 位是 1 表示第 i 片已经收到（第二步开始写）；直接传给对象存储时没有它，收到哪些片问存储；
//   - 用户的有序集合 user:{uid}:sessions：成员是没传完的会话 ID，分数是过期时间，用来数每人有几个。
type RedisChunkStore struct {
	Client *redis.Client
}

func chunkSessionKey(id string) string { return "gostream:upload:v1:session:" + id }

func chunkBitmapKey(id string) string { return "gostream:upload:v1:session:" + id + ":chunks" }

func userChunkSessionsKey(userID uint64) string {
	return "gostream:upload:v1:user:" + strconv.FormatUint(userID, 10) + ":sessions"
}

// createChunkSessionScript 在 Redis 里一次完成"清掉过期的、数一数、没满才创建"。整段脚本原子执行，
// 中间插不进别的命令，两个同时到达的请求不会都看到"还剩一个名额"。
// KEYS[1] 是用户的有序集合，KEYS[2] 是会话哈希；ARGV[1] 是现在、ARGV[2] 是过期时间（都是 Unix 秒），
// ARGV[3] 是每人上限，ARGV[4] 是会话 ID，从 ARGV[5] 起是会话哈希的"字段, 值"。
// 传进脚本的参数都是字符串，所以上限要先 tonumber 才能和 ZCARD 的结果比较。
// 返回 1 表示创建了，0 表示已经满了。
var createChunkSessionScript = redis.NewScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[3]) then
  return 0
end
redis.call('HSET', KEYS[2], unpack(ARGV, 5))
redis.call('EXPIREAT', KEYS[2], ARGV[2])
redis.call('ZADD', KEYS[1], ARGV[2], ARGV[4])
redis.call('EXPIREAT', KEYS[1], ARGV[2])
return 1
`)

// Create 保存一个新会话；这个用户没传完的会话已经有 MaxChunkSessionsPerUser 个时返回 ErrTooManyChunkSessions。
// now 用来清掉已经过期的会话，由调用方传入，测试里可以控制时间。
// 每个会话的有效期一样长，最新的会话最晚过期，所以用户的集合跟着它过期：用户不再上传，集合也会消失。
func (s *RedisChunkStore) Create(ctx context.Context, session ChunkSession, now time.Time) error {
	expires := session.ExpiresAt.Unix()
	keys := []string{userChunkSessionsKey(session.UserID), chunkSessionKey(session.ID)}
	args := []any{
		now.Unix(), expires, MaxChunkSessionsPerUser, session.ID,
		"user", session.UserID,
		"name", session.Filename,
		"size", session.Size,
		"chunk_size", session.ChunkSize,
		"chunks", session.Chunks,
		"md5", session.MD5,
		"expires", expires,
		"state", session.State,
	}
	if session.ObjectUpload != "" {
		args = append(args, "object_upload", session.ObjectUpload)
	}
	created, err := createChunkSessionScript.Run(ctx, s.Client, keys, args...).Int()
	if err != nil {
		return fmt.Errorf("创建上传会话失败: %w", err)
	}
	if created == 0 {
		return ErrTooManyChunkSessions
	}
	return nil
}

// Get 读出会话和已经收到的分片；会话不存在或已过期时返回 ErrChunkSessionNotFound。
// 它不管会话属于谁，那是 ChunkService 的事。
func (s *RedisChunkStore) Get(ctx context.Context, id string) (ChunkSession, error) {
	values, err := s.Client.HGetAll(ctx, chunkSessionKey(id)).Result()
	if err != nil {
		return ChunkSession{}, fmt.Errorf("读取上传会话失败: %w", err)
	}
	if len(values) == 0 { // 键不存在时 HGETALL 返回空哈希，不报错
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	userID, err1 := strconv.ParseUint(values["user"], 10, 64)
	size, err2 := strconv.ParseInt(values["size"], 10, 64)
	chunkSize, err3 := strconv.ParseInt(values["chunk_size"], 10, 64)
	chunks, err4 := strconv.Atoi(values["chunks"])
	expires, err5 := strconv.ParseInt(values["expires"], 10, 64)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return ChunkSession{}, fmt.Errorf("上传会话 %s 的数据无效: %w", id, err)
	}
	bitmap, err := s.Client.Get(ctx, chunkBitmapKey(id)).Bytes()
	if err != nil && !errors.Is(err, redis.Nil) { // 位图不存在，说明一片都还没收到
		return ChunkSession{}, fmt.Errorf("读取分片进度失败: %w", err)
	}
	return ChunkSession{
		ID:        id,
		UserID:    userID,
		Filename:  values["name"],
		Size:      size,
		ChunkSize: chunkSize,
		Chunks:    chunks,
		MD5:       values["md5"],
		ExpiresAt: time.Unix(expires, 0),
		State:     values["state"],
		Received:  receivedChunks(bitmap, chunks),

		ObjectUpload: values["object_upload"],
	}, nil
}

// receivedChunks 把位图解码成已经收到的分片序号。Redis 位图在每个字节里高位在前：
// 第 0 片是第 0 个字节的最高位（0x80），第 7 片是它的最低位，第 8 片是第 1 个字节的最高位。
func receivedChunks(bitmap []byte, chunks int) []int {
	var received []int
	for i := 0; i < chunks && i/8 < len(bitmap); i++ {
		if bitmap[i/8]&(0x80>>(i%8)) != 0 {
			received = append(received, i)
		}
	}
	return received
}

// markChunkScript 在会话还在接收分片时记下一片：检查状态和设置位图在一步里完成，
// 第三步开始合并以后，晚到的分片就记不上了。KEYS[1] 是会话哈希，KEYS[2] 是位图，ARGV[1] 是分片序号。
// 位图的过期时间设成会话里记的过期时间，两者同时消失。
// 返回 1 表示记下了，0 表示会话已经不接收分片，-1 表示会话不存在。
var markChunkScript = redis.NewScript(`
local session = redis.call('HMGET', KEYS[1], 'state', 'expires')
if not session[1] then
  return -1
end
if session[1] ~= 'uploading' then
  return 0
end
redis.call('SETBIT', KEYS[2], ARGV[1], 1)
redis.call('EXPIREAT', KEYS[2], session[2])
return 1
`)

// MarkReceived 在位图里记下第 index 片已经收到；同一片记两次和记一次一样。
// 会话不存在时返回 ErrChunkSessionNotFound，不再接收分片时返回 ErrChunkSessionNotUploading。
func (s *RedisChunkStore) MarkReceived(ctx context.Context, id string, index int) error {
	keys := []string{chunkSessionKey(id), chunkBitmapKey(id)}
	result, err := markChunkScript.Run(ctx, s.Client, keys, index).Int()
	if err != nil {
		return fmt.Errorf("记录分片失败: %w", err)
	}
	return chunkScriptResult(result)
}

// deleteChunkSessionScript 删除一个还在接收分片的会话：会话哈希、位图，以及它在用户集合里占的名额。
// KEYS[1] 是会话哈希，KEYS[2] 是位图，KEYS[3] 是用户的有序集合，ARGV[1] 是会话 ID。返回值和 markChunkScript 一样。
var deleteChunkSessionScript = redis.NewScript(`
local state = redis.call('HGET', KEYS[1], 'state')
if not state then
  return -1
end
if state ~= 'uploading' then
  return 0
end
redis.call('DEL', KEYS[1], KEYS[2])
redis.call('ZREM', KEYS[3], ARGV[1])
return 1
`)

// Delete 删除会话并空出名额（取消上传）；磁盘上的分片由调用方删除。返回的错误同 MarkReceived。
func (s *RedisChunkStore) Delete(ctx context.Context, session ChunkSession) error {
	keys := []string{chunkSessionKey(session.ID), chunkBitmapKey(session.ID), userChunkSessionsKey(session.UserID)}
	result, err := deleteChunkSessionScript.Run(ctx, s.Client, keys, session.ID).Int()
	if err != nil {
		return fmt.Errorf("删除上传会话失败: %w", err)
	}
	return chunkScriptResult(result)
}

// chunkScriptResult 把两个脚本的返回值翻译成错误。
func chunkScriptResult(result int) error {
	switch result {
	case 1:
		return nil
	case 0:
		return ErrChunkSessionNotUploading
	case -1:
		return ErrChunkSessionNotFound
	default:
		return fmt.Errorf("上传会话脚本返回了意外的结果 %d", result)
	}
}

// beginMergeScript 开始合并：会话还在接收分片，或者上一次合并的锁已经过期（抢到锁的进程中途崩溃了），
// 就改成 merging，记下这次合并的令牌和锁的过期时间。检查和修改在一个脚本里完成，
// 两个同时到达的合并请求只有一个能改成功。KEYS[1] 是会话哈希；ARGV[1] 是现在、ARGV[3] 是锁的过期时间
// （都是 Unix 秒），ARGV[2] 是令牌。锁的过期时间一定有，读不出数字时按 0 算，也就是已经过期。
// 返回 1 表示由调用方合并，0 表示别人正在合并（锁还没过期），2 表示已经合并好了，-1 表示会话不存在。
var beginMergeScript = redis.NewScript(`
local session = redis.call('HMGET', KEYS[1], 'state', 'merge_until')
if not session[1] then
  return -1
end
if session[1] == 'completed' then
  return 2
end
if session[1] == 'merging' and (tonumber(session[2]) or 0) > tonumber(ARGV[1]) then
  return 0
end
redis.call('HSET', KEYS[1], 'state', 'merging', 'merge_token', ARGV[2], 'merge_until', ARGV[3])
return 1
`)

// BeginMerge 开始合并会话 id，锁到 lockUntil 为止；返回 nil 表示由调用方合并。
// 已经合并好返回 errChunkSessionCompleted, 别人正在合并返回 ErrChunkSessionMerging, 不存在返回 ErrChunkSessionNotFound。
func (s *RedisChunkStore) BeginMerge(ctx context.Context, id, token string, now, lockUntil time.Time) error {
	result, err := beginMergeScript.Run(ctx, s.Client, []string{chunkSessionKey(id)}, now.Unix(), token, lockUntil.Unix()).Int()
	if err != nil {
		return fmt.Errorf("开始合并失败: %w", err)
	}
	return mergeScriptResult(result)
}

// finishMergeScript 在令牌对得上时把会话标记成 completed，并空出它在用户集合里的名额。
// 令牌对不上，说明锁过期后被别的请求接手了，这次不算数。会话哈希和位图留到原来的过期时间：
// 再调用一次合并，直接返回同样的结果。KEYS[1] 是会话哈希，KEYS[2] 是用户的有序集合；
// ARGV[1] 是令牌，ARGV[2] 是会话 ID。返回值和 beginMergeScript 一样，0 表示令牌对不上。
var finishMergeScript = redis.NewScript(`
local session = redis.call('HMGET', KEYS[1], 'state', 'merge_token')
if not session[1] then
  return -1
end
if session[1] == 'completed' then
  return 2
end
if session[1] ~= 'merging' or session[2] ~= ARGV[1] then
  return 0
end
redis.call('HSET', KEYS[1], 'state', 'completed')
redis.call('HDEL', KEYS[1], 'merge_token', 'merge_until')
redis.call('ZREM', KEYS[2], ARGV[2])
return 1
`)

// FinishMerge 令牌对得上时把会话标记成completed，并空出名额；令牌对不上返回ErrChunkSessionMerging,已经被别人标记成completed 返回 errChunkSessionCompleted，会话不存在返回 ErrChunkSessionNotFound。
func (s *RedisChunkStore) FinishMerge(ctx context.Context, session ChunkSession, token string) error {
	keys := []string{chunkSessionKey(session.ID), userChunkSessionsKey(session.UserID)}
	result, err := finishMergeScript.Run(ctx, s.Client, keys, token, session.ID).Int()
	if err != nil {
		return fmt.Errorf("标记合并完成失败: %w", err)
	}
	return mergeScriptResult(result)
}

// releaseMergeScript 合并失败时放开锁：令牌对得上，就把会话放回 uploading；对不上（锁已经被别人接手、
// 会话已经合并好或者没了）什么也不做。KEYS[1] 是会话哈希，ARGV[1] 是令牌。返回 1 表示放回了，0 表示什么也没做。
var releaseMergeScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'merge_token') ~= ARGV[1] then
  return 0
end
redis.call('HSET', KEYS[1], 'state', 'uploading')
redis.call('HDEL', KEYS[1], 'merge_token', 'merge_until')
return 1
`)

// ReleaseMerge 放开这次合并的锁，会话回到 uploading；令牌对不上时什么也不做。
func (s *RedisChunkStore) ReleaseMerge(ctx context.Context, id, token string) error {
	if err := releaseMergeScript.Run(ctx, s.Client, []string{chunkSessionKey(id)}, token).Err(); err != nil {
		return fmt.Errorf("放开合并锁失败: %w", err)
	}
	return nil
}

// mergeScriptResult 把 beginMergeScript 和 finishMergeScript 的返回值翻译成错误
func mergeScriptResult(result int) error {
	switch result {
	case 1:
		return nil
	case 0:
		return ErrChunkSessionMerging
	case 2:
		return errChunkSessionCompleted
	case -1:
		return ErrChunkSessionNotFound
	default:
		return fmt.Errorf("合并脚本返回了意外的结果 %d", result)
	}
}
