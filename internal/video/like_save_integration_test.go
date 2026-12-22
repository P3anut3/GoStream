package video

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// saver is the repository of the fixture's database, for writing operations with versions of their own.
func (f likeCountFixture) saver() *SQLLikeRepository {
	return &SQLLikeRepository{DB: database.WrapSQL(f.pool)}
}

// rows returns video_likes as "user:video=liked@version" in the order of the primary key.
func (f likeCountFixture) rows() string {
	f.t.Helper()
	return f.lines("SELECT CONCAT(user_id, ':', video_id, '=', liked, '@', version) FROM video_likes ORDER BY user_id, video_id")
}

// events returns the outbox as "type user:video" in the order of the events.
func (f likeCountFixture) events() string {
	f.t.Helper()
	return f.lines(`SELECT CONCAT(event_type, ' ', COALESCE(JSON_EXTRACT(payload, '$.actor_id'), '-'), ':', JSON_EXTRACT(payload, '$.video_id'))
		FROM outbox_events ORDER BY id`)
}

func (f likeCountFixture) lines(query string) string {
	f.t.Helper()
	rows, err := f.pool.QueryContext(f.ctx, query)
	f.must(err)
	defer rows.Close()
	var all []string
	for rows.Next() {
		var line string
		f.must(rows.Scan(&line))
		all = append(all, line)
	}
	f.must(rows.Err())
	return strings.Join(all, ", ")
}

// TestSaveLikesInAnyOrder: a fan likes, unlikes, likes and unlikes a video. In whatever order the four
// arrive, and although every one of them arrives twice, the last one is what stays.
func TestSaveLikesInAnyOrder(t *testing.T) {
	ops := []LikeOp{{Liked: true, Version: 101}, {Liked: false, Version: 102}, {Liked: true, Version: 103}, {Liked: false, Version: 104}}
	var orders [][]int
	var walk func(done []int)
	walk = func(done []int) {
		if len(done) == len(ops) {
			orders = append(orders, slices.Clone(done))
			return
		}
		for i := range ops {
			if !slices.Contains(done, i) {
				walk(append(done, i))
			}
		}
	}
	walk(nil)
	f := newLikeCountFixture(t, len(orders), 1)
	var wg sync.WaitGroup // every order is a fan of its own, so they can go at the same time
	for i, order := range orders {
		wg.Go(func() {
			for _, step := range order {
				op := ops[step]
				op.UserID, op.VideoID = uint64(i+1), 1
				for range 2 {
					if err := f.saver().SaveLikes(f.ctx, []LikeOp{op}); err != nil {
						t.Errorf("order %v: %v", order, err)
					}
				}
			}
		})
	}
	wg.Wait()
	var want []string
	for i := range orders {
		want = append(want, fmt.Sprintf("%d:1=0@104", i+1))
	}
	if got := f.rows(); got != strings.Join(want, ", ") {
		t.Fatalf("rows %s", got)
	}
	// In the order in which they were made, all four are changes; the last one first, there is none.
	perFan := make(map[string]int)
	for _, event := range strings.Split(f.lines("SELECT CONCAT(event_type, ' ', JSON_EXTRACT(payload, '$.actor_id')) FROM outbox_events WHERE event_type = 'like.created'"), ", ") {
		perFan[event]++
	}
	if perFan["like.created 1"] != 2 || perFan["like.created 24"] != 0 {
		t.Fatalf("events %v", perFan)
	}
	f.must(f.counts.Recount(f.ctx, []uint64{1}))
	if got := f.stored(); got != "1:0" {
		t.Fatalf("nobody likes the video any more, counted %q", got)
	}
}

// TestSaveLikesAtTheSameTime: the API wrote a like directly because RabbitMQ did not answer in time, and
// the worker writes the same like from the queue. Both find no row and add it; one of them is too late,
// looks again and finds that nothing is left to do. The author is told once.
func TestSaveLikesAtTheSameTime(t *testing.T) {
	f := newLikeCountFixture(t, 2, 1)
	for _, tc := range []struct {
		name         string
		fan          uint64
		ops          [2]LikeOp
		rows, events string
	}{
		{name: "the_same_like", fan: 1, ops: [2]LikeOp{{1, 1, true, 100}, {1, 1, true, 100}},
			rows: "1:1=1@100", events: "like.created 1:1"},
	} {
		// The fan's row is locked, so both stop after they have looked for the like, just before they add it.
		other, err := f.pool.BeginTx(f.ctx, nil)
		f.must(err)
		defer other.Rollback()
		if _, err := other.ExecContext(f.ctx, "UPDATE users SET password_hash = 'y' WHERE id = ?", tc.fan); err != nil {
			t.Fatal(err)
		}
		saved := make(chan error, 2)
		for _, op := range tc.ops {
			go func() { saved <- f.saver().SaveLikes(f.ctx, []LikeOp{op}) }()
		}
		f.waitForLockWaits(2)
		f.must(other.Commit())
		f.must(<-saved)
		f.must(<-saved)
		if rows, events := f.rows(), f.events(); rows != tc.rows || events != tc.events {
			t.Fatalf("%s: rows %q, events %q", tc.name, rows, events)
		}
	}
	// Different operations at the same time: whoever comes first, the newer one stays.
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	if _, err := other.ExecContext(f.ctx, "UPDATE users SET password_hash = 'y' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 2)
	for _, op := range []LikeOp{{2, 1, false, 200}, {2, 1, true, 100}} {
		go func() { saved <- f.saver().SaveLikes(f.ctx, []LikeOp{op}) }()
	}
	f.waitForLockWaits(2)
	f.must(other.Commit())
	f.must(<-saved)
	f.must(<-saved)
	if got := f.rows(); got != "1:1=1@100, 2:1=0@200" {
		t.Fatalf("rows %q", got)
	}
}

// waitForLockWaits waits until n transactions in the test's database are waiting for a lock. It does not ask
// information_schema.INNODB_TRX: its answers are cached, and a cache that is read more often than every
// 0.1 seconds is never refreshed.
func (f likeCountFixture) waitForLockWaits(n int) {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var waiting int
		f.must(f.pool.QueryRowContext(f.ctx, `SELECT COUNT(DISTINCT w.REQUESTING_ENGINE_TRANSACTION_ID)
			FROM performance_schema.data_lock_waits w JOIN performance_schema.data_locks l ON l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
			WHERE l.OBJECT_SCHEMA = DATABASE()`).Scan(&waiting))
		if waiting == n {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%d transactions wait for a lock, want %d", waiting, n)
		}
	}
}

// TestSaveLikesWaitForANewerOne: another transaction is about to write a newer operation on the same like.
// An older one that comes meanwhile has to wait and look again; if it looked at the row as it was before, it
// would write over the newer one.
func TestSaveLikesWaitForANewerOne(t *testing.T) {
	f := newLikeCountFixture(t, 1, 1)
	f.must(f.saver().SaveLikes(f.ctx, []LikeOp{{1, 1, true, 100}}))
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	if _, err := other.ExecContext(f.ctx, "UPDATE video_likes SET liked = 0, version = 300 WHERE user_id = 1 AND video_id = 1"); err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 1)
	go func() { saved <- f.saver().SaveLikes(f.ctx, []LikeOp{{1, 1, true, 200}}) }()
	f.waitForLockWaits(1)
	f.must(other.Commit())
	f.must(<-saved)
	if got := f.rows(); got != "1:1=0@300" {
		t.Fatalf("the newer operation must stay, found %q", got)
	}
}

// TestSaveLikesKeepTheirVideo: a video cannot be deleted while a like of it is being written. Otherwise the
// like would fail halfway, and look like one of a user who does not exist, which is never tried again.
func TestSaveLikesKeepTheirVideo(t *testing.T) {
	f := newLikeCountFixture(t, 1, 1)
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	// The fan's row is locked: the like stops after it has looked at the video, just before it is added.
	if _, err := other.ExecContext(f.ctx, "UPDATE users SET password_hash = 'y' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	saved, deleted := make(chan error, 1), make(chan error, 1)
	go func() { saved <- f.saver().SaveLikes(f.ctx, []LikeOp{{1, 1, true, 100}}) }()
	f.waitForLockWaits(1)
	go func() {
		deleted <- (&GORMVideoRepository{DB: database.WrapSQL(f.pool)}).DeleteOwned(f.ctx, 1, 1000)
	}()
	f.waitForLockWaits(2)
	f.must(other.Commit())
	if err := <-saved; err != nil {
		t.Fatalf("the like: %v", err)
	}
	f.must(<-deleted)
	if got := f.rows(); got != "" {
		t.Fatalf("the deleted video must take its likes with it, found %q", got)
	}
}

// TestSaveLikesDoNotHoldUpOthers: looking for a like that is not there must not lock the gap where it
// would be: other people's likes go into the same gap.
func TestSaveLikesDoNotHoldUpOthers(t *testing.T) {
	f := newLikeCountFixture(t, 2, 1)
	other, err := f.pool.BeginTx(f.ctx, nil)
	f.must(err)
	defer other.Rollback()
	if _, err := other.ExecContext(f.ctx, "UPDATE users SET password_hash = 'y' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- f.saver().SaveLikes(f.ctx, []LikeOp{{1, 1, true, 100}}) }()
	f.waitForLockWaits(1)
	go func() { second <- f.saver().SaveLikes(f.ctx, []LikeOp{{2, 1, true, 100}}) }()
	select {
	case err := <-second:
		f.must(err)
	case <-time.After(5 * time.Second):
		t.Error("a like must not wait for somebody else's like")
	}
	f.must(other.Commit())
	f.must(<-first)
	if got := f.rows(); got != "1:1=1@100, 2:1=1@100" {
		t.Fatalf("rows %q", got)
	}
}

// TestSaveLikesWithoutTheirUser: a like of a user who does not exist can never be saved, which the worker
// has to know; the rest of its batch goes nowhere either, and is saved once it comes on its own.
func TestSaveLikesWithoutTheirUser(t *testing.T) {
	f := newLikeCountFixture(t, 1, 1)
	bad, good := LikeOp{404, 1, true, 100}, LikeOp{1, 1, true, 100}
	if err := f.saver().SaveLikes(f.ctx, []LikeOp{good, bad}); !errors.Is(err, ErrInvalidLikeOp) || !strings.Contains(err.Error(), "用户不存在") {
		t.Fatalf("got %v", err)
	}
	if got := f.rows() + f.events(); got != "" {
		t.Fatalf("the batch must be rolled back, found %q", got)
	}
	f.must(f.saver().SaveLikes(f.ctx, []LikeOp{good}))
	if got := f.rows(); got != "1:1=1@100" {
		t.Fatalf("rows %q", got)
	}
}

// saveAsWorker saves a batch as the worker's consumer does: one that fails is split in halves.
func (f likeCountFixture) saveAsWorker(ops []LikeOp) error {
	err := f.saver().SaveLikes(f.ctx, ops)
	if err == nil || len(ops) == 1 {
		return err
	}
	half := len(ops) / 2
	return errors.Join(f.saveAsWorker(ops[:half]), f.saveAsWorker(ops[half:]))
}

// TestSaveLikesUnderLoad: batches as from two workers, single likes as from the API, and authors deleting
// videos, all at once and about the same likes. A batch may lose to the others so often that it is split;
// a single like never fails, and in the end every like is what the newest operation says.
func TestSaveLikesUnderLoad(t *testing.T) {
	const fans, videos, deleted = 12, 16, 6
	f := newLikeCountFixture(t, fans, videos)
	var version atomic.Uint64
	var mu sync.Mutex
	newest := make(map[likeKey]LikeOp)
	next := func(random *rand.Rand) LikeOp {
		op := LikeOp{UserID: 1 + random.Uint64N(fans), VideoID: 1 + random.Uint64N(videos), Liked: random.IntN(3) > 0, Version: version.Add(1)}
		mu.Lock()
		defer mu.Unlock()
		if op.Version > newest[op.key()].Version {
			newest[op.key()] = op
		}
		return op
	}
	var wg sync.WaitGroup
	for writer := range 6 {
		size := 1
		if writer < 2 {
			size = 60
		}
		wg.Go(func() {
			random := rand.New(rand.NewPCG(uint64(writer), 7))
			for range 25 {
				ops := make([]LikeOp, size)
				for i := range ops {
					ops[i] = next(random)
				}
				random.Shuffle(size, func(i, j int) { ops[i], ops[j] = ops[j], ops[i] })
				if err := f.saveAsWorker(ops); err != nil {
					t.Errorf("saving %d: %v", size, err)
				}
			}
		})
	}
	wg.Go(func() {
		repository := &GORMVideoRepository{DB: database.WrapSQL(f.pool)}
		for id := uint64(1); id <= deleted; id++ {
			if err := repository.DeleteOwned(f.ctx, id, 1000); err != nil {
				t.Errorf("deleting video %d: %v", id, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	wg.Wait()
	var want []LikeOp
	for _, op := range newest {
		if op.VideoID > deleted {
			want = append(want, op)
		}
	}
	slices.SortFunc(want, func(a, b LikeOp) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.VideoID, b.VideoID))
	})
	var lines []string
	for _, op := range want {
		lines = append(lines, fmt.Sprintf("%d:%d=%d@%d", op.UserID, op.VideoID, btoi(op.Liked), op.Version))
	}
	if got := f.rows(); got != strings.Join(lines, ", ") {
		t.Fatalf("got  %s\nwant %s", got, strings.Join(lines, ", "))
	}
}

// TestLikeVersionsMigration: the 011 migration turns the table of the 002 migration into the one of
// scripts/schema.sql. The likes that were there stay, count, and lose to any new operation; the code from
// before the migration still works on the new table, which the order of the upgrade relies on.
func TestLikeVersionsMigration(t *testing.T) {
	f := newLikeCountFixture(t, 3, 2)
	definition := func() string {
		t.Helper()
		var table, definition string
		f.must(f.pool.QueryRowContext(f.ctx, "SHOW CREATE TABLE video_likes").Scan(&table, &definition))
		return definition
	}
	migrate := func(name string) {
		t.Helper()
		script, err := os.ReadFile("../../scripts/migrations/" + name)
		f.must(err)
		for _, statement := range strings.Split(string(script), ";") {
			if strings.TrimSpace(statement) != "" {
				f.exec(statement)
			}
		}
	}
	fromSchema := definition()
	f.exec("DROP TABLE video_likes")
	migrate("002_video_likes.sql")
	f.exec("INSERT INTO video_likes (user_id, video_id) VALUES (1, 1), (2, 1)")
	migrate("011_like_versions.sql")
	if fromMigration := definition(); fromSchema != fromMigration {
		t.Fatalf("schema.sql and the migrations must create the same table\nschema.sql:\n%s\n002 and 011:\n%s", fromSchema, fromMigration)
	}
	if got := f.rows(); got != "1:1=1@0, 2:1=1@0" {
		t.Fatalf("after the migration: %q", got)
	}
	f.must(f.counts.Recount(f.ctx, []uint64{1}))
	if got := f.stored(); got != "1:2" {
		t.Fatalf("counted %q", got)
	}
	f.must(f.likes.UnLikeVideo(f.ctx, 1, 1))
	f.must(f.likes.LikeVideo(f.ctx, 2, 1)) // liked already: no event
	if got := f.events(); got != "like.changed -:1" {
		t.Fatalf("events %q", got)
	}
	// What the API and the worker did before the migration.
	f.exec("INSERT INTO video_likes (user_id, video_id) SELECT 3, id FROM videos WHERE id = 2")
	f.exec("DELETE FROM video_likes WHERE user_id = 2 AND video_id = 1")
	f.must(f.counts.Recount(f.ctx, []uint64{1, 2}))
	if got := f.stored(); got != "1:0 2:1" {
		t.Fatalf("counted %q", got)
	}
}

// TestLikesUseTheIndex: counting the likes of a video reads the index alone, and finding a batch's likes
// reads the primary key, however few rows there are.
func TestLikesUseTheIndex(t *testing.T) {
	db := mysqltest.New(t).DB
	for _, tc := range []struct{ query, key, extra string }{
		{"SELECT COUNT(*) FROM video_likes l WHERE l.video_id = 1 AND l.liked = 1", "idx_video_likes_video_liked", "Using index"},
		{"SELECT user_id, video_id, liked, version FROM video_likes WHERE (user_id, video_id) IN ((1,1),(1,2),(2,1)) ORDER BY user_id, video_id FOR UPDATE", "PRIMARY", "Using where"},
	} {
		var id int
		var selectType, table, access string
		var partitions, possible, key, length, ref, extra sql.NullString
		var examined int
		var filtered float64
		if err := db.QueryRow("EXPLAIN "+tc.query).Scan(&id, &selectType, &table, &partitions, &access, &possible, &key, &length, &ref, &examined, &filtered, &extra); err != nil {
			t.Fatal(err)
		}
		if key.String != tc.key || extra.String != tc.extra {
			t.Errorf("%s\nuses key %q (%s), want %q (%s)", tc.query, key.String, extra.String, tc.key, tc.extra)
		}
	}
}
