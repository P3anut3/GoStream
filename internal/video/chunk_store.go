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
//   - 会话哈希 session:{id}：用户、文件名、大小、分片规则、MD5、过期时间和状态；
//   - 分片位图 session:{id}:chunks：第 i 位是 1 表示第 i 片已经收到（第二步开始写）；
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
	created, err := createChunkSessionScript.Run(ctx, s.Client, keys,
		now.Unix(), expires, MaxChunkSessionsPerUser, session.ID,
		"user", session.UserID,
		"name", session.Filename,
		"size", session.Size,
		"chunk_size", session.ChunkSize,
		"chunks", session.Chunks,
		"md5", session.MD5,
		"expires", expires,
		"state", session.State,
	).Int()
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
