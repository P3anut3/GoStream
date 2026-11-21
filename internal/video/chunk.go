package video

import (
	"errors"
	"time"
)

// 分片上传的规则都由服务端决定，客户端只能照着用。
const (
	ChunkSize               = 5 << 20        // 每片 5 MiB，只有最后一片可以更小
	MaxChunkedUploadSize    = 1 << 30        // 分片上传的文件最大 1 GiB，也就是最多 205 片
	ChunkSessionTTL         = 24 * time.Hour // 会话从创建起 24 小时后过期，上传分片不会延长
	MaxChunkSessionsPerUser = 3              // 每人同时最多 3 个没传完的上传
	maxChunkFilenameLength  = 255            // 文件名最多 255 个字符
)

// ChunkStateUploading 表示会话还在接收分片；合并用到的状态在第三步加入。
const ChunkStateUploading = "uploading"

var (
	ErrChunkSessionNotFound = errors.New("上传会话不存在或已过期")
	ErrTooManyChunkSessions = errors.New("没传完的上传太多了，请先传完或取消一个")
	ErrInvalidFilename      = errors.New("文件名必须以 .mp4 结尾，最多 255 个字符")
	ErrInvalidFileSize      = errors.New("文件大小必须在 1 字节到 1 GiB 之间")
	ErrInvalidMD5           = errors.New("md5 必须是 32 位十六进制字符串")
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
	State     string    // 会话状态，现在只有 ChunkStateUploading
	Received  []int     // 已经收到的分片序号，从小到大
}

// chunkCount 计算 size 字节的文件要分几片：除法向上取整，最后一片可以不满。
func chunkCount(size int64) int {
	return int((size + ChunkSize - 1) / ChunkSize)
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
