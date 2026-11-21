package video

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// ChunkStore 保存分片上传的会话；RedisChunkStore 是它的实现，测试里可以换成假的。
type ChunkStore interface {
	// Create 保存新会话；用户没传完的会话已经满了时返回 ErrTooManyChunkSessions。
	Create(ctx context.Context, session ChunkSession, now time.Time) error
	// Get 读出会话和已经收到的分片；不存在或已过期时返回 ErrChunkSessionNotFound。
	Get(ctx context.Context, id string) (ChunkSession, error)
}

// 编译期检查：RedisChunkStore 必须实现 ChunkStore，方法签名对不上时这里直接编译失败。
var _ ChunkStore = (*RedisChunkStore)(nil)

type ChunkService struct {
	store ChunkStore
	now   func() time.Time // 当前时间；测试里换成固定的时间
}

func NewChunkService(store ChunkStore) *ChunkService {
	return &ChunkService{store: store, now: time.Now}
}

// Start 检查要上传的文件，为 userID 创建上传会话。分片大小、片数和过期时间都由服务端决定。
func (s *ChunkService) Start(ctx context.Context, userID uint64, filename string, size int64, digest string) (ChunkSession, error) {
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
	now := s.now()
	session := ChunkSession{
		ID:        newChunkSessionID(),
		UserID:    userID,
		Filename:  filename,
		Size:      size,
		ChunkSize: ChunkSize,
		Chunks:    chunkCount(size),
		MD5:       digest,
		ExpiresAt: now.Add(ChunkSessionTTL),
		State:     ChunkStateUploading,
	}
	if err := s.store.Create(ctx, session, now); err != nil {
		return ChunkSession{}, err
	}
	return session, nil
}

// Status 返回 userID 自己的会话和已经收到的分片，页面刷新后靠它续传。
// 别人的会话和不存在的会话一样返回 ErrChunkSessionNotFound，不让人试探哪些 ID 存在。
func (s *ChunkService) Status(ctx context.Context, userID uint64, id string) (ChunkSession, error) {
	// 先检查格式：格式不对就不用查 Redis，也拼不出别的键（比如在 ID 后面加 ":chunks"）。
	if !isLowerHex32(id) {
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	session, err := s.store.Get(ctx, id)
	if err != nil {
		return ChunkSession{}, err
	}
	if session.UserID != userID {
		return ChunkSession{}, ErrChunkSessionNotFound
	}
	return session, nil
}

// newChunkSessionID 用 16 字节随机数生成会话 ID（32 个十六进制字符），别人猜不到。
func newChunkSessionID() string {
	b := make([]byte, 16)
	rand.Read(b) // Go 1.24 起 crypto/rand.Read 不会返回错误：拿不到系统随机数时程序直接退出
	return hex.EncodeToString(b)
}
