package main

import (
	"testing"
	"time"

	"gostream/internal/config"
	"gostream/internal/database"
)

func TestDatabasePoolTakesEveryField(t *testing.T) {
	got := databasePool(config.DatabaseConfig{DSN: "unused", MaxOpenConns: 7, MaxIdleConns: 5, ConnMaxLifetime: 3 * time.Minute, ConnMaxIdleTime: 40 * time.Second})
	want := database.Pool{MaxOpen: 7, MaxIdle: 5, MaxLifetime: 3 * time.Minute, MaxIdleTime: 40 * time.Second}
	if got != want {
		t.Fatalf("every pool setting reaches the database package: %+v", got)
	}
}
