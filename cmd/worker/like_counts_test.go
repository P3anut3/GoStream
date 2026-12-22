package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/mq"
	"gostream/internal/outbox"
	"gostream/internal/testutil/mysqltest"
	"gostream/internal/video"
)

// fakeCounts records what is counted and answers with the errors in turn.
type fakeCounts struct {
	mu        sync.Mutex
	recounted [][]uint64
	at        []time.Time // when Reconcile was called
	fixed     []int
	errs      []error
}

func (f *fakeCounts) Recount(_ context.Context, ids []uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recounted = append(f.recounted, slices.Clone(ids))
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return err
	}
	return nil
}

func (f *fakeCounts) Reconcile(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.at)
	f.at = append(f.at, time.Now())
	if n >= len(f.fixed) {
		return 0, nil
	}
	return f.fixed[n], f.errs[n]
}

func likesOf(videos ...uint64) []outbox.Event {
	events := make([]outbox.Event, len(videos))
	for i, v := range videos {
		events[i] = outbox.Event{ID: uint64(i + 1), Type: outbox.TypeLikeChanged, Payload: fmt.Appendf(nil, `{"video_id":%d}`, v), CreatedAt: time.Now()}
	}
	return events
}

// TestRecountLikes: a batch counts every video in it once, whatever the number of likes; an event without
// a video fails its batch, and on its own it goes to the dead-letter queue; a database error is retried.
func TestRecountLikes(t *testing.T) {
	ctx := context.Background()
	counts := &fakeCounts{}
	if err := recountLikes(counts)(ctx, likesOf(9, 3, 9, 9, 3, 4)); err != nil {
		t.Fatal(err)
	}
	if len(counts.recounted) != 1 || !slices.Equal(counts.recounted[0], []uint64{3, 4, 9}) {
		t.Fatalf("counted %v, want videos 3, 4 and 9 once each", counts.recounted)
	}

	bad := outbox.Event{ID: 7, Type: outbox.TypeLikeCreated, Payload: []byte(`{"actor_id":1}`)}
	counts = &fakeCounts{}
	if err := recountLikes(counts)(ctx, append(likesOf(3), bad)); !errors.Is(err, video.ErrInvalidLikeEvent) || len(counts.recounted) != 0 {
		t.Fatalf("a batch with a bad event must fail before counting: %v, %v", err, counts.recounted)
	}
	if err := recountLike(counts)(ctx, bad); !errors.Is(err, mq.ErrReject) || len(counts.recounted) != 0 {
		t.Fatalf("a bad event on its own must be rejected: %v, %v", err, counts.recounted)
	}

	down := errors.New("database unavailable")
	counts = &fakeCounts{errs: []error{down, down}}
	if err := recountLikes(counts)(ctx, likesOf(3)); !errors.Is(err, down) {
		t.Fatalf("got %v", err)
	}
	if err := recountLike(counts)(ctx, likesOf(3)[0]); !errors.Is(err, down) || errors.Is(err, mq.ErrReject) {
		t.Fatalf("a database error must be retried, not rejected: %v", err)
	}
	if err := recountLike(counts)(ctx, likesOf(5)[0]); err != nil || !slices.Equal(counts.recounted[2], []uint64{5}) {
		t.Fatalf("got %v, counted %v", err, counts.recounted)
	}
}

// TestReconcileLikes: the counts are checked at once and then every interval, also after a failure, until
// the worker stops; only a repair or a failure is logged.
func TestReconcileLikes(t *testing.T) {
	var logs strings.Builder
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	synctest.Test(t, func(t *testing.T) {
		counts := &fakeCounts{fixed: []int{2, 0, 0}, errs: []error{nil, errors.New("no table"), nil}}
		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		done := make(chan struct{})
		go func() { reconcileLikes(ctx, counts, time.Hour); close(done) }()
		time.Sleep(3*time.Hour + time.Minute)
		cancel()
		<-done
		var at []time.Duration
		for _, when := range counts.at {
			at = append(at, when.Sub(start))
		}
		if !slices.Equal(at, []time.Duration{0, time.Hour, 2 * time.Hour, 3 * time.Hour}) {
			t.Fatalf("checked at %v", at)
		}
		if stopped := time.Since(start); stopped != 3*time.Hour+time.Minute {
			t.Fatalf("stopping must not wait for the next check, took until %v", stopped)
		}
	})
	if want := "点赞数对账：2 个视频对不上，已经重新数过\n点赞数对账失败，1h0m0s 后再对: no table\n"; logs.String() != want {
		t.Fatalf("logged %q, want %q", logs.String(), want)
	}
}

// TestWorkerCountsLikes runs the whole worker against a real MySQL and RabbitMQ: likes, an own like and an
// unlike that the API wrote directly change the stored counts within seconds, a hundred likes on one
// video take only a few counts, and a like without an event is found when the worker starts.
// GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL must point to disposable servers.
func TestWorkerCountsLikes(t *testing.T) {
	amqpURL := os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if amqpURL == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	test := mysqltest.New(t)
	writer := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(writer) })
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
	for _, queue := range []string{mq.NotificationsQueue, mq.LikeCountsQueue, mq.DeadLetterQueue} {
		if _, err := ch.QueuePurge(queue, false); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := test.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const fans = 100
	exec("INSERT INTO users (id, username, password_hash) VALUES (1000, 'counted_author', 'x')")
	for i := 1; i <= fans; i++ {
		exec("INSERT INTO users (id, username, password_hash) VALUES (?, ?, 'x')", i, fmt.Sprintf("counted_fan_%d", i))
	}
	for id := 1; id <= 3; id++ {
		exec("INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (?, 1000, 'counted', '/media/videos/c.mp4', '/cover.svg')", id)
	}
	count := func(video uint64) (n int) {
		t.Helper()
		if err := test.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT like_count FROM video_stats WHERE video_id = ?), 0)", video).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitFor := func(what string, video uint64, want int) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); count(video) != want; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: video %d counts %d likes, want %d", what, video, count(video), want)
			}
		}
	}
	// A like that left no event, as after a lost message: only the check at the start can find it.
	exec("INSERT INTO video_likes (user_id, video_id) VALUES (1, 3)")

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- run(workerCtx, config.WorkerConfig{DSN: test.DSN, AMQPURL: amqpURL}, func(relay *outbox.Relay, _ ...*mq.Consumer) {
			relay.PollInterval = 100 * time.Millisecond
		})
	}()
	waitFor("the check at the start", 3, 1)

	db := database.WrapSQL(test.DB)
	likes := video.NewLikeService(&video.SQLLikeRepository{DB: db}, video.NewVideoService(&video.GORMVideoRepository{DB: db}, nil), nil, nil)
	var counts int
	var name string
	updates := func() int {
		t.Helper()
		if err := test.DB.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Com_insert_select'").Scan(&name, &counts); err != nil {
			t.Fatal(err)
		}
		return counts
	}
	before := updates()
	for fan := uint64(1); fan <= fans; fan++ {
		if err := likes.LikeVideo(ctx, fan, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := likes.LikeVideo(ctx, 1000, 2); err != nil { // an own like notifies nobody but counts
		t.Fatal(err)
	}
	waitFor("the likes", 1, fans)
	waitFor("the own like", 2, 1)
	// Every count takes its locks with an INSERT … SELECT, and nothing else here uses one.
	if used := updates() - before; used > 15 {
		t.Errorf("%d likes took %d counts: they are not counted in batches", fans, used)
	} else {
		t.Logf("%d likes on one video took %d counts", fans, used)
	}
	if err := likes.UnLikeVideo(ctx, 7, 1); err != nil {
		t.Fatal(err)
	}
	waitFor("the unlike", 1, fans-1)

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the worker must stop cleanly, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop after its context was canceled")
	}
	for _, queue := range []string{mq.LikeCountsQueue, mq.DeadLetterQueue} {
		if d, ok, err := ch.Get(queue, true); err != nil || ok {
			t.Fatalf("%s must be empty, found event %s of type %s, %v", queue, d.MessageId, d.Type, err)
		}
	}
}
