package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"gostream/internal/auth"

	"github.com/redis/go-redis/v9"
)

// hotVideo is the video every fan likes, and its author.
type hotVideo struct{ id, author uint64 }

// prepareHot adds the fans, the users who like in the benchmark, an author of their own, and the hot
// video, published a second after the newest one so that it heads the latest feed. As with the seeded
// users, nobody can log in as them with a password: the benchmark signs their tokens itself. It
// refuses a database that has them already, since the measurement must start from data it knows.
func prepareHot(ctx context.Context, db *sql.DB, fans int, now time.Time) (hotVideo, []uint64, error) {
	if fans < 1 {
		return hotVideo{}, nil, errors.New("need at least 1 fan")
	}
	var existing int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username LIKE 'fan\_%' OR username = 'hot_author'`).Scan(&existing); err != nil {
		return hotVideo{}, nil, err
	}
	if existing > 0 {
		return hotVideo{}, nil, fmt.Errorf("the database already has %d fans or the hot author: start from a fresh one", existing)
	}
	created := now.Truncate(time.Second)
	rows := make([][]any, fans)
	for i := range rows {
		rows[i] = []any{fmt.Sprintf("fan_%06d", i+1), "!", created}
	}
	if err := insertRows(ctx, db, "INSERT INTO users (username, password_hash, created_at) VALUES ", 3, rows); err != nil {
		return hotVideo{}, nil, err
	}
	fanIDs, err := ids(ctx, db, `SELECT id FROM users WHERE username LIKE 'fan\_%' ORDER BY id`)
	if err != nil {
		return hotVideo{}, nil, err
	}
	result, err := db.ExecContext(ctx, "INSERT INTO users (username, password_hash, created_at) VALUES ('hot_author', '!', ?)", created)
	if err != nil {
		return hotVideo{}, nil, err
	}
	author, err := result.LastInsertId()
	if err != nil {
		return hotVideo{}, nil, err
	}
	result, err = db.ExecContext(ctx, `INSERT INTO videos (author_id, title, play_url, cover_url, created_at)
		SELECT ?, 'hot video', '/media/videos/hot.mp4', '/cover.svg', COALESCE(MAX(created_at), ?) + INTERVAL 1 SECOND FROM videos`,
		author, created)
	if err != nil {
		return hotVideo{}, nil, err
	}
	video, err := result.LastInsertId()
	if err != nil {
		return hotVideo{}, nil, err
	}
	return hotVideo{id: uint64(video), author: uint64(author)}, fanIDs, nil
}

// addLikes makes fans like the video, with multi-row inserts straight into MySQL, and has them counted:
// the read phase measures how many likes there are, not how they got there. Fresh statistics afterwards,
// so that MySQL plans its queries for the rows that are there.
func addLikes(ctx context.Context, db *sql.DB, video uint64, fans []uint64) error {
	rows := make([][]any, len(fans))
	for i, fan := range fans {
		rows[i] = []any{fan, video}
	}
	if err := insertRows(ctx, db, "INSERT INTO video_likes (user_id, video_id) VALUES ", 2, rows); err != nil {
		return err
	}
	if err := countLikes(ctx, db); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "ANALYZE TABLE video_likes, video_stats")
	return err
}

// resetHot removes the hot video's likes, sets its like count back to 0 and removes every outbox event,
// so that each write round starts from the same state. All the events come from the benchmark's likes:
// nothing seeded goes through the API.
func resetHot(ctx context.Context, db *sql.DB, video uint64) error {
	if _, err := db.ExecContext(ctx, "DELETE FROM video_likes WHERE video_id = ?", video); err != nil {
		return err
	}
	if err := countLikes(ctx, db); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "DELETE FROM outbox_events")
	return err
}

// settleTimeout is how long the benchmark waits for the worker to write the likes that the API accepted.
const settleTimeout = 30 * time.Second

// waitForLikes waits until video has want likes in MySQL, and returns how many it has and how long that took.
// With RabbitMQ the API answers before the worker has written a like; without it they are all there at once.
// After timeout it returns what is there: the report says that likes are missing.
func waitForLikes(ctx context.Context, db *sql.DB, video uint64, want int, timeout time.Duration) (stored int, took time.Duration, err error) {
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		stored, err = countRows(ctx, db, "SELECT COUNT(*) FROM video_likes WHERE video_id = ? AND liked = 1", video)
		took = time.Since(start)
		if err != nil || stored >= want || took >= timeout {
			return stored, took, err
		}
	}
}

// countRows runs a query that counts something.
func countRows(ctx context.Context, db *sql.DB, query string, args ...any) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// createSessions logs every user in the way the login endpoint does: it creates a session in Redis
// with auth.RedisSessionStore, 32 at a time. It returns the session IDs in the order of users.
func createSessions(ctx context.Context, client *redis.Client, users []uint64) ([]string, error) {
	store := &auth.RedisSessionStore{Client: client}
	sessions := make([]string, len(users))
	var next atomic.Int64
	var failed atomic.Pointer[error]
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for failed.Load() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(users)) {
					return
				}
				id, _, err := store.Create(ctx, users[i])
				if err != nil {
					failed.CompareAndSwap(nil, &err)
					return
				}
				sessions[i] = id
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return nil, *err
	}
	return sessions, nil
}

// signTokens signs an access token for every user's session with the API's secret. A token lasts
// auth.AccessTokenTTL (15 minutes), so the benchmark signs them again before each phase.
func signTokens(users []uint64, sessions []string, secret []byte) ([]string, error) {
	tokens := make([]string, len(users))
	for i, user := range users {
		token, err := auth.GenerateToken(user, sessions[i], secret)
		if err != nil {
			return nil, err
		}
		tokens[i] = token
	}
	return tokens, nil
}
