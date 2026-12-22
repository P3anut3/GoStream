package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"gostream/internal/testutil/mysqltest"
)

func TestPrepareHotAddsTheFansAndTheNewestVideo(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, err := seed(ctx, database.DB, seedOptions{users: 20, authors: 4, videos: 50, likes: 60, days: 3, seed: 3}, now); err != nil {
		t.Fatal(err)
	}
	hot, fans, err := prepareHot(ctx, database.DB, 30, now)
	if err != nil || len(fans) != 30 {
		t.Fatalf("30 fans: %d, %v", len(fans), err)
	}
	var newest, author uint64
	var authorName string
	if err := database.DB.QueryRowContext(ctx, "SELECT id FROM videos ORDER BY created_at DESC, id DESC LIMIT 1").Scan(&newest); err != nil || newest != hot.id {
		t.Fatalf("the hot video must head the latest feed: newest %d, hot %d, %v", newest, hot.id, err)
	}
	err = database.DB.QueryRowContext(ctx, "SELECT v.author_id, u.username FROM videos v JOIN users u ON u.id = v.author_id WHERE v.id = ?", hot.id).Scan(&author, &authorName)
	if err != nil || author != hot.author || authorName != "hot_author" {
		t.Fatalf("the hot video's author: %d %q, %v", author, authorName, err)
	}
	if n, err := countRows(ctx, database.DB, `SELECT COUNT(*) FROM users WHERE username LIKE 'fan\_%' AND password_hash = '!'`); err != nil || n != 30 {
		t.Fatalf("30 fans nobody can log in as with a password: %d, %v", n, err)
	}
	if _, _, err := prepareHot(ctx, database.DB, 30, now); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("a database with fans must be refused: %v", err)
	}
	if _, _, err := prepareHot(ctx, database.DB, 0, now); err == nil {
		t.Fatal("no fans must be refused")
	}

	likes := func() int {
		t.Helper()
		n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM video_likes WHERE video_id = ?", hot.id)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, step := range []struct{ from, to int }{{0, 10}, {10, 25}, {25, 25}} {
		if err := addLikes(ctx, database.DB, hot.id, fans[step.from:step.to]); err != nil {
			t.Fatal(err)
		}
		if got := likes(); got != step.to {
			t.Fatalf("after adding fans %d to %d: %d likes", step.from, step.to, got)
		}
		if n, err := countRows(ctx, database.DB, "SELECT COALESCE(SUM(like_count), 0) FROM video_stats WHERE video_id = ?", hot.id); err != nil || n != step.to {
			t.Fatalf("after adding fans %d to %d the count says %d, %v", step.from, step.to, n, err)
		}
	}
	// Likes that the worker has not written yet are waited for; ones that never come are not, for ever.
	written := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := database.DB.ExecContext(ctx, "INSERT INTO video_likes (user_id, video_id) VALUES (?, ?)", fans[25], hot.id)
		written <- err
	}()
	if n, took, err := waitForLikes(ctx, database.DB, hot.id, 26, 10*time.Second); err != nil || n != 26 || took < 50*time.Millisecond {
		t.Fatalf("waiting for the 26th like: %d after %v, %v", n, took, err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if n, took, err := waitForLikes(ctx, database.DB, hot.id, 27, 100*time.Millisecond); err != nil || n != 26 || took < 100*time.Millisecond {
		t.Fatalf("a like that never comes: %d after %v, %v", n, took, err)
	}
	// A like through the API would also have left an event in the outbox.
	if _, err := database.DB.ExecContext(ctx, "INSERT INTO outbox_events (event_type, payload) VALUES ('like.created', '{}')"); err != nil {
		t.Fatal(err)
	}
	if err := resetHot(ctx, database.DB, hot.id); err != nil {
		t.Fatal(err)
	}
	if got := likes(); got != 0 {
		t.Fatalf("the reset must remove the hot video's likes: %d left", got)
	}
	if n, err := countRows(ctx, database.DB, "SELECT SUM(like_count) FROM video_stats"); err != nil || n != 60 {
		t.Fatalf("after the reset only the 60 seeded likes may be counted: %d, %v", n, err)
	}
	if n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM outbox_events"); err != nil || n != 0 {
		t.Fatalf("the reset must empty the outbox: %d, %v", n, err)
	}
	if n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM video_likes"); err != nil || n != 60 {
		t.Fatalf("the seeded likes of other videos must stay: %d, %v", n, err)
	}
}

// What the hot-video benchmark reads from MySQL: the API user's statements with the rows they examined,
// the status counters, the syncs of the logs, the settings, and all of it around a round (observe).
func TestHotReadsWhatMySQLRecorded(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, err := seed(ctx, database.DB, seedOptions{users: 10, authors: 2, videos: 20, likes: 10, days: 1, seed: 5}, now); err != nil {
		t.Fatal(err)
	}
	hot, fans, err := prepareHot(ctx, database.DB, 40, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := addLikes(ctx, database.DB, hot.id, fans); err != nil {
		t.Fatal(err)
	}
	stats, user, api := apiConnection(t, database, true)
	if err := enableStatementCPU(ctx, stats); err != nil {
		t.Fatal(err)
	}
	settings, err := readSettings(ctx, stats)
	if err != nil || !strings.HasPrefix(settings.version, "8.") || settings.bufferPool <= 0 || settings.isolation == "" ||
		settings.timeZone == "" || settings.systemTimeZone == "" {
		t.Fatalf("settings: %+v, %v", settings, err)
	}

	m := &meter{stats: stats, schema: database.Name, mysqlUser: user}
	o, err := observe(ctx, m, nil, func(ctx context.Context) error {
		for range 3 {
			var n int
			if err := api.QueryRowContext(ctx, "SELECT COUNT(*) FROM video_likes WHERE video_id = ?", hot.id).Scan(&n); err != nil || n != 40 {
				t.Errorf("the hot video's likes: %d, %v", n, err)
			}
		}
		// A commit by someone else in the meantime: the status counters and the syncs see it.
		_, err := database.DB.ExecContext(ctx, "INSERT INTO outbox_events (event_type, payload) VALUES ('like.created', '{}')")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.start.IsZero() || o.end.Before(o.start) || o.hasPool {
		t.Fatalf("times %v to %v, pool %v (no /metrics given)", o.start, o.end, o.hasPool)
	}
	var counted *digestStat
	for i, d := range o.digests {
		if strings.Contains(d.digest, "video_likes") && strings.Contains(d.digest, "COUNT") {
			counted = &o.digests[i]
		}
	}
	// Picoseconds turned into time: three counts of 40 rows take well under 50 ms, and with the CPU
	// time turned on, some CPU.
	if counted == nil || counted.count != 3 || counted.rowsExamined < 3*40 || counted.total <= 0 || counted.total > 50*time.Millisecond || counted.cpu <= 0 {
		t.Fatalf("the counting statement, 3 times over 40 likes: %+v in %+v", counted, o.digests)
	}
	selects := 0.0
	for _, s := range o.statements {
		if s.event == "statement/sql/select" {
			selects += float64(s.count)
		}
	}
	if selects != 3 {
		t.Fatalf("the API's user sent 3 selects, and only those count: %+v", o.statements)
	}
	for _, name := range statusNames {
		if _, ok := o.status[name]; !ok {
			t.Fatalf("status counter %s missing: %v", name, o.status)
		}
	}
	if settings.flushAtCommit == 1 && (o.status[redoFsyncs] < 1 || o.syncs[redoLogFile].count < 1) {
		t.Fatalf("a commit syncs the redo log: status %v, syncs %+v", o.status, o.syncs)
	}
	if settings.logBin && settings.syncBinlog == 1 && o.syncs[binaryLogFile].count < 1 {
		t.Fatalf("a commit syncs the binary log: %+v", o.syncs)
	}
	if o.status[rowLockWaits] != 0 {
		t.Fatalf("nothing waited for a row lock: %v", o.status)
	}
	// The round's counts are differences: smaller than the totals since MySQL started, which include
	// the seeding before the round.
	total, err := readStatus(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	totalSyncs, err := readFileSyncs(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	if o.status[redoBytes] >= total[redoBytes] || o.syncs[redoLogFile].count >= totalSyncs[redoLogFile].count {
		t.Fatalf("the round's redo bytes %v and syncs %d must be less than the totals %v and %d",
			o.status[redoBytes], o.syncs[redoLogFile].count, total[redoBytes], totalSyncs[redoLogFile].count)
	}
}
