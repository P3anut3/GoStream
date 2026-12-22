package video

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"gostream/internal/database"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"gostream/internal/auth"
	ut "gostream/internal/testutil"
)

// TestSQLLikeRepositoryUnLikeVideo: the like and the event that has the video's likes counted again go
// together, in one transaction; without a like there is nothing to count again.
func TestSQLLikeRepositoryUnLikeVideo(t *testing.T) {
	const deleteSQL = "DELETE FROM `video_likes` WHERE user_id = ? AND video_id = ?"
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name                   string
		affected               int64
		deleteError, sendError error
		wantStatements         []string
		wantCommit             bool
	}{
		{name: "existing_like_deleted", affected: 1, wantStatements: []string{deleteSQL, outboxInsertSQL}, wantCommit: true},
		{name: "absent_like_is_success", wantStatements: []string{deleteSQL}, wantCommit: true},
		{name: "database_error_preserved", deleteError: failure, wantStatements: []string{deleteSQL}},
		{name: "outbox_failure_keeps_the_like", affected: 1, sendError: failure, wantStatements: []string{deleteSQL, outboxInsertSQL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			db := &txTestDB{ctx: ctx, exec: func(query string, args []driver.NamedValue) (driver.Result, error) {
				if query == outboxInsertSQL {
					if len(args) != 2 || args[0].Value != "like.changed" || args[1].Value != `{"video_id":34}` {
						t.Errorf("unexpected event: %v", args)
					}
					return driver.RowsAffected(1), tc.sendError
				}
				if len(args) != 2 || args[0].Value != int64(12) || args[1].Value != int64(34) {
					t.Error("DELETE must match both user ID 12 and video ID 34")
				}
				return driver.RowsAffected(tc.affected), tc.deleteError
			}}
			pool := sql.OpenDB(db)
			t.Cleanup(func() { pool.Close() })
			err := (&SQLLikeRepository{DB: database.WrapSQL(pool)}).UnLikeVideo(ctx, 12, 34)
			if want := cmp.Or(tc.deleteError, tc.sendError); !errors.Is(err, want) {
				t.Fatalf("expected cause %v, got %v", want, err)
			}
			db.expect(t, tc.wantStatements, tc.wantCommit)
		})
	}
}

type unlikeRepositoryFunc func(context.Context, uint64, uint64) error

func (f unlikeRepositoryFunc) GetLikeStatus(context.Context, uint64, uint64) (LikeStatus, error) {
	return LikeStatus{}, errors.New("unlike test must not query status")
}

func (f unlikeRepositoryFunc) LikeVideo(context.Context, uint64, uint64) error {
	return errors.New("unlike test must not call LikeVideo")
}
func (f unlikeRepositoryFunc) UnLikeVideo(ctx context.Context, userID, videoID uint64) error {
	return f(ctx, userID, videoID)
}

func TestLikeServiceUnLikeVideo(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"}, {name: "database_error_preserved", err: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			repo := unlikeRepositoryFunc(func(got context.Context, userID, videoID uint64) error {
				calls++
				if got != ctx || userID != 12 || videoID != 34 {
					t.Error("service must forward context and both IDs")
				}
				return tc.err
			})
			if err := NewLikeService(repo).UnLikeVideo(ctx, 12, 34); !errors.Is(err, tc.err) {
				t.Fatalf("expected %v, got %v", tc.err, err)
			}
			if calls != 1 {
				t.Errorf("expected one repository call, got %d", calls)
			}
		})
	}
}

func TestUnLikeServiceHTTPResponse(t *testing.T) {
	secret := []byte("test-only-secret-key-at-least-32-bytes")
	token, err := auth.GenerateToken(12, "", secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "repeated_cancel_is_success", want: 204},
		{name: "database_error_is_safe", err: errors.New("private database details"), want: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			repo := unlikeRepositoryFunc(func(_ context.Context, userID, videoID uint64) error {
				calls++
				if userID != 12 || videoID != 34 {
					t.Error("expected JWT identity 12 and path video ID 34")
				}
				return tc.err
			})
			h := gin.New()
			handler := &Handler{LikeService: NewLikeService(repo)}
			h.DELETE("/videos/:id/like", auth.JWTAuth(secret, nil), handler.UnLike)
			for i := 0; i < 2; i++ {
				resp := ut.PerformRequest(h, http.MethodDelete, "/videos/34/like", nil, ut.Header{Key: "Authorization", Value: "Bearer " + token}).Result()
				if resp.StatusCode() != tc.want {
					t.Fatalf("expected %d, got %d", tc.want, resp.StatusCode())
				}
				if tc.want == 204 {
					if len(resp.Body()) != 0 {
						t.Error("204 must have no body")
					}
				} else {
					var failure struct {
						Error string `json:"error"`
					}
					if err := json.Unmarshal(resp.Body(), &failure); err != nil || failure.Error != "取消点赞失败" {
						t.Fatal("expected safe unlike error message")
					}
				}
			}
			if calls != 2 {
				t.Errorf("expected two repository calls, got %d", calls)
			}
		})
	}
}
