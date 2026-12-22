package video

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gostream/internal/database"
	"gostream/internal/outbox"
	"gostream/internal/testutil/mysqltest"
)

func TestLikedVideoID(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          uint64
	}{
		{name: "a_like", payload: `{"actor_id":7,"author_id":3,"video_id":42}`, want: 42},
		{name: "an_unlike", payload: `{"video_id":42}`, want: 42},
		{name: "no_video", payload: `{"actor_id":7}`},
		{name: "not_json", payload: `{`},
		{name: "wrong_type", payload: `{"video_id":"42"}`},
	} {
		got, err := LikedVideoID(outbox.Event{ID: 9, Payload: []byte(tc.payload)})
		if got != tc.want || (err == nil) != (tc.want != 0) || err != nil && !errors.Is(err, ErrInvalidLikeEvent) {
			t.Errorf("%s: got %d, %v", tc.name, got, err)
		}
	}
}

// countRows are the rows the counting SELECT answers with.
type countRows struct {
	rows [][2]int64
	next int
}

func (r *countRows) Columns() []string { return []string{"video_id", "like_count"} }
func (r *countRows) Close() error      { return nil }
func (r *countRows) Next(dest []driver.Value) error {
	if r.next == len(r.rows) {
		return io.EOF
	}
	dest[0], dest[1] = r.rows[r.next][0], r.rows[r.next][1]
	r.next++
	return nil
}

// TestLikeCountsRecount checks the order of the statements, which is what makes the count right: the rows
// are locked first, counted then and written last, all in one transaction; any failure rolls it back.
func TestLikeCountsRecount(t *testing.T) {
	const (
		lockSQL  = "INSERT INTO video_stats (video_id, like_count) SELECT id, 0 FROM videos WHERE id IN (?,?) ORDER BY id ON DUPLICATE KEY UPDATE like_count = video_stats.like_count"
		countSQL = "SELECT s.video_id, (SELECT COUNT(*) FROM video_likes l WHERE l.video_id = s.video_id AND l.liked = 1) AS like_count FROM video_stats s WHERE s.video_id IN (?,?) ORDER BY s.video_id"
		writeSQL = "INSERT INTO `video_stats` (`video_id`,`like_count`) VALUES (?,?),(?,?) ON DUPLICATE KEY UPDATE `like_count`=VALUES(`like_count`)"
	)
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		name           string
		counts         [][2]int64
		failAt         string
		wantStatements []string
		wantCommit     bool
	}{
		{name: "counts", counts: [][2]int64{{30, 5}, {34, 0}}, wantStatements: []string{lockSQL, countSQL, writeSQL}, wantCommit: true},
		{name: "every_video_is_deleted", wantStatements: []string{lockSQL, countSQL}, wantCommit: true},
		{name: "lock_fails", failAt: lockSQL, wantStatements: []string{lockSQL}},
		{name: "count_fails", failAt: countSQL, wantStatements: []string{lockSQL, countSQL}},
		{name: "write_fails", counts: [][2]int64{{30, 5}, {34, 0}}, failAt: writeSQL, wantStatements: []string{lockSQL, countSQL, writeSQL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			answer := func(query string, args []driver.NamedValue, want ...int64) error {
				for i, w := range want {
					if len(args) != len(want) || args[i].Value != w {
						t.Errorf("%s: arguments %v, want %v", query, args, want)
						break
					}
				}
				if query == tc.failAt {
					return failure
				}
				return nil
			}
			db := &txTestDB{ctx: ctx,
				exec: func(query string, args []driver.NamedValue) (driver.Result, error) {
					if query == writeSQL {
						return driver.RowsAffected(2), answer(query, args, 30, 5, 34, 0)
					}
					return driver.RowsAffected(2), answer(query, args, 30, 34)
				},
				query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
					return &countRows{rows: tc.counts}, answer(query, args, 30, 34)
				}}
			pool := sql.OpenDB(db)
			t.Cleanup(func() { pool.Close() })
			err := (&LikeCounts{DB: database.WrapSQL(pool)}).Recount(ctx, []uint64{30, 34})
			if tc.failAt == "" && err != nil || tc.failAt != "" && !errors.Is(err, failure) {
				t.Fatalf("got %v", err)
			}
			db.expect(t, tc.wantStatements, tc.wantCommit)
		})
	}
	if err := (&LikeCounts{}).Recount(context.Background(), nil); err != nil {
		t.Fatalf("no videos, no work: %v", err)
	}
}

// likeCountFixture is a database with an author, fans and videos for the tests below.
type likeCountFixture struct {
	t      *testing.T
	ctx    context.Context
	pool   *sql.DB
	likes  *LikeService // without a queue: a like is in MySQL when it returns
	counts *LikeCounts
}

func newLikeCountFixture(t *testing.T, fans, videos int) likeCountFixture {
	t.Helper()
	pool := mysqltest.New(t).DB
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	db := database.WrapSQL(pool)
	f := likeCountFixture{t: t, ctx: ctx, pool: pool, likes: newDirectLikes(db), counts: &LikeCounts{DB: db}}
	f.exec("INSERT INTO users (id, username, password_hash) VALUES (1000, 'count_author', 'x')")
	for i := 1; i <= fans; i++ {
		f.exec("INSERT INTO users (id, username, password_hash) VALUES (?, ?, 'x')", i, fmt.Sprintf("count_fan_%d", i))
	}
	for i := 1; i <= videos; i++ {
		f.exec("INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (?, 1000, 'counted', '/media/videos/c.mp4', '/cover.svg')", i)
	}
	return f
}

// newDirectLikes is the like service as the API has it without RabbitMQ.
func newDirectLikes(db *gorm.DB) *LikeService {
	return NewLikeService(&SQLLikeRepository{DB: db}, NewVideoService(&GORMVideoRepository{DB: db}, nil), nil, nil)
}

func (f likeCountFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f likeCountFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// stored returns the count table as "video:count" in the order of the videos.
func (f likeCountFixture) stored() string {
	f.t.Helper()
	rows, err := f.pool.QueryContext(f.ctx, "SELECT video_id, like_count FROM video_stats ORDER BY video_id")
	f.must(err)
	defer rows.Close()
	var all []string
	for rows.Next() {
		var id, count uint64
		f.must(rows.Scan(&id, &count))
		all = append(all, fmt.Sprintf("%d:%d", id, count))
	}
	f.must(rows.Err())
	return strings.Join(all, " ")
}

// TestLikeCountsMySQLIntegration follows the count of real likes: it is what COUNT(*) says after a like,
// an own like and an unlike, however often a video is counted; a video without likes gets 0, a deleted
// one gets no row; and Reconcile finds and repairs exactly the counts that are wrong.
func TestLikeCountsMySQLIntegration(t *testing.T) {
	f := newLikeCountFixture(t, 5, 4)
	for fan := uint64(1); fan <= 3; fan++ {
		f.must(f.likes.LikeVideo(f.ctx, fan, 1))
	}
	f.must(f.likes.LikeVideo(f.ctx, 1000, 2)) // the author's own video
	status := func(user, video uint64) LikeStatus {
		t.Helper()
		s, err := f.likes.GetLikeStatus(f.ctx, user, video)
		f.must(err)
		return s
	}
	// Before the worker has counted, the total is the old one, but one's own like shows at once.
	if got := status(1, 1); got != (LikeStatus{LikeCount: 0, Liked: true}) {
		t.Fatalf("before the count: %+v", got)
	}
	for range 2 { // the same events delivered again
		f.must(f.counts.Recount(f.ctx, []uint64{1, 2, 3, 999}))
		if got := f.stored(); got != "1:3 2:1 3:0" {
			t.Fatalf("counted %q", got)
		}
	}
	if got := status(1, 1); got != (LikeStatus{LikeCount: 3, Liked: true}) {
		t.Fatalf("a fan sees %+v", got)
	}
	if got := status(5, 1); got != (LikeStatus{LikeCount: 3}) {
		t.Fatalf("somebody else sees %+v", got)
	}
	if got := status(1, 4); got != (LikeStatus{}) { // no row in the count table yet
		t.Fatalf("a video that was never counted: %+v", got)
	}
	if _, err := f.likes.GetLikeStatus(f.ctx, 1, 999); !errors.Is(err, ErrLikeVideoNotFound) {
		t.Fatalf("a missing video: %v", err)
	}
	f.must(f.likes.UnLikeVideo(f.ctx, 2, 1))
	f.must(f.counts.Recount(f.ctx, []uint64{1}))
	if got := f.stored(); got != "1:2 2:1 3:0" {
		t.Fatalf("after an unlike: %q", got)
	}

	// Changes nobody was told about: a lost event, a count somebody edited, a like deleted by hand.
	f.must(f.likes.LikeVideo(f.ctx, 4, 4))
	f.exec("UPDATE video_stats SET like_count = 77 WHERE video_id = 3")
	f.exec("DELETE FROM video_likes WHERE video_id = 2")
	if n, err := f.counts.Reconcile(f.ctx); err != nil || n != 3 {
		t.Fatalf("videos 2, 3 and 4 are wrong, Reconcile found %d, %v", n, err)
	}
	if got := f.stored(); got != "1:2 2:0 3:0 4:1" {
		t.Fatalf("after reconciling: %q", got)
	}
	if n, err := f.counts.Reconcile(f.ctx); err != nil || n != 0 {
		t.Fatalf("nothing is wrong any more, Reconcile found %d, %v", n, err)
	}
	f.exec("DELETE FROM videos WHERE id = 1")
	if got := f.stored(); got != "2:0 3:0 4:1" {
		t.Fatalf("a deleted video must take its count with it: %q", got)
	}
	f.must(f.counts.Recount(f.ctx, []uint64{1}))
	if got := f.stored(); got != "2:0 3:0 4:1" {
		t.Fatalf("a deleted video must not be counted again: %q", got)
	}
}

// TestLikeCountsWaitForEachOther: a worker that starts counting while another one is not finished waits
// and then counts again, so an older number never replaces a newer one. The likes themselves never wait.
func TestLikeCountsWaitForEachOther(t *testing.T) {
	f := newLikeCountFixture(t, 5, 1)
	for fan := uint64(1); fan <= 3; fan++ {
		f.must(f.likes.LikeVideo(f.ctx, fan, 1))
	}
	f.must(f.counts.Recount(f.ctx, []uint64{1}))
	// Another worker has locked the count and counted 3, but has not written it yet.
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	if _, err := other.ExecContext(f.ctx, "UPDATE video_stats SET like_count = like_count WHERE video_id = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(f.ctx, "SELECT like_count FROM video_stats WHERE video_id = 1 FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	liked := make(chan error, 1)
	go func() { liked <- f.likes.LikeVideo(f.ctx, 4, 1) }()
	select {
	case err := <-liked:
		f.must(err)
	case <-time.After(5 * time.Second):
		t.Fatal("a like must not wait for a count")
	}
	counted := make(chan error, 1)
	go func() { counted <- f.counts.Recount(f.ctx, []uint64{1}) }()
	select {
	case err := <-counted:
		t.Fatalf("the second count must wait for the first one, returned %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	// A like that commits while the second count waits must be in it as well.
	f.must(f.likes.LikeVideo(f.ctx, 5, 1))
	if _, err := other.ExecContext(f.ctx, "UPDATE video_stats SET like_count = 3 WHERE video_id = 1"); err != nil {
		t.Fatal(err)
	}
	f.must(other.Commit())
	f.must(<-counted)
	if got := f.stored(); got != "1:5" {
		t.Fatalf("the last word must be the newest count, got %q", got)
	}
}

// TestLikeCountsDoNotHoldUpNewVideos: an event can be about a video that is deleted by now. Looking for it
// must not lock the gap where it was: new videos go into a gap too, the one at the end of the table, and
// would wait until the count is done.
func TestLikeCountsDoNotHoldUpNewVideos(t *testing.T) {
	f := newLikeCountFixture(t, 1, 2)
	f.exec("INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (10, 1000, 'last', '/v', '/c')")
	f.must(f.counts.Recount(f.ctx, []uint64{10}))
	// Another worker holds the count of video 10, so counting videos 5 (deleted) and 10 stops halfway.
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	if _, err := other.ExecContext(f.ctx, "UPDATE video_stats SET like_count = 1 WHERE video_id = 10"); err != nil {
		t.Fatal(err)
	}
	counted := make(chan error, 1)
	go func() { counted <- f.counts.Recount(f.ctx, []uint64{5, 10}) }()
	select {
	case err := <-counted:
		t.Fatalf("the count must wait for the other worker, returned %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	published := make(chan error, 1)
	go func() {
		_, err := f.pool.ExecContext(f.ctx, "INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (5, 1000, 'new', '/v', '/c')")
		published <- err
	}()
	select {
	case err := <-published:
		f.must(err)
	case <-time.After(5 * time.Second):
		t.Error("a new video must not wait for a count")
	}
	f.must(other.Commit())
	f.must(<-counted)
	if got := f.stored(); got != "10:0" {
		t.Fatalf("got %q", got)
	}
}

// TestLikeCountsUnderLoad: likes, unlikes, deleted videos and four workers counting the same videos at
// once, in different orders. Counting must not deadlock, and the counts end up right.
func TestLikeCountsUnderLoad(t *testing.T) {
	const fans, videos = 30, 6
	f := newLikeCountFixture(t, fans, videos)
	stop := make(chan struct{})
	var counting, liking sync.WaitGroup
	for w := range 4 {
		counting.Go(func() {
			ids := []uint64{1, 2, 3, 4, 5, 6}
			if w%2 == 1 {
				slices.Reverse(ids)
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := f.counts.Recount(f.ctx, ids); err != nil {
					t.Errorf("counting: %v", err)
					return
				}
			}
		})
	}
	for fan := uint64(1); fan <= fans; fan++ {
		liking.Go(func() {
			for v := uint64(1); v <= videos; v++ {
				if err := f.likes.LikeVideo(f.ctx, fan, v); err != nil {
					t.Errorf("like: %v", err)
				}
				if (fan+v)%3 == 0 {
					if err := f.likes.UnLikeVideo(f.ctx, fan, v); err != nil {
						t.Errorf("unlike: %v", err)
					}
				}
			}
		})
	}
	liking.Wait()
	close(stop)
	counting.Wait()
	f.must(f.counts.Recount(f.ctx, []uint64{1, 2, 3, 4, 5, 6}))
	if got := f.stored(); got != "1:20 2:20 3:20 4:20 5:20 6:20" {
		t.Fatalf("got %q, want 20 likes on every video", got)
	}
	if n, err := f.counts.Reconcile(f.ctx); err != nil || n != 0 {
		t.Fatalf("Reconcile found %d wrong counts, %v", n, err)
	}
}

// TestVideoStatsMigration: the 010 migration makes the same table as scripts/schema.sql, counts the likes
// that are already there, and can be run twice.
func TestVideoStatsMigration(t *testing.T) {
	f := newLikeCountFixture(t, 3, 3)
	var table, fromSchema, fromMigration string
	f.must(f.pool.QueryRowContext(f.ctx, "SHOW CREATE TABLE video_stats").Scan(&table, &fromSchema))
	f.exec("DROP TABLE video_stats")
	f.exec("INSERT INTO video_likes (user_id, video_id) VALUES (1, 1), (2, 1), (3, 1), (1, 3)")
	migration, err := os.ReadFile("../../scripts/migrations/010_video_stats.sql")
	f.must(err)
	for range 2 {
		for _, statement := range strings.Split(string(migration), ";") {
			if strings.TrimSpace(statement) != "" {
				f.exec(statement)
			}
		}
		if got := f.stored(); got != "1:3 3:1" {
			t.Fatalf("the migration counted %q", got)
		}
	}
	f.must(f.pool.QueryRowContext(f.ctx, "SHOW CREATE TABLE video_stats").Scan(&table, &fromMigration))
	if fromSchema != fromMigration {
		t.Fatalf("schema.sql and the 010 migration must create the same table\nschema.sql:\n%s\n010:\n%s", fromSchema, fromMigration)
	}
	if n, err := f.counts.Reconcile(f.ctx); err != nil || n != 0 {
		t.Fatalf("after the migration no count may be wrong, got %d, %v", n, err)
	}
}
