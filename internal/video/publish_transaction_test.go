package video

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"gostream/internal/database"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gostream/internal/auth"
	ut "gostream/internal/testutil"
)

func TestPublishTransaction(t *testing.T) {
	secret := []byte("test-only-secret-key-at-least-32-bytes")
	token, err := auth.GenerateToken(123, "", secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, videoStatus, coverStatus, fail string
		cover                                bool
		want                                 int
	}{
		{name: "default_cover_commits", videoStatus: "pending", want: 201},
		{name: "uploaded_cover_commits_both", videoStatus: "pending", coverStatus: "pending", cover: true, want: 201},
		{name: "published_file_reuse_allowed", videoStatus: "published", want: 201},
		{name: "deleting_video_rejected", videoStatus: "deleting", want: 409},
		{name: "deleting_cover_rejected", videoStatus: "pending", coverStatus: "deleting", cover: true, want: 409},
		{name: "video_lookup_error_is_500", fail: "video_query", want: 500},
		{name: "cover_lookup_error_is_500", videoStatus: "pending", cover: true, fail: "cover_query", want: 500},
		{name: "insert_failure_rolls_back", videoStatus: "pending", fail: "insert", want: 500},
		// Without the event the followers' inboxes would miss the video: then it must not be published either.
		{name: "event_failure_rolls_back_insert", videoStatus: "pending", fail: "event", want: 500},
		{name: "video_status_failure_rolls_back_insert", videoStatus: "pending", fail: "video_update", want: 500},
		{name: "cover_status_failure_rolls_back_video_status_and_insert", videoStatus: "pending", coverStatus: "pending", cover: true, fail: "cover_update", want: 500},
		// Not knowing the publish time only costs the feed's cache a rebuild: the video is still published.
		{name: "publish_time_read_failure_still_publishes", videoStatus: "pending", fail: "created_at", want: 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &publishTransactionStore{t: t, videoStatus: tc.videoStatus, coverStatus: tc.coverStatus, fail: tc.fail}
			db := sql.OpenDB(store)
			t.Cleanup(func() { db.Close() })
			// Someone probed the next ID (99) before it was published, leaving a "missing" marker.
			cache := &commitCheckingCache{fakeVideoCache: newFakeVideoCache(), store: store}
			cache.items[99] = nil
			latest := &fakeLatestFeed{committed: func() bool { return store.committed }}
			handler := &Handler{DB: database.WrapSQL(db), VideoService: NewVideoService(&fakeVideoRepository{}, cache), LatestFeed: latest}
			h := gin.New()
			h.POST("/videos", auth.JWTAuth(secret, nil), handler.Publish)
			coverURL := "/cover.svg"
			if tc.cover {
				coverURL = "/media/covers/cover.png"
			}
			body, err := json.Marshal(map[string]string{"title": "transaction test", "play_url": "/media/videos/video.mp4", "cover_url": coverURL})
			if err != nil {
				t.Fatal(err)
			}
			resp := ut.PerformRequest(h, http.MethodPost, "/videos", &ut.Body{Body: bytes.NewReader(body), Len: len(body)},
				ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: "Bearer " + token}).Result()
			if resp.StatusCode() != tc.want {
				t.Errorf("expected HTTP %d, got %d: %s", tc.want, resp.StatusCode(), resp.Body())
			}
			if tc.want == 201 {
				if !store.committed || store.rolledBack || !store.inserted || !store.announced || !store.videoUpdated || store.coverUpdated != tc.cover {
					t.Error("success must commit the video, its event and all supplied upload statuses")
				}
				if _, marked := cache.items[99]; marked || !cache.clearedAfterCommit {
					t.Error("publishing must clear the new video's missing marker after the commit")
				}
				if !store.createdRead {
					t.Error("the publish time must be read inside the transaction, after the insert")
				}
				if len(latest.published) != 1 || !latest.afterCommit {
					t.Fatalf("publishing must tell the latest feed once, after the commit (calls %d)", len(latest.published))
				}
				wantTime := publishedTime
				if tc.fail == "created_at" {
					wantTime = time.Time{} // unknown: the feed drops its timeline instead of placing the video
				}
				got := latest.published[0]
				if got.ID != 99 || got.AuthorID != 123 || got.Title != "transaction test" || got.PlayURL != "/media/videos/video.mp4" ||
					got.CoverURL != coverURL || !got.CreatedAt.Equal(wantTime) {
					t.Errorf("the latest feed must get the published video with MySQL's publish time, got %+v", got)
				}
			} else {
				if store.committed || !store.rolledBack {
					t.Error("failure must rollback without committing partial changes")
				}
				if _, _, _, deletes := cache.counts(); deletes != 0 || len(latest.published) != 0 {
					t.Error("a failed publish must not touch the caches")
				}
			}
			if strings.Contains(string(resp.Body()), "private storage failure") {
				t.Error("response must not expose internal database errors")
			}
		})
	}
}

// commitCheckingCache records whether the transaction had committed when the cache was cleared:
// clearing before the commit would let a concurrent read put the marker straight back.
type commitCheckingCache struct {
	*fakeVideoCache
	store              *publishTransactionStore
	clearedAfterCommit bool
}

func (c *commitCheckingCache) Delete(ctx context.Context, id uint64) error {
	c.clearedAfterCommit = c.store.committed
	return c.fakeVideoCache.Delete(ctx, id)
}

// fakeLatestFeed records what the latest feed was told and, for publishing, whether the
// transaction had committed by then.
type fakeLatestFeed struct {
	published   []Video
	deleted     []uint64
	committed   func() bool
	afterCommit bool
}

func (f *fakeLatestFeed) VideoPublished(_ context.Context, video Video) {
	f.published = append(f.published, video)
	if f.committed != nil {
		f.afterCommit = f.committed()
	}
}

func (f *fakeLatestFeed) VideoDeleted(_ context.Context, id uint64) {
	f.deleted = append(f.deleted, id)
}

// publishedTime is the publish time the fake MySQL gives the new row.
var publishedTime = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

// A transactional driver injects failures at each stage and observes Commit/Rollback.
// Actual MySQL persistence is checked separately by TestDeleteIntegration.
type publishTransactionStore struct {
	t                                                           *testing.T
	videoStatus, coverStatus, fail                              string
	inserted, videoUpdated, coverUpdated, committed, rolledBack bool
	createdRead, announced                                      bool
}

func (s *publishTransactionStore) Connect(context.Context) (driver.Conn, error) {
	return &publishTransactionConn{s: s}, nil
}
func (*publishTransactionStore) Driver() driver.Driver { return txTestDriver{} }

// active belongs to the connection: a write through another one would not be undone with the transaction.
type publishTransactionConn struct {
	s      *publishTransactionStore
	active bool
}

func (*publishTransactionConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (*publishTransactionConn) Close() error                { return nil }
func (c *publishTransactionConn) Begin() (driver.Tx, error) { c.active = true; return c, nil }
func (c *publishTransactionConn) Commit() error             { c.s.committed = true; c.active = false; return nil }
func (c *publishTransactionConn) Rollback() error {
	c.s.rolledBack = true
	c.active = false
	return nil
}
func (c *publishTransactionConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s := c.s
	if !c.active {
		s.t.Error("lookup must execute inside transaction")
	}
	q := strings.Join(strings.Fields(strings.ReplaceAll(query, "`", "")), " ")
	if strings.HasPrefix(q, "SELECT created_at FROM videos WHERE id = ?") {
		// The publish time MySQL gave the new row, read back inside the transaction.
		if !s.inserted {
			s.t.Error("the publish time must be read after the insert")
		}
		if len(args) == 0 || args[0].Value != int64(99) {
			return nil, errors.New("the publish time must be read for the new video")
		}
		s.createdRead = true
		if s.fail == "created_at" {
			return nil, errors.New("private storage failure")
		}
		return &publishTransactionRows{columns: []string{"created_at"}, values: []driver.Value{publishedTime}}, nil
	}
	if q != "SELECT id,status FROM uploads WHERE saved_name = ? AND user_id = ? AND file_type = ? LIMIT ? FOR UPDATE" {
		s.t.Errorf("expected ownership lookup with row lock, got %s", q)
	}
	if len(args) != 4 || args[1].Value != int64(123) || args[3].Value != int64(1) {
		return nil, errors.New("incorrect identity arguments")
	}
	cover := args[2].Value == "cover"
	id, status, name, failure := int64(11), s.videoStatus, "video.mp4", "video_query"
	if cover {
		id, status, name, failure = 22, s.coverStatus, "cover.png", "cover_query"
	}
	if args[0].Value != name {
		s.t.Error("lookup must use supplied media filename")
	}
	if s.fail == failure {
		return nil, errors.New("private storage failure")
	}
	return &publishTransactionRows{values: []driver.Value{id, status}}, nil
}
func (c *publishTransactionConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s := c.s
	if !c.active {
		s.t.Error("write must execute inside transaction")
	}
	q := strings.Join(strings.Fields(strings.ReplaceAll(query, "`", "")), " ")
	if strings.HasPrefix(q, "INSERT INTO videos") {
		if s.fail == "insert" {
			return nil, errors.New("private storage failure")
		}
		s.inserted = true
		return publishTransactionResult{}, nil
	}
	if q == "INSERT INTO outbox_events (event_type, payload) VALUES (?, ?)" {
		if s.fail == "event" {
			return nil, errors.New("private storage failure")
		}
		if !s.inserted || len(args) != 2 || args[0].Value != "video.published" || args[1].Value != `{"video_id":99,"author_id":123}` {
			s.t.Errorf("the event must name the new video and its author, got %v", args)
		}
		s.announced = true
		return driver.RowsAffected(1), nil
	}
	if q != "UPDATE uploads SET status=? WHERE id = ?" || len(args) != 2 || args[0].Value != "published" {
		return nil, errors.New("unexpected upload status update")
	}
	if !s.inserted {
		s.t.Error("test expects video insertion before status updates")
	}
	switch args[1].Value {
	case int64(11):
		if s.fail == "video_update" {
			return nil, errors.New("private storage failure")
		}
		s.videoUpdated = true
	case int64(22):
		if s.fail == "cover_update" {
			return nil, errors.New("private storage failure")
		}
		s.coverUpdated = true
	default:
		return nil, errors.New("incorrect upload ID")
	}
	return driver.RowsAffected(1), nil
}

type publishTransactionResult struct{}

func (publishTransactionResult) LastInsertId() (int64, error) { return 99, nil }
func (publishTransactionResult) RowsAffected() (int64, error) { return 1, nil }

type publishTransactionRows struct {
	columns []string // nil means the ownership lookup's id and status
	values  []driver.Value
	done    bool
}

func (r *publishTransactionRows) Columns() []string {
	if r.columns != nil {
		return r.columns
	}
	return []string{"id", "status"}
}
func (*publishTransactionRows) Close() error { return nil }
func (r *publishTransactionRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	copy(dest, r.values)
	r.done = true
	return nil
}
