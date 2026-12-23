package video

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ChunkCleanupGrace 是分片目录的宽限期：最近这么久里有改动的目录，这一轮先不动。
// 每传一片、每次开始合并，都会在目录里新建临时文件，目录的修改时间跟着更新；
// 10 分钟比合并最长的 1 分钟、合并锁的 2 分钟都长得多。
const ChunkCleanupGrace = 10 * time.Minute

// 分片目录可以删掉的两种原因。
const (
	ChunkLeftoverGone      = "过期或已取消" // Redis 里已经没有这个会话
	ChunkLeftoverCompleted = "已经合并好"  // 会话还在，但是分片已经用不着了
)

// ChunkSessionReader 读出上传会话。清理只需要这一种方法，RedisChunkStore 已经实现了它。
type ChunkSessionReader interface {
	// Get 读出会话；不存在或已过期时返回 ErrChunkSessionNotFound。
	Get(ctx context.Context, id string) (ChunkSession, error)
}

// 编译期检查：RedisChunkStore 的 Get 和接口对不上时，这里直接编译失败。
var _ ChunkSessionReader = (*RedisChunkStore)(nil)

// ChunkLeftover 是一个可以删掉的分片目录（或者对象存储里的一次分片上传）：它的会话已经结束，API 不会再读里面的分片。
type ChunkLeftover struct {
	ID      string    // 会话 ID，也是目录名
	Reason  string    // ChunkLeftoverGone 或 ChunkLeftoverCompleted
	ModTime time.Time // 目录最后一次改动的时间；在对象存储里时是开始上传的时间
	// ObjectUpload 是对象存储给这次分片上传的编号；分片在磁盘上时是空的。
	ObjectUpload string
}

// ChunkCleanupService 删除会话已经结束、却还留在磁盘上的分片目录 (取消、过期或合并后还没删掉的目录)
type ChunkCleanupService struct {
	sessions  ChunkSessionReader
	dir       string                  // 分片目录：每个会话在里面有一个用会话 ID 命名的子目录
	removeAll func(path string) error // 删除一个目录；测试里会换成失败的
}

func NewChunkCleanupService(sessions ChunkSessionReader, dir string) *ChunkCleanupService {
	return &ChunkCleanupService{sessions: sessions, dir: dir, removeAll: os.RemoveAll}
}

// FindLeftovers 按目录名的顺序找出最多 limit 个可以删掉的分片目录，只读不删，预览和 RunOnce 都用它。
// 判断和 API 一样以 Redis 为准：会话不存在或已经合并好才算，还在上传或合并的不动。
// 查会话出错马上停下，返回已经找到的和这个错误：不知道状态的目录，一个都不能算进去
func (s *ChunkCleanupService) FindLeftovers(ctx context.Context, now time.Time, limit int) ([]ChunkLeftover, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("处理数量必须为 1～1000")
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // 还没有人用过分片上传，目录还没建
	}
	if err != nil {
		return nil, fmt.Errorf("读取分片目录失败: %w", err)
	}
	var leftovers []ChunkLeftover
	for _, entry := range entries {
		if len(leftovers) >= limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return leftovers, err
		}
		id := entry.Name()
		// 名字不是会话 ID 的不是我们建的，不碰；这也保证拼出来的路径一定在分片目录里面。
		if !isLowerHex32(id) {
			continue
		}
		// Lstat 看的是这一项自己：不跟着符号链接走，修改时间也是自己的。
		info, err := os.Lstat(filepath.Join(s.dir, id))
		if errors.Is(err, os.ErrNotExist) {
			continue // 刚被 API 删掉了
		}
		if err != nil {
			return leftovers, fmt.Errorf("读取分片目录 %s 失败: %w", id, err)
		}
		if !info.IsDir() {
			continue // 文件和符号链接都不是会话目录
		}
		if now.Sub(info.ModTime()) < ChunkCleanupGrace {
			continue // 最近还有改动，可能有请求正在写
		}
		session, err := s.sessions.Get(ctx, id)
		switch {
		case errors.Is(err, ErrChunkSessionNotFound):
			leftovers = append(leftovers, ChunkLeftover{ID: id, Reason: ChunkLeftoverGone, ModTime: info.ModTime()})
		case err != nil:
			return leftovers, fmt.Errorf("查询上传会话 %s 失败，这一轮不再判断其他分片目录: %w", id, err)
		case session.State == ChunkStateCompleted:
			leftovers = append(leftovers, ChunkLeftover{ID: id, Reason: ChunkLeftoverCompleted, ModTime: info.ModTime()})
		}
		// 其他状态（uploading、merging）：会话还活着，分片还要用，不动
	}
	return leftovers, nil
}

// RunOnce 找出最多 limit 个可以删掉的分片目录，逐个删除，返回删除成功和失败的数量。
// 会话结束以后不会再变回活着，所以找到就可以删掉，不用像上传记录那样加锁再查一遍
// 一个目录删不掉就记下来删别的，下一轮再试；查会话出错时，已经找到的照样删，最后一起返回错误。
func (s *ChunkCleanupService) RunOnce(ctx context.Context, now time.Time, limit int) (CleanupReport, error) {
	var report CleanupReport
	leftovers, findErr := s.FindLeftovers(ctx, now, limit)
	var failures []error
	for _, leftover := range leftovers {
		if err := ctx.Err(); err != nil {
			return report, errors.Join(append(failures, err)...) // 超时或 Ctrl+C：剩下的不删了
		}
		if err := s.removeAll(filepath.Join(s.dir, leftover.ID)); err != nil {
			report.Failed++
			failures = append(failures, fmt.Errorf("删除分片目录 %s 失败: %w", leftover.ID, err))
			continue
		}
		report.Succeeded++
	}
	return report, errors.Join(append(failures, findErr)...)
}
