package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gostream/internal/auth"
	"gostream/internal/testutil/mysqltest"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestPrepareCapacityAddsWhatIsMissingOnce(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, err := seed(ctx, database.DB, seedOptions{users: 20, authors: 5, videos: 40, likes: 30, days: 3, seed: 3}, now); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	data, err := prepareCapacity(ctx, database.DB, client, 30, 3, 2, 1, now)
	if err != nil || len(data.visitors) != 30 || len(data.sessions) != 30 || len(data.authors) != 5 || len(data.videos) != 40 {
		t.Fatalf("30 visitors with sessions, 5 authors, 40 videos: %d %d %d %d, %v",
			len(data.visitors), len(data.sessions), len(data.authors), len(data.videos), err)
	}
	count := func(query string) int {
		t.Helper()
		n, err := countRows(ctx, database.DB, query)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func() {
		t.Helper()
		if n := count(`SELECT COUNT(*) FROM users WHERE username LIKE 'visitor\_%' AND password_hash = '!'`); n != 30 {
			t.Fatalf("30 visitors nobody can log in as with a password: %d", n)
		}
		// Every visitor follows 3 different authors.
		if n := count(`SELECT COUNT(*) FROM (SELECT f.follower_id FROM follows f JOIN users u ON u.id = f.follower_id
			WHERE u.username LIKE 'visitor\_%' GROUP BY f.follower_id HAVING COUNT(DISTINCT f.followee_id) = 3) AS ok`); n != 30 {
			t.Fatalf("every visitor follows 3 different authors: %d visitors do", n)
		}
		if n := count("SELECT COUNT(*) FROM follows"); n != 90 {
			t.Fatalf("90 follows: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM video_comments c JOIN users u ON u.id = c.user_id WHERE u.username LIKE 'visitor\_%'`); n != 80 {
			t.Fatalf("2 comments on each of the 40 videos: %d", n)
		}
	}
	check()
	again, err := prepareCapacity(ctx, database.DB, client, 30, 3, 2, 1, now)
	if err != nil || !slices.Equal(again.visitors, data.visitors) {
		t.Fatalf("a second run finds the same visitors: %v", err)
	}
	check() // nothing added twice
	if slices.Equal(again.sessions, data.sessions) {
		t.Fatal("every run logs the visitors in again, with fresh sessions")
	}
	if _, err := prepareCapacity(ctx, database.DB, client, 31, 3, 2, 1, now); err == nil || !strings.Contains(err.Error(), "has 30 visitors") {
		t.Fatalf("another number of visitors must be refused: %v", err)
	}
	if _, err := prepareCapacity(ctx, database.DB, client, 30, 6, 2, 1, now); err == nil {
		t.Fatal("more follows than authors must be refused")
	}
}

// A step against a fake API, whose every request runs one query as the API's MySQL user: the step
// counts only its own requests and statements, not the warm-up's, and reads the runtime gauges.
func TestRunStepMeasuresOnlyTheStep(t *testing.T) {
	database := mysqltest.New(t)
	stats, user, api := apiConnection(t, database, true)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "go_goroutines 7\nprocess_resident_memory_bytes 1048576\ngo_memstats_heap_inuse_bytes 10\n"+
				"go_sql_max_open_connections 50\ngo_sql_wait_count_total 0\ngo_gc_duration_seconds_sum 0.5\ngo_gc_duration_seconds_count 9\n")
			return
		case "/fail":
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		hits.Add(1)
		var one int
		if err := api.QueryRowContext(r.Context(), "SELECT 1").Scan(&one); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	cfg := &capacityConfig{meter: meter{stats: stats, schema: database.Name, mysqlUser: user, metrics: server.URL + "/metrics"},
		step: 500 * time.Millisecond, warmup: 100 * time.Millisecond, maxInFlight: 100, stopP99: time.Second, stopErrors: 0.01, minShare: 0.5}
	send := func(ctx context.Context, i int) error {
		return call(ctx, server.Client(), http.MethodGet, server.URL+"/x", "", nil, http.StatusOK)
	}
	s, err := cfg.runStep(context.Background(), server.Client(), 200, send, send)
	if err != nil {
		t.Fatal(err)
	}
	// 200 a second: 20 in the warm-up, then 100 in the step.
	if s.target != 200 || s.summary.count != 100 || s.summary.errors != 0 || s.overload != "" || hits.Load() != 120 {
		t.Fatalf("100 requests in the step after 20 in the warm-up: %+v, %d hits, overload %q", s.summary, hits.Load(), s.overload)
	}
	if s.elapsed < 495*time.Millisecond || s.peakInFlight < 1 || s.lagP99 > 100*time.Millisecond || len(s.samples) != 100 ||
		s.lagP99 != lagPercentile(s.samples, 0.99) {
		t.Fatalf("elapsed %v, in flight %d, lag %v, %d samples", s.elapsed, s.peakInFlight, s.lagP99, len(s.samples))
	}
	if s.peaks.readings == 0 || s.peaks.goroutines != 7 || s.peaks.resident != 1<<20 || s.peaks.heap != 10 {
		t.Fatalf("the runtime gauges: %+v", s.peaks)
	}
	if !s.hasPool || s.gcCount != 0 || s.start.IsZero() || s.end.Before(s.start) {
		t.Fatalf("pool %v, collections %v, %v to %v", s.hasPool, s.gcCount, s.start, s.end)
	}
	selects := int64(0)
	for _, statement := range s.statements {
		if statement.event == "statement/sql/select" {
			selects += statement.count
		}
	}
	if selects != 100 {
		t.Fatalf("the API's user sent 100 selects in the step, the warm-up's do not count: %d (%+v)", selects, s.statements)
	}
	failing := func(ctx context.Context, i int) error {
		return call(ctx, server.Client(), http.MethodGet, server.URL+"/fail", "", nil, http.StatusOK)
	}
	s, err = cfg.runStep(context.Background(), server.Client(), 200, send, failing)
	if err != nil {
		t.Fatal(err)
	}
	if s.summary.errors != 100 || !strings.Contains(s.overload, "失败 100 个") {
		t.Fatalf("a step whose every request failed is too much: %d errors, %q", s.summary.errors, s.overload)
	}
}

// ladderAPI answers the requests of the capacity benchmarks with the status the API answers when they
// succeed, wants a valid access token where the API does, and keeps who liked what, who asked for the
// following feed and how many of each kind of request it was sent. The following feed fails once it
// has been asked failFollowingAfter times (0: never); a follow takes slowFollow once the fake has been
// sent more than slowAfter requests.
type ladderAPI struct {
	secret             []byte
	failFollowingAfter int64
	slowAfter          int64
	slowFollow         time.Duration

	requests, following atomic.Int64
	mu                  sync.Mutex
	likes               [][2]uint64 // user, video
	followingUsers      map[uint64]int
	kinds               map[string]int
}

func newLadderAPI(secret []byte) *ladderAPI {
	return &ladderAPI{secret: secret, followingUsers: map[uint64]int{}, kinds: map[string]int{}}
}

func (f *ladderAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := f.requests.Add(1)
	var user uint64
	if header := r.Header.Get("Authorization"); header != "" {
		id, _, err := auth.ParseToken(strings.TrimPrefix(header, "Bearer "), f.secret)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		user = id
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	videoPath := len(parts) >= 2 && parts[0] == "videos"
	var kind string
	status := http.StatusOK
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/feed" && user == 0:
		kind = "feed-guest"
	case r.Method == http.MethodGet && r.URL.Path == "/feed":
		kind = "feed-user"
	case r.Method == http.MethodGet && r.URL.Path == "/feed/following":
		kind = "following"
		if f.failFollowingAfter > 0 && f.following.Add(1) > f.failFollowingAfter {
			status = http.StatusInternalServerError
		}
		f.mu.Lock()
		f.followingUsers[user]++
		f.mu.Unlock()
	case r.Method == http.MethodGet && r.URL.Path == "/notifications/unread-count":
		kind = "unread"
	case r.Method == http.MethodGet && videoPath && len(parts) == 2:
		kind = "detail"
	case r.Method == http.MethodGet && videoPath && len(parts) == 3 && parts[2] == "like":
		kind = "like-status"
	case r.Method == http.MethodPut && videoPath && len(parts) == 3 && parts[2] == "like":
		kind, status = "like", http.StatusNoContent
		video, _ := strconv.ParseUint(parts[1], 10, 64)
		f.mu.Lock()
		f.likes = append(f.likes, [2]uint64{user, video})
		f.mu.Unlock()
	case r.Method == http.MethodGet && videoPath && len(parts) == 3 && parts[2] == "comments":
		kind = "comments"
	case r.Method == http.MethodPost && videoPath && len(parts) == 3 && parts[2] == "comments":
		kind, status = "comment", http.StatusCreated
		var body struct{ Content string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Content == "" {
			status = http.StatusBadRequest
		}
	case r.Method == http.MethodPut && len(parts) == 3 && parts[0] == "users" && parts[2] == "follow":
		kind, status = "follow", http.StatusNoContent
		if f.slowFollow > 0 && n > f.slowAfter {
			time.Sleep(f.slowFollow)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if user == 0 && kind != "feed-guest" && kind != "detail" && kind != "comments" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.kinds[kind]++
	f.mu.Unlock()
	w.WriteHeader(status)
}

// likedPairs are the (user, video) pairs the fake was given, sorted.
func (f *ladderAPI) likedPairs() [][2]uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	pairs := slices.Clone(f.likes)
	slices.SortFunc(pairs, func(a, b [2]uint64) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return pairs
}

// wantPairs are the (user, video) pairs of likes from, from+1, ... from+n-1, sorted.
func wantPairs(data capacityData, from, n int) [][2]uint64 {
	pairs := make([][2]uint64, n)
	for i := range pairs {
		visitor, video := likePair(from+i, len(data.visitors), len(data.videos))
		pairs[i] = [2]uint64{data.visitors[visitor], data.videos[video]}
	}
	slices.SortFunc(pairs, func(a, b [2]uint64) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return pairs
}

// ladderData is 10 visitors with sessions, 2 authors and 10 videos: 100 pairs of visitor and video.
func ladderData() capacityData {
	data := capacityData{authors: []uint64{1, 2}}
	for i := range 10 {
		data.visitors = append(data.visitors, uint64(11+i))
		data.sessions = append(data.sessions, fmt.Sprintf("session-%d", i))
		data.videos = append(data.videos, uint64(101+i))
	}
	return data
}

// ladderConfig measures the fake API at server, short steps, MySQL as database's.
func ladderConfig(t *testing.T, database mysqltest.Database, server *httptest.Server, secret []byte) *capacityConfig {
	stats, user, _ := apiConnection(t, database, true)
	return &capacityConfig{meter: meter{stats: stats, schema: database.Name, mysqlUser: user}, api: server.URL, data: database.DB, secret: secret,
		limit: 10, zipfS: 1.1, seed: 1, step: 400 * time.Millisecond, warmup: 100 * time.Millisecond, maxInFlight: 100,
		stopP99: time.Second, stopErrors: 0.01, minShare: 0.5}
}

func TestRunLaddersStopAtTheFirstStepTooMuch(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	if _, err := database.DB.ExecContext(ctx, `INSERT INTO outbox_events (event_type, payload) VALUES ('video.liked', '{}')`); err != nil {
		t.Fatal(err)
	}
	secret := []byte("ramp-test-secret")
	// 50 a second is 5 requests of warm-up and 20 in the step, 100 a second 10 and 40: the following feed
	// fails from its 51st request on, 25 of the 40 in its second step.
	api := newLadderAPI(secret)
	api.failFollowingAfter = 50
	server := httptest.NewServer(api)
	defer server.Close()
	data := ladderData()
	cfg := ladderConfig(t, database, server, secret)
	cfg.endpoints, cfg.followingSteps, cfg.likeSteps = []string{endpointFollowing, endpointLike}, []int{50, 100, 200}, []int{50, 100}
	ladders, err := runLadders(ctx, cfg, server.Client(), data, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(ladders) != 2 || ladders[0].endpoint != endpointFollowing || ladders[1].endpoint != endpointLike {
		t.Fatalf("a ladder for each endpoint, in the order given: %+v", ladders)
	}
	following := ladders[0].steps
	if len(following) != 2 || following[0].overload != "" || following[0].summary.errors != 0 || following[1].target != 100 ||
		!strings.Contains(following[1].overload, "失败 25 个") || api.following.Load() != 75 {
		t.Fatalf("the following feed stops after its second step: %d steps, %q, %d requests", len(following), following[len(following)-1].overload, api.following.Load())
	}
	if len(api.followingUsers) != len(data.visitors) || api.followingUsers[0] != 0 {
		t.Fatalf("every visitor asks for their own following feed, signed in: %v", api.followingUsers)
	}
	likes := ladders[1].steps
	if len(likes) != 2 || likes[0].overload != "" || likes[1].overload != "" || likes[0].summary.errors+likes[1].summary.errors != 0 {
		t.Fatalf("both like steps held, every like signed by its visitor: %+v", likes)
	}
	// 75 likes with the warm-ups: the first 75 pairs, none twice.
	if got := api.likedPairs(); !slices.Equal(got, wantPairs(data, 0, 75)) {
		t.Fatalf("the likes must be the first 75 pairs of visitor and video: %v", got)
	}
	if n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM outbox_events"); err != nil || n != 0 {
		t.Fatalf("the outbox is emptied after the ladders: %d, %v", n, err)
	}
}

func TestRunMixLadderStopsOnOneSlowKind(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	if _, err := database.DB.ExecContext(ctx, `INSERT INTO outbox_events (event_type, payload, published_at) VALUES
		('video.liked', '{}', NOW()), ('video.liked', '{}', NULL), ('video.commented', '{}', NULL)`); err != nil {
		t.Fatal(err)
	}
	secret := []byte("mix-test-secret")
	// The first step is 220 requests with its warm-up. From then on a follow takes 150 ms, more than
	// stopP99, but follows are 0.5% of the requests: too few to move the p99 of all of them.
	api := newLadderAPI(secret)
	api.slowAfter, api.slowFollow = 220, 150*time.Millisecond
	server := httptest.NewServer(api)
	defer server.Close()
	data := ladderData()
	cfg := ladderConfig(t, database, server, secret)
	cfg.step, cfg.stopP99, cfg.mixSteps = time.Second, 100*time.Millisecond, []int{200, 1000, 4000}
	results, err := runMixLadder(ctx, cfg, server.Client(), data, len(data.visitors)*len(data.videos)/2, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].overload != "" || results[0].summary.count != 200 {
		t.Fatalf("the first step held and the third never ran: %d steps", len(results))
	}
	follows := slices.IndexFunc(mixKinds, func(k mixKind) bool { return k.key == "follow" })
	second := results[1]
	if second.kinds[follows].count == 0 || second.overload != fmt.Sprintf("关注的 p99 %s 毫秒", ms(second.kinds[follows].p99)) ||
		second.summary.p99 > cfg.stopP99 || second.summary.errors != 0 {
		t.Fatalf("only the follows were too slow: %d follows, %q, p99 of all %v", second.kinds[follows].count, second.overload, second.summary.p99)
	}
	total := 0
	for k, kind := range second.kinds {
		total += kind.count
		if api.kinds[mixKinds[k].key] == 0 {
			t.Errorf("%s was never sent", mixKinds[k].key)
		}
	}
	if total != 1000 || second.pending != 2 || second.events != 3 || second.notifications != 0 {
		t.Fatalf("1000 requests by kind, 2 events pending of 3, no notifications: %d, %d, %d, %d", total, second.pending, second.events, second.notifications)
	}
	// The likes start halfway through the 100 pairs, so that they never meet a ramp's.
	if got := api.likedPairs(); len(got) == 0 || !slices.Equal(got, wantPairs(data, 50, len(got))) {
		t.Fatalf("the likes must be pairs 50, 51, ...: %v", got)
	}
}
