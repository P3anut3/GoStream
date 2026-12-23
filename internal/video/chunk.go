package video

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// 分片上传的规则都由服务端决定，客户端只能照着用。
const (
	ChunkSize               = 5 << 20         // 每片 5 MiB，只有最后一片可以更小
	MaxChunkedUploadSize    = 1 << 30         // 分片上传的文件最大 1 GiB，也就是最多 205 片
	ChunkSessionTTL         = 24 * time.Hour  // 会话从创建起 24 小时后过期，上传分片不会延长
	MaxChunkSessionsPerUser = 3               // 每人同时最多 3 个没传完的上传
	maxChunkFilenameLength  = 255             // 文件名最多 255 个字符
	ChunkMergeTimeout       = time.Minute     // 一次合并最多做 1 分钟
	ChunkMergeLock          = 2 * time.Minute // 合并锁 2 分钟后过期：抢到锁的进程中途崩溃，过了这个时间别的请求可以接手
)

// 会话的三种状态：uploading 接收分片 → merging 正在合并 → completed 合并好了。
const (
	ChunkStateUploading = "uploading"
	ChunkStateMerging   = "merging"
	ChunkStateCompleted = "completed"
)

var (
	ErrChunkSessionNotFound = errors.New("上传会话不存在或已过期")
	ErrTooManyChunkSessions = errors.New("没传完的上传太多了，请先传完或取消一个")
	ErrInvalidFilename      = errors.New("文件名必须以 .mp4 结尾，最多 255 个字符")
	ErrInvalidFileSize      = errors.New("文件大小必须在 1 字节到 1 GiB 之间")
	ErrInvalidMD5           = errors.New("md5 必须是 32 位十六进制字符串")
	// 下面四个是上传分片时的错误：第一个返回 409，其余返回 400。
	ErrChunkSessionNotUploading = errors.New("这个上传已经开始合并或已经完成，不能再改动")
	ErrInvalidChunkIndex        = errors.New("分片序号必须是这个上传范围内的整数")
	ErrInvalidChunkSize         = errors.New("分片大小不对")
	ErrChunkMD5Mismatch         = errors.New("分片内容和 X-Chunk-MD5 对不上，请重传这一片")
	// ErrOldUploadPage：分片现在由页面直接传给对象存储，还往 API 传的是没有刷新过的旧页面，返回 400。
	ErrOldUploadPage = errors.New("上传方式已经更新，请刷新页面后再上传")
	// 下面四个是合并时的错误：前两个返回 409，第三个返回 400，第四个返回 415。
	ErrChunksMissing       = errors.New("还有分片没传完，传完再合并")
	ErrChunkSessionMerging = errors.New("正在合并，请稍后再试")
	ErrMergedFileMismatch  = errors.New("合并出来的文件和创建上传时给的大小或 MD5 对不上，请重新上传")
	ErrNotMP4              = errors.New("文件内容未识别为 MP4")
	// errChunkSessionCompleted 表示会话已经合并好了。只在包里用：Complete 收到它，就返回合并的结果。
	errChunkSessionCompleted = errors.New("这个上传已经合并好了")
)

// ChunkSession 是一次分片上传的状态，保存在 Redis 里。
type ChunkSession struct {
	ID        string    // 32 个十六进制字符的随机 ID
	UserID    uint64    // 创建会话的用户，只有这个用户能查询和继续上传
	Filename  string    // 只用来显示，从来不拿它拼路径
	Size      int64     // 整个文件的字节数
	ChunkSize int64     // 创建时的分片大小：以后改了常量，已有的会话不受影响
	Chunks    int       // 一共多少片
	MD5       string    // 整个文件的 MD5（小写），合并后用来确认文件完整
	ExpiresAt time.Time // 过期时间，不会延长
	State     string    // 会话状态：uploading、merging 或 completed
	Received  []int     // 已经收到的分片序号，从小到大
	// ObjectUpload 是对象存储给这次分片上传的编号；空的表示分片传给 API、放在它的磁盘上。
	ObjectUpload string
}

// newChunkSession 检查要上传的文件，准备好它的会话。分片大小、片数和过期时间都由服务端决定。
func newChunkSession(userID uint64, filename string, size int64, digest string, now time.Time) (ChunkSession, error) {
	filename = strings.TrimSpace(filename)
	if !strings.EqualFold(filepath.Ext(filename), ".mp4") || utf8.RuneCountInString(filename) > maxChunkFilenameLength {
		return ChunkSession{}, ErrInvalidFilename
	}
	if size < 1 || size > MaxChunkedUploadSize {
		return ChunkSession{}, ErrInvalidFileSize
	}
	// spark-md5 算出来的是小写；统一成小写，合并后比较时就不用再管大小写。
	digest = strings.ToLower(digest)
	if !isLowerHex32(digest) {
		return ChunkSession{}, ErrInvalidMD5
	}
	return ChunkSession{
		ID:        newChunkSessionID(),
		UserID:    userID,
		Filename:  filename,
		Size:      size,
		ChunkSize: ChunkSize,
		Chunks:    chunkCount(size),
		MD5:       digest,
		ExpiresAt: now.Add(ChunkSessionTTL),
		State:     ChunkStateUploading,
	}, nil
}

// ownChunkSession 读出 userID 自己的会话。别人的会话和不存在的会话一样返回 ErrChunkSessionNotFound，不让人试探哪些 ID 存在。
func ownChunkSession(ctx context.Context, sessions ChunkSessionReader, userID uint64, id string) (ChunkSession, error) {
	// 先检查格式：格式不对就不用查 Redis，也拼不出别的键（比如在 ID 后面加 ":chunks"）。
	if !isLowerHex32(id) {
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	session, err := sessions.Get(ctx, id)
	if err != nil {
		return ChunkSession{}, err
	}
	if session.UserID != userID {
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	return session, nil
}

// MergedVideo 是合并好的视频，字段和普通上传返回的一样
type MergedVideo struct {
	Filename  string // 上传时的文件名，只用来显示
	SavedName string // 视频目录里的文件名
	Size      int64  // 文件字节数
}

// chunkCount 计算 size 字节的文件要分几片：除法向上取整，最后一片可以不满。
func chunkCount(size int64) int {
	return int((size + ChunkSize - 1) / ChunkSize)
}

// chunkLength 返回第 index 片应该有多少字节：除了最后一片，每片都正好是会话的分片大小，
// 最后一片是剩下的部分。用会话里记下的分片大小，不用常量。
func chunkLength(session ChunkSession, index int) int64 {
	if index == session.Chunks-1 {
		return session.Size - session.ChunkSize*int64(session.Chunks-1)
	}
	return session.ChunkSize
}

// mergedVideoName 是会话合并出来的视频文件：会话 ID 加 .mp4。会话 ID 和普通上传的随机文件名一样
// 是 32 个小写十六进制字符，所以清理命令也得认得它；同一个会话不管合并几次，都是同一个文件名。
func mergedVideoName(id string) string {
	return id + ".mp4"
}

// isLowerHex32 判断 s 是不是 32个小写十六进制字符：会话 ID 和 MD5 都是这个格式。
func isLowerHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}
