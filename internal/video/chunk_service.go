package video

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	// BeginMerge 开始合并：会话还在接收分片、或者上一次合并的锁已经过期时，改成 merging，记下令牌，锁到 lockUntil。
	// 已经合并好返回 errChunkSessionCompleted，别人正在合并返回 ErrChunkSessionMerging，不存在返回 ErrChunkSessionNotFound。
	BeginMerge(ctx context.Context, id, token string, now, lockUntil time.Time) error
	// FinishMerge 令牌对得上时把会话标记成 completed，并空出名额；令牌对不上返回 ErrChunkSessionMerging，
	// 已经被别人标记成 completed 返回 errChunkSessionCompleted。
	FinishMerge(ctx context.Context, session ChunkSession, token string) error
	// ReleaseMerge 合并失败时把会话放回 uploading；令牌对不上时什么也不做。
	ReleaseMerge(ctx context.Context, id, token string) error
}

// UploadRecorder 记下合并好的视频文件，发布时靠这条记录确认文件属于谁；SQLUploadRepository 实现它。
type UploadRecorder interface {
	// AddMergedVideo 给 userID 记一条 pending 的视频上传记录；这条记录已经有了也算成功。
	AddMergedVideo(ctx context.Context, userID uint64, savedName string) error
}

// 编译期检查：两个实现的方法签名对不上时，这里直接编译失败。
var (
	_ ChunkStore     = (*RedisChunkStore)(nil)
	_ UploadRecorder = (*SQLUploadRepository)(nil)
)

type ChunkService struct {
	store    ChunkStore
	uploads  UploadRecorder
	dir      string           // 分片目录：每个会话在里面有一个用会话 ID 命名的子目录
	videoDir string           // 视频目录：合并好的文件放在这里，和普通上传的视频一起
	now      func() time.Time // 当前时间；测试里换成固定的时间
}

func NewChunkService(store ChunkStore, uploads UploadRecorder, dir, videoDir string) *ChunkService {
	return &ChunkService{store: store, uploads: uploads, dir: dir, videoDir: videoDir, now: time.Now}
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
		slog.WarnContext(ctx, "删除分片目录失败", "error", err)
	}
	return nil
}

// Complete 把 userID 的分片按顺序合并成一个视频，放进视频目录，写一条 pending 的上传记录，之后照常发布。
// 已经合并好的会话直接返回同样的结果；同时到达的合并只有一个真正去做，其他返回 ErrChunkSessionMerging
func (s *ChunkService) Complete(ctx context.Context, userID uint64, id string) (MergedVideo, error) {
	session, err := s.Status(ctx, userID, id)
	if err != nil {
		return MergedVideo{}, err
	}
	merged := MergedVideo{Filename: session.Filename, SavedName: mergedVideoName(id), Size: session.Size}
	if session.State == ChunkStateCompleted {
		return merged, nil //合并过了：再调一次，返回同样的结果
	}
	// 位图只会从 0 变成 1，这里看到都收到了，抢锁的时候也一定都还在，所以这个检查不用放进脚本。
	if len(session.Received) != session.Chunks {
		return MergedVideo{}, ErrChunksMissing
	}
	token := newChunkSessionID() // 这次合并的令牌，也是 16字节随机数：之后放开锁、标记完成，都要对得上
	now := s.now()
	err = s.store.BeginMerge(ctx, id, token, now, now.Add(ChunkMergeLock))
	if errors.Is(err, errChunkSessionCompleted) {
		return merged, nil // 刚刚被另一个请求合并好了。
	}
	if err != nil {
		return MergedVideo{}, err
	}
	// 合并不随请求取消：浏览器断开了也做完，下次调用直接拿到结果；但最多做 ChunkMergeTimeout， 比锁短
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ChunkMergeTimeout)
	defer cancel()
	if err := s.merge(ctx, session, token, merged.SavedName); err != nil {
		// 合并超时的话 ctx 已经结束，收尾用一个不会结束的上下文(Redis 客户端自己有超时)。
		cleanup := context.WithoutCancel(ctx)
		// 放开锁：令牌对得上才放回 uploading；锁已经被别人接手时什么也不做
		if releaseErr := s.store.ReleaseMerge(cleanup, id, token); releaseErr != nil {
			slog.WarnContext(cleanup, "放开合并锁失败，它会自动过期", "expires_in", ChunkMergeLock.String(), "error", releaseErr)
		}
		if errors.Is(err, ErrMergedFileMismatch) || errors.Is(err, ErrNotMP4) {
			//文件本身有问题，再合并一次结果也一样：像取消一样删掉会话和分片，空出名额
			if cancelErr := s.Cancel(cleanup, userID, id); cancelErr != nil {
				slog.WarnContext(cleanup, "删除没有通过校验的上传失败", "error", cancelErr)
			}
		}
		return MergedVideo{}, err
	}
	// 分片已经用不着了，删不掉只记录日志，留给第四步的清理。
	if err := os.RemoveAll(s.sessionDir(id)); err != nil {
		slog.WarnContext(ctx, "删除分片目录失败", "error", err)
	}
	return merged, nil
}

// merge 合并、校验，再按顺序写下结果：先写上传记录，再把文件改名放进视频目录，最后把会话标记成 completed。
//   - 先记录、后放文件：崩在改名之前，记录在、文件不在，清理命令会删掉这条记录；
//     反过来文件在、记录不在，清理命令是顺着记录找文件的，这个文件就没人删得掉了。
//   - 最后才标记：会话说"合并好了"的时候，文件和记录一定都在。
//
// 文件名由会话 ID 决定，所以合并做第二遍（锁过期后被接手）写的还是同一个文件、同一条记录。
func (s *ChunkService) merge(ctx context.Context, session ChunkSession, token string, savedName string) error {
	tmp, err := mergeChunks(ctx, s.sessionDir(session.ID), session)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) //改名成功以后原来位置已经没有文件，这里什么也不做
	if err := s.uploads.AddMergedVideo(ctx, session.UserID, savedName); err != nil {
		return err
	}
	if err := os.MkdirAll(s.videoDir, 0o755); err != nil {
		return fmt.Errorf("创建视频目录失败：%w", err)
	}
	// 临时文件在 分片目录里: 改名要求分片目录和视频目录在同一个文件系统上
	if err := os.Rename(tmp, filepath.Join(s.videoDir, savedName)); err != nil {
		return fmt.Errorf("把合并好的文件放进视频目录失败:%w", err)
	}
	err = s.store.FinishMerge(ctx, session, token)
	if errors.Is(err, errChunkSessionCompleted) {
		return nil // 锁过期后被别人接手，而且已经合并好了：文件名一样，结果也一样
	}
	return err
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
