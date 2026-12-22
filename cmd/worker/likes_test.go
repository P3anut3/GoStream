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
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/mq"
	"gostream/internal/outbox"
	"gostream/internal/testutil/mysqltest"
	"gostream/internal/video"
)

// fakeLikes records the batches it is asked to save and answers with err.
type fakeLikes struct {
	saved [][]video.LikeOp
	err   error
}

func (f *fakeLikes) SaveLikes(_ context.Context, ops []video.LikeOp) error {
	f.saved = append(f.saved, slices.Clone(ops))
	return f.err
}

func likeMessage(t *testing.T, op video.LikeOp) outbox.Event {
	t.Helper()
	message, err := op.Message()
	if err != nil {
		t.Fatal(err)
	}
	return message
}

// TestSaveLikesHandlers: a batch is saved in one go; a message that is no like fails its batch before
// anything is saved, and on its own it goes to the dead-letter queue, as does a like that can never be
// saved; any other error is tried again.
func TestSaveLikesHandlers(t *testing.T) {
	ctx := context.Background()
	ops := []video.LikeOp{{UserID: 1, VideoID: 7, Liked: true, Version: 100}, {UserID: 2, VideoID: 7, Version: 101}}
	messages := []outbox.Event{likeMessage(t, ops[0]), likeMessage(t, ops[1])}
	likes := &fakeLikes{}
	if err := saveLikes(likes)(ctx, messages); err != nil || len(likes.saved) != 1 || !slices.Equal(likes.saved[0], ops) {
		t.Fatalf("saved %v, %v", likes.saved, err)
	}

	bad := outbox.Event{ID: 9, Payload: []byte(`{"user_id":1}`)}
	likes = &fakeLikes{}
	if err := saveLikes(likes)(ctx, append(messages, bad)); !errors.Is(err, video.ErrInvalidLikeOp) || len(likes.saved) != 0 {
		t.Fatalf("a batch with a bad message: %v, saved %v", err, likes.saved)
	}
	if err := saveLike(likes)(ctx, bad); !errors.Is(err, mq.ErrReject) || len(likes.saved) != 0 {
		t.Fatalf("a bad message on its own: %v, saved %v", err, likes.saved)
	}
	likes = &fakeLikes{err: fmt.Errorf("%w: no such user", video.ErrInvalidLikeOp)}
	if err := saveLike(likes)(ctx, messages[0]); !errors.Is(err, mq.ErrReject) {
		t.Fatalf("a like that can never be saved: %v", err)
	}
	down := errors.New("database unavailable")
	likes = &fakeLikes{err: down}
	if err := saveLike(likes)(ctx, messages[0]); !errors.Is(err, down) || errors.Is(err, mq.ErrReject) {
		t.Fatalf("a database error must be tried again: %v", err)
	}
}

// senderQueue is the API's side of the likes queue (cmd/server has its own).
type senderQueue struct{ sender *mq.Sender }

func (q senderQueue) Enqueue(ctx context.Context, op video.LikeOp) error {
	message, err := op.Message()
	if err != nil {
		return err
	}
	return q.sender.Send(ctx, message)
}

// TestWorkerSavesLikes runs the whole worker against a real MySQL and RabbitMQ. Likes are taken while the
// worker is not there, and nothing is in MySQL until it is; then every like is stored once, counted, and
// told to the author once, although messages come twice and between them are two that can never be saved,
// which end up in the dead-letter queue. Likes that come together are written together.
// GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL must point to disposable servers.
func TestWorkerSavesLikes(t *testing.T) {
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
	for _, queue := range []string{mq.LikesQueue, mq.NotificationsQueue, mq.LikeCountsQueue, mq.DeadLetterQueue} {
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
	const fans = 60
	exec("INSERT INTO users (id, username, password_hash) VALUES (1000, 'liked_author', 'x')")
	for i := 1; i <= fans; i++ {
		exec("INSERT INTO users (id, username, password_hash) VALUES (?, ?, 'x')", i, fmt.Sprintf("liking_fan_%d", i))
	}
	for id := 1; id <= 5; id++ {
		exec("INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (?, 1000, 'liked', '/media/videos/l.mp4', '/cover.svg')", id)
	}
	number := func(query string, args ...any) (n int) {
		t.Helper()
		if err := test.DB.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitFor := func(what string, want int, query string, args ...any) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); number(query, args...) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: got %d, want %d", what, number(query, args...), want)
			}
		}
	}
	const likesOf = "SELECT COUNT(*) FROM video_likes WHERE video_id = ? AND liked = 1"

	sender := &mq.Sender{URL: amqpURL, Queue: mq.LikesQueue, Timeout: 5 * time.Second}
	senderCtx, stopSender := context.WithCancel(ctx)
	defer stopSender()
	go sender.Run(senderCtx)
	for deadline := time.Now().Add(10 * time.Second); !sender.Connected(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sender did not connect")
		}
	}
	db := database.WrapSQL(test.DB)
	likes := video.NewLikeService(&video.SQLLikeRepository{DB: db}, video.NewVideoService(&video.GORMVideoRepository{DB: db}, nil), senderQueue{sender}, nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for fan := uint64(1); fan <= fans; fan++ {
		must(likes.LikeVideo(ctx, fan, 1))
	}
	must(likes.UnLikeVideo(ctx, 1, 1))
	again := likeMessage(t, video.LikeOp{UserID: 5, VideoID: 2, Liked: true, Version: uint64(time.Now().UnixMicro())})
	broken := outbox.Event{ID: 11, Type: "like.op", Payload: []byte(`{"user_id":5}`), CreatedAt: time.Now()}
	stranger := likeMessage(t, video.LikeOp{UserID: 404, VideoID: 1, Liked: true, Version: 12})
	deleted := likeMessage(t, video.LikeOp{UserID: 5, VideoID: 404, Liked: true, Version: 13})
	for _, message := range []outbox.Event{again, broken, stranger, deleted, again} {
		must(sender.Send(ctx, message))
	}
	if n := number("SELECT COUNT(*) FROM video_likes"); n != 0 {
		t.Fatalf("without the worker nothing reaches MySQL, found %d rows", n)
	}

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- run(workerCtx, config.WorkerConfig{DSN: test.DSN, AMQPURL: amqpURL}, func(relay *outbox.Relay, _ ...*mq.Consumer) {
			relay.PollInterval = 100 * time.Millisecond
		})
	}()
	waitFor("the likes", fans-1, likesOf, 1)
	waitFor("the like that came twice", 1, likesOf, 2)
	const stored = "SELECT COALESCE((SELECT like_count FROM video_stats WHERE video_id = ?), 0)"
	waitFor("the count", fans-1, stored, 1)
	waitFor("the other count", 1, stored, 2)
	// Fan 1 unliked the video: whether the author heard of that like depends on how the batches fell. The
	// others are fans 2 to 60 on video 1, and fan 5 on video 2.
	const others = fans
	waitFor("the notifications", others, "SELECT COUNT(*) FROM notifications WHERE recipient_id = 1000 AND actor_id > 1")
	if n := number("SELECT COUNT(DISTINCT actor_id, video_id) FROM notifications WHERE actor_id > 1"); n != others {
		t.Fatalf("%d different likes were told, want %d", n, others)
	}
	for want := map[string]bool{"11": true, "12": true}; len(want) > 0; {
		var dead amqp.Delivery
		for deadline := time.Now().Add(10 * time.Second); dead.MessageId == ""; time.Sleep(20 * time.Millisecond) {
			if dead, _, err = ch.Get(mq.DeadLetterQueue, true); err != nil || time.Now().After(deadline) {
				t.Fatalf("waiting for messages %v in the dead-letter queue: %v", want, err)
			}
		}
		if !want[dead.MessageId] {
			t.Fatalf("message %s (%s) does not belong in the dead-letter queue", dead.MessageId, dead.Body)
		}
		delete(want, dead.MessageId)
	}

	// 180 likes at once, with the worker running.
	const statements = "SELECT COALESCE(SUM(COUNT_STAR), 0) FROM performance_schema.events_statements_summary_by_digest WHERE SCHEMA_NAME = DATABASE() AND DIGEST_TEXT LIKE 'INSERT INTO `video_likes`%'"
	before := number(statements)
	var wg sync.WaitGroup
	for fan := uint64(1); fan <= fans; fan++ {
		for id := uint64(3); id <= 5; id++ {
			wg.Go(func() {
				if err := likes.LikeVideo(ctx, fan, id); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	for id := 3; id <= 5; id++ {
		waitFor("the likes that came at once", fans, likesOf, id)
	}
	if used := number(statements) - before; used > 60 {
		t.Errorf("%d likes took %d INSERT statements: they are not written in batches", 3*fans, used)
	} else {
		t.Logf("%d likes took %d INSERT statements", 3*fans, used)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the worker must stop cleanly, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop after its context was canceled")
	}
	for _, queue := range []string{mq.LikesQueue, mq.DeadLetterQueue} {
		if d, ok, err := ch.Get(queue, true); err != nil || ok {
			t.Fatalf("%s must be empty, found message %s, %v", queue, d.MessageId, err)
		}
	}
	for _, queue := range []string{mq.NotificationsQueue, mq.LikeCountsQueue} { // the last likes' events may still be there
		if _, err := ch.QueuePurge(queue, false); err != nil {
			t.Fatal(err)
		}
	}
}
