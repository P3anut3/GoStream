package video

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"gostream/internal/objectstore"
)

const (
	// partURLLifetime 是一片的上传地址多久过期：一片 5 MiB，每秒只有 6 KB 的网络也传得完。过期了页面会再要一个。
	partURLLifetime = 15 * time.Minute
	// directCleanupTimeout 是合并失败以后收尾的时限，和请求无关。
	directCleanupTimeout = 10 * time.Second
)

// ObjectParts 是直接上传要用的对象存储操作；objectstore.Store 实现它，测试里换成假的。
type ObjectParts interface {
	StartParts(ctx context.Context, key, contentType string) (uploadID string, err error)
	SignPart(ctx context.Context, key, uploadID string, number int, size int64, md5Hex string, expires time.Duration) (objectstore.SignedPart, error)
	Parts(ctx context.Context, key, uploadID string) ([]objectstore.Part, error)
	CompleteParts(ctx context.Context, key, uploadID string, parts []objectstore.Part) error
	AbortParts(ctx context.Context, key, uploadID string) error
	Size(ctx context.Context, key string) (int64, error)
	ReadStart(ctx context.Context, key string, n int64) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// DirectUploadRecorder 比 UploadRecorder 多一个撤回：先记录、再合并，合并出来的文件不合格时要撤回。
type DirectUploadRecorder interface {
	UploadRecorder
	// RemoveMergedVideo 删掉 AddMergedVideo 记下、还没有发布的记录。
	RemoveMergedVideo(ctx context.Context, userID uint64, savedName string) error
}

// 编译期检查：实现的方法签名对不上时，这里直接编译失败。
var (
	_ ObjectParts          = (*objectstore.Store)(nil)
	_ DirectUploadRecorder = (*SQLUploadRepository)(nil)
)

// DirectUploadService 也是分片上传，和 ChunkService 用同样的会话，但是视频的内容不经过 API：页面向 API 要每一片的上传地址，
// 自己把这一片传给对象存储；传齐以后 API 让存储把它们合成一个文件。
//
// 收到了哪些片，以存储为准，Redis 里不另外记：页面传完一片不用再告诉 API，也就不会出现"传上去了但是没记上"。
type DirectUploadService struct {
	store   ChunkStore
	uploads DirectUploadRecorder
	objects ObjectParts
	now     func() time.Time // 当前时间；测试里换成固定的时间
}

func NewDirectUploadService(store ChunkStore, uploads DirectUploadRecorder, objects ObjectParts) *DirectUploadService {
	return &DirectUploadService{store: store, uploads: uploads, objects: objects, now: time.Now}
}

// sessionKey 是会话 id 合并出来的对象，和普通上传的视频在一起。
func sessionKey(id string) string { return objectKey("video", mergedVideoName(id)) }

// Start 检查要上传的文件，在存储里开始一次分片上传，再为 userID 创建会话。
func (s *DirectUploadService) Start(ctx context.Context, userID uint64, filename string, size int64, digest string) (ChunkSession, error) {
	now := s.now()
	session, err := newChunkSession(userID, filename, size, digest, now)
	if err != nil {
		return ChunkSession{}, err
	}
	session.ObjectUpload, err = s.objects.StartParts(ctx, sessionKey(session.ID), "video/mp4")
	if err != nil {
		return ChunkSession{}, err
	}
	if err := s.store.Create(ctx, session, now); err != nil {
		// 名额满了，或者 Redis 出错：刚开始的这次上传没有人会用到。取消不了的话，清理命令以后会取消它。
		s.abort(ctx, session)
		return ChunkSession{}, err
	}
	return session, nil
}

// Status 返回 userID 自己的会话和存储已经收到的分片，页面刷新后靠它续传。
func (s *DirectUploadService) Status(ctx context.Context, userID uint64, id string) (ChunkSession, error) {
	session, err := ownChunkSession(ctx, s.store, userID, id)
	if err != nil {
		return ChunkSession{}, err
	}
	if session.State != ChunkStateUploading { // 传齐了才会开始合并
		session.Received = allChunks(session)
		return session, nil
	}
	parts, assembled, err := s.parts(ctx, session)
	switch {
	case err != nil:
		return ChunkSession{}, err
	case assembled:
		session.Received = allChunks(session)
	default:
		session.Received = receivedParts(session, parts)
	}
	return session, nil
}

// SignChunk 给第 index 片签一个上传地址。digest 是这一片的 MD5，写进签名里，存储收到以后会核对。
func (s *DirectUploadService) SignChunk(ctx context.Context, userID uint64, id string, index int, digest string) (objectstore.SignedPart, error) {
	session, err := ownChunkSession(ctx, s.store, userID, id)
	if err != nil {
		return objectstore.SignedPart{}, err
	}
	if session.State != ChunkStateUploading {
		return objectstore.SignedPart{}, ErrChunkSessionNotUploading
	}
	if index < 0 || index >= session.Chunks {
		return objectstore.SignedPart{}, ErrInvalidChunkIndex
	}
	if !isLowerHex32(digest) {
		return objectstore.SignedPart{}, ErrInvalidMD5
	}
	// 存储的片号从 1 开始，我们的从 0 开始。
	return s.objects.SignPart(ctx, sessionKey(id), session.ObjectUpload, index+1, chunkLength(session, index), digest, partURLLifetime)
}

// Cancel 取消 userID 自己的上传：先删 Redis 里的会话、空出名额，再让存储丢掉已经收到的分片。
func (s *DirectUploadService) Cancel(ctx context.Context, userID uint64, id string) error {
	session, err := ownChunkSession(ctx, s.store, userID, id)
	if err != nil {
		return err
	}
	if err := s.store.Delete(ctx, session); err != nil {
		return err
	}
	s.abort(ctx, session)
	return nil
}

// Complete 让存储把 userID 的分片合成一个视频，记一条 pending 的上传记录，之后照常发布。
// 已经合并好的会话直接返回同样的结果；同时到达的合并只有一个真正去做，其他返回 ErrChunkSessionMerging。
func (s *DirectUploadService) Complete(ctx context.Context, userID uint64, id string) (MergedVideo, error) {
	session, err := ownChunkSession(ctx, s.store, userID, id)
	if err != nil {
		return MergedVideo{}, err
	}
	merged := MergedVideo{Filename: session.Filename, SavedName: mergedVideoName(id), Size: session.Size}
	if session.State == ChunkStateCompleted {
		return merged, nil
	}
	parts, assembled, err := s.parts(ctx, session)
	if err != nil {
		return MergedVideo{}, err
	}
	if !assembled && len(receivedParts(session, parts)) != session.Chunks {
		return MergedVideo{}, ErrChunksMissing
	}
	token := newChunkSessionID()
	now := s.now()
	err = s.store.BeginMerge(ctx, id, token, now, now.Add(ChunkMergeLock))
	if errors.Is(err, errChunkSessionCompleted) {
		return merged, nil
	}
	if err != nil {
		return MergedVideo{}, err
	}
	// 合并不随请求取消：浏览器断开了也做完，下次调用直接拿到结果；但最多做 ChunkMergeTimeout，比锁短。
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), ChunkMergeTimeout)
	defer cancel()
	if err := s.assemble(work, session, parts, token); err != nil {
		s.giveUp(ctx, session, token, err)
		return MergedVideo{}, err
	}
	return merged, nil
}

// assemble 按顺序做四件事，中间任何一步崩了，再调用一次都能接着做完：
//  1. 先写上传记录。反过来的话，崩在合并之后、记录之前，文件就没有人认领了：清理命令是顺着记录找文件的。
//  2. 让存储合并。上一次已经合并过了的，存储会说这次上传不存在，这时看文件在不在。
//  3. 检查大小和文件头。合并以前读不到内容，只能放在后面；取的是开头 512 字节，不是整个文件。
//  4. 最后才把会话标记成 completed：会话说"合并好了"的时候，文件和记录一定都在。
//
// 每一片的内容，存储在收下的时候已经核对过 MD5 了，这里不用再读一遍。
func (s *DirectUploadService) assemble(ctx context.Context, session ChunkSession, parts []objectstore.Part, token string) error {
	key := sessionKey(session.ID)
	if err := s.uploads.AddMergedVideo(ctx, session.UserID, mergedVideoName(session.ID)); err != nil {
		return err
	}
	if len(parts) > 0 {
		if err := s.objects.CompleteParts(ctx, key, session.ObjectUpload, parts); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			return err
		}
	}
	size, err := s.objects.Size(ctx, key)
	if err != nil {
		return err
	}
	if size != session.Size {
		return fmt.Errorf("%w：合并出来是 %d 字节，应该是 %d 字节", ErrMergedFileMismatch, size, session.Size)
	}
	head, err := s.objects.ReadStart(ctx, key, 512)
	if err != nil {
		return err
	}
	if http.DetectContentType(head) != "video/mp4" {
		return ErrNotMP4
	}
	err = s.store.FinishMerge(ctx, session, token)
	if errors.Is(err, errChunkSessionCompleted) {
		return nil // 锁过期后被别人接手，而且已经合并好了：是同一个文件，结果也一样
	}
	return err
}

// giveUp 在合并失败以后收尾。合并可能是因为超时失败的，所以用一个新的时限。
func (s *DirectUploadService) giveUp(ctx context.Context, session ChunkSession, token string, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), directCleanupTimeout)
	defer cancel()
	// 放开锁：令牌对得上才放回 uploading；锁已经被别人接手时什么也不做。
	if err := s.store.ReleaseMerge(ctx, session.ID, token); err != nil {
		slog.WarnContext(ctx, "放开合并锁失败，它会自动过期", "expires_in", ChunkMergeLock.String(), "error", err)
	}
	if !errors.Is(cause, ErrMergedFileMismatch) && !errors.Is(cause, ErrNotMP4) {
		return // 存储、MySQL 或者 Redis 暂时出错：什么都不用撤，再调用一次就接着做
	}
	// 文件本身有问题，再合并一次结果也一样：文件、记录和会话都不要了。先删文件，它最不该留下。
	if err := s.objects.Delete(ctx, sessionKey(session.ID)); err != nil {
		slog.WarnContext(ctx, "删除没有通过检查的文件失败", "error", err)
		return // 留着记录：过期以后清理命令会顺着它再删一次
	}
	if err := s.uploads.RemoveMergedVideo(ctx, session.UserID, mergedVideoName(session.ID)); err != nil {
		slog.WarnContext(ctx, "删除没有通过检查的上传记录失败", "error", err)
	}
	if err := s.store.Delete(ctx, session); err != nil {
		slog.WarnContext(ctx, "删除没有通过检查的上传会话失败", "error", err)
	}
}

// parts 问存储收到了哪些片。assembled 表示已经合并成文件了：上一次合并做完了，但是还没来得及标记就崩了。
// 分片和文件都不在，说明这次上传已经没了（比如被清理掉了），会话也就没有用了。
func (s *DirectUploadService) parts(ctx context.Context, session ChunkSession) (parts []objectstore.Part, assembled bool, err error) {
	key := sessionKey(session.ID)
	parts, err = s.objects.Parts(ctx, key, session.ObjectUpload)
	if !errors.Is(err, objectstore.ErrNotFound) {
		return parts, false, err
	}
	_, err = s.objects.Size(ctx, key)
	if errors.Is(err, objectstore.ErrNotFound) {
		if err := s.store.Delete(ctx, session); err != nil {
			slog.WarnContext(ctx, "删除已经没有内容的上传会话失败", "error", err)
		}
		return nil, false, ErrChunkSessionNotFound
	}
	return nil, err == nil, err
}

// abort 让存储丢掉这次上传。失败只记日志：清理命令会找出没有会话的上传，再取消一次。
func (s *DirectUploadService) abort(ctx context.Context, session ChunkSession) {
	if err := s.objects.AbortParts(context.WithoutCancel(ctx), sessionKey(session.ID), session.ObjectUpload); err != nil {
		slog.WarnContext(ctx, "取消对象存储里的分片上传失败", "error", err)
	}
}

// receivedParts 把存储收到的片换成分片序号。长度不对的不算：正常不会有，因为长度也写在签名里。
func receivedParts(session ChunkSession, parts []objectstore.Part) []int {
	received := make([]int, 0, len(parts))
	for _, p := range parts {
		if index := p.Number - 1; index >= 0 && index < session.Chunks && p.Size == chunkLength(session, index) {
			received = append(received, index)
		}
	}
	return received
}

func allChunks(session ChunkSession) []int {
	all := make([]int, session.Chunks)
	for index := range all {
		all[index] = index
	}
	return all
}
