package main

import (
	"context"
	"database/sql"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gostream/internal/testutil/mysqltest"

	"github.com/go-sql-driver/mysql"
)

func TestSeedFillsAnEmptyDatabase(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	opts := seedOptions{users: 50, authors: 5, videos: 300, likes: 400, days: 30, seed: 7}
	counts, err := seed(ctx, database.DB, opts, now)
	if err != nil || counts != (seedCounts{users: 50, videos: 300, likes: 400}) {
		t.Fatalf("seed: %+v %v", counts, err)
	}
	var strangers int
	if err := database.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM videos WHERE author_id NOT IN
		(SELECT id FROM (SELECT id FROM users ORDER BY id LIMIT 5) AS authors)`).Scan(&strangers); err != nil || strangers != 0 {
		t.Fatalf("only the first 5 users publish: %d others, %v", strangers, err)
	}
	var oldest, newest time.Time
	if err := database.DB.QueryRowContext(ctx, "SELECT MIN(created_at), MAX(created_at) FROM videos").Scan(&oldest, &newest); err != nil {
		t.Fatal(err)
	}
	if oldest.Before(now.Add(-30*24*time.Hour)) || newest.After(now) {
		t.Fatalf("the videos were published over the last 30 days: %v to %v", oldest, newest)
	}
	var loginable int
	if err := database.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE password_hash <> '!'").Scan(&loginable); err != nil || loginable != 0 {
		t.Fatalf("nobody may log in as a benchmark user: %d, %v", loginable, err)
	}
	if _, err := seed(ctx, database.DB, opts, now); err == nil || !strings.Contains(err.Error(), "already has 300 videos") {
		t.Fatalf("a database with videos must be refused: %v", err)
	}
	// The same seed gives the same data.
	other := mysqltest.New(t)
	if _, err := seed(ctx, other.DB, opts, now); err != nil {
		t.Fatal(err)
	}
	if first, second := videoRows(t, database.DB), videoRows(t, other.DB); first != second {
		t.Fatalf("the same seed must give the same videos:\n%s\n%s", first, second)
	}
	for _, bad := range []seedOptions{
		{users: 5, authors: 6, videos: 1, days: 1},
		{users: 2, authors: 1, videos: 2, likes: 3, days: 1},
		{users: 2, authors: 1, videos: 2, days: 0},
	} {
		if _, err := seed(ctx, mysqltest.New(t).DB, bad, now); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
}

func videoRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT author_id, created_at FROM videos ORDER BY id LIMIT 20")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var author uint64
		var at time.Time
		if err := rows.Scan(&author, &at); err != nil {
			t.Fatal(err)
		}
		b.WriteString(at.UTC().Format(time.DateTime) + " " + string(rune('0'+author%10)) + "\n")
	}
	return b.String()
}

// performance_schema counts what the API's MySQL user sends, prepared statements included, and leaves
// out the benchmark's own statements and the health checks' pings.
// apiConnection returns the benchmark's connection (root, no default schema), and a MySQL user of its
// own for the API with a pool connected as that user, with charset=utf8mb4 as in the API's DSN. The
// user is dropped after the test. interpolate picks how the driver sends a query with arguments:
// prepared on the server (prepare, execute, close) or with the arguments escaped into the SQL (one
// text statement). It is set either way, so the test environment's server DSN does not decide it.
func apiConnection(t *testing.T, database mysqltest.Database, interpolate bool) (stats *sql.DB, user string, api *sql.DB) {
	t.Helper()
	root, err := mysql.ParseDSN(database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	root.DBName = ""
	if stats, err = sql.Open("mysql", root.FormatDSN()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stats.Close() })
	user = "fb_" + database.Name[len(database.Name)-12:]
	for _, statement := range []string{
		"CREATE USER '" + user + "'@'%' IDENTIFIED BY 'feedbench-test-password'",
		"GRANT SELECT ON `" + database.Name + "`.* TO '" + user + "'@'%'",
	} {
		if _, err := stats.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { stats.Exec("DROP USER IF EXISTS '" + user + "'@'%'") })
	apiConfig := *root
	apiConfig.User, apiConfig.Passwd, apiConfig.DBName = user, "feedbench-test-password", database.Name
	apiConfig.Params = map[string]string{"charset": "utf8mb4"}
	apiConfig.InterpolateParams = interpolate
	if api, err = sql.Open("mysql", apiConfig.FormatDSN()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close() })
	return stats, user, api
}

func TestStatementsCountTheAPIsQueries(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interpolate bool
		want        map[string]int64 // statements by kind
		digests     map[string]int64 // text statements by digest
	}{
		// Prepared on the server: each of the 3 queries with arguments is a Prepare, an Execute and a Close.
		{"prepared", false,
			map[string]int64{"statement/com/Prepare": 3, "statement/com/Execute": 3, "statement/com/Close stmt": 3, "statement/sql/select": 2, "statement/sql/set_option": 1},
			map[string]int64{"SELECT COUNT ( * ) FROM `users`": 2, "SET NAMES `utf8mb4`": 1}},
		// interpolateParams: the driver escapes the arguments into the SQL, so the 3 queries are text
		// statements too, and MySQL's digest puts the ? back.
		{"interpolated", true,
			map[string]int64{"statement/sql/select": 5, "statement/sql/set_option": 1},
			map[string]int64{"SELECT COUNT ( * ) FROM `users`": 2, "SET NAMES `utf8mb4`": 1, "SELECT `id` FROM `videos` WHERE `id` > ? LIMIT ?": 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := mysqltest.New(t)
			stats, user, api := apiConnection(t, database, tc.interpolate)
			ctx := context.Background()
			if opened, err := connectionsOpened(ctx, stats, user); err != nil || opened != 0 {
				t.Fatalf("a new user has opened no connections: %d %v", opened, err)
			}
			// The driver sends SET NAMES on every new connection, because the DSN sets charset.
			api.SetMaxOpenConns(1)
			if err := resetStatements(ctx, stats); err != nil {
				t.Fatal(err)
			}
			if err := resetTextStatements(ctx, stats); err != nil {
				t.Fatal(err)
			}
			if err := api.PingContext(ctx); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				rows, err := api.QueryContext(ctx, "SELECT id FROM videos WHERE id > ? LIMIT ?", 0, 5)
				if err != nil {
					t.Fatal(err)
				}
				rows.Close()
			}
			var n int
			for range 2 {
				if err := api.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
					t.Fatal(err)
				}
			}
			if err := api.PingContext(ctx); err != nil {
				t.Fatal(err)
			}
			// Root's statements (the benchmark's) must not count for the API's user.
			if err := stats.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+database.Name+"`.users").Scan(&n); err != nil {
				t.Fatal(err)
			}
			statements, err := readStatements(ctx, stats, user)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int64{}
			for _, s := range statements {
				counts[s.event] = s.count
				if s.total <= 0 {
					t.Fatalf("a statement that ran took some time: %+v", s)
				}
			}
			if !maps.Equal(counts, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, counts)
			}
			// Either way 5 queries ran: 3 with arguments and 2 COUNT(*); SET NAMES is not one.
			queries := perRequest(isQuery, false)(result{summary: summary{count: 1}, hasStatements: true, statements: statements})
			if queries != 5 {
				t.Fatalf("5 queries; SET NAMES is not one, got %v", queries)
			}
			// The text statements by digest of the API's schema: root's COUNT(*) has no default schema
			// and is not among them.
			texts, err := readTextStatements(ctx, stats, database.Name)
			if err != nil {
				t.Fatal(err)
			}
			digests := map[string]int64{}
			for _, s := range texts {
				digests[s.digest] = s.count
			}
			if !maps.Equal(digests, tc.digests) {
				t.Fatalf("want the text statements %v, got %v", tc.digests, digests)
			}
			if opened, err := connectionsOpened(ctx, stats, user); err != nil || opened != 1 {
				t.Fatalf("the API's user opened one connection: %d %v", opened, err)
			}
			if err := resetStatements(ctx, stats); err != nil {
				t.Fatal(err)
			}
			if statements, err := readStatements(ctx, stats, user); err != nil || len(statements) != 0 {
				t.Fatalf("after a reset nothing is counted: %+v %v", statements, err)
			}
		})
	}
}

// measure counts only the round: what the API did before it does not count, and the connections are
// those opened during the round. Without idle connections every request opens one, so there is one
// SET NAMES per request, and it is not a query.
func TestMeasureCountsOnlyTheRound(t *testing.T) {
	database := mysqltest.New(t)
	stats, user, api := apiConnection(t, database, false)
	ctx := context.Background()
	var n int
	if err := api.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		t.Fatal(err)
	}
	api.SetMaxIdleConns(0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		if err := api.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM videos WHERE id > ?", 0).Scan(&n); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	sc := scenario{key: scenarioMiss, feedURL: server.URL, run: func(ctx context.Context) ([]sample, time.Duration, error) {
		samples, err := sequential(ctx, getter(client, server.URL), 4, func(context.Context) error { return nil })
		return samples, time.Second, err
	}}
	r, err := measure(ctx, config{stats: stats, schema: database.Name, mysqlUser: user}, client, sc, 1)
	if err != nil || r.summary.count != 4 || r.summary.errors != 0 || !r.hasStatements {
		t.Fatalf("4 requests, each with one query: %+v %v", r, err)
	}
	if r.connections != 4 || connectionsPerRequest(r) != 1 {
		t.Fatalf("every request opened a connection, and the one before the round does not count: %d", r.connections)
	}
	if got := queriesPerRequest(r); got != 1 {
		t.Fatalf("one query per request; SET NAMES and the COUNT(*) before the round are not among them: %v in %+v", got, r.statements)
	}
	digests := map[string]int64{}
	for _, s := range r.texts {
		digests[s.digest] = s.count
	}
	if digests["SET NAMES `utf8mb4`"] != 4 || len(digests) != 1 {
		t.Fatalf("the only text statements of the round are the 4 SET NAMES: %v", digests)
	}
}
