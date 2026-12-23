package video

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gostream/internal/database"
)

// TestSQLUploadRepositoryAddMergedVideo checks the statement and its errors without MySQL: a record
// that is already there (an earlier try of the same merge wrote it) counts as written.
func TestSQLUploadRepositoryAddMergedVideo(t *testing.T) {
	const insertSQL = "INSERT INTO `uploads` (`user_id`,`saved_name`,`file_type`) VALUES (?,?,?)"
	boom := errors.New("connection refused")
	unknownUser := &mysql.MySQLError{Number: 1452, Message: "foreign key constraint fails"}
	for _, tc := range []struct {
		name    string
		execErr error
		want    error
	}{
		{name: "recorded"},
		{name: "already_recorded_by_an_earlier_try", execErr: &mysql.MySQLError{Number: 1062}},
		{name: "wrapped_duplicate", execErr: fmt.Errorf("driver: %w", &mysql.MySQLError{Number: 1062})},
		{name: "unknown_user_is_not_a_duplicate", execErr: unknownUser, want: unknownUser},
		{name: "database_down", execErr: boom, want: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var args []driver.NamedValue
			db := &txTestDB{ctx: ctx, exec: func(query string, got []driver.NamedValue) (driver.Result, error) {
				if query != insertSQL {
					return nil, errors.New("unexpected statement: " + query)
				}
				args = got
				if tc.execErr != nil {
					return nil, tc.execErr
				}
				return insertResult{id: 42, rows: 1}, nil
			}}
			name := testChunkID(1) + ".mp4"
			err := (&SQLUploadRepository{DB: database.WrapSQL(sql.OpenDB(db))}).AddMergedVideo(ctx, 7, name)
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			// The status is left to the column's default, pending, like a plain upload.
			if len(args) != 3 || args[0].Value != int64(7) || args[1].Value != name || args[2].Value != "video" {
				t.Fatalf("unexpected arguments %v", args)
			}
			if db.wrongContext {
				t.Fatal("the merge's context must reach the database")
			}
		})
	}
}

// TestAddMergedVideoMySQLIntegration writes merged videos into a real uploads table.
// GOSTREAM_TEST_MYSQL_DSN must point to a disposable server; the test creates and drops its own database.
func TestAddMergedVideoMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("GOSTREAM_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set GOSTREAM_TEST_MYSQL_DSN to a disposable MySQL server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := database.OpenDB(dsn, database.Pool{})
	if err != nil {
		t.Fatal("cannot connect to the disposable MySQL server")
	}
	defer admin.Close()
	name := fmt.Sprintf("gostream_merged_upload_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE `"+name+"`"); err != nil {
			t.Error(err)
		}
	}()
	config, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.DBName, config.ParseTime = name, true
	pool, err := database.OpenDB(config.FormatDSN(), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema, err := os.ReadFile("../../scripts/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range strings.Split(string(schema), ";") {
		if statement = strings.TrimSpace(statement); strings.HasPrefix(statement, "CREATE TABLE ") {
			if _, err := pool.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	result, err := pool.ExecContext(ctx, "INSERT INTO users(username, password_hash) VALUES ('merger', 'test fixture, not a login')")
	if err != nil {
		t.Fatal(err)
	}
	userID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	repository := &SQLUploadRepository{DB: database.WrapSQL(pool)}
	saved := testChunkID(1) + ".mp4"
	// The second try of the same merge writes nothing new and is not an error.
	for range 2 {
		if err := repository.AddMergedVideo(ctx, uint64(userID), saved); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	var owner uint64
	var fileType, status string
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*), MAX(user_id), MAX(file_type), MAX(status) FROM uploads WHERE saved_name = ?", saved).Scan(&count, &owner, &fileType, &status); err != nil {
		t.Fatal(err)
	}
	if count != 1 || owner != uint64(userID) || fileType != "video" || status != "pending" {
		t.Fatalf("got %d records of user %d, type %q, status %q; want one pending video of user %d", count, owner, fileType, status, userID)
	}
	// Taking it back works for its owner and only until it is published.
	stays := func(what string, user int64, status string, want bool) {
		t.Helper()
		if _, err := pool.ExecContext(ctx, "UPDATE uploads SET status = ? WHERE saved_name = ?", status, saved); err != nil {
			t.Fatal(err)
		}
		if err := repository.RemoveMergedVideo(ctx, uint64(user), saved); err != nil {
			t.Fatal(err)
		}
		var left bool
		if err := pool.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM uploads WHERE saved_name = ?)", saved).Scan(&left); err != nil || left != want {
			t.Fatalf("%s: still there %v, want %v, %v", what, left, want, err)
		}
	}
	stays("someone else's", userID+1, "pending", true)
	stays("a published one", userID, "published", true)
	stays("one that nobody has published", userID, "pending", false)
	// A user that does not exist is an error, not a record that is already there.
	if err := repository.AddMergedVideo(ctx, uint64(userID)+100, testChunkID(2)+".mp4"); err == nil {
		t.Fatal("a record for a missing user must fail")
	}
}
