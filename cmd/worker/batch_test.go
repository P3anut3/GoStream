package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/mq"
	"gostream/internal/notification"
	"gostream/internal/outbox"
)

func (r stubRepository) CreateBatch(context.Context, []notification.Notification) error { return r.err }

func (r orderedRepository) CreateBatch(ctx context.Context, batch []notification.Notification) error {
	*r.steps = append(*r.steps, fmt.Sprintf("store %d", len(batch)))
	return r.stubRepository.CreateBatch(ctx, batch)
}

func likeFor(id, author uint64) outbox.Event {
	return outbox.Event{ID: id, Type: outbox.TypeLikeCreated, CreatedAt: time.Now(),
		Payload: fmt.Appendf(nil, `{"actor_id":2,"author_id":%d,"video_id":4}`, author)}
}

// TestHandleEvents: a batch is stored first, then every author in it is signaled once; a batch that
// cannot be stored signals nobody and fails, so that the consumer handles it one by one; signals that
// cannot be sent change nothing and are logged on one line.
func TestHandleEvents(t *testing.T) {
	var logs strings.Builder
	writer := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(writer) })
	events := []outbox.Event{likeFor(1, 3), likeFor(2, 9), likeFor(3, 3), likeFor(4, 3)}

	var steps []string
	signals := &recordingSignals{steps: &steps}
	if err := handleEvents(notification.NewService(orderedRepository{steps: &steps}), signals)(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(steps, []string{"store 4", "signal", "signal"}) || !slices.Equal(signals.recipients, []uint64{3, 9}) {
		t.Fatalf("steps %v for recipients %v, want the batch stored and then authors 3 and 9 signaled once", steps, signals.recipients)
	}

	down := errors.New("database unavailable")
	signals = &recordingSignals{}
	if err := handleEvents(notification.NewService(stubRepository{err: down}), signals)(context.Background(), events); !errors.Is(err, down) || len(signals.recipients) != 0 {
		t.Fatalf("got %v and signals for %v, want the database error and no signals", err, signals.recipients)
	}
	unknown := outbox.Event{ID: 5, Type: "video.deleted", Payload: []byte(`{}`), CreatedAt: time.Now()}
	if err := handleEvents(notification.NewService(stubRepository{}), signals)(context.Background(), append(events, unknown)); err == nil || len(signals.recipients) != 0 {
		t.Fatalf("a batch with an invalid event must fail, got %v and signals for %v", err, signals.recipients)
	}
	if logs.Len() != 0 {
		t.Fatalf("nothing to log so far: %q", logs.String())
	}

	signals = &recordingSignals{err: errors.New("redis down")}
	if err := handleEvents(notification.NewService(stubRepository{}), signals)(context.Background(), events); err != nil {
		t.Fatalf("the notifications are stored, so a failed signal is no error: %v", err)
	}
	if !slices.Equal(signals.recipients, []uint64{3, 9}) || strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "2 个人") {
		t.Fatalf("every author must be tried and one line logged, got %v and %q", signals.recipients, logs.String())
	}
	// Without Redis nobody is signaled.
	if err := handleEvents(notification.NewService(stubRepository{}), nil)(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

// TestWorkerStoresNotificationsInBatches runs the whole worker against a real MySQL and RabbitMQ with
// 300 events waiting in the outbox: every event becomes one notification, and MySQL sees far fewer
// INSERT statements than notifications. GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL must point
// to disposable servers; the test creates and drops its own database and empties the queues.
func TestWorkerStoresNotificationsInBatches(t *testing.T) {
	dsn, amqpURL := os.Getenv("GOSTREAM_TEST_MYSQL_DSN"), os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if dsn == "" || amqpURL == "" {
		t.Skip("set GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL to disposable servers")
	}
	writer := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(writer) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := database.OpenDB(dsn, database.Pool{})
	if err != nil {
		t.Fatal("cannot connect to the disposable MySQL server")
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("gostream_worker_batch_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + name + "`"); err != nil {
			t.Error(err)
		}
	})
	dbConfig, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	dbConfig.DBName = name
	dbConfig.ParseTime = true
	pool, err := database.OpenDB(dbConfig.FormatDSN(), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	schema, err := os.ReadFile("../../scripts/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{}
	for _, statement := range strings.Split(string(schema), ";") {
		if statement = strings.TrimSpace(statement); strings.HasPrefix(statement, "CREATE TABLE ") {
			statements = append(statements, statement)
		}
	}
	const events = 300
	for _, statement := range append(statements,
		"INSERT INTO users (id, username, password_hash) VALUES (1, 'batch_author', 'x'), (2, 'batch_fan', 'x')",
		"INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (1, 1, 'b', '/media/videos/b.mp4', '/cover.svg')",
		"INSERT INTO outbox_events (event_type, payload) VALUES "+strings.TrimSuffix(strings.Repeat(`('like.created', '{"actor_id":2,"author_id":1,"video_id":1}'),`, events), ","),
	) {
		if _, err := pool.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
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
	// MySQL counts INSERT … VALUES and INSERT … SELECT (which stores a single notification) separately.
	inserts := func() (total int) {
		t.Helper()
		for _, counter := range []string{"Com_insert", "Com_insert_select"} {
			var name string
			var n int
			if err := admin.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE '"+counter+"'").Scan(&name, &n); err != nil {
				t.Fatal(err)
			}
			total += n
		}
		return total
	}
	stored := func(db *sql.DB) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT event_id) FROM notifications").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	before := inserts()
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- run(workerCtx, config.WorkerConfig{DSN: dbConfig.FormatDSN(), AMQPURL: amqpURL}, nil) }()
	for deadline := time.Now().Add(20 * time.Second); stored(pool) < events; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d events became notifications", stored(pool), events)
		}
	}
	used := inserts() - before
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the worker must stop cleanly, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop after its context was canceled")
	}
	t.Logf("%d notifications took %d INSERT statements", events, used)
	if used > events/10 {
		t.Fatalf("%d notifications took %d INSERT statements: they are not stored in batches", events, used)
	}
}
