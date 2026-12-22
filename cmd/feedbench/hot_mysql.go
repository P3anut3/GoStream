package main

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
	"time"
)

// digestStat is one normalized statement the API sent during a round, from MySQL's per-digest
// summary: how often it ran, the time and the CPU it took in MySQL, and the rows it read and returned.
// Only text statements have a digest. The API sends text statements when its DSN has
// interpolateParams=true, as compose.yaml sets; with false, its queries with arguments are prepared
// statements and do not show up here.
type digestStat struct {
	digest                 string
	count                  int64
	total, cpu             time.Duration
	rowsExamined, rowsSent int64
}

// readDigests returns the statements run with schema as the default schema since the last reset
// (resetTextStatements), the ones MySQL spent most time on first. The benchmark's own connection has
// no default schema, so its statements are left out.
func readDigests(ctx context.Context, db *sql.DB, schema string) ([]digestStat, error) {
	rows, err := db.QueryContext(ctx, `SELECT DIGEST_TEXT, COUNT_STAR, SUM_TIMER_WAIT, SUM_CPU_TIME, SUM_ROWS_EXAMINED, SUM_ROWS_SENT
		FROM performance_schema.events_statements_summary_by_digest
		WHERE SCHEMA_NAME = ? AND DIGEST_TEXT IS NOT NULL
		ORDER BY SUM_TIMER_WAIT DESC, DIGEST_TEXT`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var digests []digestStat
	for rows.Next() {
		var d digestStat
		var wait, cpu uint64
		if err := rows.Scan(&d.digest, &d.count, &wait, &cpu, &d.rowsExamined, &d.rowsSent); err != nil {
			return nil, err
		}
		// performance_schema counts in picoseconds.
		d.total, d.cpu = time.Duration(wait/1000), time.Duration(cpu/1000)
		digests = append(digests, d)
	}
	return digests, rows.Err()
}

// enableStatementCPU turns on the CPU time of statements in performance_schema (the consumer
// events_statements_cpu, which MySQL 8.0.28 added switched off). It costs a little on every
// statement, the same in every scenario. It needs a user allowed to change the setup (root here).
func enableStatementCPU(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "UPDATE performance_schema.setup_consumers SET ENABLED = 'YES' WHERE NAME = 'events_statements_cpu'")
	return err
}

// The global status counters a round compares before and after.
const (
	rowLockWaits = "Innodb_row_lock_waits" // row lock requests that had to wait
	rowLockTime  = "Innodb_row_lock_time"  // milliseconds spent waiting for row locks
	redoFsyncs   = "Innodb_os_log_fsyncs"  // fsync() calls on the redo log
	redoBytes    = "Innodb_os_log_written" // bytes written to the redo log
	dataFsyncs   = "Innodb_data_fsyncs"    // fsync() calls of InnoDB, the redo log's included
	rowsRead     = "Innodb_rows_read"      // rows and index entries read from InnoDB tables, whoever asked
)

var statusNames = []string{rowLockWaits, rowLockTime, redoFsyncs, redoBytes, dataFsyncs, rowsRead}

// readStatus reads the counters in statusNames from MySQL's global status.
func readStatus(ctx context.Context, db *sql.DB) (map[string]float64, error) {
	args := make([]any, len(statusNames))
	for i, name := range statusNames {
		args[i] = name
	}
	rows, err := db.QueryContext(ctx, "SELECT VARIABLE_NAME, VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME IN (?"+
		strings.Repeat(", ?", len(statusNames)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	status := make(map[string]float64, len(statusNames))
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return nil, err
		}
		if status[name], err = strconv.ParseFloat(value, 64); err != nil {
			return nil, err
		}
	}
	return status, rows.Err()
}

// fileSync is how often MySQL synced one kind of file to disk and how long that took in all.
// performance_schema counts a sync (fsync) among a file's "misc" operations, with the rare open and
// close; for the log files those are next to nothing.
type fileSync struct {
	count int64
	total time.Duration
}

// The files whose syncs a commit waits for: the redo log (innodb_flush_log_at_trx_commit=1), and the
// binary log (sync_binlog=1).
const (
	redoLogFile   = "wait/io/file/innodb/innodb_log_file"
	binaryLogFile = "wait/io/file/sql/binlog"
)

// readFileSyncs reads how often the redo log and the binary log have been synced since MySQL started.
func readFileSyncs(ctx context.Context, db *sql.DB) (map[string]fileSync, error) {
	rows, err := db.QueryContext(ctx, `SELECT EVENT_NAME, COUNT_MISC, SUM_TIMER_MISC
		FROM performance_schema.file_summary_by_event_name WHERE EVENT_NAME IN (?, ?)`, redoLogFile, binaryLogFile)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	syncs := map[string]fileSync{}
	for rows.Next() {
		var name string
		var s fileSync
		var picoseconds uint64
		if err := rows.Scan(&name, &s.count, &picoseconds); err != nil {
			return nil, err
		}
		s.total = time.Duration(picoseconds / 1000)
		syncs[name] = s
	}
	return syncs, rows.Err()
}

// syncsSince is what happened between two reads of readFileSyncs.
func syncsSince(after, before map[string]fileSync) map[string]fileSync {
	d := make(map[string]fileSync, len(after))
	for name, s := range after {
		d[name] = fileSync{count: s.count - before[name].count, total: s.total - before[name].total}
	}
	return d
}

// mean is how long one sync took on average, in milliseconds; NaN without syncs.
func (s fileSync) mean() float64 {
	if s.count == 0 {
		return math.NaN()
	}
	return msOf(s.total) / float64(s.count)
}

// mysqlSettings are the server settings behind the numbers: when a commit waits for the disk, how much
// of the data fits in memory, the isolation level, and the time zone new sessions start with (with
// SYSTEM, every conversion of a TIMESTAMP asks the C library, which takes a lock of the whole process).
type mysqlSettings struct {
	version                   string
	flushAtCommit, syncBinlog int64
	logBin                    bool
	bufferPool                int64
	isolation                 string
	timeZone, systemTimeZone  string
}

func readSettings(ctx context.Context, db *sql.DB) (mysqlSettings, error) {
	var s mysqlSettings
	err := db.QueryRowContext(ctx, `SELECT @@version, @@innodb_flush_log_at_trx_commit, @@sync_binlog, @@log_bin,
		@@innodb_buffer_pool_size, @@transaction_isolation, @@global.time_zone, @@system_time_zone`).
		Scan(&s.version, &s.flushAtCommit, &s.syncBinlog, &s.logBin, &s.bufferPool, &s.isolation, &s.timeZone, &s.systemTimeZone)
	return s, err
}
