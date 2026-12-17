package main

import (
	"context"

	"gostream/internal/feed"
	"gostream/internal/video"
)

// latestFeed 把 video 包的"作品发布了、删除了"转给 feed.Service，让首页时间线增量更新。
// video 和 feed 两个包互不 import：video 只认识自己的 LatestFeed 接口，feed 只认识 FeedItem，
// 两边的类型在这里转换。
type latestFeed struct{ service *feed.Service }

func (l latestFeed) VideoPublished(ctx context.Context, v video.Video) {
	l.service.AddLatest(ctx, feed.FeedItem{
		ID: v.ID, AuthorID: v.AuthorID, Title: v.Title,
		PlayURL: v.PlayURL, CoverURL: v.CoverURL, CreatedAt: v.CreatedAt,
	})
}

func (l latestFeed) VideoDeleted(ctx context.Context, id uint64) { l.service.RemoveLatest(ctx, id) }
