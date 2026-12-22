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
	items := make([]FeedItem, 0)
	query := r.DB.WithContext(ctx).Table("videos AS v").
		Select("v.id,v.author_id,v.title,v.play_url,v.cover_url,v.created_at").
		Joins("JOIN follows AS f ON f.followee_id = v.author_id").
		Where("f.follower_id = ?", viewerID).
		Order("v.created_at desc").
		Order("v.id desc").
		Limit(limit)

	if position != nil {
		// 外层括号不能省：AND 比 OR 优先，漏掉括号会让 OR 后半段绕过上面的关注者条件。
		query = query.Where("((v.created_at < ?) OR (v.created_at = ? AND v.id < ?))", position.CreatedAt, position.CreatedAt, position.ID)
	}

	if err := query.Find(&items).Error; err != nil {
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
