package video

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log"
	"os"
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
	// MarkReceived 记下第 index 片已经收到；会话不存在时返回 ErrChunkSessionNotFound，
	// 不再接收分片时返回 ErrChunkSessionNotUploading。
	MarkReceived(ctx context.Context, id string, index int) error
	// Delete 删除会话并空出名额；返回的错误同 MarkReceived。
	Delete(ctx context.Context, session ChunkSession) error
}

// 编译期检查：RedisChunkStore 必须实现 ChunkStore，方法签名对不上时这里直接编译失败。
var _ ChunkStore = (*RedisChunkStore)(nil)

type ChunkService struct {
	store ChunkStore
	dir   string           // 分片目录：每个会话在里面有一个用会话 ID 命名的子目录
	now   func() time.Time // 当前时间；测试里换成固定的时间
}

func NewChunkService(store ChunkStore, dir string) *ChunkService {
	return &ChunkService{store: store, dir: dir, now: time.Now}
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

// UploadChunk 保存 userID 上传的第 index 片：先写文件，写好了再在位图里记下。
// digest 是这一片的 MD5，body 是这一片的内容；同一片可以重传，结果一样。
func (s *ChunkService) UploadChunk(ctx context.Context, userID uint64, id string, index int, digest string, body io.Reader) error {
	// 不存在、过期、别人的、ID 格式不对：都是 ErrChunkSessionNotFound。
	session, err := s.Status(ctx, userID, id)
	if err != nil {
		return err
	}
	if session.State != ChunkStateUploading {
		return ErrChunkSessionNotUploading
	}
	if index < 0 || index >= session.Chunks {
		return ErrInvalidChunkIndex
	}
	digest = strings.ToLower(digest)
	if !isLowerHex32(digest) {
		return ErrInvalidMD5
	}
	// 先写文件，再记位图：位图里是 1，就一定有完整的文件。
	if err := saveChunk(s.sessionDir(id), index, chunkLength(session, index), digest, body); err != nil {
		return err
	}
	return s.store.MarkReceived(ctx, id, index)
}

// Cancel 取消 userID 自己的上传：先删 Redis 里的会话、空出名额，再删磁盘上的分片。
func (s *ChunkService) Cancel(ctx context.Context, userID uint64, id string) error {
	session, err := s.Status(ctx, userID, id)
	if err != nil {
		return err
	}
	if err := s.store.Delete(ctx, session); err != nil {
		return err
	}
	// 会话删掉了，名额也空出来了，取消已经生效；目录删不掉只记日志，留给第四步的清理。
	if err := os.RemoveAll(s.sessionDir(id)); err != nil {
		log.Printf("删除分片目录失败: %v", err)
	}
	return nil
}

// sessionDir 是会话 id 的分片目录。调用前 id 必须已经检查过格式：
// 空的 id 会让它变成整个分片目录，RemoveAll 就会删掉所有人的分片。
func (s *ChunkService) sessionDir(id string) string {
	return filepath.Join(s.dir, id)
}

// newChunkSessionID 用 16 字节随机数生成会话 ID（32 个十六进制字符），别人猜不到。
func newChunkSessionID() string {
	b := make([]byte, 16)
	rand.Read(b) // Go 1.24 起 crypto/rand.Read 不会返回错误：拿不到系统随机数时程序直接退出
	return hex.EncodeToString(b)
}
