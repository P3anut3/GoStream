package notification

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gostream/internal/database"
	"gostream/internal/outbox"
)

func (r *fakeRepository) CreateBatch(ctx context.Context, batch []Notification) error {
	r.got = append(r.got, batch...)
	events := make([]uint64, len(batch))
	for i, n := range batch {
		events[i] = n.EventID
	}
	r.record(ctx, "CreateBatch %v", events)
	return r.err
}

// TestServiceHandleEvents: a batch is converted and stored with one call, in order; one invalid event
// keeps the whole batch from being stored, and the caller learns that something was wrong.
func TestServiceHandleEvents(t *testing.T) {
	ctx := context.WithValue(context.Background(), contextKey{}, "request")
	like, comment := likeOf(41, 7, 3, 42), commentOf(42, 8, 3, 42, 5)

	t.Run("stores_the_batch", func(t *testing.T) {
		repo := &fakeRepository{}
		if err := NewService(repo).HandleEvents(ctx, []outbox.Event{like, comment}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(repo.calls, []string{"CreateBatch [41 42]"}) || repo.ctxs[0] != ctx {
			t.Fatalf("calls: %v", repo.calls)
		}
		first, second := repo.got[0], repo.got[1]
		if first.RecipientID != 3 || first.ActorID != 7 || first.VideoID != 42 || first.EventType != like.Type || first.CommentID != nil || !first.CreatedAt.Equal(eventTime) {
			t.Fatalf("like: %+v", first)
		}
		if second.ActorID != 8 || second.EventType != comment.Type || second.CommentID == nil || *second.CommentID != 5 {
			t.Fatalf("comment: %+v", second)
		}
	})
	t.Run("one_invalid_event_stores_nothing", func(t *testing.T) {
		repo := &fakeRepository{}
		unknown := outbox.Event{ID: 43, Type: "video.deleted", Payload: []byte(`{}`), CreatedAt: eventTime}
		if err := NewService(repo).HandleEvents(ctx, []outbox.Event{like, unknown, comment}); !errors.Is(err, ErrInvalidEvent) {
			t.Fatalf("expected ErrInvalidEvent, got %v", err)
		}
		if len(repo.calls) != 0 {
			t.Fatalf("nothing may be stored: %v", repo.calls)
		}
	})
	t.Run("a_database_error_is_returned", func(t *testing.T) {
		down := errors.New("database unavailable")
		if err := NewService(&fakeRepository{err: down}).HandleEvents(ctx, []outbox.Event{like}); !errors.Is(err, down) {
			t.Fatalf("got %v", err)
		}
	})
}

// TestGORMRepositoryCreateBatch checks the statements: one SELECT finds the videos that still exist,
// one INSERT stores the rest; without such videos there is no INSERT.
func TestGORMRepositoryCreateBatch(t *testing.T) {
	const selectSQL = "SELECT id FROM videos WHERE id IN (?,?,?)"
	const insertSQL = "INSERT INTO `notifications` (`recipient_id`,`actor_id`,`event_id`,`event_type`,`video_id`,`comment_id`,`created_at`) " +
		"VALUES (?,?,?,?,?,?,?),(?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE `recipient_id`=`recipient_id`"
	down := errors.New("database unavailable")
	comment := uint64(9)
	batch := []Notification{
		{RecipientID: 3, ActorID: 7, EventID: 41, EventType: "like.created", VideoID: 42, CreatedAt: eventTime},
		{RecipientID: 4, ActorID: 7, EventID: 42, EventType: "like.created", VideoID: 50, CreatedAt: eventTime},
		{RecipientID: 3, ActorID: 8, EventID: 43, EventType: "comment.created", VideoID: 42, CommentID: &comment, CreatedAt: eventTime},
	}
	for _, tc := range []struct {
		name      string
		batch     []Notification
		found     []int64
		queryErr  error
		execErr   error
		wantCalls []string
		wantErr   error
	}{
		{name: "skips_the_deleted_video", batch: batch, found: []int64{42}, wantCalls: []string{"select", "insert"}},
		{name: "every_video_is_deleted", batch: batch, wantCalls: []string{"select"}},
		{name: "empty_batch"},
		{name: "select_fails", batch: batch, queryErr: down, wantCalls: []string{"select"}, wantErr: down},
		{name: "insert_fails", batch: batch, found: []int64{42}, execErr: down, wantCalls: []string{"select", "insert"}, wantErr: down},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls []string
			repo := newFakeRepository(t, fakeConnector{
				query: func(got context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
					calls = append(calls, "select")
					if got != ctx {
						t.Error("the caller's context must reach the SELECT")
					}
					if normalize(query) != selectSQL || !slices.Equal(values(args), []driver.Value{int64(42), int64(50), int64(42)}) {
						t.Errorf("unexpected SELECT: %s %v", normalize(query), values(args))
					}
					rows := &fakeRows{columns: []string{"id"}}
					for _, id := range tc.found {
						rows.rows = append(rows.rows, []driver.Value{id})
					}
					return rows, tc.queryErr
				},
				exec: func(got context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
					calls = append(calls, "insert")
					if got != ctx {
						t.Error("the caller's context must reach the INSERT")
					}
					if normalize(query) != insertSQL {
						t.Errorf("unexpected INSERT:\n%s\nwant\n%s", normalize(query), insertSQL)
					}
					arguments := values(args)
					if len(arguments) != 14 || arguments[2] != int64(41) || arguments[5] != nil || arguments[9] != int64(43) || arguments[12] != int64(9) {
						t.Errorf("unexpected arguments: %v", arguments)
					}
					return driver.RowsAffected(2), tc.execErr
				},
			})
			err := repo.CreateBatch(ctx, tc.batch)
			if tc.wantErr == nil && err != nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("calls %v, want %v", calls, tc.wantCalls)
			}
		})
	}
}

// TestCreateBatchMySQLIntegration runs batches against a real MySQL: they leave the same rows as
// single events, copies of an event leave one, a deleted video is skipped without taking the rest
// with it, a missing user fails the batch without writing any of it, and the same batch handled by
// eight workers at once still leaves one row per event.
func TestCreateBatchMySQLIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	databases := newTestDatabases(t, ctx)
	pool := databases.create("notification_batches", true)
	f := fixtures{t: t, ctx: ctx, pool: pool}
	author, fan := f.user("batch_author"), f.user("batch_fan")
	video, deleted := f.video(author, "kept"), f.video(author, "deleted")
	comment := f.exec("INSERT INTO video_comments (video_id, user_id, content) VALUES (?, ?, 'nice')", video, fan)
	f.exec("DELETE FROM videos WHERE id = ?", deleted)
	service := NewService(&GORMRepository{DB: database.WrapSQL(pool)})

	// rows returns every notification of the given events as text, without its own ID and event ID.
	rows := func(events ...uint64) []string {
		t.Helper()
		marks := strings.TrimSuffix(strings.Repeat("?,", len(events)), ",")
		args := make([]any, len(events))
		for i, id := range events {
			args[i] = id
		}
		result, err := pool.QueryContext(ctx, `SELECT recipient_id, actor_id, event_type, video_id, comment_id, created_at, read_at
			FROM notifications WHERE event_id IN (`+marks+`) ORDER BY id`, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		var all []string
		for result.Next() {
			var recipient, actor, videoID uint64
			var kind string
			var commentID sql.NullInt64
			var created time.Time
			var read sql.NullTime
			if err := result.Scan(&recipient, &actor, &kind, &videoID, &commentID, &created, &read); err != nil {
				t.Fatal(err)
			}
			all = append(all, fmt.Sprintf("%d %d %s %d %v %s %v", recipient, actor, kind, videoID, commentID, created.UTC(), read.Valid))
		}
		if err := result.Err(); err != nil {
			t.Fatal(err)
		}
		return all
	}

	// The reference: a like and a comment stored one by one.
	for _, e := range []outbox.Event{likeOf(1, fan, author, video), commentOf(2, fan, author, video, comment)} {
		if err := service.HandleEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// The same like and comment as a batch, with a second copy of the like, an event that is stored
	// already and one for the deleted video.
	batch := []outbox.Event{likeOf(11, fan, author, video), likeOf(13, fan, author, deleted), likeOf(11, fan, author, video),
		likeOf(1, fan, author, video), commentOf(12, fan, author, video, comment)}
	for range 2 { // the second time the whole batch is delivered again
		if err := service.HandleEvents(ctx, batch); err != nil {
			t.Fatal(err)
		}
		if got, want := rows(11, 12), rows(1, 2); len(want) != 2 || !slices.Equal(got, want) {
			t.Fatalf("the batch left\n%v\nsingle events leave\n%v", got, want)
		}
	}
	if got := rows(13); len(got) != 0 {
		t.Fatalf("a deleted video has nobody to notify, got %v", got)
	}

	// A user that does not exist: the batch fails as a whole, and nothing of it is written.
	err := service.HandleEvents(ctx, []outbox.Event{likeOf(21, fan, author, video), likeOf(22, 999999, author, video), likeOf(23, fan, author, video)})
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1452 {
		t.Fatalf("expected the foreign key error, got %v", err)
	}
	if got := rows(21, 22, 23); len(got) != 0 {
		t.Fatalf("a failed batch must not leave rows, got %v", got)
	}

	// Eight workers get the same 100 events. A deadlock between them may fail a batch; the consumer
	// then handles it one by one, as here.
	same := make([]outbox.Event, 100)
	for i := range same {
		same[i] = likeOf(uint64(101+i), fan, author, video)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := service.HandleEvents(ctx, same); err != nil {
				t.Logf("one batch failed and is handled one by one: %v", err)
				for _, e := range same {
					if err := service.HandleEvent(ctx, e); err != nil {
						t.Errorf("event %d: %v", e.ID, err)
					}
				}
			}
		})
	}
	wg.Wait()
	var total, distinct int
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT event_id) FROM notifications WHERE event_id BETWEEN 101 AND 200").Scan(&total, &distinct); err != nil {
		t.Fatal(err)
	}
	if total != 100 || distinct != 100 {
		t.Fatalf("got %d notifications for %d events, want one for each of 100", total, distinct)
	}
}
