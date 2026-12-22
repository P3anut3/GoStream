package feed

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

type GORMRepository struct {
	DB *gorm.DB
}

func (r *GORMRepository) ListLatest(ctx context.Context, position *Position, limit int) ([]FeedItem, error) {
	items := make([]FeedItem, 0)
	query := r.DB.WithContext(ctx).Table("videos").
		Select("id,author_id,title,play_url,cover_url,created_at").
		Order("created_at desc").
		Order("id desc").
		Limit(limit)

	if position != nil {
		query = query.Where("(created_at <?) OR (created_at = ? AND id < ?)", position.CreatedAt, position.CreatedAt, position.ID)
	}

	if err := query.Find(&items).Error; err != nil {
		return nil, fmt.Errorf("查询最新视频失败: %w", err)
	}
	return items, nil
}

// ListFollowing 只取 viewerID 关注的作者的作品，排序和续读条件与最新流相同。
func (r *GORMRepository) ListFollowing(ctx context.Context, viewerID uint64, position *Position, limit int) ([]FeedItem, error) {
	return r.listFollowed(ctx, "", viewerID, position, limit)
}

// ListFollowingBig 和 ListFollowing 一样，但是只看粉丝太多的作者（big_authors）。
func (r *GORMRepository) ListFollowingBig(ctx context.Context, viewerID uint64, position *Position, limit int) ([]FeedItem, error) {
	return r.listFollowed(ctx, "JOIN big_authors AS b ON b.author_id = f.followee_id", viewerID, position, limit)
}

// newestOfEach 接在"关注的每一个作者"后面，取这个作者最新的几个视频，参数是个数；%s 处可以加续读条件。
//
// ORDER BY 要把 author_id 也写上。它在这里是固定的，写不写结果都一样；但是不写，MySQL 就认不出这是索引
// (author_id, created_at) 的倒序，又会把这个作者的视频全部读出来排序。
// 用 EXPLAIN ANALYZE 看，读 videos 的那一行带 (reverse) 才是倒着读索引。
const newestOfEach = `JOIN LATERAL (
			SELECT id, created_at FROM videos WHERE author_id = f.followee_id%s
			ORDER BY author_id DESC, created_at DESC, id DESC LIMIT ?
		) AS t`

// listFollowed 先从关注的每个作者那里取最新的 limit 个，再合在一起取前 limit 个：就算这一页全是同一个作者的，
// 也够用。关注 200 人、每人 200 个视频时，读 2200 条索引就行；把这些作者的视频都读出来排序，要读 40000 行。
// authors 可以再连一张表，只留下一部分作者。
func (r *GORMRepository) listFollowed(ctx context.Context, authors string, viewerID uint64, position *Position, limit int) ([]FeedItem, error) {
	after, args := "", make([]any, 0, 6)
	if position != nil {
		// 外层括号不能省：AND 比 OR 优先，漏掉括号会让 OR 后半段绕过前面的作者条件。
		after = " AND (created_at < ? OR (created_at = ? AND id < ?))"
		args = append(args, position.CreatedAt, position.CreatedAt, position.ID)
	}
	args = append(args, limit, viewerID, limit)
	items := make([]FeedItem, 0)
	err := r.DB.WithContext(ctx).Raw(`SELECT v.id, v.author_id, v.title, v.play_url, v.cover_url, v.created_at
		FROM (
			SELECT t.id FROM follows AS f `+authors+`
			`+fmt.Sprintf(newestOfEach, after)+`
			WHERE f.follower_id = ?
			ORDER BY t.created_at DESC, t.id DESC LIMIT ?
		) AS page
		JOIN videos AS v ON v.id = page.id
		ORDER BY v.created_at DESC, v.id DESC`, args...).Scan(&items).Error
	if err != nil {
		return nil, fmt.Errorf("查询关注流失败: %w", err)
	}
	return items, nil
}

// LoadMetadata 用两次批量查询补全整批作品，避免逐条查询产生 N+1。
func (r *GORMRepository) LoadMetadata(ctx context.Context, videoIDs, authorIDs []uint64, viewerID uint64) (Metadata, error) {
	result := Metadata{Authors: make(map[uint64]string), Likes: make(map[uint64]LikeSummary)}
	if len(videoIDs) == 0 {
		return result, nil
	}
	var authors []struct {
		ID       uint64
		Username string
	}
	if len(authorIDs) > 0 {
		if err := r.DB.WithContext(ctx).Table("users").Select("id,username").Where("id IN ?", authorIDs).Find(&authors).Error; err != nil {
			return Metadata{}, fmt.Errorf("批量查询作者失败: %w", err)
		}
	}
	for _, author := range authors {
		result.Authors[author.ID] = author.Username
	}
	// 点赞数读 video_stats 里 worker 数好的，不再现数，所以热门视频和普通视频一样快。
	// 从 videos 开始连，不从 video_stats 开始：视频的第一个赞还没数进去时，也要看得到“我点过”。
	var summaries []LikeSummary
	err := r.DB.WithContext(ctx).Raw(`SELECT v.id AS video_id, COALESCE(s.like_count, 0) AS like_count,
		l.user_id IS NOT NULL AS liked
		FROM videos v
		LEFT JOIN video_stats s ON s.video_id = v.id
		LEFT JOIN video_likes l ON l.user_id = ? AND l.video_id = v.id AND l.liked = 1
		WHERE v.id IN ?`, viewerID, videoIDs).Scan(&summaries).Error
	if err != nil {
		return Metadata{}, fmt.Errorf("批量查询点赞失败: %w", err)
	}
	for _, summary := range summaries {
		result.Likes[summary.VideoID] = summary
	}
	return result, nil
}
