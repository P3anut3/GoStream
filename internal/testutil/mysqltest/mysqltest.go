// Package mysqltest gives each MySQL integration test a database of its own on the disposable
// MySQL server that GOSTREAM_TEST_MYSQL_DSN points to: scripts/integration-test.sh starts one
// locally, and the CI integration job runs one as a service container. Without the variable the
// tests skip. The project's own database is never used.
package mysqltest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// EnvDSN names the environment variable with the DSN of the disposable server, without a database
// name, for example root@tcp(127.0.0.1:3306)/?parseTime=true.
const EnvDSN = "GOSTREAM_TEST_MYSQL_DSN"

// ServerDSN returns the DSN of the disposable server, or skips the test when it is not set.
func ServerDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv(EnvDSN)
	if dsn == "" {
		t.Skip("set " + EnvDSN + " to a disposable MySQL server (scripts/integration-test.sh starts one)")
	}
	return dsn
}

// Database is one test's database on the disposable server.
type Database struct {
	DB   *sql.DB // connection pool to the database, closed when the test ends
	DSN  string  // DSN of the database, for a program the test starts
	Name string  // generated name, gostream_test_ followed by 16 hexadecimal characters
}

// New creates a database with a generated name on the disposable server, creates in it every table
// of scripts/schema.sql, and drops it when the test ends. It skips the test when there is no
// server; any other problem fails the test.
func New(t testing.TB) Database {
	t.Helper()
	config, err := mysql.ParseDSN(ServerDSN(t))
	if err != nil {
		t.Fatalf("%s is not a valid DSN", EnvDSN)
	}
	config.ParseTime = true
	adminConfig := config.Clone()
	adminConfig.DBName = ""
	admin, err := sql.Open("mysql", adminConfig.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var random [8]byte
	rand.Read(random[:]) // never fails since Go 1.24
	name := "gostream_test_" + hex.EncodeToString(random[:])
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Only this generated name is ever passed to CREATE DATABASE and DROP DATABASE.
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("cannot create a test database on the disposable server: %v", err)
	}
	// Cleanups run last-in first-out: the test's pool is closed before its database is dropped.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE `"+name+"`"); err != nil {
			t.Errorf("cannot drop test database %s: %v", name, err)
		}
	})
	config.DBName = name
	db, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile(filepath.Join(moduleRoot(t), "scripts", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	tables := 0
	for _, statement := range strings.Split(string(schema), ";") {
		statement = strings.TrimSpace(statement)
		// Never run the schema's CREATE DATABASE or USE: they name the project's database.
		if !strings.HasPrefix(statement, "CREATE TABLE ") {
			continue
		}
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("cannot create the tables of scripts/schema.sql: %v", err)
		}
		tables++
	}
	if tables == 0 {
		t.Fatal("scripts/schema.sql has no CREATE TABLE statement")
	}
	return Database{DB: db, DSN: config.FormatDSN(), Name: name}
}

// RowsRead runs fn and returns how many rows and index entries MySQL read for it, its own temporary tables included:
// a query that reads and sorts more than it returns shows here, however small the test's tables are. The pool is
// limited to one connection meanwhile, because MySQL counts per connection; fn must not need two at once.
func (d Database) RowsRead(t testing.TB, fn func()) int {
	t.Helper()
	d.DB.SetMaxOpenConns(1)
	defer d.DB.SetMaxOpenConns(0)
	count := func() (n int) {
		t.Helper()
		if err := d.DB.QueryRow(`SELECT SUM(VARIABLE_VALUE) FROM performance_schema.session_status WHERE VARIABLE_NAME IN
			('Handler_read_first', 'Handler_read_key', 'Handler_read_last', 'Handler_read_next', 'Handler_read_prev',
			'Handler_read_rnd', 'Handler_read_rnd_next')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := count()
	before := count() // counting reads a little itself
	fn()
	return count() - before - (before - first)
}

// moduleRoot finds the directory with go.mod, starting from the package being tested.
func moduleRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot find go.mod above the test's directory")
		}
		dir = parent
	}
}
