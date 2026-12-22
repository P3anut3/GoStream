package follow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

// fakeRepository keeps Service tests away from the database; an unset method fails if called.
type fakeRepository struct {
	follow      func(context.Context, uint64, uint64) error
	unfollow    func(context.Context, uint64, uint64) error
	isFollowing func(context.Context, uint64, uint64) (bool, error)
}

func (f fakeRepository) Follow(ctx context.Context, followerID, followeeID uint64) error {
	if f.follow == nil {
		return errors.New("unexpected Follow")
	}
	return f.follow(ctx, followerID, followeeID)
}

func (f fakeRepository) Unfollow(ctx context.Context, followerID, followeeID uint64) error {
	if f.unfollow == nil {
		return errors.New("unexpected Unfollow")
	}
	return f.unfollow(ctx, followerID, followeeID)
}

func (f fakeRepository) IsFollowing(ctx context.Context, followerID, followeeID uint64) (bool, error) {
	if f.isFollowing == nil {
		return false, errors.New("unexpected IsFollowing")
	}
	return f.isFollowing(ctx, followerID, followeeID)
}

// fakeFeed records whose following feed was told about a new follow.
type fakeFeed struct{ followed []uint64 }

func (f *fakeFeed) Followed(_ context.Context, followerID uint64) {
	f.followed = append(f.followed, followerID)
}

// TestServiceFollow: only a follow that was just stored changes what the follower's feed must show, so only
// that one is told to the feed.
func TestServiceFollow(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name                       string
		repositoryError, wantError error
		wantTold                   []uint64
	}{
		{name: "first_follow", wantTold: []uint64{12}},
		{name: "duplicate_is_success", repositoryError: ErrAlreadyFollowing},
		{name: "wrapped_duplicate_is_success", repositoryError: fmt.Errorf("repository: %w", ErrAlreadyFollowing)},
		{name: "missing_target_preserved", repositoryError: ErrUserNotFound, wantError: ErrUserNotFound},
		{name: "database_error_preserved", repositoryError: failure, wantError: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls, feed := 0, &fakeFeed{}
			service := NewService(fakeRepository{follow: func(got context.Context, followerID, followeeID uint64) error {
				calls++
				if got != ctx || followerID != 12 || followeeID != 34 {
					t.Error("context and IDs must reach the repository unchanged")
				}
				if len(feed.followed) != 0 {
					t.Error("the feed must hear about the follow after it is stored, not before")
				}
				return tc.repositoryError
			}}, feed)
			if err := service.Follow(ctx, 12, 34); !errors.Is(err, tc.wantError) {
				t.Fatalf("expected %v, got %v", tc.wantError, err)
			}
			if calls != 1 {
				t.Errorf("expected one repository call, got %d", calls)
			}
			if !slices.Equal(feed.followed, tc.wantTold) {
				t.Errorf("the feed was told about %v, want %v", feed.followed, tc.wantTold)
			}
		})
	}
}

// TestServiceFollowWithoutAFeed: without Redis there are no inboxes to tell.
func TestServiceFollowWithoutAFeed(t *testing.T) {
	service := NewService(fakeRepository{follow: func(context.Context, uint64, uint64) error { return nil }}, nil)
	if err := service.Follow(context.Background(), 12, 34); err != nil {
		t.Fatal(err)
	}
}

func TestServiceFollowRejectsSelfWithoutDatabase(t *testing.T) {
	service := NewService(fakeRepository{follow: func(context.Context, uint64, uint64) error {
		t.Error("self-follow must be rejected before reaching the repository")
		return nil
	}}, nil)
	if err := service.Follow(context.Background(), 12, 12); !errors.Is(err, ErrCannotFollowSelf) {
		t.Fatalf("expected ErrCannotFollowSelf, got %v", err)
	}
}

func TestServiceUnfollow(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name                       string
		followeeID                 uint64
		repositoryError, wantError error
	}{
		{name: "unfollow", followeeID: 34},
		// Unfollow has no self rule: that relation can never exist, so removing it is a no-op.
		{name: "self_unfollow_is_forwarded", followeeID: 12},
		{name: "database_error_preserved", followeeID: 34, repositoryError: failure, wantError: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			service := NewService(fakeRepository{unfollow: func(got context.Context, followerID, followeeID uint64) error {
				calls++
				if got != ctx || followerID != 12 || followeeID != tc.followeeID {
					t.Error("context and IDs must reach the repository unchanged")
				}
				return tc.repositoryError
			}}, nil)
			if err := service.Unfollow(ctx, 12, tc.followeeID); !errors.Is(err, tc.wantError) {
				t.Fatalf("expected %v, got %v", tc.wantError, err)
			}
			if calls != 1 {
				t.Errorf("expected one repository call, got %d", calls)
			}
		})
	}
}

func TestServiceIsFollowing(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name            string
		following       bool
		repositoryError error
	}{
		{name: "following", following: true},
		{name: "not_following"},
		{name: "missing_target_preserved", repositoryError: ErrUserNotFound},
		{name: "database_error_preserved", repositoryError: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			service := NewService(fakeRepository{isFollowing: func(got context.Context, followerID, followeeID uint64) (bool, error) {
				calls++
				if got != ctx || followerID != 12 || followeeID != 34 {
					t.Error("context and IDs must reach the repository unchanged")
				}
				return tc.following, tc.repositoryError
			}}, nil)
			following, err := service.IsFollowing(ctx, 12, 34)
			if !errors.Is(err, tc.repositoryError) || following != tc.following {
				t.Fatalf("expected (%v, %v), got (%v, %v)", tc.following, tc.repositoryError, following, err)
			}
			if calls != 1 {
				t.Errorf("expected one repository call, got %d", calls)
			}
		})
	}
}
