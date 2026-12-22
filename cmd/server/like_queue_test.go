package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/auth"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/mq"
	"gostream/internal/testutil/mysqltest"
	"gostream/internal/video"
)

func quietLogs(t *testing.T) {
	writer, logger := log.Writer(), slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	t.Cleanup(func() { slog.SetDefault(logger); log.SetOutput(writer) })
}

// Without RabbitMQ there is no queue at all, as a true nil interface: a nil pointer inside the interface
// would make every like try a sender that does not exist.
func TestNewLikeQueueWithoutRabbitMQ(t *testing.T) {
	quietLogs(t)
	registry := prometheus.NewRegistry()
	queue, closeQueue := newLikeQueue(config.AMQPConfig{}, registry)
	closeQueue()
	if queue != nil {
		t.Fatalf("got %T, want nil", queue)
	}
	if body := scrape(registry); strings.Contains(body, "gostream_like_queue_connected") {
		t.Errorf("there is no queue to report on:\n%s", body)
	}
}

// The counter of accepted likes is created with exactly the paths the like service records, so a path
// added on one side and not the other shows up here.
func TestLikeMetricsCoverEveryPath(t *testing.T) {
	registry := prometheus.NewRegistry()
	newAppMetrics(registry, nil)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, family := range families {
		if family.GetName() == "gostream_likes_accepted_total" {
			for _, metric := range family.GetMetric() {
				paths = append(paths, metric.GetLabel()[0].GetValue())
			}
		}
	}
	slices.Sort(paths)
	if !slices.Equal(paths, []string{video.LikePathDirect, video.LikePathQueue}) {
		t.Fatalf("paths %v", paths)
	}
}

// likeRouter is the real router on a database of its own, with one fan who is signed in and one video.
type likeRouter struct {
	t        *testing.T
	test     mysqltest.Database
	handler  http.Handler
	registry *prometheus.Registry
	token    string
}

func newLikeRouter(t *testing.T, queue video.LikeQueue, registry *prometheus.Registry) likeRouter {
	t.Helper()
	test := mysqltest.New(t)
	redisClient := newRedisClient(miniredis.RunT(t).Addr(), "")
	t.Cleanup(func() { redisClient.Close() })
	for _, statement := range []string{
		"INSERT INTO users (id, username, password_hash) VALUES (1, 'queue_author', 'x'), (2, 'queue_fan', 'x')",
		"INSERT INTO videos (id, author_id, title, play_url, cover_url) VALUES (1, 1, 'q', '/media/videos/q.mp4', '/cover.svg')",
	} {
		if _, err := test.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	secret := []byte("like-queue-test-secret-at-least-32-bytes")
	session, _, err := (&auth.RedisSessionStore{Client: redisClient}).Create(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.GenerateToken(2, session, secret)
	if err != nil {
		t.Fatal(err)
	}
	router := newRouter(database.WrapSQL(test.DB), secret, newTestFeedCursor(t), newTestStorage(t), redisClient, false, nil, queue, newAppMetrics(registry, nil))
	return likeRouter{t: t, test: test, handler: router, registry: registry, token: token}
}

func (r likeRouter) send(method, path string, want int) string {
	r.t.Helper()
	request := httptest.NewRequest(method, path, nil)
	request.Header.Set("Authorization", "Bearer "+r.token)
	response := httptest.NewRecorder()
	r.handler.ServeHTTP(response, request)
	if response.Code != want {
		r.t.Fatalf("%s %s: got %d %s, want %d", method, path, response.Code, response.Body, want)
	}
	return response.Body.String()
}

// stored returns the fan's rows as "video=liked".
func (r likeRouter) stored() string {
	r.t.Helper()
	var rows string
	if err := r.test.DB.QueryRow("SELECT COALESCE(GROUP_CONCAT(video_id, '=', liked ORDER BY video_id), '') FROM video_likes WHERE user_id = 2").Scan(&rows); err != nil {
		r.t.Fatal(err)
	}
	return rows
}

func (r likeRouter) expectMetrics(lines ...string) {
	r.t.Helper()
	body := scrape(r.registry)
	for _, line := range lines {
		if !strings.Contains(body, line+"\n") {
			r.t.Fatalf("/metrics must show %q:\n%s", line, body)
		}
	}
}

// TestLikesWithoutTheBroker: RabbitMQ is configured but cannot be reached. The API starts all the same, and
// likes are in MySQL when they are answered.
func TestLikesWithoutTheBroker(t *testing.T) {
	quietLogs(t)
	registry := prometheus.NewRegistry()
	queue, closeQueue := newLikeQueue(config.AMQPConfig{URL: "amqp://gostream:s3cret@127.0.0.1:1/"}, registry)
	defer closeQueue()
	r := newLikeRouter(t, queue, registry)
	r.send("PUT", "/videos/1/like", 204)
	if got := r.stored(); got != "1=1" {
		t.Fatalf("after the like: %q", got)
	}
	if body := r.send("GET", "/videos/1/like", 200); !strings.Contains(body, `"liked":true`) {
		t.Fatalf("the fan sees %s", body)
	}
	if body := r.send("GET", "/feed?limit=1", 200); !strings.Contains(body, `"liked":true`) {
		t.Fatalf("the feed shows %s", body)
	}
	r.send("DELETE", "/videos/1/like", 204)
	if got := r.stored(); got != "1=0" {
		t.Fatalf("after the unlike: %q", got)
	}
	// The row is still there, but it is not a like any more.
	if body := r.send("GET", "/videos/1/like", 200); !strings.Contains(body, `"liked":false`) {
		t.Fatalf("the fan sees %s", body)
	}
	if body := r.send("GET", "/feed?limit=1", 200); !strings.Contains(body, `"liked":false`) {
		t.Fatalf("the feed shows %s", body)
	}
	r.send("PUT", "/videos/404/like", 404)
	r.expectMetrics("gostream_like_queue_connected 0", `gostream_likes_accepted_total{path="direct"} 2`, `gostream_likes_accepted_total{path="queue"} 0`)
}

// TestLikesGoThroughTheQueue: with RabbitMQ a like is answered once it is in the queue, before anything is
// in MySQL; a missing video is refused before that. After the API has let go of the queue, as when RabbitMQ
// goes away, likes are written directly. GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_AMQP_URL must point to
// disposable servers; the test empties the likes queue.
func TestLikesGoThroughTheQueue(t *testing.T) {
	amqpURL := os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if amqpURL == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	quietLogs(t)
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
	if _, err := ch.QueuePurge(mq.LikesQueue, false); err != nil {
		t.Fatal(err)
	}
	registry := prometheus.NewRegistry()
	queue, closeQueue := newLikeQueue(config.AMQPConfig{URL: amqpURL}, registry)
	defer closeQueue()
	r := newLikeRouter(t, queue, registry)
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(scrape(registry), "gostream_like_queue_connected 1"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the API did not connect to RabbitMQ")
		}
	}

	r.send("PUT", "/videos/404/like", 404)
	r.send("PUT", "/videos/1/like", 204)
	r.send("DELETE", "/videos/1/like", 204)
	if got := r.stored(); got != "" {
		t.Fatalf("the worker writes the likes, not the API: %q", got)
	}
	r.expectMetrics(`gostream_likes_accepted_total{path="direct"} 0`, `gostream_likes_accepted_total{path="queue"} 2`)
	versions := make(map[bool]uint64)
	for deadline := time.Now().Add(10 * time.Second); len(versions) < 2; time.Sleep(10 * time.Millisecond) {
		message, ok, err := ch.Get(mq.LikesQueue, true)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("found %d of 2 messages: %v", len(versions), err)
		}
		if !ok {
			continue
		}
		var op video.LikeOp
		if err := json.Unmarshal(message.Body, &op); err != nil || op.UserID != 2 || op.VideoID != 1 || versions[op.Liked] != 0 {
			t.Fatalf("message %s, %v", message.Body, err)
		}
		versions[op.Liked] = op.Version
	}
	if versions[true] == 0 || versions[false] <= versions[true] {
		t.Fatalf("the unlike must be newer than the like: %v", versions)
	}

	closeQueue()
	r.send("PUT", "/videos/1/like", 204)
	if got := r.stored(); got != "1=1" {
		t.Fatalf("without the queue: %q", got)
	}
	r.expectMetrics("gostream_like_queue_connected 0", `gostream_likes_accepted_total{path="direct"} 1`, `gostream_likes_accepted_total{path="queue"} 2`)
	if _, ok, err := ch.Get(mq.LikesQueue, true); err != nil || ok {
		t.Fatalf("the queue must be empty: %v, %v", ok, err)
	}
}

// Enqueue reports what the sender reports: the like service then writes to MySQL itself.
func TestLikeQueueReportsAMissingConnection(t *testing.T) {
	queue := likeQueue{sender: &mq.Sender{Queue: mq.LikesQueue}}
	if err := queue.Enqueue(context.Background(), video.LikeOp{UserID: 1, VideoID: 1, Liked: true, Version: 1}); !errors.Is(err, mq.ErrNotConnected) {
		t.Fatalf("got %v", err)
	}
}
