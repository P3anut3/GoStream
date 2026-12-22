package video

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"gostream/internal/database"
)

// likeTestDB answers the statements of SaveLikes: which videos there are and whose, and which likes are
// stored already. failures are returned by the statements that start with the given text, in turn; from the
// first one on, the likes of another transaction are stored as well.
type likeTestDB struct {
	txTestDB
	authors  map[int64]int64 // video ID → author ID
	stored   []likeRow
	failures map[string][]error
	others   []likeRow
	args     map[string][]driver.Value // statement → its arguments, the last time it ran
}

func newLikeTestDB(t *testing.T, ctx context.Context, db *likeTestDB) *SQLLikeRepository {
	t.Helper()
	db.ctx = ctx
	db.args = make(map[string][]driver.Value)
	answer := func(query string, args []driver.NamedValue) error {
		var values []driver.Value
		for _, arg := range args {
			values = append(values, arg.Value)
		}
		db.args[query] = values
		for start, failures := range db.failures {
			if strings.HasPrefix(query, start) && len(failures) > 0 {
				db.failures[start] = failures[1:]
				db.stored, db.others = append(db.stored, db.others...), nil
				return failures[0]
			}
		}
		return nil
	}
	db.exec = func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(len(args)), answer(query, args)
	}
	db.query = func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if err := answer(query, args); err != nil {
			return nil, err
		}
		if strings.HasPrefix(query, "SELECT id, author_id FROM videos") {
			rows := &txTestRows{columns: []string{"id", "author_id"}}
			for _, arg := range args {
				if author, ok := db.authors[arg.Value.(int64)]; ok {
					rows.values = append(rows.values, []driver.Value{arg.Value, author})
				}
			}
			return rows, nil
		}
		rows := &txTestRows{columns: []string{"user_id", "video_id", "liked", "version"}}
		for _, row := range db.stored {
			for i := 0; i+1 < len(args); i += 2 {
				if args[i].Value == int64(row.UserID) && args[i+1].Value == int64(row.VideoID) {
					rows.values = append(rows.values, []driver.Value{int64(row.UserID), int64(row.VideoID), row.Liked, int64(row.Version)})
				}
			}
		}
		return rows, nil
	}
	pool := sql.OpenDB(&db.txTestDB)
	t.Cleanup(func() { pool.Close() })
	return &SQLLikeRepository{DB: database.WrapSQL(pool)}
}

// The statements SaveLikes sends, whitespace-normalized, for n videos, likes or rows.
func lockVideosSQL(n int) string {
	return "SELECT id, author_id FROM videos WHERE id IN (" + repeated("?", ",", n) + ") ORDER BY id FOR SHARE"
}
func lockLikesSQL(n int) string {
	return "SELECT user_id, video_id, liked, version FROM video_likes WHERE (user_id, video_id) IN (" + repeated("(?,?)", ",", n) + ") ORDER BY user_id, video_id FOR UPDATE"
}
func addLikesSQL(n int) string {
	return "INSERT INTO `video_likes` (`user_id`,`video_id`,`liked`,`version`) VALUES " + repeated("(?,?,?,?)", ",", n)
}
func updateLikesSQL(n int) string {
	return addLikesSQL(n) + " ON DUPLICATE KEY UPDATE `liked`=VALUES(`liked`),`version`=VALUES(`version`)"
}

func addEventsSQL(n int) string {
	return "INSERT INTO outbox_events (event_type, payload) VALUES " + repeated("(?, ?)", ", ", n)
}
func repeated(mark, separator string, n int) string {
	return strings.Join(slices.Repeat([]string{mark}, n), separator)
}

// TestSaveLikes: what a batch turns into. Every statement runs in one transaction, and each case lists the
// rows that are added, the rows that are updated, and the events.
func TestSaveLikes(t *testing.T) {
	like := func(user, video, version uint64) LikeOp { return LikeOp{user, video, true, version} }
	unlike := func(user, video, version uint64) LikeOp { return LikeOp{user, video, false, version} }
	const author = 9
	for _, tc := range []struct {
		name                   string
		ops                    []LikeOp
		stored                 []likeRow
		added, updated, events []string
	}{
		{name: "a_new_like_tells_the_author", ops: []LikeOp{like(1, 30, 100)},
			added: []string{"1 30 true 100"}, events: []string{`like.created {"actor_id":1,"author_id":9,"video_id":30}`}},
		{name: "an_own_like_is_only_counted", ops: []LikeOp{like(author, 30, 100)},
			added: []string{"9 30 true 100"}, events: []string{`like.changed {"video_id":30}`}},
		{name: "an_unlike_keeps_the_row", ops: []LikeOp{unlike(1, 30, 200)}, stored: []likeRow{{1, 30, true, 100}},
			updated: []string{"1 30 false 200"}, events: []string{`like.changed {"video_id":30}`}},
		{name: "liking_again_after_an_unlike_tells_the_author", ops: []LikeOp{like(1, 30, 300)}, stored: []likeRow{{1, 30, false, 200}},
			updated: []string{"1 30 true 300"}, events: []string{`like.created {"actor_id":1,"author_id":9,"video_id":30}`}},
		{name: "a_like_from_before_the_versions", ops: []LikeOp{unlike(1, 30, 200)}, stored: []likeRow{{1, 30, true, 0}},
			updated: []string{"1 30 false 200"}, events: []string{`like.changed {"video_id":30}`}},
		// The time is kept, but nothing changed: nobody is told and nothing is counted again.
		{name: "liking_twice", ops: []LikeOp{like(1, 30, 200)}, stored: []likeRow{{1, 30, true, 100}}, updated: []string{"1 30 true 200"}},
		{name: "an_unlike_without_a_like", ops: []LikeOp{unlike(1, 30, 200)}, added: []string{"1 30 false 200"}},
		// What is older than the row, or the row itself, changes nothing.
		{name: "the_same_like_again", ops: []LikeOp{like(1, 30, 100)}, stored: []likeRow{{1, 30, true, 100}}},
		{name: "a_like_that_comes_late", ops: []LikeOp{like(1, 30, 100)}, stored: []likeRow{{1, 30, false, 200}}},
		{name: "an_unlike_that_comes_late", ops: []LikeOp{unlike(1, 30, 100)}, stored: []likeRow{{1, 30, true, 200}}},
		{name: "a_deleted_video", ops: []LikeOp{like(1, 404, 100)}},
		{name: "the_newest_in_the_batch_wins", ops: []LikeOp{unlike(1, 30, 200), like(1, 30, 300), like(1, 30, 100)},
			added: []string{"1 30 true 300"}, events: []string{`like.created {"actor_id":1,"author_id":9,"video_id":30}`}},
		{name: "liked_and_unliked_within_a_batch", ops: []LikeOp{like(1, 30, 100), unlike(1, 30, 200)}, added: []string{"1 30 false 200"}},
		{name: "a_mixed_batch", stored: []likeRow{{2, 30, true, 100}, {3, 30, true, 100}, {4, 31, true, 900}},
			ops:     []LikeOp{like(5, 31, 500), unlike(3, 30, 500), like(1, 31, 500), like(1, 30, 500), unlike(2, 30, 500), unlike(4, 31, 500), like(6, 404, 500)},
			added:   []string{"1 30 true 500", "1 31 true 500", "5 31 true 500"},
			updated: []string{"2 30 false 500", "3 30 false 500"},
			events: []string{`like.created {"actor_id":1,"author_id":9,"video_id":30}`, `like.created {"actor_id":1,"author_id":9,"video_id":31}`,
				`like.changed {"video_id":30}`, `like.changed {"video_id":30}`, `like.created {"actor_id":5,"author_id":9,"video_id":31}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			db := &likeTestDB{authors: map[int64]int64{30: author, 31: author}, stored: tc.stored}
			given := slices.Clone(tc.ops)
			if err := newLikeTestDB(t, ctx, db).SaveLikes(ctx, tc.ops); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(given, tc.ops) {
				t.Error("the caller's operations must stay as they were")
			}
			videos, pairs := make(map[uint64]bool), make(map[likeKey]bool)
			for _, op := range tc.ops {
				videos[op.VideoID], pairs[op.key()] = true, true
			}
			want := []string{lockVideosSQL(len(videos)), lockLikesSQL(len(pairs))}
			// rows and events read back what a statement was given, a line for every row.
			lines := func(statement string, n, width int) []string {
				var all []string
				for args := range slices.Chunk(db.args[statement], width) {
					all = append(all, strings.TrimSuffix(fmt.Sprintln(anySlice(args)...), "\n"))
				}
				want = append(want, statement)
				return all
			}
			if n := len(tc.added); n > 0 {
				if got := lines(addLikesSQL(n), n, 4); !slices.Equal(got, tc.added) {
					t.Errorf("added %q, want %q", got, tc.added)
				}
			}
			if n := len(tc.updated); n > 0 {
				if got := lines(updateLikesSQL(n), n, 4); !slices.Equal(got, tc.updated) {
					t.Errorf("updated %q, want %q", got, tc.updated)
				}
			}
			if n := len(tc.events); n > 0 {
				if got := lines(addEventsSQL(n), n, 2); !slices.Equal(got, tc.events) {
					t.Errorf("events %q, want %q", got, tc.events)
				}
			}
			db.expect(t, want, true)
		})
	}
	if err := (&SQLLikeRepository{}).SaveLikes(context.Background(), nil); err != nil {
		t.Fatalf("no operations, no work: %v", err)
	}
}

func anySlice(values []driver.Value) []any {
	all := make([]any, len(values))
	for i, v := range values {
		all[i] = v
	}
	return all
}

// TestSaveLikesAfterALostRace: after we looked for the rows, somebody else added two of them: the same like,
// and an older one. The second time both are seen: nothing is left to do for the first, the second is
// updated, and only what this transaction changes gets an event.
func TestSaveLikesAfterALostRace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := &likeTestDB{authors: map[int64]int64{30: 9, 31: 9, 32: 9},
		failures: map[string][]error{addLikesSQL(3): {&mysql.MySQLError{Number: 1062}}},
		others:   []likeRow{{1, 30, true, 100}, {1, 31, true, 90}}}
	ops := []LikeOp{{1, 30, true, 100}, {1, 31, false, 200}, {1, 32, true, 100}, {1, 404, true, 100}}
	if err := newLikeTestDB(t, ctx, db).SaveLikes(ctx, ops); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, statement := range db.statements {
		got = append(got, statement.sql)
	}
	want := []string{lockVideosSQL(4), lockLikesSQL(4), addLikesSQL(3),
		lockVideosSQL(4), lockLikesSQL(4), addLikesSQL(1), updateLikesSQL(1), addEventsSQL(2)}
	if !slices.Equal(got, want) || db.began != 2 || db.rolledBack != 1 || db.committed != 1 {
		t.Fatalf("statements %q, want %q; began %d, rolled back %d, committed %d", got, want, db.began, db.rolledBack, db.committed)
	}
	if added, updated := fmt.Sprint(db.args[addLikesSQL(1)]), fmt.Sprint(db.args[updateLikesSQL(1)]); added != "[1 32 true 100]" || updated != "[1 31 false 200]" {
		t.Errorf("added %s, updated %s", added, updated)
	}
	if events := fmt.Sprint(db.args[addEventsSQL(2)]); events != `[like.changed {"video_id":31} like.created {"actor_id":1,"author_id":9,"video_id":32}]` {
		t.Errorf("events %s", events)
	}
}

// TestSaveLikesFailures: whatever fails, nothing is kept and the cause comes back. Only when another
// transaction was faster does it start again, five times at most; a user who does not exist is reported
// as an operation that can never be saved.
func TestSaveLikesFailures(t *testing.T) {
	down := errors.New("database unavailable")
	duplicate, deadlock := &mysql.MySQLError{Number: 1062}, &mysql.MySQLError{Number: 1213}
	noUser := &mysql.MySQLError{Number: 1452}
	const videos, likes, add, events = "SELECT id", "SELECT user_id", "INSERT INTO `video_likes`", "INSERT INTO outbox"
	for _, tc := range []struct {
		name                string
		at                  string
		failures            []error
		beginErr, commitErr error
		want                error
		wantInvalid         bool
		wantBegan           int
	}{
		{name: "begin", beginErr: down, want: down, wantBegan: 1},
		{name: "videos", at: videos, failures: []error{down}, want: down, wantBegan: 1},
		{name: "likes", at: likes, failures: []error{down}, want: down, wantBegan: 1},
		{name: "add", at: add, failures: []error{down}, want: down, wantBegan: 1},
		{name: "events", at: events, failures: []error{down}, want: down, wantBegan: 1},
		{name: "commit", commitErr: down, want: down, wantBegan: 1},
		{name: "somebody_added_the_row_first", at: add, failures: []error{duplicate}, wantBegan: 2},
		{name: "deadlocks_while_locking", at: likes, failures: []error{deadlock, deadlock, deadlock, deadlock}, wantBegan: 5},
		{name: "deadlocks_all_the_time", at: likes, failures: []error{deadlock, deadlock, deadlock, deadlock, deadlock, deadlock}, want: deadlock, wantBegan: 5},
		{name: "a_deadlock_and_then_a_failure", at: likes, failures: []error{deadlock, down}, want: down, wantBegan: 2},
		{name: "no_such_user", at: add, failures: []error{noUser}, want: noUser, wantInvalid: true, wantBegan: 1},
		{name: "no_such_user_after_a_lost_race", at: add, failures: []error{duplicate, noUser}, want: noUser, wantInvalid: true, wantBegan: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			db := &likeTestDB{txTestDB: txTestDB{beginErr: tc.beginErr, commitErr: tc.commitErr},
				authors: map[int64]int64{30: 9}, failures: map[string][]error{tc.at: tc.failures}}
			err := newLikeTestDB(t, ctx, db).SaveLikes(ctx, []LikeOp{{1, 30, true, 100}})
			if tc.want == nil && err != nil || !errors.Is(err, tc.want) || errors.Is(err, ErrInvalidLikeOp) != tc.wantInvalid {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if db.began != tc.wantBegan {
				t.Errorf("%d transactions, want %d", db.began, tc.wantBegan)
			}
			if wantCommits := btoi(tc.want == nil || tc.commitErr != nil); db.committed != wantCommits {
				t.Errorf("%d commits, want %d", db.committed, wantCommits)
			}
			for _, statement := range db.statements {
				if !statement.inTx {
					t.Errorf("%q ran outside the transaction", statement.sql)
				}
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
