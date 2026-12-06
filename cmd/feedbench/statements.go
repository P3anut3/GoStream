package main

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// statementCount is how often the API's MySQL user sent one kind of statement during a round and
// the time MySQL spent on it, from performance_schema: a text query (statement/sql/select …) or one
// step of a prepared statement (statement/com/Prepare, Execute, Close stmt). The Go driver prepares
// every query that has arguments, so each of those is a Prepare, an Execute and a Close.
//
// The counts are per user, not per statement text: MySQL keeps statement digests only for text
// queries, not for the executions of prepared statements.
type statementCount struct {
	event string
	count int64
	total time.Duration
}

// resetStatements empties MySQL's per-user statement summary, so that a round counts only its own
// statements. It needs a user allowed to truncate performance_schema tables (root here).
func resetStatements(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "TRUNCATE TABLE performance_schema.events_statements_summary_by_user_by_event_name")
	return err
}

// readStatements returns what user sent since the last reset, most frequent first. The benchmark
// connects as another user, so its own statements are left out; so are pings, which the health
// checks send every few seconds and which are not queries.
func readStatements(ctx context.Context, db *sql.DB, user string) ([]statementCount, error) {
	rows, err := db.QueryContext(ctx, `SELECT EVENT_NAME, COUNT_STAR, SUM_TIMER_WAIT
		FROM performance_schema.events_statements_summary_by_user_by_event_name
		WHERE USER = ? AND COUNT_STAR > 0 AND EVENT_NAME <> 'statement/com/Ping'
		ORDER BY COUNT_STAR DESC, EVENT_NAME`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var counts []statementCount
	for rows.Next() {
		var s statementCount
		var picoseconds uint64
		if err := rows.Scan(&s.event, &s.count, &picoseconds); err != nil {
			return nil, err
		}
		s.total = time.Duration(picoseconds / 1000)
		counts = append(counts, s)
	}
	return counts, rows.Err()
}

// isQuery reports whether the event is a query that ran: the execution of a prepared statement, or a
// text statement other than SET NAMES (statement/sql/set_option), which the driver sends when it opens
// a connection. Preparing and closing are steps of a query, not queries of their own.
func isQuery(event string) bool {
	return event == "statement/com/Execute" || (strings.HasPrefix(event, "statement/sql/") && event != "statement/sql/set_option")
}

// connectionsOpened returns how many connections user has opened to MySQL since it started (0 before
// the first). Two reads around a round tell how many connections the round opened.
func connectionsOpened(ctx context.Context, db *sql.DB, user string) (int64, error) {
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COALESCE(SUM(TOTAL_CONNECTIONS), 0) FROM performance_schema.users WHERE USER = ?", user).Scan(&total)
	return total, err
}

// textStatement is a text statement sent with schema as the default schema, normalized by MySQL
// (literals replaced by ?), and how often it ran. Only text statements have such a digest.
type textStatement struct {
	digest string
	count  int64
}

// resetTextStatements empties MySQL's per-digest statement summary.
func resetTextStatements(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "TRUNCATE TABLE performance_schema.events_statements_summary_by_digest")
	return err
}

// readTextStatements returns the text statements run with schema as the default schema since the
// last reset, most frequent first. The benchmark's own connection has no default schema.
func readTextStatements(ctx context.Context, db *sql.DB, schema string) ([]textStatement, error) {
	rows, err := db.QueryContext(ctx, `SELECT DIGEST_TEXT, COUNT_STAR
		FROM performance_schema.events_statements_summary_by_digest
		WHERE SCHEMA_NAME = ? AND DIGEST_TEXT IS NOT NULL
		ORDER BY COUNT_STAR DESC, DIGEST_TEXT`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var statements []textStatement
	for rows.Next() {
		var s textStatement
		if err := rows.Scan(&s.digest, &s.count); err != nil {
			return nil, err
		}
		statements = append(statements, s)
	}
	return statements, rows.Err()
}
