package feed

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// followingFixture is a database of its own on the disposable MySQL server (GOSTREAM_TEST_MYSQL_DSN), with the real
// current schema, dropped when the test ends.
type followingFixture struct {
	t    *testing.T
	ctx  context.Context
	test mysqltest.Database
	repo *GORMRepository
}

func newFollowingFixture(t *testing.T, users int) followingFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	test := mysqltest.New(t)
	f := followingFixture{t: t, ctx: ctx, test: test, repo: &GORMRepository{DB: database.WrapSQL(test.DB)}}
	rows := make([]string, users)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, 'user_%d', 'x')", i+1, i+1)
	}
	f.exec("INSERT INTO users (id, username, password_hash) VALUES " + strings.Join(rows, ", "))
	return f
}

func (f followingFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.test.DB.ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f followingFixture) follow(follower uint64, followees ...uint64) {
	f.t.Helper()
	marks, args := make([]string, len(followees)), make([]any, 0, 2*len(followees))
	for i, followee := range followees {
		marks[i] = "(?, ?)"
		args = append(args, follower, followee)
	}
	f.exec("INSERT INTO follows (follower_id, followee_id) VALUES "+strings.Join(marks, ", "), args...)
}

type fixtureVideo struct {
	id, author uint64
	at         time.Time
}

func (f followingFixture) publish(videos ...fixtureVideo) {
	f.t.Helper()
	marks, args := make([]string, len(videos)), make([]any, 0, 4*len(videos))
	for i, v := range videos {
		marks[i] = "(?, ?, ?, '/media/videos/f.mp4', '/cover.svg', ?)"
		args = append(args, v.id, v.author, fmt.Sprintf("video %d", v.id), v.at)
	}
	f.exec("INSERT INTO videos (id, author_id, title, play_url, cover_url, created_at) VALUES "+strings.Join(marks, ", "), args...)
}

func (f followingFixture) following(viewer uint64, position *Position, limit int) []FeedItem {
	f.t.Helper()
	items, err := f.repo.ListFollowing(f.ctx, viewer, position, limit)
	if err != nil {
		f.t.Fatal(err)
	}
	if items == nil {
		f.t.Fatal("expected a non-nil slice")
	}
	return items
}

func itemIDs(items []FeedItem) []uint64 {
	ids := make([]uint64, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func TestListFollowingMySQLIntegration(t *testing.T) {
	// Users 1..5: A is the viewer, B and C are followed by A, D is followed only by E.
	const viewer, b, c, d, e uint64 = 1, 2, 3, 4, 5
	f := newFollowingFixture(t, 5)
	stamp := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	f.publish(
		fixtureVideo{101, b, stamp},
		fixtureVideo{102, d, stamp}, // same time as the boundary, smaller ID, author not followed by A
		fixtureVideo{103, c, stamp},
		fixtureVideo{104, b, stamp.Add(time.Minute)},
		fixtureVideo{105, d, stamp.Add(2 * time.Minute)},
	)
	f.follow(viewer, b, c)
	f.follow(e, d)

	expectIDs := func(viewerID uint64, position *Position, limit int, want []uint64) []FeedItem {
		t.Helper()
		items := f.following(viewerID, position, limit)
		if got := itemIDs(items); !reflect.DeepEqual(got, want) {
			t.Fatalf("viewer %d after %v: got %v, want %v", viewerID, position, got, want)
		}
		return items
	}
	// Only B's and C's videos, newest first; D's videos never appear for A.
	first := expectIDs(viewer, nil, 2, []uint64{104, 103})
	// Every field of the page comes along.
	want := FeedItem{ID: 104, AuthorID: b, Title: "video 104", PlayURL: "/media/videos/f.mp4", CoverURL: "/cover.svg", CreatedAt: first[0].CreatedAt}
	if first[0] != want || !first[0].CreatedAt.Equal(stamp.Add(time.Minute)) {
		t.Fatalf("got %+v", first[0])
	}
	// Continuing from (stamp, 103) must not let video 102 (same time, smaller ID) slip in.
	boundary := &Position{CreatedAt: first[1].CreatedAt, ID: first[1].ID}
	expectIDs(viewer, boundary, 2, []uint64{101})
	expectIDs(viewer, &Position{CreatedAt: stamp, ID: 101}, 2, []uint64{})
	// Relations are directed: B follows nobody, E only sees D.
	expectIDs(b, nil, 10, []uint64{})
	expectIDs(e, nil, 10, []uint64{105, 102})
	// After unfollowing C, a new query no longer contains C's video.
	f.exec("DELETE FROM follows WHERE follower_id = ? AND followee_id = ?", viewer, c)
	expectIDs(viewer, nil, 10, []uint64{104, 101})
}

// plainFollowing is the query the feed used before: read every video of the followed authors, sort them all. It is
// slow, but hard to get wrong, so the other ways to find a page are compared with it.
func (f followingFixture) plainFollowing(viewer uint64, position *Position, limit int) []FeedItem {
	f.t.Helper()
	query := f.repo.DB.WithContext(f.ctx).Table("videos AS v").
		Select("v.id,v.author_id,v.title,v.play_url,v.cover_url,v.created_at").
		Joins("JOIN follows AS f ON f.followee_id = v.author_id").
		Where("f.follower_id = ?", viewer).
		Order("v.created_at DESC, v.id DESC").Limit(limit)
	if position != nil {
		query = query.Where("(v.created_at < ? OR (v.created_at = ? AND v.id < ?))", position.CreatedAt, position.CreatedAt, position.ID)
	}
	items := make([]FeedItem, 0)
	if err := query.Find(&items).Error; err != nil {
		f.t.Fatal(err)
	}
	return items
}

// TestListFollowingMatchesThePlainQuery: every page of random feeds is the same as with the plain query. Many videos
// share a second, and their ids are not in the order of their times.
func TestListFollowingMatchesThePlainQuery(t *testing.T) {
	const authors, viewers = 12, 4
	f := newFollowingFixture(t, authors+viewers)
	rng := rand.New(rand.NewPCG(4, 2026))
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	var videos []fixtureVideo
	for author := range uint64(authors) {
		for range rng.IntN(60) { // some authors have hardly any
			videos = append(videos, fixtureVideo{author: author + 1, at: base.Add(time.Duration(rng.IntN(40)) * time.Second)})
		}
	}
	for i, id := range rng.Perm(len(videos)) {
		videos[i].id = uint64(id + 1)
	}
	f.publish(videos...)
	for v := range uint64(viewers) {
		var followees []uint64
		for _, author := range rng.Perm(authors)[:1+rng.IntN(authors)] {
			followees = append(followees, uint64(author+1))
		}
		f.follow(authors+1+v, followees...)
	}
	pages := 0
	for v := range uint64(viewers) {
		for _, limit := range []int{1, 3, 11} {
			var position *Position
			for {
				got, want := f.following(authors+1+v, position, limit), f.plainFollowing(authors+1+v, position, limit)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("viewer %d, limit %d, after %+v:\n got %v\nwant %v", v, limit, position, itemIDs(got), itemIDs(want))
				}
				pages++
				if len(got) < limit {
					break
				}
				last := got[len(got)-1]
				position = &Position{CreatedAt: last.CreatedAt, ID: last.ID}
			}
		}
	}
	if pages < 100 {
		t.Fatalf("only %d pages compared", pages)
	}
}

// TestListFollowingReadsOnlyTheNewest: a page reads the newest few entries of every followed author, not all their
// videos. MySQL sorts every author's videos again as soon as the inner ORDER BY does not match the index.
func TestListFollowingReadsOnlyTheNewest(t *testing.T) {
	const authors, each, limit = 20, 100, 11
	f := newFollowingFixture(t, authors+1)
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	var videos []fixtureVideo
	for i := range authors * each {
		videos = append(videos, fixtureVideo{uint64(i + 1), uint64(i%authors + 1), base.Add(time.Duration(i) * time.Minute)})
	}
	f.publish(videos...)
	f.follow(authors+1, numbers(1, authors)...)
	f.exec("ANALYZE TABLE videos, follows")
	var items []FeedItem
	read := f.test.RowsRead(t, func() { items = f.following(authors+1, nil, limit) })
	if len(items) != limit || items[0].ID != authors*each {
		t.Fatalf("got %v", itemIDs(items))
	}
	// 11 entries of each of 20 authors, read once from the index and once from MySQL's temporary table, the 20
	// follows and the page's 11 rows, plus finding the places to start.
	if most := 2*authors*(limit+3) + authors + 3*limit; read > most {
		t.Fatalf("one page read %d entries, want at most %d; all the videos would be %d", read, most, authors*each)
	}
	// The counter itself: a query that has to read every entry of the index counts them all.
	every := f.test.RowsRead(t, func() {
		var sum int
		if err := f.test.DB.QueryRowContext(f.ctx, "SELECT SUM(author_id) FROM videos FORCE INDEX (idx_videos_author_created) WHERE author_id > 0").Scan(&sum); err != nil {
			t.Fatal(err)
		}
	})
	if every < authors*each {
		t.Fatalf("reading %d entries counted only %d", authors*each, every)
	}
}

// TestAuthorIndexMigration: migration 012 turns the old videos table into the one of schema.sql.
func TestAuthorIndexMigration(t *testing.T) {
	f := newFollowingFixture(t, 1)
	definition := func() string {
		t.Helper()
		var table, definition string
		if err := f.test.DB.QueryRowContext(f.ctx, "SHOW CREATE TABLE videos").Scan(&table, &definition); err != nil {
			t.Fatal(err)
		}
		return definition
	}
	keys := func() string {
		t.Helper()
		var list sql.NullString
		if err := f.test.DB.QueryRowContext(f.ctx, `SELECT GROUP_CONCAT(CONCAT(INDEX_NAME, '.', SEQ_IN_INDEX, '=', COLUMN_NAME) ORDER BY INDEX_NAME, SEQ_IN_INDEX SEPARATOR ' ')
			FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'videos'`).Scan(&list); err != nil {
			t.Fatal(err)
		}
		return list.String
	}
	want := "idx_videos_author_created.1=author_id idx_videos_author_created.2=created_at idx_videos_created_at_id.1=created_at idx_videos_created_at_id.2=id PRIMARY.1=id"
	if got := keys(); got != want {
		t.Fatalf("schema.sql has the indexes %s", got)
	}
	// An existing installation, before the migration.
	f.exec("ALTER TABLE videos ADD KEY idx_videos_author_id (author_id), DROP KEY idx_videos_author_created")
	f.publish(fixtureVideo{7, 1, time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)})
	migration, err := os.ReadFile("../../scripts/migrations/012_videos_author_created_index.sql")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(string(migration))
	if got := keys(); got != want {
		t.Fatalf("after the migration the indexes are %s", got)
	}
	if got := definition(); strings.Contains(got, "idx_videos_author_id") || !strings.Contains(got, "fk_videos_author") {
		t.Fatalf("after the migration:\n%s", got)
	}
	// The foreign key still finds an index that starts with author_id, and still works.
	if _, err := f.test.DB.ExecContext(f.ctx, "DELETE FROM users WHERE id = 1"); err == nil {
		t.Fatal("a user with videos must not be deletable")
	}
}
