package follow

import (
	"context"
	"errors"
)

// Repository 是 Service 需要的数据访问能力；GORMRepository 是它的 MySQL 实现。
type Repository interface {
	Follow(ctx context.Context, followerID, followeeID uint64) error
	Unfollow(ctx context.Context, followerID, followeeID uint64) error
	IsFollowing(ctx context.Context, followerID, followeeID uint64) (bool, error)
}

// 编译期检查：GORMRepository 必须实现 Repository，方法签名对不上时这里直接编译失败。
var _ Repository = (*GORMRepository)(nil)

// FollowingFeed 让关注流跟上关注关系；feed.Inboxes 实现了它，由 main.go 装配进来。
// 接口定义在使用它的 follow 包里，follow 包就不需要 import feed 包。
type FollowingFeed interface {
	// Followed 在关注成功以后调用。取消关注不用告诉它：关注流每次读都会核对还关不关注。
	Followed(ctx context.Context, followerID uint64)
}

type Service struct {
	repository Repository
	feed       FollowingFeed // 可以为 nil
}

func NewService(repository Repository, feed FollowingFeed) *Service {
	return &Service{repository: repository, feed: feed}
}

// Follow 拒绝关注自己，重复关注视为成功，保证 PUT 可以安全重试
func (s *Service) Follow(ctx context.Context, followerID, followeeID uint64) error {
	if followerID == followeeID {
		return ErrCannotFollowSelf
	}
	err := s.repository.Follow(ctx, followerID, followeeID)
	// 业务规则：已经关注也算成功
	if errors.Is(err, ErrAlreadyFollowing) {
		return nil
	}
	if err == nil && s.feed != nil {
		s.feed.Followed(ctx, followerID)
	}
	return err
}

// Unfollow 本来没关注，目标不存在都算成功，结果都是"不再关注"。
func (s *Service) Unfollow(ctx context.Context, followerID, followeeID uint64) error {
	return s.repository.Unfollow(ctx, followerID, followeeID)
}

// IsFollowing 目标用户不存在时返回 ErrUserNotFound
func (s *Service) IsFollowing(ctx context.Context, followerID, followeeID uint64) (bool, error) {
	return s.repository.IsFollowing(ctx, followerID, followeeID)
}
