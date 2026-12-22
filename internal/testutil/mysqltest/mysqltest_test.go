package mysqltest

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestServerDSNSkipsWithoutAServer(t *testing.T) {
	t.Setenv(EnvDSN, "")
	reached := false
	t.Run("without_server", func(t *testing.T) {
		ServerDSN(t)
		reached = true
	})
	if reached {
		t.Fatal("ServerDSN must skip the test when " + EnvDSN + " is empty")
	}
}

// New gives every call a database of its own with the whole schema, and drops it at the end.
func TestNewCreatesTheSchemaAndDropsTheDatabase(t *testing.T) {
	serverDSN := ServerDSN(t)
	// A server DSN without parseTime still gives databases that scan times: New turns it on.
	withoutParseTime, err := mysql.ParseDSN(serverDSN)
	if err != nil {
		t.Fatal(err)
	}
	withoutParseTime.ParseTime = false
	t.Setenv(EnvDSN, withoutParseTime.FormatDSN())
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	wantTables := strings.Count(string(schema), "CREATE TABLE ")
	var names []string
	t.Run("two_databases", func(t *testing.T) {
		first, second := New(t), New(t)
		if first.Name == second.Name || !strings.HasPrefix(first.Name, "gostream_test_") || len(first.Name) != len("gostream_test_")+16 {
			t.Fatalf("each database needs a generated name of its own, got %q and %q", first.Name, second.Name)
		}
		names = []string{first.Name, second.Name}
		for _, database := range []Database{first, second} {
			var current string
			var tables int
			if err := database.DB.QueryRow("SELECT DATABASE(), (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE())").Scan(&current, &tables); err != nil {
				t.Fatal(err)
			}
			if current != database.Name || tables != wantTables {
				t.Fatalf("database %s has %d tables, want the schema's %d", current, tables, wantTables)
			}
			// The DSN reaches the same database, with times parsed, for a program the test starts.
			config, err := mysql.ParseDSN(database.DSN)
			if err != nil || config.DBName != database.Name || !config.ParseTime {
				t.Fatalf("DSN %q must name the test database and parse times", database.DSN)
			}
		}
		// The two databases are separate, and times come back as time.Time.
		if _, err := first.DB.Exec("INSERT INTO users(username, password_hash) VALUES ('only_in_first', 'fixture')"); err != nil {
			t.Fatal(err)
		}
		var created time.Time
		if err := first.DB.QueryRow("SELECT created_at FROM users").Scan(&created); err != nil || created.IsZero() {
			t.Fatalf("created_at must scan into time.Time: %v", err)
		}
		var count int
		if err := second.DB.QueryRow("SELECT COUNT(*) FROM users").Scan(&count); err != nil || count != 0 {
			t.Fatalf("the second database must not see the first one's rows: %d, %v", count, err)
		}
	})
	config, err := mysql.ParseDSN(serverDSN)
	if err != nil {
		t.Fatal(err)
	}
	config.DBName = ""
	admin, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, name := range names {
		var count int
		if err := admin.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", name).Scan(&count); err != nil || count != 0 {
			t.Fatalf("database %s must be dropped when its test ends: %d, %v", name, count, err)
		}
	}
	if len(names) != 2 {
		t.Fatal("the subtest did not create its databases")
	}
}

// RowsRead counts what MySQL read for the function, not what it returned, and nothing of the counting itself.
func TestRowsRead(t *testing.T) {
	test := New(t)
	if _, err := test.DB.Exec("INSERT INTO users (username, password_hash) VALUES ('a', 'x'), ('b', 'x'), ('c', 'x'), ('d', 'x'), ('e', 'x')"); err != nil {
		t.Fatal(err)
	}
	query := func(query string) func() {
		return func() {
			var id uint64
			if err := test.DB.QueryRow(query).Scan(&id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := test.RowsRead(t, func() {}); n != 0 {
		t.Errorf("doing nothing read %d rows", n)
	}
	if n := test.RowsRead(t, query("SELECT id FROM users WHERE username = 'c'")); n != 1 {
		t.Errorf("one row by a unique key: %d", n)
	}
	// No index helps here: MySQL reads all five to return one.
	if n := test.RowsRead(t, query("SELECT id FROM users ORDER BY password_hash, id DESC LIMIT 1")); n < 5 || n > 9 {
		t.Errorf("sorting five rows to return one: %d", n)
	}
}
