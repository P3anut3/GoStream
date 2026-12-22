package video

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gostream/internal/outbox"
)

// ErrInvalidLikeEvent 表示点赞事件的内容解析不了，或者没有视频 ID：重试多少次都没用。
var ErrInvalidLikeEvent = errors.New("点赞事件无效")

// LikedVideoID 从点赞事件里取出视频 ID。like.created 和 like.changed 里都有 video_id，计数只需要它。
func LikedVideoID(e outbox.Event) (uint64, error) {
	var payload struct {
		VideoID uint64 `json:"video_id"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return 0, fmt.Errorf("%w: 事件 %d 的内容无法解析: %v", ErrInvalidLikeEvent, e.ID, err)
	}
	if payload.VideoID == 0 {
		return 0, fmt.Errorf("%w: 事件 %d 缺少 video_id", ErrInvalidLikeEvent, e.ID)
	}
	return payload.VideoID, nil
}

// LikeCounts 维护 video_stats 里的点赞数。只有 worker 写这张表，API 只读。
type LikeCounts struct{ DB *gorm.DB }

// likeCount 是 video_stats 里的一行。
type likeCount struct {
	VideoID   uint64
	LikeCount uint64
}

// Recount 把这些视频的赞重新数一遍，写进计数表。
// 写的是数出来的结果，不是加几减几，所以同一个事件重复处理几遍，结果都一样。
// 事务用“读已提交”：默认的“可重复读”在第 1 步查 videos 时会加间隙锁，数到已经删除的视频时，
// 别人发布新视频要等这个事务结束。
func (c *LikeCounts) Recount(ctx context.Context, videoIDs []uint64) error {
	if len(videoIDs) == 0 {
		return nil
	}
	return c.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 1、先锁住计数表里的这些行：还没有的补一行 0，已经有的保持原样；视频已经删除的不补。
		// 两个 worker 同时数同一个视频时，后来的在这里等前一个写完再数，就不会拿旧的数盖掉新的。
		// 按 ID 的顺序锁，两边的顺序一样，不会互相等成死锁。
		if err := tx.Exec(`INSERT INTO video_stats (video_id, like_count)
			SELECT id, 0 FROM videos WHERE id IN ? ORDER BY id
			ON DUPLICATE KEY UPDATE like_count = video_stats.like_count`, videoIDs).Error; err != nil {
			return fmt.Errorf("锁住点赞数失败: %w", err)
		}
		// 2、再数。普通的 SELECT 不加锁，不会和正在点赞的人互相等。
		var counts []likeCount
		if err := tx.Raw(`SELECT s.video_id,
			(SELECT COUNT(*) FROM video_likes l WHERE l.video_id = s.video_id AND l.liked = 1) AS like_count
			FROM video_stats s WHERE s.video_id IN ? ORDER BY s.video_id`, videoIDs).Scan(&counts).Error; err != nil {
			return fmt.Errorf("重新数点赞失败: %w", err)
		}
		if len(counts) == 0 {
			return nil // 这些视频都已经删除了
		}
		// 3、写回去：INSERT … ON DUPLICATE KEY UPDATE like_count = VALUES(like_count)，一条语句写完。
		if err := tx.Table("video_stats").Clauses(clause.OnConflict{
			DoUpdates: clause.AssignmentColumns([]string{"like_count"}),
		}).Create(&counts).Error; err != nil {
			return fmt.Errorf("写入点赞数失败: %w", err)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// reconcileBatch 是对账时一个事务最多重数多少个视频，免得一次锁住太多行。
const reconcileBatch = 500

// Reconcile 对账：找出点赞数和点赞记录对不上的视频，重新数一遍，返回对不上的有几个。
// 事件漏了、有人直接改了数据库，都靠它改回来。有人正在点赞时，刚写进去、还没轮到数的也算在里面，这很正常。
func (c *LikeCounts) Reconcile(ctx context.Context) (int, error) {
	var wrong []uint64
	if err := c.DB.WithContext(ctx).Raw(`SELECT v.id FROM videos v
		LEFT JOIN video_stats s ON s.video_id = v.id
		LEFT JOIN (SELECT video_id, COUNT(*) AS n FROM video_likes WHERE liked = 1 GROUP BY video_id) l ON l.video_id = v.id
		WHERE COALESCE(s.like_count, 0) <> COALESCE(l.n, 0) ORDER BY v.id`).Scan(&wrong).Error; err != nil {
		return 0, fmt.Errorf("核对点赞数失败: %w", err)
	}
	for batch := range slices.Chunk(wrong, reconcileBatch) {
		if err := c.Recount(ctx, batch); err != nil {
			return 0, err
		}
	}
	return len(wrong), nil
}
