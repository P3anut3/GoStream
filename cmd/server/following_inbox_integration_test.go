package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"gostream/internal/database"
	"gostream/internal/feed"
	"gostream/internal/testutil/mysqltest"
)

// TestFollowingInboxHTTPIntegration reads GET /feed/following through two routers over the same MySQL data, one with
// Redis and one without. Whether a page comes from the inbox, from MySQL because it is beyond the inbox, or because
// Redis is gone: both must return the same bytes. A follow shows the new author's older videos on the next read.
// GOSTREAM_TEST_MYSQL_DSN must point to a disposable server.
func TestFollowingInboxHTTPIntegration(t *testing.T) {
	test := mysqltest.New(t)
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	server := miniredis.RunT(t)
	client := newRedisClient(server.Addr(), "")
	t.Cleanup(func() { client.Close() })
	registry := prometheus.NewRegistry()
	db, secret, storage := database.WrapSQL(test.DB), []byte("test-only-jwt-secret-at-least-32-bytes"), newTestStorage(t)
	routers := map[string]http.Handler{
		"inbox": newRouter(db, secret, newTestFeedCursor(t), storage, client, false, nil, nil, newAppMetrics(registry, nil)),
		"mysql": newRouter(db, secret, newTestFeedCursor(t), storage, nil, false, nil, nil, nil),
	}
	send := func(router, method, path, token, body string) (int, string) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		routers[router].ServeHTTP(response, request)
		return response.Code, response.Body.String()
	}
	const credentials = `{"username":"heavy_reader","password":"following-inbox-password"}`
	if status, body := send("mysql", http.MethodPost, "/users", "", credentials); status != http.StatusCreated {
		t.Fatalf("register: %d %s", status, body)
	}
	tokens := make(map[string]string) // every router keeps its own sessions
	var reader uint64
	for name := range routers {
		status, body := send(name, http.MethodPost, "/login", "", credentials)
		var login struct {
			ID    uint64 `json:"id"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(body), &login); err != nil || status != http.StatusOK || login.Token == "" {
			t.Fatalf("login: %d %s", status, body)
		}
		reader, tokens[name] = login.ID, login.Token
	}

	// Authors 1001 to 1101 are followed, 1102 is not yet. Everybody has two videos, some at the same time.
	const firstAuthor, authors = 1001, feed.LightFollowees + 2
	var users, follows, videos []string
	for i := range authors {
		author := firstAuthor + i
		users = append(users, fmt.Sprintf("(%d, 'author_%d', 'x')", author, author))
		if i < authors-1 {
			follows = append(follows, fmt.Sprintf("(%d, %d)", reader, author))
		}
		for j := range 2 {
			videos = append(videos, fmt.Sprintf("(%d, %d, 'video', '/media/videos/a.mp4', '/cover.svg', '2026-12-01 10:00:00' + INTERVAL %d MINUTE)",
				1+i+j*authors, author, (i*7+j*11)%60))
		}
	}
	for _, insert := range []string{
		"INSERT INTO users (id, username, password_hash) VALUES " + strings.Join(users, ", "),
		"INSERT INTO follows (follower_id, followee_id) VALUES " + strings.Join(follows, ", "),
		"INSERT INTO videos (id, author_id, title, play_url, cover_url, created_at) VALUES " + strings.Join(videos, ", "),
	} {
		if _, err := test.DB.ExecContext(ctx, insert); err != nil {
			t.Fatal(err)
		}
	}
	// There is no worker here: say for it that every push is done.
	if err := feed.NewRedisInbox(client).MarkAlive(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	server.SetTTL("gostream:feed:push:alive", time.Hour)
	inboxKey := fmt.Sprintf("gostream:feed:inbox:v1:%d", reader)

	// walk reads the whole feed in pages of 20 through both routers and returns the videos in order.
	walk := func(when string) (ids []uint64) {
		t.Helper()
		cursor := ""
		for {
			path := "/feed/following?limit=20"
			if cursor != "" {
				path += "&cursor=" + url.QueryEscape(cursor)
			}
			status, got := send("inbox", http.MethodGet, path, tokens["inbox"], "")
			wantStatus, want := send("mysql", http.MethodGet, path, tokens["mysql"], "")
			if status != http.StatusOK || wantStatus != http.StatusOK || got != want {
				t.Fatalf("%s, GET %s:\n%d %s\nwithout Redis:\n%d %s", when, path, status, got, wantStatus, want)
			}
			var page struct {
				Videos []struct {
					ID uint64 `json:"id"`
				} `json:"videos"`
				NextCursor string `json:"next_cursor"`
				HasMore    bool   `json:"has_more"`
			}
			if err := json.Unmarshal([]byte(got), &page); err != nil {
				t.Fatal(err)
			}
			for _, video := range page.Videos {
				ids = append(ids, video.ID)
			}
			if cursor = page.NextCursor; !page.HasMore {
				return ids
			}
		}
	}
	built := func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if stored, err := server.ZMembers(inboxKey); err == nil && len(stored) == 101 && stored[0] == "more" {
				return
			}
			if time.Now().After(deadline) {
				stored, err := server.ZMembers(inboxKey)
				t.Fatalf("no complete inbox in the background: %d members, %v", len(stored), err)
			}
		}
	}
	sources := func() (counts []string) {
		for _, line := range strings.Split(scrape(registry), "\n") {
			if name, value, found := strings.Cut(line, "} "); found && strings.HasPrefix(line, "gostream_feed_following_pages_total") && value != "0" {
				counts = append(counts, strings.TrimSuffix(strings.TrimPrefix(name, `gostream_feed_following_pages_total{source="`), `"`)+" "+value)
			}
		}
		return counts
	}

	if ids := walk("without an inbox yet"); len(ids) != 2*(authors-1) {
		t.Fatalf("%d videos, want %d", len(ids), 2*(authors-1))
	}
	built()
	before := sources()
	walk("from the inbox")
	// 202 videos in pages of 20, one more read for each: the first four pages are within the inbox's 100.
	if after := sources(); slices.Equal(before, after) || !slices.ContainsFunc(after, func(s string) bool { return strings.HasPrefix(s, "inbox ") }) ||
		!slices.ContainsFunc(after, func(s string) bool { return strings.HasPrefix(s, "beyond ") }) {
		t.Fatalf("pages came from %v, before that from %v", after, before)
	}

	newcomer := uint64(firstAuthor + authors - 1)
	if status, body := send("inbox", http.MethodPut, fmt.Sprintf("/users/%d/follow", newcomer), tokens["inbox"], ""); status != http.StatusNoContent {
		t.Fatalf("follow: %d %s", status, body)
	}
	if server.Exists(inboxKey) {
		t.Fatal("the inbox lacks the new author's older videos and must be dropped")
	}
	if ids := walk("right after a follow"); len(ids) != 2*authors || !slices.Contains(ids, uint64(authors)) {
		t.Fatalf("%d videos, want %d with the new author's", len(ids), 2*authors)
	}
	built()
	walk("with the new author in the inbox")
	if status, body := send("inbox", http.MethodDelete, fmt.Sprintf("/users/%d/follow", newcomer), tokens["inbox"], ""); status != http.StatusNoContent {
		t.Fatalf("unfollow: %d %s", status, body)
	}
	if ids := walk("right after an unfollow"); len(ids) != 2*(authors-1) || !server.Exists(inboxKey) {
		t.Fatalf("%d videos, want %d without the author's; the inbox stays: %v", len(ids), 2*(authors-1), server.Exists(inboxKey))
	}
}
