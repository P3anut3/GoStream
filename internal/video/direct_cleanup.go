package video

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gostream/internal/objectstore"
)

// maxListedUploads 是一轮最多看多少次没有结束的分片上传。
const maxListedUploads = 10000

// UnfinishedUploads 列出和取消对象存储里没有结束的分片上传；objectstore.Store 实现它。
type UnfinishedUploads interface {
	Uploads(ctx context.Context, prefix string, limit int) ([]objectstore.Upload, error)
	AbortParts(ctx context.Context, key, uploadID string) error
}

var _ UnfinishedUploads = (*objectstore.Store)(nil)

// DirectCleanupService 取消会话已经结束、却还留在对象存储里的分片上传（用户没传完就过期了的，或者取消时存储正好连不上的）。
// 和 ChunkCleanupService 做的是同一件事，只是分片不在磁盘上。不取消的话，这些分片看不见，却一直占着地方。
type DirectCleanupService struct {
	sessions ChunkSessionReader
	objects  UnfinishedUploads
}

func NewDirectCleanupService(sessions ChunkSessionReader, objects UnfinishedUploads) *DirectCleanupService {
	return &DirectCleanupService{sessions: sessions, objects: objects}
}

// FindLeftovers 找出最多 limit 次可以取消的分片上传，只读不改。规则和 ChunkCleanupService.FindLeftovers 一样：
// 会话不存在或已经合并好才算；刚开始不久的不算，它的会话可能还没写进 Redis；查会话出错马上停下。
func (s *DirectCleanupService) FindLeftovers(ctx context.Context, now time.Time, limit int) ([]ChunkLeftover, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("处理数量必须为 1～1000")
	}
	prefix := objectKey("video", "")
	uploads, err := s.objects.Uploads(ctx, prefix, maxListedUploads)
	if err != nil {
		return nil, err
	}
	var leftovers []ChunkLeftover
	for _, upload := range uploads {
		if len(leftovers) >= limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return leftovers, err
		}
		id := strings.TrimSuffix(strings.TrimPrefix(upload.Key, prefix), ".mp4")
		// 名字不是我们起的，不碰。
		if upload.Key != sessionKey(id) || !isLowerHex32(id) || now.Sub(upload.Started) < ChunkCleanupGrace {
			continue
		}
		leftover := ChunkLeftover{ID: id, ModTime: upload.Started, ObjectUpload: upload.ID}
		session, err := s.sessions.Get(ctx, id)
		switch {
		case errors.Is(err, ErrChunkSessionNotFound):
			leftover.Reason = ChunkLeftoverGone
		case err != nil:
			return leftovers, fmt.Errorf("查询上传会话 %s 失败，这一轮不再判断其他分片上传: %w", id, err)
		case session.State == ChunkStateCompleted:
			leftover.Reason = ChunkLeftoverCompleted
		default:
			continue // 还在上传或者合并
		}
		leftovers = append(leftovers, leftover)
	}
	return leftovers, nil
}

// RunOnce 找出最多 limit 次可以取消的分片上传，逐个取消，返回成功和失败的数量。
// 一次取消不了就记下来取消别的，下一轮再试；查会话出错时，已经找到的照样取消，最后一起返回错误。
func (s *DirectCleanupService) RunOnce(ctx context.Context, now time.Time, limit int) (CleanupReport, error) {
	var report CleanupReport
	leftovers, findErr := s.FindLeftovers(ctx, now, limit)
	var failures []error
	for _, leftover := range leftovers {
		if err := ctx.Err(); err != nil {
			return report, errors.Join(append(failures, err)...)
		}
		if err := s.objects.AbortParts(ctx, sessionKey(leftover.ID), leftover.ObjectUpload); err != nil {
			report.Failed++
			failures = append(failures, fmt.Errorf("取消分片上传 %s 失败: %w", leftover.ID, err))
			continue
		}
		report.Succeeded++
	}
	return report, errors.Join(append(failures, findErr)...)
}
