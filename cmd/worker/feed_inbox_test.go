package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/feed"
	"gostream/internal/follow"
	"gostream/internal/mq"
	"gostream/internal/outbox"
	"gostream/internal/testutil/mysqltest"
)

type inboxHandlerFunc func(ctx context.Context, e outbox.Event) error

func (f inboxHandlerFunc) Handle(ctx context.Context, e outbox.Event) error { return f(ctx, e) }

// TestUpdateInbox: an event that can never be handled goes to the dead-letter queue, any other failure is tried
// again, and without Redis there are no inboxes, so that every event is done with.
func TestUpdateInbox(t *testing.T) {
	ctx := context.Background()
	event := outbox.Event{ID: 7, Type: outbox.TypeVideoPublished}
	down := errors.New("connection refused")
	for _, tc := range []struct {
		name     string
		err      error
		rejected bool
	}{
		{name: "handled"},
		{name: "never_possible", err: fmt.Errorf("%w: no video", feed.ErrInvalidEvent), rejected: true},
		{name: "not_now", err: down},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got outbox.Event
			err := updateInbox(inboxHandlerFunc(func(_ context.Context, e outbox.Event) error { got = e; return tc.err }))(ctx, event)
			if !errors.Is(err, tc.err) || errors.Is(err, mq.ErrReject) != tc.rejected || got.ID != 7 {
				t.Fatalf("got %v for event %+v", err, got)
			}
		})
	}
	writer := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(writer) })
	inboxes, closeInboxes := newFanout(nil, config.RedisConfig{})
	defer closeInboxes()
	if inboxes != nil {
		t.Fatalf("without Redis there must be a nil interface, got %T", inboxes)
	}
	if err := updateInbox(inboxes)(ctx, event); err != nil {
		t.Fatal(err)
	}
}

// pageSources remembers where the last page of the following feed came from.
type pageSources struct {
	mu   sync.Mutex
	last string
}

func (s *pageSources) Page(source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = source
}

func (*pageSources) Build(string) {}

// TestWorkerKeepsTheInboxes runs the whole worker against a real MySQL and RabbitMQ, and a Redis in memory. A
// reader who follows many authors gets the pages from the inbox and sees new videos and newly followed authors
// there. While the worker is gone, the inbox is soon no longer trusted, and the pages show new videos all the same;
// when the worker is back, it catches up first, and then the inbox is used again.
// GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL must point to disposable servers.
func TestWorkerKeepsTheInboxes(t *testing.T) {
	amqpURL := os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if amqpURL == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	test := mysqltest.New(t)
	writer, logger := log.Writer(), slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	t.Cleanup(func() { slog.SetDefault(logger); log.SetOutput(writer) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		t.Fatal("cannot connect to the disposable RabbitMQ")
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := mq.DeclareTopology(ch); err != nil {
		t.Fatal(err)
	}
	for _, queue := range []string{mq.FeedInboxQueue, mq.DeadLetterQueue} {
		if _, err := ch.QueuePurge(queue, false); err != nil {
			t.Fatal(err)
		}
	}

	// The reader is user 1 and follows users 2 to 102; user 103 published long ago and is followed later.
	const reader, newcomer = 1, 103
	var users, follows []string
	for id := 1; id <= newcomer; id++ {
		users = append(users, fmt.Sprintf("(%d, 'inbox_user_%d', 'x')", id, id))
		if id != reader && id != newcomer {
			follows = append(follows, fmt.Sprintf("(%d, %d)", reader, id))
		}
	}
	db := database.WrapSQL(test.DB)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	insert := func(query string) {
		t.Helper()
		_, err := test.DB.ExecContext(ctx, query)
		must(err)
	}
	insert("INSERT INTO users (id, username, password_hash) VALUES " + strings.Join(users, ", "))
	insert("INSERT INTO follows (follower_id, followee_id) VALUES " + strings.Join(follows, ", "))
	insert(`INSERT INTO videos (id, author_id, title, play_url, cover_url, created_at) VALUES
		(1, 2, 'old', '/media/videos/a.mp4', '/cover.svg', NOW() - INTERVAL 3 DAY),
		(2, 3, 'old', '/media/videos/a.mp4', '/cover.svg', NOW() - INTERVAL 1 DAY),
		(3, 103, 'old', '/media/videos/a.mp4', '/cover.svg', NOW() - INTERVAL 2 DAY)`)
	publish := func(id, author uint64) { // what the API does
		t.Helper()
		must(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (?, ?, 'new', '/media/videos/a.mp4', '/cover.svg')", id, author).Error; err != nil {
				return err
			}
			return outbox.Add(tx, outbox.TypeVideoPublished, outbox.VideoPublished{VideoID: id, AuthorID: author})
		}))
	}

	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	sources := &pageSources{}
	inboxes := feed.NewInboxes(&feed.GORMRepository{DB: db}, feed.NewRedisInbox(client), sources)
	expect := func(when, source string, want ...uint64) {
		t.Helper()
		items, err := inboxes.Page(ctx, reader, nil, 10)
		must(err)
		var got []uint64
		for _, item := range items {
			got = append(got, item.ID)
		}
		if sources.last != source || !slices.Equal(got, want) {
			t.Fatalf("%s: videos %v from %q, want %v from %q", when, got, sources.last, want, source)
		}
	}
	// eventually reads until the page comes from the inbox and shows these videos.
	eventually := func(what string, want ...uint64) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			items, err := inboxes.Page(ctx, reader, nil, 10)
			must(err)
			var got []uint64
			for _, item := range items {
				got = append(got, item.ID)
			}
			if sources.last == feed.SourceInbox && slices.Equal(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: videos %v from %q, want %v from the inbox", what, got, sources.last, want)
			}
		}
	}
	start := func() (stop func()) {
		workerCtx, cancelWorker := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- run(workerCtx, config.WorkerConfig{DSN: test.DSN, AMQPURL: amqpURL, Redis: config.RedisConfig{Addr: server.Addr()}}, func(relay *outbox.Relay, _ ...*mq.Consumer) {
				if relay.Heartbeat <= 0 || 3*relay.Heartbeat >= feed.PushValid {
					t.Errorf("a heartbeat every %v: two may be lost before the inboxes, valid for %v, are given up", relay.Heartbeat, feed.PushValid)
				}
				relay.PollInterval, relay.Heartbeat = 50*time.Millisecond, 200*time.Millisecond
			})
		}()
		return func() {
			t.Helper()
			cancelWorker()
			select {
			case err := <-done:
				must(err)
			case <-time.After(5 * time.Second):
				t.Fatal("the worker did not stop after its context was canceled")
			}
		}
	}

	expect("before the worker has ever run", feed.SourceStale, 2, 1)
	stop := start()
	eventually("the worker runs", 2, 1)
	publish(10, 50)
	eventually("a new video", 10, 2, 1)
	// The API drops the inbox itself; here only the event tells of the new follow.
	must((&follow.GORMRepository{DB: db}).Follow(ctx, reader, newcomer))
	eventually("a newly followed author", 10, 2, 3, 1)
	stop()

	publish(11, 60)
	server.FastForward(feed.PushValid)
	expect("the worker has been gone for 10 seconds", feed.SourceStale, 11, 10, 2, 3, 1)
	stop = start()
	eventually("the worker is back", 11, 10, 2, 3, 1)
	stop()
	if message, found, err := ch.Get(mq.DeadLetterQueue, true); err != nil || found {
		t.Fatalf("nothing belongs in the dead-letter queue: %s, %v", message.Body, err)
	}
}
