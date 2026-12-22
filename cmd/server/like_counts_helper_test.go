package main

import (
	"context"
	"database/sql"
	"testing"

	"gostream/internal/database"
	"gostream/internal/video"
)

// countLikes stands in for the worker, which does not run in these tests: it brings the like counts in
// video_stats in line with the likes, as the worker does a moment after every like and unlike.
func countLikes(t *testing.T, pool *sql.DB) {
	t.Helper()
	if _, err := (&video.LikeCounts{DB: database.WrapSQL(pool)}).Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}
