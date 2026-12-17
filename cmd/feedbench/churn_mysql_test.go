package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gostream/internal/auth"
	"gostream/internal/testutil/mysqltest"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestPrepareChurnPublishersAndUploads(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	secret := []byte("churn-test-secret-at-least-32-bytes-long")
	cfg := &churnConfig{data: database.DB, redis: client, secret: secret, publishers: 4}
	if _, err := cfg.preparePublishers(ctx, now); err == nil || !strings.Contains(err.Error(), "seed") {
		t.Fatalf("a database without videos must be refused: %v", err)
	}
	if _, err := seed(ctx, database.DB, seedOptions{users: 10, authors: 3, videos: 20, likes: 0, days: 2, seed: 4}, now); err != nil {
		t.Fatal(err)
	}
	pub, err := cfg.preparePublishers(ctx, now)
	if err != nil || len(pub.publishers) != 4 || len(pub.sessions) != 4 {
		t.Fatalf("4 publishers, logged in: %+v, %v", pub, err)
	}
	countPublishers := func() int {
		t.Helper()
		n, err := countRows(ctx, database.DB, `SELECT COUNT(*) FROM users WHERE username LIKE 'publisher\_%' AND password_hash = '!'`)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countPublishers(); n != 4 {
		t.Fatalf("4 publishers nobody can log in as with a password: %d", n)
	}
	// Every session is a real one: a token signed for it names its publisher.
	tokens, err := signTokens(pub.publishers, pub.sessions, secret)
	if err != nil {
		t.Fatal(err)
	}
	store := &auth.RedisSessionStore{Client: client}
	for i, token := range tokens {
		user, session, err := auth.ParseToken(token, secret)
		if err != nil || user != pub.publishers[i] || session != pub.sessions[i] {
			t.Fatalf("token %d: user %d, session %q (%v)", i, user, session, err)
		}
		if exists, err := store.Exists(ctx, session); err != nil || !exists {
			t.Fatalf("session %d (%s) is not in Redis: %v", i, session, err)
		}
	}

	// Upload i waits to be published and belongs to publisher i mod 4; a second batch goes on numbering.
	uploads, err := cfg.addUploads(ctx, pub, 21)
	if err != nil || len(uploads) != 21 || pub.added != 21 {
		t.Fatalf("21 uploads: %d (%d added), %v", len(uploads), pub.added, err)
	}
	more, err := cfg.addUploads(ctx, pub, 5)
	if err != nil || len(more) != 5 || pub.added != 26 {
		t.Fatalf("5 more uploads: %d (%d added), %v", len(more), pub.added, err)
	}
	if none, err := cfg.addUploads(ctx, pub, 0); err != nil || len(none) != 0 || pub.added != 26 {
		t.Fatalf("no uploads: %v (%d added), %v", none, pub.added, err)
	}
	for batch, names := range [][]string{uploads, more} {
		for i, name := range names {
			var owner uint64
			var status, fileType string
			if err := database.DB.QueryRowContext(ctx, "SELECT user_id, status, file_type FROM uploads WHERE saved_name = ?", name).Scan(&owner, &status, &fileType); err != nil {
				t.Fatalf("batch %d, upload %d (%s): %v", batch, i, name, err)
			}
			if owner != pub.publishers[i%4] || status != "pending" || fileType != "video" {
				t.Fatalf("batch %d, upload %d (%s): owner %d, status %s, type %s", batch, i, name, owner, status, fileType)
			}
		}
	}
	if slices.Contains(uploads, more[0]) {
		t.Fatalf("the second batch reuses a name: %s", more[0])
	}

	// A second run finds the same publishers, logs them in again and names its uploads apart.
	again, err := cfg.preparePublishers(ctx, now.Add(time.Minute))
	if err != nil || !slices.Equal(again.publishers, pub.publishers) || countPublishers() != 4 {
		t.Fatalf("a second run: %+v, %d publishers, %v", again, countPublishers(), err)
	}
	for i := range pub.sessions {
		if again.sessions[i] == pub.sessions[i] {
			t.Fatalf("session %d: the same publisher needs a fresh session", i)
		}
	}
	later, err := cfg.addUploads(ctx, again, 21)
	if err != nil || slices.Contains(uploads, later[0]) {
		t.Fatalf("a second run's uploads: first %s, %v", later[0], err)
	}
	cfg.publishers = 5
	if _, err := cfg.preparePublishers(ctx, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "has 4 publishers") {
		t.Fatalf("another number of publishers must be refused: %v", err)
	}
}

// A step adds the uploads its publishes take, warm-up included, and signs fresh tokens; every publish
// takes an upload of its own, as the upload's owner.
func TestPublishingStepAddsItsUploads(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	if _, err := seed(ctx, database.DB, seedOptions{users: 10, authors: 3, videos: 20, likes: 0, days: 2, seed: 6}, now); err != nil {
		t.Fatal(err)
	}
	secret := []byte("churn-test-secret-at-least-32-bytes-long")
	api := &churnAPI{secret: secret, owner: func(name string) uint64 {
		var owner uint64
		if err := database.DB.QueryRowContext(ctx, "SELECT user_id FROM uploads WHERE saved_name = ? AND status = 'pending'", name).Scan(&owner); err != nil {
			return 0
		}
		return owner
	}}
	server := httptest.NewServer(api)
	defer server.Close()
	cfg := &limitsConfig{churnConfig: churnConfig{api: server.URL, metrics: server.URL + "/metrics", data: database.DB, redis: client, secret: secret,
		publishers: 3, limit: 10, warmup: 100 * time.Millisecond, step: 500 * time.Millisecond, maxInFlight: 100},
		stopP99: time.Second, stopErrors: 0.01, minShare: 0.95}
	pub, err := cfg.preparePublishers(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	run := cfg.stepRunner(ctx, server.Client(), pub)
	first, err := run(100, 20)
	if err != nil || first.publishes.count != 10 || first.publishes.errors != 0 || first.overload != "" {
		t.Fatalf("the first step: publishes %+v, overload %q, %v", first.publishes, first.overload, err)
	}
	second, err := run(100, 40)
	if err != nil || second.publishes.count != 20 || second.publishes.errors != 0 || second.overload != "" {
		t.Fatalf("the second step: publishes %+v, overload %q, %v", second.publishes, second.overload, err)
	}
	// 2 + 10 uploads, then 4 + 20: all of them published, none twice.
	var uploads int
	if err := database.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM uploads WHERE saved_name LIKE 'churn-%'").Scan(&uploads); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	published, refused := slices.Clone(api.published), slices.Clone(api.refused)
	api.mu.Unlock()
	slices.Sort(published)
	if uploads != 36 || pub.added != 36 || len(refused) != 0 || len(slices.Compact(published)) != 36 {
		t.Fatalf("%d uploads (%d added), %d published, refused %v", uploads, pub.added, len(published), refused)
	}
	// Publishes the API refuses make the step too much.
	api.owner = func(string) uint64 { return 0 }
	refusedStep, err := run(100, 20)
	if err != nil || refusedStep.publishes.errors != 10 || !strings.Contains(refusedStep.overload, "发布失败 10 个") {
		t.Fatalf("refused publishes: %+v, overload %q, %v", refusedStep.publishes, refusedStep.overload, err)
	}
}

// fakeFeed serves the latest feed from a list of video IDs, page by page, the cursor being the offset.
type fakeFeed struct {
	videos []uint64
	status int
	pages  int
}

func (f *fakeFeed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if r.URL.Path != "/feed" || err != nil || limit < 1 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	f.pages++
	offset := 0
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		if offset, err = strconv.Atoi(cursor); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	end := min(offset+limit, len(f.videos))
	videos := []map[string]uint64{}
	for _, id := range f.videos[min(offset, end):end] {
		videos = append(videos, map[string]uint64{"id": id})
	}
	next := ""
	if end < len(f.videos) {
		next = strconv.Itoa(end)
	}
	json.NewEncoder(w).Encode(map[string]any{"videos": videos, "next_cursor": next, "has_more": next != ""})
}

// The check walks the pages and compares the newest videos with MySQL's, in order: a video missing on
// the first page or further down, or two swapped, does not pass; a failing page is an error.
func TestChurnNewestMatchesMySQL(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if _, err := seed(ctx, database.DB, seedOptions{users: 10, authors: 3, videos: 40, likes: 0, days: 2, seed: 5}, now); err != nil {
		t.Fatal(err)
	}
	all, err := ids(ctx, database.DB, "SELECT id FROM videos ORDER BY created_at DESC, id DESC")
	if err != nil || len(all) != 40 {
		t.Fatalf("seeded videos: %v %v", all, err)
	}
	feed := &fakeFeed{}
	server := httptest.NewServer(feed)
	defer server.Close()
	cfg := &churnConfig{api: server.URL, data: database.DB, limit: 10, checkVideos: 25}
	without := func(i int) []uint64 { return slices.Delete(slices.Clone(all), i, i+1) }
	swapped := slices.Clone(all)
	swapped[21], swapped[22] = swapped[22], swapped[21]
	for _, tc := range []struct {
		name   string
		videos []uint64
		want   string
		pages  int
	}{
		{"newest_in_order", all, "一致", 3},
		{"missing_the_newest", without(0), "漏了 1 个", 3},
		{"missing_one_further_down", without(23), "漏了 1 个", 3},
		{"missing_one_past_the_check", without(30), "一致", 3},
		{"swapped_further_down", swapped, "顺序不一样", 3},
		{"feed_ends_early", all[:15], "漏了 10 个、多了 0 个", 2},
	} {
		feed.videos, feed.pages = tc.videos, 0
		check, err := cfg.checkNewest(ctx, server.Client())
		if err != nil || check.String() != tc.want || feed.pages != tc.pages {
			t.Errorf("%s: %q after %d pages, want %q after %d (%v)", tc.name, check.String(), feed.pages, tc.want, tc.pages, err)
		}
	}
	feed.status = http.StatusInternalServerError
	if _, err := cfg.checkNewest(ctx, server.Client()); err == nil {
		t.Error("a failing page must be an error, not a mismatch")
	}
	// In a step, a check that fails is noted and the run goes on.
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer metrics.Close()
	cfg.metrics, cfg.api = metrics.URL, server.URL
	step, err := cfg.runStep(ctx, server.Client(), 0, 0, nil)
	if err != nil || !strings.HasPrefix(step.newest, "没查成：") {
		t.Fatalf("a failing check in a step: %q, %v", step.newest, err)
	}
}
