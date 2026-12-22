package feed

import (
	"context"
	"reflect"
	"testing"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// TestListLatestMySQLIntegration runs in a database of its own on the disposable MySQL server
// (GOSTREAM_TEST_MYSQL_DSN), dropped when the test ends. A session-local temporary table shadows
// videos on one dedicated connection, so the test alone decides which rows the repository sees.
func TestListLatestMySQLIntegration(t *testing.T) {
	pool := mysqltest.New(t).DB
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal("cannot obtain dedicated connection")
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, `CREATE TEMPORARY TABLE videos (
		id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
		author_id BIGINT UNSIGNED NOT NULL,
		title VARCHAR(100) NOT NULL,
		play_url VARCHAR(1024) NOT NULL,
		cover_url VARCHAR(1024) NOT NULL,
		created_at TIMESTAMP NOT NULL
	)`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cleanupCancel()
		if _, err := conn.ExecContext(cleanupCtx, "DROP TEMPORARY TABLE IF EXISTS videos"); err != nil {
			t.Error(err)
		}
	}()
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: conn, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	repo := &GORMRepository{DB: db}
	assertIDs := func(items []FeedItem, err error, want []uint64) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if items == nil {
			t.Fatal("expected non-nil slice")
		}
		ids := make([]uint64, len(items))
		for i := range items {
			ids[i] = items[i].ID
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("IDs = %v, want %v", ids, want)
		}
	}
	items, err := repo.ListLatest(ctx, nil, 2)
	assertIDs(items, err, []uint64{})
	stamp := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	insert := func(id uint64, at time.Time) {
		t.Helper()
		_, err := conn.ExecContext(ctx, `INSERT INTO videos(id,author_id,title,play_url,cover_url,created_at) VALUES (?,1,?,?,?,?)`, id, "feed fixture", "/media/videos/fixture.mp4", "/cover.svg", at)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(99, stamp.Add(-time.Minute))
	insert(100, stamp)
	insert(101, stamp)
	insert(102, stamp)
	insert(103, stamp.Add(time.Minute))
	items, err = repo.ListLatest(ctx, nil, 3)
	assertIDs(items, err, []uint64{103, 102, 101}) // Service can request limit + 1.
	items, err = repo.ListLatest(ctx, nil, 2)
	assertIDs(items, err, []uint64{103, 102})
	boundary := &Position{CreatedAt: items[1].CreatedAt, ID: items[1].ID}
	insert(104, stamp.Add(2*time.Minute))
	// A cursor carries values, so its original row need not still exist.
	if _, err := conn.ExecContext(ctx, "DELETE FROM videos WHERE id = ?", 102); err != nil {
		t.Fatal(err)
	}
	items, err = repo.ListLatest(ctx, boundary, 2)
	assertIDs(items, err, []uint64{101, 100})
	boundary = &Position{CreatedAt: items[1].CreatedAt, ID: items[1].ID}
	items, err = repo.ListLatest(ctx, boundary, 2)
	assertIDs(items, err, []uint64{99})
	boundary = &Position{CreatedAt: items[0].CreatedAt, ID: items[0].ID}
	items, err = repo.ListLatest(ctx, boundary, 2)
	assertIDs(items, err, []uint64{})
	items, err = repo.ListLatest(ctx, nil, 2)
	assertIDs(items, err, []uint64{104, 103}) // Refresh sees the new head.
}

// TestLoadMetadataMySQLIntegration: the counts come from video_stats as the worker left them, whatever the
// likes say by now, while a viewer's own like comes from the likes themselves, also when the video has
// never been counted. A like that was taken back is still a row, but not a like. Guests like nothing.
func TestLoadMetadataMySQLIntegration(t *testing.T) {
	pool := mysqltest.New(t).DB
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, statement := range []string{
		"INSERT INTO users (id, username, password_hash) VALUES (1, 'meta_author', 'x'), (2, 'meta_viewer', 'x')",
		"INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (10, 1, 'a', '/v', '/c'), (11, 1, 'b', '/v', '/c'), (12, 1, 'c', '/v', '/c')",
		"INSERT INTO video_likes (user_id, video_id) VALUES (2, 10), (2, 11), (1, 12)",
		"INSERT INTO video_likes (user_id, video_id, liked, version) VALUES (2, 12, 0, 5)",
		"INSERT INTO video_stats (video_id, like_count) VALUES (10, 100000), (12, 7)",
	} {
		if _, err := pool.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	repo := &GORMRepository{DB: database.WrapSQL(pool)}
	for _, tc := range []struct {
		name   string
		viewer uint64
		want   map[uint64]LikeSummary
	}{
		{name: "viewer", viewer: 2, want: map[uint64]LikeSummary{
			10: {VideoID: 10, LikeCount: 100000, Liked: true},
			11: {VideoID: 11, LikeCount: 0, Liked: true}, // the first like, not counted yet
			12: {VideoID: 12, LikeCount: 7},
		}},
		{name: "guest", want: map[uint64]LikeSummary{10: {VideoID: 10, LikeCount: 100000}, 11: {VideoID: 11}, 12: {VideoID: 12, LikeCount: 7}}},
	} {
		got, err := repo.LoadMetadata(ctx, []uint64{12, 99, 11, 10}, []uint64{1}, tc.viewer)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Likes, tc.want) || got.Authors[1] != "meta_author" {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
