package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/observe"
)

func TestDatabasePoolTakesEveryField(t *testing.T) {
	got := databasePool(config.DatabaseConfig{DSN: "unused", MaxOpenConns: 7, MaxIdleConns: 5, ConnMaxLifetime: 3 * time.Minute, ConnMaxIdleTime: 40 * time.Second})
	want := database.Pool{MaxOpen: 7, MaxIdle: 5, MaxLifetime: 3 * time.Minute, MaxIdleTime: 40 * time.Second}
	if got != want {
		t.Fatalf("every pool setting reaches the database package: %+v", got)
	}
}

// The API's pool shows on the debug port as go_sql_* with db_name="gostream", next to the other metrics.
func TestAppMetricsExportThePoolStatistics(t *testing.T) {
	// sql.Open connects to nothing yet; the statistics come from the pool object itself.
	db, err := sql.Open("mysql", "user:password@tcp(127.0.0.1:1)/gostream")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(7)
	registry := observe.NewRegistry()
	newAppMetrics(registry, db)
	text := scrape(registry)
	for _, line := range []string{
		`go_sql_max_open_connections{db_name="gostream"} 7`,
		`go_sql_open_connections{db_name="gostream"} 0`,
		`go_sql_in_use_connections{db_name="gostream"} 0`,
		`go_sql_idle_connections{db_name="gostream"} 0`,
		`go_sql_wait_count_total{db_name="gostream"} 0`,
		`go_sql_wait_duration_seconds_total{db_name="gostream"} 0`,
		`go_sql_max_idle_closed_total{db_name="gostream"} 0`,
		`go_sql_max_idle_time_closed_total{db_name="gostream"} 0`,
		`go_sql_max_lifetime_closed_total{db_name="gostream"} 0`,
		`gostream_feed_timeline_reads_total{result="hit"} 0`,
	} {
		if !strings.Contains(text, "\n"+line+"\n") {
			t.Fatalf("/metrics must show %q", line)
		}
	}
	// Without a pool (the router tests) there is nothing about it.
	registry = observe.NewRegistry()
	newAppMetrics(registry, nil)
	if strings.Contains(scrape(registry), "go_sql_") {
		t.Fatal("no database, no go_sql_ metrics")
	}
}
