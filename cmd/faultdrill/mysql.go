package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// store is the drills' own connection to MySQL, as root: it writes the videos and whom the reader follows, counts
// events and notifications, locks tables and reads the process list.
type store struct {
	db *sql.DB
}

// openStore connects with the root DSN in FAULTDRILL_MYSQL_DSN to the gostream database.
func openStore() (*store, error) {
	dsn := os.Getenv("FAULTDRILL_MYSQL_DSN")
	if dsn == "" {
		return nil, errors.New("set FAULTDRILL_MYSQL_DSN to a root DSN without a database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("FAULTDRILL_MYSQL_DSN is not a valid DSN")
	}
	cfg.DBName, cfg.ParseTime, cfg.InterpolateParams = "gostream", true, true
	cfg.Timeout = 5 * time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to MySQL: %w", err)
	}
	return &store{db: db}, nil
}

// seedVideos writes n videos of author, one minute apart and the newest a minute ago, and returns
// their IDs from the oldest to the newest.
func (s *store) seedVideos(ctx context.Context, author uint64, n int) ([]uint64, error) {
	var query strings.Builder
	query.WriteString("INSERT INTO videos (author_id, title, play_url, cover_url, created_at) VALUES ")
	args := make([]any, 0, 5*n)
	for i := 1; i <= n; i++ {
		if i > 1 {
			query.WriteString(", ")
		}
		query.WriteString("(?, ?, ?, ?, NOW() - INTERVAL ? MINUTE)")
		args = append(args, author, fmt.Sprintf("演练视频 %d", i),
			fmt.Sprintf("/uploads/videos/drill-%d.mp4", i), fmt.Sprintf("/uploads/covers/drill-%d.jpg", i), n+1-i)
	}
	if _, err := s.db.ExecContext(ctx, query.String(), args...); err != nil {
		return nil, fmt.Errorf("write the videos: %w", err)
	}
	ids, err := s.ids(ctx, "SELECT id FROM (SELECT id FROM videos WHERE author_id = ? ORDER BY id DESC LIMIT ?) AS newest ORDER BY id", author, n)
	if err != nil {
		return nil, err
	}
	if len(ids) != n {
		return nil, fmt.Errorf("wrote %d videos, found %d", n, len(ids))
	}
	return ids, nil
}

// comments counts the comments whose text begins with marker, and how many different texts they have.
func (s *store) comments(ctx context.Context, marker string) (rows, distinct int, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT content) FROM video_comments WHERE content LIKE CONCAT(?, ' %')", marker).Scan(&rows, &distinct)
	return rows, distinct, err
}

// ids runs a query for IDs.
func (s *store) ids(ctx context.Context, query string, args ...any) ([]uint64, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// seedFollowing has reader follow author and authors-1 others, each with two videos that are older than the author's.
func (s *store) seedFollowing(ctx context.Context, reader, author uint64, authors int) error {
	names := make([]any, authors-1)
	for i := range names {
		names[i] = fmt.Sprintf("drill_other%d", i+1)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO users (username, password_hash) VALUES (?, '!')"+strings.Repeat(", (?, '!')", len(names)-1), names...); err != nil {
		return fmt.Errorf("write the other authors: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO videos (author_id, title, play_url, cover_url, created_at)
		SELECT u.id, '更早的视频', '/media/videos/older.mp4', '/cover.svg', NOW() - INTERVAL days.n DAY
		FROM users AS u JOIN (SELECT 1 AS n UNION ALL SELECT 2) AS days WHERE u.username LIKE 'drill\_other%'`); err != nil {
		return fmt.Errorf("write the other authors' videos: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO follows (follower_id, followee_id)
		SELECT ?, id FROM users WHERE id = ? OR username LIKE 'drill\_other%'`, reader, author); err != nil {
		return fmt.Errorf("write whom the reader follows: %w", err)
	}
	return nil
}

// newestFollowed returns the newest n videos of the authors whom reader follows, found the plain way.
func (s *store) newestFollowed(ctx context.Context, reader uint64, n int) ([]uint64, error) {
	return s.ids(ctx, `SELECT v.id FROM videos AS v JOIN follows AS f ON f.followee_id = v.author_id
		WHERE f.follower_id = ? ORDER BY v.created_at DESC, v.id DESC LIMIT ?`, reader, n)
}

// addUpload notes a video file that user has uploaded, as the upload endpoint does.
func (s *store) addUpload(ctx context.Context, user uint64, file string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err := s.db.ExecContext(ctx, "INSERT INTO uploads (user_id, saved_name, file_type, status) VALUES (?, ?, 'video', 'pending')", user, file)
	return err
}

// eventCounts is how far the likes have travelled: into video_likes, and with their events from the outbox
// to RabbitMQ to the notifications.
type eventCounts struct {
	stored        int // likes in MySQL
	pending       int // outbox events not yet sent to RabbitMQ
	likes         int // like events in the outbox, sent or not
	notifications int // notifications of the author
	missing       int // like events without a notification
	miscounted    int // videos whose count in video_stats is not the number of their likes
}

// counts reads eventCounts; recipient is the author whose videos the fans like.
func (s *store) counts(ctx context.Context, recipient uint64) (eventCounts, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var c eventCounts
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM video_likes WHERE liked = 1),
		(SELECT COUNT(*) FROM outbox_events WHERE published_at IS NULL),
		(SELECT COUNT(*) FROM outbox_events WHERE event_type = 'like.created'),
		(SELECT COUNT(*) FROM notifications WHERE recipient_id = ?),
		(SELECT COUNT(*) FROM outbox_events AS e LEFT JOIN notifications AS n ON n.event_id = e.id
			WHERE e.event_type = 'like.created' AND n.id IS NULL),
		(SELECT COUNT(*) FROM videos AS v LEFT JOIN video_stats AS s ON s.video_id = v.id
			WHERE COALESCE(s.like_count, 0) <> (SELECT COUNT(*) FROM video_likes AS l WHERE l.video_id = v.id AND l.liked = 1))`, recipient).
		Scan(&c.stored, &c.pending, &c.likes, &c.notifications, &c.missing, &c.miscounted)
	return c, err
}

// lockTables write-locks the tables that the latest feed reads, on a connection of its own (the lock
// belongs to the session that took it), and returns the function that releases it.
func (s *store) lockTables(ctx context.Context) (unlock func() error, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "LOCK TABLES videos WRITE, users WRITE, video_likes WRITE"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("LOCK TABLES: %w", err)
	}
	return func() error {
		_, err := conn.ExecContext(context.Background(), "UNLOCK TABLES")
		conn.Close()
		return err
	}, nil
}

// lockWaiters counts the connections of the API and the worker (user gostream, not from inside the
// MySQL container, where Compose's health check connects) and how many of them wait for a lock.
func (s *store) lockWaiters(ctx context.Context) (waiting, total int, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(STATE LIKE 'Waiting for%lock'), 0), COUNT(*)
		FROM performance_schema.processlist
		WHERE USER = 'gostream' AND HOST NOT LIKE 'localhost%' AND HOST NOT LIKE '127.0.0.1%'`).Scan(&waiting, &total)
	return waiting, total, err
}
