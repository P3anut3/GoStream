package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"gostream/internal/outbox"
)

// memoryFollowing knows what MySQL knows about authors, followers and videos, and answers the queries of the
// following feed from it, in the plainest way there is.
type memoryFollowing struct {
	mu      sync.Mutex
	follows map[[2]uint64]bool // reader, author
	big     map[uint64]bool
	videos  []FeedItem
	asked   []string                 // the queries so far
	answer  func(query string) error // what happens to a query, called without the lock; nil: it just works
}

func newMemoryFollowing() *memoryFollowing {
	return &memoryFollowing{follows: make(map[[2]uint64]bool), big: make(map[uint64]bool)}
}

func (r *memoryFollowing) ask(query string) error {
	r.mu.Lock()
	r.asked = append(r.asked, query)
	answer := r.answer
	r.mu.Unlock()
	if answer == nil {
		return nil
	}
	return answer(query)
}

// queries returns the queries since the last call.
func (r *memoryFollowing) queries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	asked := r.asked
	r.asked = nil
	return asked
}

func (r *memoryFollowing) change(do func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	do()
}

// feed is the plain truth: every video that passes, newest first.
func (r *memoryFollowing) feed(passes func(FeedItem) bool) []FeedItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := make([]FeedItem, 0)
	for _, video := range newestFirst(r.videos) {
		if passes(video) {
			items = append(items, video)
		}
	}
	return items
}

func (r *memoryFollowing) page(position *Position, limit int, passes func(FeedItem) bool) []FeedItem {
	items := r.feed(func(video FeedItem) bool {
		return passes(video) && (position == nil || video.CreatedAt.Before(position.CreatedAt) ||
			video.CreatedAt.Equal(position.CreatedAt) && video.ID < position.ID)
	})
	return items[:min(limit, len(items))]
}

func (r *memoryFollowing) ListFollowing(_ context.Context, viewer uint64, position *Position, limit int) ([]FeedItem, error) {
	if err := r.ask("ListFollowing"); err != nil {
		return nil, err
	}
	return r.page(position, limit, func(v FeedItem) bool { return r.follows[[2]uint64{viewer, v.AuthorID}] }), nil
}

func (r *memoryFollowing) ListFollowingBig(_ context.Context, viewer uint64, position *Position, limit int) ([]FeedItem, error) {
	if err := r.ask("ListFollowingBig"); err != nil {
		return nil, err
	}
	return r.page(position, limit, func(v FeedItem) bool { return r.big[v.AuthorID] && r.follows[[2]uint64{viewer, v.AuthorID}] }), nil
}

// ListStillFollowed promises no order, so it returns the oldest first.
func (r *memoryFollowing) ListStillFollowed(_ context.Context, viewer uint64, ids []uint64) ([]FeedItem, error) {
	if err := r.ask("ListStillFollowed"); err != nil {
		return nil, err
	}
	items := r.feed(func(v FeedItem) bool { return slices.Contains(ids, v.ID) && r.follows[[2]uint64{viewer, v.AuthorID}] })
	slices.Reverse(items)
	return items, nil
}

func (r *memoryFollowing) CountFollowees(_ context.Context, user uint64, most int) (int, error) {
	if err := r.ask("CountFollowees"); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for pair := range r.follows {
		if pair[0] == user {
			n++
		}
	}
	return min(n, most), nil
}

func (r *memoryFollowing) ListForInbox(_ context.Context, user uint64, limit int) ([]Position, error) {
	if err := r.ask("ListForInbox"); err != nil {
		return nil, err
	}
	var newest []Position
	for _, v := range r.page(nil, limit, func(v FeedItem) bool { return !r.big[v.AuthorID] && r.follows[[2]uint64{user, v.AuthorID}] }) {
		newest = append(newest, Position{CreatedAt: v.CreatedAt, ID: v.ID})
	}
	return newest, nil
}

func (r *memoryFollowing) FindPublished(_ context.Context, id uint64) (PublishedVideo, error) {
	if err := r.ask("FindPublished"); err != nil {
		return PublishedVideo{}, err
	}
	found := r.feed(func(v FeedItem) bool { return v.ID == id })
	if len(found) == 0 {
		return PublishedVideo{}, ErrVideoNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return PublishedVideo{Position: Position{CreatedAt: found[0].CreatedAt, ID: id}, AuthorID: found[0].AuthorID, Big: r.big[found[0].AuthorID]}, nil
}

func (r *memoryFollowing) ListFans(_ context.Context, author uint64, limit int) ([]uint64, error) {
	if err := r.ask("ListFans"); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var fans []uint64
	for pair := range r.follows {
		if pair[1] == author && len(fans) < limit {
			fans = append(fans, pair[0])
		}
	}
	return fans, nil
}

func (r *memoryFollowing) MarkBigAuthor(_ context.Context, author uint64) error {
	if err := r.ask("MarkBigAuthor"); err != nil {
		return err
	}
	r.change(func() { r.big[author] = true })
	return nil
}

func (r *memoryFollowing) ListLatest(context.Context, *Position, int) ([]FeedItem, error) {
	return nil, errors.New("the following feed must not query the latest feed")
}

func (r *memoryFollowing) LoadMetadata(context.Context, []uint64, []uint64, uint64) (Metadata, error) {
	return Metadata{}, nil
}

// inboxCounts keeps the sources of the pages and the results of the builds, in order.
type inboxCounts struct {
	mu            sync.Mutex
	pages, builds []string
}

func (m *inboxCounts) Page(source string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pages = append(m.pages, source)
}

func (m *inboxCounts) Build(result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.builds = append(m.builds, result)
}

// take returns what was counted since the last call.
func (m *inboxCounts) take() (pages, builds []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pages, builds, m.pages, m.builds = m.pages, m.builds, nil, nil
	return pages, builds
}

// heavyReader follows authors 1 to 101, one more than a reader without an inbox may follow.
const heavyReader uint64 = 1000

type inboxesTest struct {
	t       *testing.T
	repo    *memoryFollowing
	store   *RedisInbox
	server  *miniredis.Miniredis
	metrics *inboxCounts
	inboxes *Inboxes
	inbox   inboxTest // the heavy reader's
}

// newInboxesTest prepares inboxes of up to size videos and lets the pushes be up to date.
func newInboxesTest(t *testing.T, size int) *inboxesTest {
	t.Helper()
	quietSlog(t)
	store, server := newTestInbox(t, size)
	repo, metrics := newMemoryFollowing(), &inboxCounts{}
	test := &inboxesTest{t: t, repo: repo, store: store, server: server, metrics: metrics,
		inboxes: NewInboxes(repo, store, metrics), inbox: inboxTest{t, store, heavyReader}}
	test.follow(heavyReader, 1, LightFollowees+1)
	test.inbox.alive()
	t.Cleanup(test.inboxes.builds.Wait)
	return test
}

func quietSlog(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
}

func (f *inboxesTest) follow(reader, first, last uint64) {
	f.repo.change(func() {
		for author := first; author <= last; author++ {
			f.repo.follows[[2]uint64{reader, author}] = true
		}
	})
}

// publish stores videos of one author in MySQL only; their IDs are also the seconds they were published in.
func (f *inboxesTest) publish(author uint64, ids ...uint64) {
	f.repo.change(func() {
		for _, id := range ids {
			f.repo.videos = append(f.repo.videos, FeedItem{ID: id, AuthorID: author, Title: fmt.Sprintf("video %d", id), CreatedAt: publishedAt(int(id))})
		}
	})
}

func (f *inboxesTest) remove(ids ...uint64) {
	f.repo.change(func() {
		f.repo.videos = slices.DeleteFunc(f.repo.videos, func(v FeedItem) bool { return slices.Contains(ids, v.ID) })
	})
}

func numbers(from, to uint64) (ids []uint64) {
	for id := from; id <= to; id++ {
		ids = append(ids, id)
	}
	return ids
}

// page reads one page and checks it against the plain truth; it returns where the page came from and what else
// was asked of MySQL for it. A build that it started is waited for.
func (f *inboxesTest) page(reader uint64, position *Position, n int) (source string, queries []string, items []FeedItem) {
	f.t.Helper()
	f.repo.queries()
	f.metrics.take()
	items, err := f.inboxes.Page(context.Background(), reader, position, n)
	if err != nil {
		f.t.Fatal(err)
	}
	pages, _ := f.metrics.take()
	queries = f.repo.queries()
	f.inboxes.builds.Wait()
	want := f.repo.page(position, n, func(v FeedItem) bool { return f.repo.follows[[2]uint64{reader, v.AuthorID}] })
	if !slices.Equal(items, want) {
		f.t.Fatalf("after %v: got %v, want %v (from %v)", position, feedIDs(items), feedIDs(want), pages)
	}
	if len(pages) != 1 {
		f.t.Fatalf("one page was counted as %v", pages)
	}
	return pages[0], queries, items
}

func (f *inboxesTest) expect(reader uint64, position *Position, n int, source string) {
	f.t.Helper()
	if got, _, _ := f.page(reader, position, n); got != source {
		f.t.Fatalf("the page after %v came from %q, want %q", position, got, source)
	}
}

// walk reads pages until the feed ends and returns where each of them came from.
func (f *inboxesTest) walk(reader uint64, n int) (sources []string) {
	f.t.Helper()
	var position *Position
	for {
		source, _, items := f.page(reader, position, n)
		sources = append(sources, source)
		if len(items) < n {
			return sources
		}
		position = &Position{CreatedAt: items[n-1].CreatedAt, ID: items[n-1].ID}
	}
}

// TestFollowingFeedFromTheInbox: the first page of a reader without an inbox comes from MySQL and has one built;
// from then on the pages come from it, and MySQL is only asked for their rows.
func TestFollowingFeedFromTheInbox(t *testing.T) {
	f := newInboxesTest(t, 20)
	for id := range uint64(12) {
		f.publish(id%101+1, id+1)
	}
	f.expect(heavyReader, nil, 5, SourceMissing)
	if _, builds := f.metrics.take(); !slices.Equal(builds, []string{BuildOK}) {
		t.Fatalf("builds %v", builds)
	}
	if source, queries, _ := f.page(heavyReader, nil, 5); source != SourceInbox || !slices.Equal(queries, []string{"ListStillFollowed", "ListFollowingBig"}) {
		t.Fatalf("the second page came from %q, asking %v", source, queries)
	}
	if got := f.walk(heavyReader, 5); !slices.Equal(got, []string{SourceInbox, SourceInbox, SourceInbox}) {
		t.Fatalf("12 videos, 5 at a time: %v", got)
	}
	f.publish(50, 13)
	f.inbox.push(at(13, 13))
	f.expect(heavyReader, nil, 5, SourceInbox)
}

// TestFollowingFeedBeyondTheInbox: what is older than the inbox's window comes from MySQL.
func TestFollowingFeedBeyondTheInbox(t *testing.T) {
	f := newInboxesTest(t, 10)
	f.publish(3, numbers(1, 25)...)
	f.expect(heavyReader, nil, 4, SourceMissing)
	want := []string{SourceInbox, SourceInbox, SourceBeyond, SourceBeyond, SourceBeyond, SourceBeyond, SourceBeyond}
	if got := f.walk(heavyReader, 4); !slices.Equal(got, want) {
		t.Fatalf("25 videos, 4 at a time, 10 of them in the inbox: %v, want %v", got, want)
	}
}

// TestFollowingFeedSkipsWhatIsGone: nobody takes deleted videos and those of authors the reader no longer follows
// out of the inbox. They are left out while reading, and the page is filled up with what comes after them.
func TestFollowingFeedSkipsWhatIsGone(t *testing.T) {
	f := newInboxesTest(t, 30)
	f.publish(1, numbers(1, 10)...)
	f.publish(2, numbers(11, 20)...)
	f.publish(3, numbers(21, 25)...)
	f.expect(heavyReader, nil, 5, SourceMissing)
	f.remove(25, 23, 9)
	source, queries, _ := f.page(heavyReader, nil, 5)
	if want := []string{"ListStillFollowed", "ListStillFollowed", "ListFollowingBig"}; source != SourceInbox || !slices.Equal(queries, want) {
		t.Fatalf("two of the first five are gone: from %q, asking %v", source, queries)
	}
	f.repo.change(func() { delete(f.repo.follows, [2]uint64{heavyReader, 2}) })
	if source, queries, _ := f.page(heavyReader, nil, 5); source != SourceInbox || len(queries) != 3 {
		t.Fatalf("12 of the first 15 are gone: the rest must come at once, from %q, asking %v", source, queries)
	}
	if got := f.walk(heavyReader, 5); slices.ContainsFunc(got, func(s string) bool { return s != SourceInbox }) {
		t.Fatalf("pages from %v", got)
	}
	// Everything in a full window is gone: only MySQL knows what comes after it.
	f = newInboxesTest(t, 10)
	f.publish(1, numbers(1, 5)...)
	f.publish(2, numbers(11, 20)...)
	f.expect(heavyReader, nil, 5, SourceMissing)
	f.repo.change(func() { delete(f.repo.follows, [2]uint64{heavyReader, 2}) })
	f.expect(heavyReader, nil, 5, SourceBeyond)
}

// TestFollowingFeedWithBigAuthors: videos of authors with too many fans are in no inbox and are added while reading.
func TestFollowingFeedWithBigAuthors(t *testing.T) {
	f := newInboxesTest(t, 30)
	f.publish(1, 2, 4, 6, 8, 10)
	f.publish(2, 1, 3, 5, 7, 9)
	f.repo.change(func() { f.repo.big[2] = true; f.repo.big[200] = true })
	f.publish(200, 11) // big, but the reader does not follow them
	f.expect(heavyReader, nil, 3, SourceMissing)
	if got := f.inbox.members(); !slices.Equal(got, members(sentinelEnd, 2, 4, 6, 8, 10)) {
		t.Fatalf("a big author's videos do not belong in the inbox: %q", got)
	}
	if got := f.walk(heavyReader, 3); !slices.Equal(got, []string{SourceInbox, SourceInbox, SourceInbox, SourceInbox}) {
		t.Fatalf("pages from %v", got)
	}
	// Author 1 gets too many fans later: the old videos are still in the inbox and come from both places.
	f.repo.change(func() { f.repo.big[1] = true })
	f.publish(1, 12)
	if got := f.walk(heavyReader, 3); !slices.Equal(got, []string{SourceInbox, SourceInbox, SourceInbox, SourceInbox}) {
		t.Fatalf("pages from %v", got)
	}
}

// TestFollowingFeedWithoutAnInbox: everybody gets the right page, whatever is wrong with the inbox.
func TestFollowingFeedWithoutAnInbox(t *testing.T) {
	t.Run("a_reader_who_follows_few", func(t *testing.T) {
		f := newInboxesTest(t, 20)
		const reader = 2000
		f.follow(reader, 1, LightFollowees)
		f.publish(5, 1, 2, 3)
		f.expect(reader, nil, 2, SourceMissing)
		if f.server.Exists(inboxKey(reader)) {
			t.Fatal("a reader who follows 100 authors needs no inbox")
		}
		f.server.Close() // not even asked again
		f.expect(reader, nil, 2, SourceLight)
	})
	t.Run("one_author_more", func(t *testing.T) {
		f := newInboxesTest(t, 20)
		f.publish(5, 1, 2, 3)
		f.expect(heavyReader, nil, 2, SourceMissing)
		f.expect(heavyReader, nil, 2, SourceInbox)
	})
	t.Run("the_pushes_are_behind", func(t *testing.T) {
		f := newInboxesTest(t, 20)
		f.publish(5, 1, 2, 3)
		f.expect(heavyReader, nil, 2, SourceMissing)
		f.publish(6, 4) // and nobody pushes it
		f.server.FastForward(PushValid)
		if source, queries, _ := f.page(heavyReader, nil, 2); source != SourceStale || !slices.Equal(queries, []string{"ListFollowing"}) {
			t.Fatalf("from %q, asking %v", source, queries)
		}
		f.inbox.drop()
		f.expect(heavyReader, nil, 2, SourceStale)
		if f.server.Exists(inboxKey(heavyReader)) {
			t.Fatal("no inbox is worth building while it could not be used")
		}
	})
	t.Run("redis_is_down", func(t *testing.T) {
		f := newInboxesTest(t, 20)
		f.publish(5, 1, 2, 3)
		f.expect(heavyReader, nil, 2, SourceMissing)
		f.server.Close()
		f.expect(heavyReader, nil, 2, SourceError)
	})
	for _, query := range []string{"ListStillFollowed", "ListFollowingBig"} {
		t.Run(query+"_fails", func(t *testing.T) {
			f := newInboxesTest(t, 20)
			f.publish(5, 1, 2, 3)
			f.expect(heavyReader, nil, 2, SourceMissing)
			failure := errors.New("lost connection")
			f.repo.change(func() {
				f.repo.answer = func(asked string) error {
					if asked == query {
						return failure
					}
					return nil
				}
			})
			f.expect(heavyReader, nil, 2, SourceError)
			f.repo.change(func() { f.repo.answer = func(string) error { return failure } })
			if items, err := f.inboxes.Page(context.Background(), heavyReader, nil, 2); !errors.Is(err, failure) || items != nil {
				t.Fatalf("MySQL is down: %v, %v", items, err)
			}
		})
	}
	t.Run("without_metrics", func(t *testing.T) {
		f := newInboxesTest(t, 20)
		f.publish(5, 1, 2, 3)
		f.inboxes = NewInboxes(f.repo, f.store, nil)
		for range 2 {
			items, err := f.inboxes.Page(context.Background(), heavyReader, nil, 2)
			f.inboxes.builds.Wait()
			if err != nil || !slices.Equal(feedIDs(items), []uint64{3, 2}) {
				t.Fatalf("%v, %v", feedIDs(items), err)
			}
		}
	})
}

// TestInboxesAreBuiltInTheBackground: no page waits for a build, a reader has one build at a time, and only a few
// readers have one at once.
func TestInboxesAreBuiltInTheBackground(t *testing.T) {
	f := newInboxesTest(t, 20)
	f.publish(5, 1, 2, 3)
	for reader := heavyReader + 1; reader <= heavyReader+5; reader++ {
		f.follow(reader, 1, LightFollowees+1)
	}
	release := make(chan struct{})
	f.repo.change(func() {
		f.repo.answer = func(query string) error {
			if query == "CountFollowees" {
				<-release
			}
			return nil
		}
	})
	read := func(reader uint64) {
		t.Helper()
		if items, err := f.inboxes.Page(context.Background(), reader, nil, 2); err != nil || !slices.Equal(feedIDs(items), []uint64{3, 2}) {
			t.Fatalf("%v, %v", feedIDs(items), err)
		}
	}
	for reader := heavyReader; reader <= heavyReader+5; reader++ { // six readers, each of them again and again
		for range 3 {
			read(reader)
		}
	}
	close(release)
	f.inboxes.builds.Wait()
	pages, builds := f.metrics.take()
	if len(pages) != 18 || slices.ContainsFunc(pages, func(s string) bool { return s != SourceMissing }) || !slices.Equal(builds, []string{BuildOK, BuildOK, BuildOK, BuildOK}) {
		t.Fatalf("pages %v, builds %v; want 18 missing ones and %d builds", pages, builds, maxBuilds)
	}
	for reader := heavyReader; reader <= heavyReader+5; reader++ {
		read(reader)
		f.inboxes.builds.Wait()
	}
	if pages, builds := f.metrics.take(); !slices.Equal(pages, []string{SourceInbox, SourceInbox, SourceInbox, SourceInbox, SourceMissing, SourceMissing}) ||
		!slices.Equal(builds, []string{BuildOK, BuildOK}) {
		t.Fatalf("afterwards: pages %v, builds %v", pages, builds)
	}
}

// TestInboxBuildResults: what becomes of a build when something goes wrong or changes on the way.
func TestInboxBuildResults(t *testing.T) {
	failure := errors.New("lost connection")
	for _, tc := range []struct {
		name  string
		query string // before this query is answered, change happens
		do    func(f *inboxesTest) error
		want  string
	}{
		{"the_followees_cannot_be_counted", "CountFollowees", func(*inboxesTest) error { return failure }, BuildError},
		{"the_videos_cannot_be_read", "ListForInbox", func(*inboxesTest) error { return failure }, BuildError},
		{"redis_fails_before_the_claim", "CountFollowees", func(f *inboxesTest) error { f.server.SetError("busy"); return nil }, BuildError},
		{"redis_fails_after_the_claim", "ListForInbox", func(f *inboxesTest) error { f.server.SetError("busy"); return nil }, BuildError},
		{"the_reader_follows_somebody_new", "ListForInbox", func(f *inboxesTest) error {
			defer f.inboxes.Followed(context.Background(), heavyReader)
			f.follow(heavyReader, 300, 300)
			return nil
		}, BuildLost},
		{"another_process_was_faster", "CountFollowees", func(f *inboxesTest) error { f.inbox.build(each(3, 2, 1)); return nil }, BuildLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInboxesTest(t, 20)
			f.publish(5, 1, 2, 3)
			f.publish(300, 4)
			f.repo.change(func() {
				f.repo.answer = func(query string) error {
					if query == tc.query {
						return tc.do(f)
					}
					return nil
				}
			})
			if _, err := f.inboxes.Page(context.Background(), heavyReader, nil, 2); err != nil {
				t.Fatal(err)
			}
			f.inboxes.builds.Wait()
			if _, builds := f.metrics.take(); !slices.Equal(builds, []string{tc.want}) {
				t.Fatalf("builds %v, want %q", builds, tc.want)
			}
			// Once nothing is in the way, the next page has the inbox built, and the one after it comes from there.
			f.repo.change(func() { f.repo.answer = nil })
			f.server.SetError("")
			f.page(heavyReader, nil, 2)
			f.expect(heavyReader, nil, 2, SourceInbox)
		})
	}
}

// TestFollowedDropsTheInbox: the new author's older videos show at once, even if the reader's request has ended.
func TestFollowedDropsTheInbox(t *testing.T) {
	f := newInboxesTest(t, 20)
	f.publish(5, 1, 3)
	f.publish(300, 2)
	f.expect(heavyReader, nil, 5, SourceMissing)
	f.expect(heavyReader, nil, 5, SourceInbox)
	f.follow(heavyReader, 300, 300)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	f.inboxes.Followed(canceled, heavyReader)
	f.expect(heavyReader, nil, 5, SourceMissing)
	f.expect(heavyReader, nil, 5, SourceInbox)
	f.server.Close()
	f.inboxes.Followed(context.Background(), heavyReader) // only logs: the follow itself has succeeded
}

// TestFollowingFeedThroughTheService: the service reads the following feed from the inboxes and nothing else.
func TestFollowingFeedThroughTheService(t *testing.T) {
	f := newInboxesTest(t, 20)
	f.publish(5, numbers(1, 9)...)
	service := NewService(f.repo, testCursorCodec(t), nil, nil)
	service.UseInboxes(f.inboxes)
	walk := func() (ids []uint64) {
		t.Helper()
		token := ""
		for {
			page, err := service.ListFollowing(context.Background(), 4, token, heavyReader)
			if err != nil {
				t.Fatal(err)
			}
			f.inboxes.builds.Wait()
			ids = append(ids, feedIDs(page.Videos)...)
			if token = page.NextCursor; !page.HasMore {
				return ids
			}
		}
	}
	want := numbers(1, 9)
	slices.Reverse(want)
	if got := walk(); !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if pages, _ := f.metrics.take(); !slices.Equal(pages, []string{SourceMissing, SourceInbox, SourceInbox}) {
		t.Fatalf("pages from %v", pages)
	}
}

// TestFollowingFeedMatchesMySQL lets readers read while authors publish, videos disappear, readers follow and
// unfollow, authors get too many fans and inboxes expire, all at random. The worker is some events behind most of
// the time. A page may lack a video whose push is still to come, and nothing else, ever.
func TestFollowingFeedMatchesMySQL(t *testing.T) {
	const readers, authors = 3, LightFollowees + 60
	ctx := context.Background()
	random := rand.New(rand.NewPCG(12, 22))
	f := newInboxesTest(t, 12)
	fanout := &Fanout{Repository: f.repo, Inbox: f.store, MostFans: 2}
	// Everybody follows more than LightFollowees authors all the time; about half of the authors have all three
	// readers as fans, which is one too many here.
	following := func(reader uint64) (n int) {
		for pair, follows := range f.repo.follows {
			if follows && pair[0] == reader {
				n++
			}
		}
		return n
	}
	for reader := heavyReader; reader < heavyReader+readers; reader++ {
		f.follow(reader, 1, LightFollowees+1)
		for range authors {
			if author := 1 + random.Uint64N(authors); following(reader) < LightFollowees+25 {
				f.follow(reader, author, author)
			}
		}
	}
	type queued struct {
		event outbox.Event
		video uint64
	}
	var queue []queued
	send := func(eventType string, payload any, video uint64) {
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		queue = append(queue, queued{outbox.Event{ID: 1, Type: eventType, Payload: body}, video})
	}
	reader := func() uint64 { return heavyReader + random.Uint64N(readers) }
	author := func() uint64 { return 1 + random.Uint64N(authors) }
	var lastID uint64
	clock := 0
	sources := make(map[string]int)
	for step := range 4000 {
		switch action := random.IntN(20); {
		case action < 8:
			lastID++
			clock += random.IntN(2) // some share a second
			video := FeedItem{ID: lastID, AuthorID: author(), CreatedAt: publishedAt(clock)}
			if random.IntN(4) == 0 {
				video.CreatedAt = publishedAt(max(1, clock-random.IntN(8))) // its transaction took a while
			}
			f.repo.change(func() { f.repo.videos = append(f.repo.videos, video) })
			send(outbox.TypeVideoPublished, outbox.VideoPublished{VideoID: video.ID, AuthorID: video.AuthorID}, video.ID)
		case action < 10:
			if newest := f.repo.feed(func(FeedItem) bool { return true }); len(newest) > 0 {
				f.remove(newest[random.IntN(min(len(newest), 15))].ID)
			}
		case action < 12:
			pair := [2]uint64{reader(), author()}
			f.repo.change(func() {
				if following(pair[0]) > LightFollowees+1 {
					delete(f.repo.follows, pair)
				}
			})
		case action < 15:
			pair := [2]uint64{reader(), author()}
			already := false
			f.repo.change(func() { already = f.repo.follows[pair]; f.repo.follows[pair] = true })
			if !already {
				send(outbox.TypeFollowCreated, outbox.FollowCreated{FollowerID: pair[0], FolloweeID: pair[1]}, 0)
				f.inboxes.Followed(ctx, pair[0])
			}
		case action == 15 && random.IntN(4) == 0:
			f.server.Del(inboxKey(reader()))
		default: // the worker handles some of what waits
			for range min(len(queue), 1+random.IntN(6)) {
				if err := fanout.Handle(ctx, queue[0].event); err != nil {
					t.Fatal(err)
				}
				queue = queue[1:]
			}
		}
		f.inbox.alive()
		// Read a few pages of one reader; builds go on in the background meanwhile.
		who, n := reader(), 1+random.IntN(7)
		var position *Position
		for range 1 + random.IntN(4) {
			got, err := f.inboxes.Page(ctx, who, position, n)
			if err != nil {
				t.Fatal(err)
			}
			late := func(id uint64) bool {
				return slices.ContainsFunc(queue, func(q queued) bool { return q.video == id }) &&
					!slices.ContainsFunc(got, func(v FeedItem) bool { return v.ID == id })
			}
			want := f.repo.page(position, n, func(v FeedItem) bool { return f.repo.follows[[2]uint64{who, v.AuthorID}] && !late(v.ID) })
			if !slices.Equal(got, want) {
				t.Fatalf("step %d, reader %d, %d after %v: got %v, want %v; %d events wait", step, who, n, position, feedIDs(got), feedIDs(want), len(queue))
			}
			if len(got) < n {
				break
			}
			position = &Position{CreatedAt: got[n-1].CreatedAt, ID: got[n-1].ID}
		}
		if random.IntN(3) == 0 {
			f.inboxes.builds.Wait()
		}
	}
	f.inboxes.builds.Wait()
	pages, builds := f.metrics.take()
	for _, source := range pages {
		sources[source]++
	}
	results := make(map[string]int)
	for _, result := range builds {
		results[result]++
	}
	t.Logf("pages %v, builds %v, %d big authors, %d videos", sources, results, len(f.repo.big), len(f.repo.videos))
	if sources[SourceInbox] < 1000 || sources[SourceBeyond] < 100 || results[BuildOK] < 100 || sources[SourceError]+sources[SourceStale] > 0 || len(f.repo.big) < 10 {
		t.Fatal("the test hardly used the inboxes")
	}
}
