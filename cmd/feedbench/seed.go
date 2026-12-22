package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"gostream/internal/database"
	"gostream/internal/video"
)

// seedOptions describes the data: users, of whom the first authors publish all the videos, spread
// over the last days days, and likes between random users and videos. The same seed gives the same
// data.
type seedOptions struct {
	users, authors, videos, likes, days int
	seed                                uint64
}

type seedCounts struct{ users, videos, likes int }

// seed fills a database that has no videos yet. It refuses one that has: the measurement must start
// from data it knows. Benchmark users get a password hash nothing matches, so nobody can log in as
// them.
func seed(ctx context.Context, db *sql.DB, opts seedOptions, now time.Time) (seedCounts, error) {
	if opts.authors < 1 || opts.authors > opts.users || opts.videos < 1 || opts.days < 1 ||
		opts.likes < 0 || opts.likes > opts.users*opts.videos/2 {
		return seedCounts{}, errors.New("need 1 <= authors <= users, videos >= 1, days >= 1 and at most users*videos/2 likes")
	}
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM videos").Scan(&existing); err != nil {
		return seedCounts{}, err
	}
	if existing > 0 {
		return seedCounts{}, fmt.Errorf("the database already has %d videos: seed an empty one", existing)
	}
	rng := rand.New(rand.NewPCG(opts.seed, opts.seed))
	created := now.Add(-time.Duration(opts.days) * 24 * time.Hour).Truncate(time.Second)

	users := make([][]any, opts.users)
	for i := range users {
		users[i] = []any{fmt.Sprintf("bench_%06d", i+1), "!", created}
	}
	if err := insertRows(ctx, db, "INSERT INTO users (username, password_hash, created_at) VALUES ", 3, users); err != nil {
		return seedCounts{}, err
	}
	userIDs, err := ids(ctx, db, "SELECT id FROM users WHERE username LIKE 'bench\\_%' ORDER BY id")
	if err != nil {
		return seedCounts{}, err
	}

	span := int64(time.Duration(opts.days) * 24 * time.Hour / time.Second)
	videos := make([][]any, opts.videos)
	for i := range videos {
		author := userIDs[rng.IntN(opts.authors)]
		at := now.Add(-time.Duration(rng.Int64N(span)) * time.Second).Truncate(time.Second)
		videos[i] = []any{author, fmt.Sprintf("bench video %d", i+1), fmt.Sprintf("/media/videos/bench-%d.mp4", i+1), "/cover.svg", at}
	}
	if err := insertRows(ctx, db, "INSERT INTO videos (author_id, title, play_url, cover_url, created_at) VALUES ", 5, videos); err != nil {
		return seedCounts{}, err
	}
	videoIDs, err := ids(ctx, db, "SELECT id FROM videos ORDER BY id")
	if err != nil {
		return seedCounts{}, err
	}

	seen := make(map[[2]uint64]bool, opts.likes)
	likes := make([][]any, 0, opts.likes)
	for len(likes) < opts.likes {
		pair := [2]uint64{userIDs[rng.IntN(len(userIDs))], videoIDs[rng.IntN(len(videoIDs))]}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		likes = append(likes, []any{pair[0], pair[1]})
	}
	if err := insertRows(ctx, db, "INSERT INTO video_likes (user_id, video_id) VALUES ", 2, likes); err != nil {
		return seedCounts{}, err
	}
	if err := countLikes(ctx, db); err != nil {
		return seedCounts{}, err
	}
	// Fresh statistics, so that MySQL plans the feed queries for the data that is there.
	if _, err := db.ExecContext(ctx, "ANALYZE TABLE users, videos, video_likes, video_stats"); err != nil {
		return seedCounts{}, err
	}
	var counts seedCounts
	err = db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM video_likes)").
		Scan(&counts.users, &counts.videos, &counts.likes)
	return counts, err
}

// countLikes brings video_stats in line with video_likes, with the worker's own code: the benchmark
// writes and deletes likes straight in MySQL, without the events that tell the worker to count again.
func countLikes(ctx context.Context, db *sql.DB) error {
	_, err := (&video.LikeCounts{DB: database.WrapSQL(db)}).Reconcile(ctx)
	return err
}

// insertRows inserts rows, each with width values, with one multi-row INSERT per 500 rows.
func insertRows(ctx context.Context, db *sql.DB, prefix string, width int, rows [][]any) error {
	const batch = 500
	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?,", width), ",") + ")"
	for start := 0; start < len(rows); start += batch {
		end := min(start+batch, len(rows))
		var query strings.Builder
		query.WriteString(prefix)
		args := make([]any, 0, (end-start)*width)
		for i, row := range rows[start:end] {
			if i > 0 {
				query.WriteByte(',')
			}
			query.WriteString(placeholder)
			args = append(args, row...)
		}
		if _, err := db.ExecContext(ctx, query.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func ids(ctx context.Context, db *sql.DB, query string) ([]uint64, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		all = append(all, id)
	}
	return all, rows.Err()
}
