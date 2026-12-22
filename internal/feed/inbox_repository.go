package feed

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// 关注流收件箱要用的查询。前三个 API 读的时候用，后三个 worker 推的时候用。

// ListStillFollowed 从 videoIDs 里挑出还在、而且作者还被 viewerID 关注着的，不保证顺序。
// 收件箱里的视频后来可能删了，作者后来可能取消关注了，都在这里核对。
func (r *GORMRepository) ListStillFollowed(ctx context.Context, viewerID uint64, videoIDs []uint64) ([]FeedItem, error) {
	items := make([]FeedItem, 0, len(videoIDs))
	if len(videoIDs) == 0 {
		return items, nil
	}
	err := r.DB.WithContext(ctx).Raw(`SELECT v.id, v.author_id, v.title, v.play_url, v.cover_url, v.created_at
		FROM videos AS v JOIN follows AS f ON f.follower_id = ? AND f.followee_id = v.author_id
		WHERE v.id IN ?`, viewerID, videoIDs).Scan(&items).Error
	if err != nil {
		return nil, fmt.Errorf("查询收件箱里的视频失败: %w", err)
	}
	return items, nil
}

// CountFollowees 数 userID 关注了多少人，数到 most 个就不数了。
func (r *GORMRepository) CountFollowees(ctx context.Context, userID uint64, most int) (int, error) {
	var n int
	err := r.DB.WithContext(ctx).Raw(`SELECT COUNT(*) FROM (SELECT 1 FROM follows WHERE follower_id = ? LIMIT ?) AS f`, userID, most).Scan(&n).Error
	if err != nil {
		return 0, fmt.Errorf("查询关注的人数失败: %w", err)
	}
	return n, nil
}

// ListForInbox 查 userID 的收件箱里该有的视频：关注的作者最新的 limit 个，从新到旧。
// 粉丝太多的作者（big_authors）不算在内，他们的视频不推，读的时候另外取。
func (r *GORMRepository) ListForInbox(ctx context.Context, userID uint64, limit int) ([]Position, error) {
	newest := make([]Position, 0, limit)
	err := r.DB.WithContext(ctx).Raw(`SELECT t.id, t.created_at FROM follows AS f
		LEFT JOIN big_authors AS b ON b.author_id = f.followee_id
		`+fmt.Sprintf(newestOfEach, "")+`
		WHERE f.follower_id = ? AND b.author_id IS NULL
		ORDER BY t.created_at DESC, t.id DESC LIMIT ?`, limit, userID, limit).Scan(&newest).Error
	if err != nil {
		return nil, fmt.Errorf("查询收件箱该有的视频失败: %w", err)
	}
	return newest, nil
}

// PublishedVideo 是推送一个视频需要知道的。
type PublishedVideo struct {
	Position
	AuthorID uint64
	Big      bool // 作者的粉丝太多，不推
}

// FindPublished 查一个刚发布的视频；已经删掉了返回 ErrVideoNotFound。
func (r *GORMRepository) FindPublished(ctx context.Context, videoID uint64) (PublishedVideo, error) {
	video := PublishedVideo{Position: Position{ID: videoID}}
	err := r.DB.WithContext(ctx).Raw(`SELECT v.author_id, v.created_at, b.author_id IS NOT NULL
		FROM videos AS v LEFT JOIN big_authors AS b ON b.author_id = v.author_id WHERE v.id = ?`, videoID).
		Row().Scan(&video.AuthorID, &video.CreatedAt, &video.Big)
	if errors.Is(err, sql.ErrNoRows) {
		return PublishedVideo{}, ErrVideoNotFound
	}
	if err != nil {
		return PublishedVideo{}, fmt.Errorf("查询刚发布的视频失败: %w", err)
	}
	return video, nil
}

// ListFans 查 authorID 的粉丝，最多 limit 个。
func (r *GORMRepository) ListFans(ctx context.Context, authorID uint64, limit int) ([]uint64, error) {
	var fans []uint64
	err := r.DB.WithContext(ctx).Raw(`SELECT follower_id FROM follows WHERE followee_id = ? LIMIT ?`, authorID, limit).Scan(&fans).Error
	if err != nil {
		return nil, fmt.Errorf("查询粉丝失败: %w", err)
	}
	return fans, nil
}

// MarkBigAuthor 记下 authorID 的粉丝太多，以后不推；已经记过也没关系。
func (r *GORMRepository) MarkBigAuthor(ctx context.Context, authorID uint64) error {
	err := r.DB.WithContext(ctx).Exec(`INSERT INTO big_authors (author_id) VALUES (?) ON DUPLICATE KEY UPDATE author_id = author_id`, authorID).Error
	if err != nil {
		return fmt.Errorf("记录粉丝太多的作者失败: %w", err)
	}
	return nil
}
