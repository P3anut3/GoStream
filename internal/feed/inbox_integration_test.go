package feed

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestInboxQueriesMatchTheModel asks a real MySQL and the in-memory model of the other tests the same questions
// about the same random data: whatever the model proves about the inboxes then holds for the SQL as well.
func TestInboxQueriesMatchTheModel(t *testing.T) {
	const users = 40
	f := newFollowingFixture(t, users)
	model := newMemoryFollowing()
	random := rand.New(rand.NewPCG(5, 2026))
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	var videos []fixtureVideo
	for author := range uint64(20) { // the other half never publishes
		for range random.IntN(30) {
			videos = append(videos, fixtureVideo{author: author + 1, at: base.Add(time.Duration(random.IntN(60)) * time.Second)})
		}
	}
	for i, id := range random.Perm(len(videos)) {
		videos[i].id = uint64(id + 1)
	}
	f.publish(videos...)
	for _, v := range videos {
		model.videos = append(model.videos, FeedItem{ID: v.id, AuthorID: v.author, CreatedAt: v.at})
	}
	for reader := uint64(1); reader <= users; reader++ {
		var followees []uint64
		for author := uint64(1); author <= users; author++ {
			if reader != author && random.IntN(3) == 0 {
				followees = append(followees, author)
				model.follows[[2]uint64{reader, author}] = true
			}
		}
		f.follow(reader, followees...)
	}
	for author := uint64(1); author <= users; author += 1 + random.Uint64N(6) {
		for range 2 { // marking an author twice is no error
			if err := f.repo.MarkBigAuthor(f.ctx, author); err != nil {
				t.Fatal(err)
			}
		}
		model.big[author] = true
	}
	// The model knows no titles and media: compare what decides the page, the rest is checked below.
	places := func(items []FeedItem) (places []FeedItem) {
		for _, item := range items {
			places = append(places, FeedItem{ID: item.ID, AuthorID: item.AuthorID, CreatedAt: item.CreatedAt.UTC()})
		}
		return places
	}
	byID := func(a, b FeedItem) int { return cmp.Compare(a.ID, b.ID) }
	compared := 0
	same := func(what string, got, want any, err, wantErr error) {
		t.Helper()
		if err != nil || wantErr != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v, %v; want %v, %v", what, got, err, want, wantErr)
		}
		compared++
	}
	for reader := uint64(1); reader <= users; reader++ {
		for _, limit := range []int{1, 4, 11, 101} {
			positions := []*Position{nil}
			for range 3 {
				v := videos[random.IntN(len(videos))]
				positions = append(positions, &Position{CreatedAt: v.at, ID: v.id + random.Uint64N(3) - 1})
			}
			for _, position := range positions {
				got, err := f.repo.ListFollowingBig(f.ctx, reader, position, limit)
				want, wantErr := model.ListFollowingBig(f.ctx, reader, position, limit)
				same("ListFollowingBig", places(got), places(want), err, wantErr)
				got, err = f.repo.ListFollowing(f.ctx, reader, position, limit)
				want, wantErr = model.ListFollowing(f.ctx, reader, position, limit)
				same("ListFollowing", places(got), places(want), err, wantErr)
			}
			newest, err := f.repo.ListForInbox(f.ctx, reader, limit)
			wantNewest, wantErr := model.ListForInbox(f.ctx, reader, limit)
			same("ListForInbox", append([]Position{}, newest...), append([]Position{}, wantNewest...), err, wantErr)
			n, err := f.repo.CountFollowees(f.ctx, reader, limit)
			wantN, wantErr := model.CountFollowees(f.ctx, reader, limit)
			same("CountFollowees", n, wantN, err, wantErr)
			fans, err := f.repo.ListFans(f.ctx, reader, limit)
			wantFans, _ := model.ListFans(f.ctx, reader, users)
			if err != nil || len(fans) != min(limit, len(wantFans)) || slices.ContainsFunc(fans, func(fan uint64) bool { return !slices.Contains(wantFans, fan) }) {
				t.Fatalf("ListFans(%d, %d): got %v, %v; the fans are %v", reader, limit, fans, err, wantFans)
			}
		}
		var ids []uint64
		for range random.IntN(30) {
			ids = append(ids, random.Uint64N(uint64(len(videos))+20)) // some do not exist
		}
		got, err := f.repo.ListStillFollowed(f.ctx, reader, ids)
		want, wantErr := model.ListStillFollowed(f.ctx, reader, ids)
		slices.SortFunc(got, byID)
		slices.SortFunc(want, byID)
		same("ListStillFollowed", places(got), places(want), err, wantErr)
	}
	for id := uint64(1); id <= uint64(len(videos))+3; id++ {
		got, err := f.repo.FindPublished(f.ctx, id)
		want, wantErr := model.FindPublished(f.ctx, id)
		got.CreatedAt = got.CreatedAt.UTC()
		if !errors.Is(err, wantErr) || got.ID != want.ID || !got.CreatedAt.Equal(want.CreatedAt) || got.AuthorID != want.AuthorID || got.Big != want.Big {
			t.Fatalf("FindPublished(%d): got %+v, %v; want %+v, %v", id, got, err, want, wantErr)
		}
	}
	if compared < 1500 || len(model.big) < 5 || len(videos) < 150 {
		t.Fatalf("%d answers compared, %d big authors, %d videos", compared, len(model.big), len(videos))
	}

	// Every field of the page comes along, from both places a page is put together from.
	f.exec("DELETE FROM follows")
	f.exec("DELETE FROM big_authors")
	f.follow(1, 2)
	f.publish(fixtureVideo{9001, 2, base.Add(time.Hour)})
	want := FeedItem{ID: 9001, AuthorID: 2, Title: "video 9001", PlayURL: "/media/videos/f.mp4", CoverURL: "/cover.svg", CreatedAt: base.Add(time.Hour)}
	fromInbox, err := f.repo.ListStillFollowed(f.ctx, 1, []uint64{9001})
	if err != nil || len(fromInbox) != 1 {
		t.Fatalf("%v, %v", fromInbox, err)
	}
	if err := f.repo.MarkBigAuthor(f.ctx, 2); err != nil {
		t.Fatal(err)
	}
	fromBig, err := f.repo.ListFollowingBig(f.ctx, 1, nil, 1)
	if err != nil || len(fromBig) != 1 {
		t.Fatalf("%v, %v", fromBig, err)
	}
	for _, got := range []FeedItem{fromInbox[0], fromBig[0]} {
		got.CreatedAt = got.CreatedAt.UTC()
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}

// TestInboxQueriesReadLittle: reading a page from the inbox costs MySQL about the page's own rows, although the
// reader follows hundreds of authors with thousands of videos; the inbox is there for nothing else.
func TestInboxQueriesReadLittle(t *testing.T) {
	const authors, perAuthor, limit = 300, 10, 11
	f := newFollowingFixture(t, authors+1)
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	var videos []fixtureVideo
	for i := range authors * perAuthor {
		videos = append(videos, fixtureVideo{uint64(i + 1), uint64(i%authors + 1), base.Add(time.Duration(i) * time.Minute)})
	}
	f.publish(videos...)
	f.follow(authors+1, numbers(1, authors)...)
	for _, author := range []uint64{7, 8, 9} {
		if err := f.repo.MarkBigAuthor(f.ctx, author); err != nil {
			t.Fatal(err)
		}
	}
	f.exec("ANALYZE TABLE videos, follows, big_authors")
	var ids []uint64
	for id := range uint64(limit) {
		ids = append(ids, authors*perAuthor-id*7)
	}
	must := func(items []FeedItem, err error, want int) {
		t.Helper()
		if err != nil || len(items) != want {
			t.Fatalf("%d videos, %v; want %d", len(items), err, want)
		}
	}
	if read := f.test.RowsRead(t, func() {
		items, err := f.repo.ListStillFollowed(f.ctx, authors+1, ids)
		must(items, err, limit)
	}); read > 3*limit {
		t.Errorf("the rows of %d videos cost %d reads", limit, read)
	}
	if read := f.test.RowsRead(t, func() {
		items, err := f.repo.ListFollowingBig(f.ctx, authors+1, nil, limit)
		must(items, err, limit)
	}); read > 150 {
		t.Errorf("the newest videos of 3 big authors cost %d reads", read)
	}
	pull := f.test.RowsRead(t, func() {
		items, err := f.repo.ListFollowing(f.ctx, authors+1, nil, limit)
		must(items, err, limit)
	})
	if pull < 10*limit*3 {
		t.Errorf("without the inbox a page costs only %d reads: the test's data does not show the difference", pull)
	}
}

// TestBigAuthorsMigration: migration 013 creates the table that schema.sql has.
func TestBigAuthorsMigration(t *testing.T) {
	f := newFollowingFixture(t, 1)
	definition := func() string {
		t.Helper()
		var table, definition string
		if err := f.test.DB.QueryRowContext(f.ctx, "SHOW CREATE TABLE big_authors").Scan(&table, &definition); err != nil {
			t.Fatal(err)
		}
		return definition
	}
	want := definition()
	f.exec("DROP TABLE big_authors")
	migration, err := os.ReadFile("../../scripts/migrations/013_big_authors.sql")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(strings.TrimSuffix(strings.TrimSpace(string(migration)), ";"))
	if got := definition(); got != want {
		t.Fatalf("migration:\n%s\nschema.sql:\n%s", got, want)
	}
}

// TestInboxQueriesReportFailures: no query turns a failure into an empty answer.
func TestInboxQueriesReportFailures(t *testing.T) {
	f := newFollowingFixture(t, 1)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	for name, query := range map[string]func() error{
		"ListStillFollowed": func() error { _, err := f.repo.ListStillFollowed(ctx, 1, []uint64{1}); return err },
		"ListFollowingBig":  func() error { _, err := f.repo.ListFollowingBig(ctx, 1, nil, 1); return err },
		"CountFollowees":    func() error { _, err := f.repo.CountFollowees(ctx, 1, 1); return err },
		"ListForInbox":      func() error { _, err := f.repo.ListForInbox(ctx, 1, 1); return err },
		"FindPublished":     func() error { _, err := f.repo.FindPublished(ctx, 1); return err },
		"ListFans":          func() error { _, err := f.repo.ListFans(ctx, 1, 1); return err },
		"MarkBigAuthor":     func() error { return f.repo.MarkBigAuthor(ctx, 1) },
	} {
		if err := query(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if items, err := f.repo.ListStillFollowed(f.ctx, 1, nil); err != nil || len(items) != 0 {
		t.Errorf("no videos to look for: %v, %v", items, err)
	}
}
