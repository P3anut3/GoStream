package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"gostream/internal/database"
	"gostream/internal/feed"
	"gostream/internal/testutil/mysqltest"
)

// TestFeedHTTPMySQLIntegration reads the public feed through the real router and MySQL, in a
// database of its own on the disposable MySQL server (GOSTREAM_TEST_MYSQL_DSN) that is dropped when
// the test ends. The two viewers register and log in through the API, so their tokens carry
// sessions the router knows; the publisher is a row of its own and never logs in.
func TestFeedHTTPMySQLIntegration(t *testing.T) {
	pool := mysqltest.New(t).DB
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db := database.WrapSQL(pool)
	var queryCount atomic.Int64
	db.Callback().Query().After("gorm:query").Register("test:count-query", func(*gorm.DB) { queryCount.Add(1) })
	db.Callback().Row().After("gorm:row").Register("test:count-row", func(*gorm.DB) { queryCount.Add(1) })
	secret := []byte("test-only-jwt-secret-at-least-32-bytes")
	server := httptest.NewServer(newRouter(db, secret, newTestFeedCursor(t), newTestStorage(t), nil, false, nil, nil, nil))
	defer server.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	post := func(path string, payload any, want int) []byte {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Post(server.URL+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var data bytes.Buffer
		if _, err := data.ReadFrom(response.Body); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != want {
			t.Fatalf("POST %s expected %d, got %d", path, want, response.StatusCode)
		}
		return data.Bytes()
	}
	login := func(username string) (uint64, string) {
		t.Helper()
		credentials := map[string]string{"username": username, "password": "feed-integration-password"}
		post("/users", credentials, http.StatusCreated)
		var account struct {
			ID    uint64 `json:"id"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(post("/login", credentials, http.StatusOK), &account); err != nil || account.ID == 0 || account.Token == "" {
			t.Fatal("login did not return an ID and a token")
		}
		return account.ID, account.Token
	}
	result, err := pool.ExecContext(ctx, "INSERT INTO users(username,password_hash) VALUES ('发布者','not-a-login-password')")
	if err != nil {
		t.Fatal(err)
	}
	publisherID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	viewerA, tokenA := login("feed_viewer_a")
	viewerB, tokenB := login("feed_viewer_b")
	stamp := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	insert := func(id int, at time.Time) {
		t.Helper()
		_, err := pool.ExecContext(ctx, `INSERT INTO videos(id,author_id,title,play_url,cover_url,created_at) VALUES (?,?,?,?,?,?)`, id, publisherID, "HTTP feed fixture", "/media/videos/fixture.mp4", "/cover.svg", at)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int{301, 302, 303} {
		insert(id, stamp)
	}
	insert(304, stamp.Add(time.Minute))
	for _, like := range [][2]uint64{{viewerA, 304}, {viewerB, 304}, {viewerA, 303}} {
		if _, err := pool.ExecContext(ctx, "INSERT INTO video_likes(user_id,video_id) VALUES (?,?)", like[0], like[1]); err != nil {
			t.Fatal(err)
		}
	}
	countLikes(t, pool)
	// get reads one page as viewer (0 for a guest) and checks its videos, their like counts, the
	// viewer's own likes, and that the page takes a fixed number of batch reads (no N+1).
	get := func(query string, ids []uint64, more bool, token string, viewer uint64) feed.ListResponse {
		t.Helper()
		beforeQueries := queryCount.Load()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/feed?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("expected public feed 200, got %d", response.StatusCode)
		}
		if response.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatal("personal state must not be shared in HTTP caches")
		}
		var body feed.ListResponse
		if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		got := make([]uint64, len(body.Videos))
		for i := range body.Videos {
			got[i] = body.Videos[i].ID
			item := body.Videos[i]
			wantCount := int64(0)
			wantLiked := false
			if item.ID == 304 {
				wantCount = 2
				wantLiked = viewer == viewerA || viewer == viewerB
			}
			if item.ID == 303 {
				wantCount = 1
				wantLiked = viewer == viewerA
			}
			if item.AuthorName != "发布者" || item.LikeCount != wantCount || item.Liked != wantLiked {
				t.Fatalf("incorrect viewer %d metadata: %+v", viewer, item)
			}
		}
		if !reflect.DeepEqual(got, ids) || body.HasMore != more || (body.NextCursor != "") != more {
			t.Fatalf("unexpected feed IDs %v, has_more %v", got, body.HasMore)
		}
		wantQueries := int64(3)
		if len(ids) == 0 {
			wantQueries = 1
		}
		if queryCount.Load()-beforeQueries != wantQueries {
			t.Fatalf("expected %d batch reads, got %d", wantQueries, queryCount.Load()-beforeQueries)
		}
		return body
	}
	// A userID in the query string is ignored: only the token says who is looking.
	first := get("limit=2&userID="+strconv.FormatUint(viewerA, 10), []uint64{304, 303}, true, "", 0)
	get("limit=2&userID="+strconv.FormatUint(viewerB, 10), []uint64{304, 303}, true, tokenA, viewerA)
	get("limit=2", []uint64{304, 303}, true, tokenB, viewerB)
	insert(305, stamp.Add(2*time.Minute))
	get("limit=2&cursor="+url.QueryEscape(first.NextCursor), []uint64{302, 301}, false, "", 0)
	get("limit=2", []uint64{305, 304}, true, "", 0)
	get("limit=50", []uint64{305, 304, 303, 302, 301}, false, tokenA, viewerA)
	older, err := newTestFeedCursor(t).Encode(feed.KindLatest, feed.Position{CreatedAt: stamp.Add(-time.Minute), ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	get("limit=10&cursor="+url.QueryEscape(older), []uint64{}, false, "", 0)
}
