package feed

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gostream/internal/outbox"
)

func event(eventType, payload string) outbox.Event {
	return outbox.Event{ID: 1, Type: eventType, Payload: []byte(payload), CreatedAt: time.Now()}
}

func publishedEvent(video, author uint64) outbox.Event {
	return event(outbox.TypeVideoPublished, fmt.Sprintf(`{"video_id":%d,"author_id":%d}`, video, author))
}

// TestFanoutPushesToTheFans: a new video goes into the inboxes of the author's fans, at the time MySQL has for it,
// and nowhere else; doing it again changes nothing.
func TestFanoutPushesToTheFans(t *testing.T) {
	ctx := context.Background()
	f := newInboxesTest(t, 20)
	fanout := &Fanout{Repository: f.repo, Inbox: f.store}
	f.follow(2000, 1, 1)
	f.follow(2001, 2, 2)
	other := inboxTest{t, f.store, 2001}
	f.publish(1, 1)
	f.inbox.build(each(1))
	other.build(nil)
	f.publish(1, 5)
	for range 2 {
		if err := fanout.Handle(ctx, publishedEvent(5, 1)); err != nil {
			t.Fatal(err)
		}
	}
	entries, state, err := f.store.Entries(ctx, heavyReader, nil, 10)
	if err != nil || state != InboxEnd || !slices.Equal(entryIDs(entries), []uint64{5, 1}) || !entries[0].CreatedAt.Equal(publishedAt(5)) {
		t.Fatalf("the fan's inbox: %v, state %d, %v", entries, state, err)
	}
	if got := other.members(); !slices.Equal(got, members(sentinelEnd)) || f.server.Exists(inboxKey(2000)) {
		t.Fatalf("somebody else's inbox: %q; a fan without one got one: %v", got, f.server.Exists(inboxKey(2000)))
	}
	// The video is gone before its push: nothing to do.
	if err := fanout.Handle(ctx, publishedEvent(77, 1)); err != nil || len(f.inbox.members()) != 3 {
		t.Fatalf("a deleted video: %v, inbox %q", err, f.inbox.members())
	}
}

// TestFanoutStopsPushingForBigAuthors: up to MostFans fans a video is pushed; with one more the author is marked,
// and from then on the fans are not even looked up.
func TestFanoutStopsPushingForBigAuthors(t *testing.T) {
	ctx := context.Background()
	f := newInboxesTest(t, 20)
	fanout := &Fanout{Repository: f.repo, Inbox: f.store, MostFans: 3}
	f.inbox.build(nil)
	handle := func(video uint64) []string {
		t.Helper()
		f.publish(1, video)
		f.repo.queries()
		if err := fanout.Handle(ctx, publishedEvent(video, 1)); err != nil {
			t.Fatal(err)
		}
		return f.repo.queries()
	}
	f.follow(2000, 1, 1)
	f.follow(2001, 1, 1)
	if got := handle(1); !slices.Equal(got, []string{"FindPublished", "ListFans"}) || !slices.Equal(f.inbox.members(), members(sentinelEnd, 1)) {
		t.Fatalf("three fans: asked %v, inbox %q", got, f.inbox.members())
	}
	f.follow(2002, 1, 1)
	if got := handle(2); !slices.Equal(got, []string{"FindPublished", "ListFans", "MarkBigAuthor"}) || !f.repo.big[1] {
		t.Fatalf("four fans: asked %v, big %v", got, f.repo.big)
	}
	if got := handle(3); !slices.Equal(got, []string{"FindPublished"}) {
		t.Fatalf("a big author: asked %v", got)
	}
	if got := f.inbox.members(); !slices.Equal(got, members(sentinelEnd, 1)) {
		t.Fatalf("a big author's videos are not pushed: %q", got)
	}
	f.expect(heavyReader, nil, 5, SourceInbox) // and the page has them all the same
	if MostFans != 10000 || (&Fanout{Repository: f.repo, Inbox: f.store}).Handle(ctx, publishedEvent(3, 1)) != nil {
		t.Fatal("the default limit")
	}
	f.repo.change(func() { clear(f.repo.big) })
	f.repo.queries()
	if err := (&Fanout{Repository: f.repo, Inbox: f.store}).Handle(ctx, publishedEvent(3, 1)); err != nil || slices.Contains(f.repo.queries(), "MarkBigAuthor") {
		t.Fatalf("without a limit of its own, four fans are not too many: %v", err)
	}
}

// TestFanoutFollowsAndHeartbeats: a new follow drops the follower's inbox, a heartbeat makes the inboxes usable.
func TestFanoutFollowsAndHeartbeats(t *testing.T) {
	ctx := context.Background()
	f := newInboxesTest(t, 20)
	fanout := &Fanout{Repository: f.repo, Inbox: f.store}
	other := inboxTest{t, f.store, 1}
	f.inbox.build(each(1))
	other.build(each(1))
	if err := fanout.Handle(ctx, event(outbox.TypeFollowCreated, fmt.Sprintf(`{"follower_id":%d,"followee_id":1}`, heavyReader))); err != nil {
		t.Fatal(err)
	}
	if f.server.Exists(inboxKey(heavyReader)) || !f.server.Exists(inboxKey(1)) {
		t.Fatal("the follower's inbox, and only that, must be dropped")
	}
	f.server.Del(pushAliveKey)
	if err := fanout.Handle(ctx, event(outbox.TypeHeartbeat, fmt.Sprintf(`{"until":%d}`, time.Now().Add(-3*time.Second).UnixMilli()))); err != nil {
		t.Fatal(err)
	}
	if ttl := f.server.TTL(pushAliveKey); ttl > 7*time.Second || ttl < 6*time.Second {
		t.Fatalf("three seconds behind: valid for %v, want 7 seconds", ttl)
	}
}

// TestFanoutErrors: an event that can never be handled is told apart from a failure that will pass, and a failure in
// the middle of a push is reported, so that the whole push is done again.
func TestFanoutErrors(t *testing.T) {
	ctx := context.Background()
	f := newInboxesTest(t, 20)
	fanout := &Fanout{Repository: f.repo, Inbox: f.store, MostFans: 1}
	for _, bad := range []outbox.Event{
		event(outbox.TypeVideoPublished, `{"author_id":1}`), event(outbox.TypeVideoPublished, `{"video_id":"x"}`),
		event(outbox.TypeFollowCreated, `{"followee_id":1}`), event(outbox.TypeFollowCreated, `nothing`),
		event(outbox.TypeHeartbeat, `{}`), event(outbox.TypeHeartbeat, `{"until":-5}`), event(outbox.TypeHeartbeat, `[]`),
		event(outbox.TypeLikeCreated, `{"video_id":1}`), event("", `{}`),
	} {
		if err := fanout.Handle(ctx, bad); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s %s: %v", bad.Type, bad.Payload, err)
		}
	}
	f.publish(1, 1)
	f.follow(2000, 1, 1) // two fans, one too many
	failure := errors.New("lost connection")
	for _, failing := range []string{"FindPublished", "ListFans", "MarkBigAuthor"} {
		f.repo.change(func() {
			f.repo.answer = func(query string) error {
				if query == failing {
					return failure
				}
				return nil
			}
		})
		if err := fanout.Handle(ctx, publishedEvent(1, 1)); !errors.Is(err, failure) || errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s fails: %v", failing, err)
		}
	}
	f.repo.change(func() { f.repo.answer = nil; clear(f.repo.big) })
	f.server.SetError("LOADING Redis is loading the dataset in memory")
	fanout.MostFans = 2
	for _, e := range []outbox.Event{publishedEvent(1, 1), event(outbox.TypeFollowCreated, `{"follower_id":1}`),
		event(outbox.TypeHeartbeat, fmt.Sprintf(`{"until":%d}`, time.Now().UnixMilli()))} {
		if err := fanout.Handle(ctx, e); err == nil || errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s while Redis fails: %v", e.Type, err)
		}
	}
}

// TestFanoutGivesUp: a query that hangs is given up after a while, so that the event is tried again.
func TestFanoutGivesUp(t *testing.T) {
	f := newInboxesTest(t, 20)
	deadline := make(chan time.Duration, 1)
	fanout := &Fanout{Repository: hangingRepository{f.repo, deadline}, Inbox: f.store}
	_ = fanout.Handle(context.Background(), publishedEvent(1, 1))
	if left := <-deadline; left <= 0 || left > fanoutTimeout {
		t.Fatalf("a query may take %v, want at most %v", left, fanoutTimeout)
	}
}

// hangingRepository reports how long a query may take.
type hangingRepository struct {
	*memoryFollowing
	deadline chan time.Duration
}

func (r hangingRepository) FindPublished(ctx context.Context, _ uint64) (PublishedVideo, error) {
	until, limited := ctx.Deadline()
	if !limited {
		r.deadline <- 0
	} else {
		r.deadline <- time.Until(until)
	}
	return PublishedVideo{}, ErrVideoNotFound
}
