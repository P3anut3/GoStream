package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gostream/internal/auth"
	"gostream/internal/testutil/mysqltest"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestFollowingCheck(t *testing.T) {
	valid := func() *followingConfig {
		return &followingConfig{meter: meter{schema: "gostream"}, api: "http://api:8080", readers: 10, limit: 10,
			duration: time.Second, rounds: 1, checkReaders: 5, checkPages: 3}
	}
	cfg := valid()
	if err := cfg.check("redis:6379", "20, 200", "1,64"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.groups, []int{20, 200}) || !slices.Equal(cfg.concurrency, []int{1, 64}) {
		t.Fatalf("groups %v, concurrency %v", cfg.groups, cfg.concurrency)
	}
	for name, tc := range map[string]struct {
		change              func(*followingConfig)
		redis, groups, conc string
	}{
		"no_api":           {func(c *followingConfig) { c.api = "" }, "r:1", "20", "1"},
		"no_redis":         {func(*followingConfig) {}, "", "20", "1"},
		"schema":           {func(c *followingConfig) { c.schema = "a b" }, "r:1", "20", "1"},
		"groups_go_down":   {func(*followingConfig) {}, "r:1", "200,20", "1"},
		"group_of_nobody":  {func(*followingConfig) {}, "r:1", "0,20", "1"},
		"no_concurrency":   {func(*followingConfig) {}, "r:1", "20", "0"},
		"no_readers":       {func(c *followingConfig) { c.readers = 0 }, "r:1", "20", "1"},
		"no_time":          {func(c *followingConfig) { c.duration = 0 }, "r:1", "20", "1"},
		"negative_warm_up": {func(c *followingConfig) { c.warmup = -1 }, "r:1", "20", "1"},
		"no_check_pages":   {func(c *followingConfig) { c.checkPages = 0 }, "r:1", "20", "1"},
	} {
		c := valid()
		tc.change(c)
		if err := c.check(tc.redis, tc.groups, tc.conc); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

// followingAPI serves GET /feed/following from MySQL for the user of the access token, the cursor being the offset,
// and counts who asked. It leaves out the video hidden, which makes its pages wrong. Its /metrics say that the first
// three pages of every reader lacked an inbox and that the others came from one, and a video that was published while
// it runs shows only some time after it was first looked for.
type followingAPI struct {
	t      *testing.T
	secret []byte
	data   mysqltest.Database
	hidden uint64
	late   time.Duration

	mu    sync.Mutex
	asked map[uint64]int
	seen  map[uint64]time.Time
}

func (f *followingAPI) shows(id uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, found := f.seen[id]; !found {
		f.seen[id] = time.Now()
	}
	return time.Since(f.seen[id]) >= f.late
}

func (f *followingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/metrics" {
		f.mu.Lock()
		defer f.mu.Unlock()
		missing, inbox := 0, 0
		for _, n := range f.asked {
			missing, inbox = missing+min(n, 3), inbox+max(n-3, 0)
		}
		fmt.Fprintf(w, "gostream_feed_following_pages_total{source=\"missing\"} %d\ngostream_feed_following_pages_total{source=\"inbox\"} %d\n", missing, inbox)
		return
	}
	user, _, err := auth.ParseToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), f.secret)
	if err != nil || r.URL.Path != "/feed/following" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.asked[user]++
	f.mu.Unlock()
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	rows, err := f.data.DB.QueryContext(r.Context(), `SELECT v.id, v.title = 'just published' FROM videos v JOIN follows f ON f.followee_id = v.author_id
		WHERE f.follower_id = ? AND v.id <> ? ORDER BY v.created_at DESC, v.id DESC LIMIT ? OFFSET ?`, user, f.hidden, limit, offset)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	videos := []map[string]uint64{}
	for rows.Next() {
		var id uint64
		var published bool
		if err := rows.Scan(&id, &published); err != nil {
			f.t.Error(err)
		}
		if !published || f.shows(id) {
			videos = append(videos, map[string]uint64{"id": id})
		}
	}
	next := ""
	if len(videos) == limit {
		next = strconv.Itoa(offset + limit)
	}
	json.NewEncoder(w).Encode(map[string]any{"videos": videos, "next_cursor": next, "has_more": next != ""})
}

// The whole run on a small site: the readers of each group follow that many different authors, every one of them
// asks signed in, every loop is counted, and pages that differ from MySQL are noticed.
func TestFollowingRunMeasuresEveryGroup(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	if _, err := seed(ctx, database.DB, seedOptions{users: 12, authors: 8, videos: 700, likes: 10, days: 9, seed: 3}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	secret := []byte("following-test-secret")
	api := &followingAPI{t: t, secret: secret, data: database, late: 30 * time.Millisecond, asked: map[uint64]int{}, seen: map[uint64]time.Time{}}
	server := httptest.NewServer(api)
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	stats, user, _ := apiConnection(t, database, true)
	cfg := &followingConfig{meter: meter{stats: stats, schema: database.Name, mysqlUser: user, metrics: server.URL + "/metrics"}, api: server.URL, redis: client, data: database.DB,
		secret: secret, groups: []int{2, 5}, readers: 3, concurrency: []int{1, 4}, limit: 10, duration: 50 * time.Millisecond, rounds: 2,
		publishes: 5, checkReaders: 2, checkPages: 3, seed: 1}
	run, err := cfg.run(ctx, server.Client(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.results) != 2*2*2 {
		t.Fatalf("2 rounds of 2 groups at 2 numbers of requests at once: %d results", len(run.results))
	}
	for _, r := range run.results {
		// Every reader asked at least four times before the first loop: none lacks an inbox any more.
		if r.summary.count == 0 || r.summary.errors != 0 || r.fromInbox != 100 {
			t.Errorf("round %d, group %d, %d at once: %+v, %v of 100 pages from inboxes", r.round, r.follows, r.concurrency, r.summary, r.fromInbox)
		}
	}
	if !run.inboxes || run.building <= 0 {
		t.Errorf("the API has inboxes: %v, built in %v", run.inboxes, run.building)
	}
	for _, follows := range cfg.groups {
		delays := run.delays[follows]
		if len(delays) != 5 || !slices.IsSorted(delays) || delays[0] < api.late {
			t.Errorf("5 videos were published for the readers of %d authors and showed 30 ms after they were asked for, got %v", follows, delays)
		}
	}
	if n, err := countRows(ctx, database.DB, `SELECT COUNT(*) FROM outbox_events e JOIN videos v ON v.id = e.payload->'$.video_id' AND v.author_id = e.payload->'$.author_id'
		WHERE e.event_type = 'video.published' AND v.title = 'just published'`); err != nil || n != 10 {
		t.Errorf("10 videos were published, %d with their event, %v", n, err)
	}
	if run.checked != 2*2*3 || run.wrong != 0 {
		t.Fatalf("3 pages of 2 readers of 2 groups compared, none wrong: %d, %d", run.checked, run.wrong)
	}
	for _, follows := range cfg.groups {
		n, err := countRows(ctx, database.DB, `SELECT COUNT(*) FROM (SELECT f.follower_id FROM follows f JOIN users u ON u.id = f.follower_id
			WHERE u.username LIKE CONCAT('reader\_', ?, '\_%') GROUP BY f.follower_id HAVING COUNT(*) = ?) AS ok`, follows, follows)
		if err != nil || n != cfg.readers {
			t.Errorf("%d readers follow %d authors: %d do, %v", cfg.readers, follows, n, err)
		}
		n, err = countRows(ctx, database.DB, `SELECT COUNT(DISTINCT f.followee_id) FROM follows f JOIN users u ON u.id = f.follower_id
			WHERE u.username LIKE CONCAT('reader\_', ?, '\_%')`, follows)
		if err != nil || n <= follows {
			t.Errorf("the readers of a group must not all follow the same %d authors: %d authors in all, %v", follows, n, err)
		}
	}
	if len(api.asked) != 2*cfg.readers {
		t.Errorf("all %d readers ask for their own feed: %v", 2*cfg.readers, api.asked)
	}
	// They take turns in the loops too, and not only while the inboxes are built: a third of the pages for each.
	for _, follows := range cfg.groups {
		readers, err := ids(ctx, database.DB, fmt.Sprintf(`SELECT id FROM users WHERE username LIKE 'reader\_%d\_%%'`, follows))
		if err != nil {
			t.Fatal(err)
		}
		measured := 0
		for _, r := range run.results {
			if r.follows == follows {
				measured += r.summary.count
			}
		}
		for _, reader := range readers {
			if api.asked[reader] < measured/cfg.readers/2 {
				t.Errorf("the %d readers of %d authors took turns for %d pages, but reader %d asked for %d", cfg.readers, follows, measured, reader, api.asked[reader])
			}
		}
	}

	// A feed that leaves out the newest video of a reader of the check is wrong from the first page on.
	readers, err := ids(ctx, database.DB, `SELECT id FROM users WHERE username LIKE 'reader\_5\_%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	err = database.DB.QueryRowContext(ctx, `SELECT v.id FROM videos v JOIN follows f ON f.followee_id = v.author_id
		WHERE f.follower_id = ? ORDER BY v.created_at DESC, v.id DESC LIMIT 1`, readers[0]).Scan(&api.hidden)
	if err != nil {
		t.Fatal(err)
	}
	group := readerGroup{follows: 5, readers: readers, sessions: []string{"a", "b", "c"}}
	if checked, wrong, err := cfg.comparePages(ctx, server.Client(), group); err != nil || checked != 6 || wrong < 3 {
		t.Fatalf("a missing video: %d pages, %d wrong, %v", checked, wrong, err)
	}
	if _, err := cfg.run(ctx, server.Client(), io.Discard); err == nil || !strings.Contains(err.Error(), "already has 6 readers") {
		t.Fatalf("a database with readers must be refused: %v", err)
	}
}

func TestInsertRowsAtOnceStopsAtAFailure(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	rows := make([][]any, 5*insertBatch+7)
	for i := range rows {
		rows[i] = []any{i + 1, "user_" + strconv.Itoa(i+1), "x"}
	}
	if err := insertRowsAtOnce(ctx, database.DB, "INSERT INTO users (id, username, password_hash) VALUES ", 3, rows); err != nil {
		t.Fatal(err)
	}
	if n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM users"); err != nil || n != len(rows) {
		t.Fatalf("%d rows of %d, %v", n, len(rows), err)
	}
	if err := insertRowsAtOnce(ctx, database.DB, "INSERT INTO users (id, username, password_hash) VALUES ", 3, rows); err == nil || !strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("the same rows again must fail with the reason, got %v", err)
	}
}

// An API without inboxes gets no events, which its worker would not know, and there is nothing to wait for.
func TestFollowingRunWithoutInboxes(t *testing.T) {
	database := mysqltest.New(t)
	ctx := context.Background()
	if _, err := seed(ctx, database.DB, seedOptions{users: 6, authors: 5, videos: 100, likes: 10, days: 9, seed: 3}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	secret := []byte("following-test-secret")
	server := httptest.NewServer(&followingAPI{t: t, secret: secret, data: database, asked: map[uint64]int{}, seen: map[uint64]time.Time{}})
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	stats, user, _ := apiConnection(t, database, true)
	cfg := &followingConfig{meter: meter{stats: stats, schema: database.Name, mysqlUser: user}, api: server.URL, redis: client, data: database.DB,
		secret: secret, groups: []int{2}, readers: 2, concurrency: []int{1}, limit: 10, duration: 20 * time.Millisecond, rounds: 1, publishes: 3, checkPages: 1, seed: 1}
	run, err := cfg.run(ctx, server.Client(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if run.inboxes || !math.IsNaN(run.results[0].fromInbox) || len(run.delays[2]) != 3 {
		t.Fatalf("inboxes %v, %v of 100 pages from them, delays %v", run.inboxes, run.results[0].fromInbox, run.delays)
	}
	if n, err := countRows(ctx, database.DB, "SELECT COUNT(*) FROM outbox_events"); err != nil || n != 0 {
		t.Fatalf("%d events, %v", n, err)
	}
}

// The CPU time of the API comes from its /metrics and that of Redis from INFO; what cannot be read is not a number.
func TestFollowingState(t *testing.T) {
	body := "# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total 12.5\n" +
		"gostream_feed_following_pages_total{source=\"inbox\"} 30\ngostream_feed_following_pages_total{source=\"light\"} 10\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), MaxRetries: -1})
	defer client.Close()
	cfg := &followingConfig{meter: meter{metrics: server.URL}, redis: client}
	state := cfg.state(context.Background(), server.Client())
	if state.apiCPU != 12500 || !math.IsNaN(state.redisCPU) || state.pages["inbox"] != 30 || state.pages["light"] != 10 {
		t.Fatalf("12.5 seconds of the API, and nothing from a Redis that does not tell: %+v", state)
	}
	if share := inboxShare(map[string]float64{"inbox": 27, "light": 9}, state.pages); share != 75 {
		t.Fatalf("3 of 4 pages came from an inbox, got %v of 100", share)
	}
	if !math.IsNaN(inboxShare(nil, nil)) || !math.IsNaN(inboxShare(state.pages, state.pages)) {
		t.Fatal("without inboxes, or without a page, there is no share")
	}
	cfg.metrics = ""
	if state := cfg.state(context.Background(), server.Client()); !math.IsNaN(state.apiCPU) || state.pages != nil {
		t.Fatalf("without /metrics nothing is known of the API, got %+v", state)
	}
	if total, ok := redisCPUTime("# CPU\r\nused_cpu_sys:1.250000\r\nused_cpu_user:2.500000\r\nused_cpu_sys_children:9.0\r\n"); !ok || total != 3.75 {
		t.Fatalf("1.25 + 2.5 seconds: %v, %v", total, ok)
	}
	if _, ok := redisCPUTime("used_cpu_sys:1.25\r\n"); ok {
		t.Fatal("half of the time is not the time")
	}
}

func TestWriteFollowingReport(t *testing.T) {
	cfg := &followingConfig{groups: []int{20, 200}, readers: 100, concurrency: []int{1, 64}, limit: 10, duration: 3 * time.Second,
		rounds: 2, publishes: 4, checkReaders: 20, checkPages: 3}
	loop := func(follows, workers, round, count, errors int, p50 time.Duration) followingResult {
		r := followingResult{follows: follows, concurrency: workers, round: round, elapsed: 2 * time.Second, apiCPU: float64(count) / 4, redisCPU: math.NaN(), fromInbox: 100 * float64(follows/200),
			summary: summary{count: count, errors: errors, p50: p50, p99: 2 * p50}}
		if errors > 0 {
			r.summary.errorKinds = map[string]int{"status 500": errors}
		}
		r.status = map[string]float64{rowsRead: float64(270 * count)}
		r.digests = []digestStat{{count: int64(count), cpu: time.Duration(count) * 500 * time.Microsecond}}
		return r
	}
	run := &followingRun{checked: 120, inboxes: true, building: 1500 * time.Millisecond, delays: map[int][]time.Duration{
		20: {time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond}}, results: []followingResult{
		loop(20, 1, 1, 1000, 0, time.Millisecond), loop(20, 1, 2, 1200, 0, 2*time.Millisecond),
		loop(20, 64, 1, 8000, 0, 5*time.Millisecond), loop(20, 64, 2, 8000, 0, 5*time.Millisecond),
		loop(200, 1, 1, 400, 0, 3*time.Millisecond), loop(200, 1, 2, 400, 0, 3*time.Millisecond),
		loop(200, 64, 1, 4000, 100, 9*time.Millisecond), loop(200, 64, 2, 4000, 100, 9*time.Millisecond),
	}}
	var out strings.Builder
	writeFollowingReport(&out, cfg, run)
	report := out.String()
	for _, want := range []string{
		"| 20 | 1 | 550（500～600） | 1.50（1.00～2.00） | 3.00（2.00～4.00） | 0 | 0% | 270 | 0.50 | 0.25 | — |",
		"| 200 | 64 | 1950 | 9.00 | 18.0 | 100 | 100% | 270 | 0.50 | 0.25 | — |",
		"直到该有收件箱的都有了，用了 1.5s",
		"| 20 | 2.00 | 4.00 | 4.00 |",
		"失败的请求：`status 500` 200",
		"120 页全部一致",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	run.wrong = 2
	out.Reset()
	if writeFollowingReport(&out, cfg, run); !strings.Contains(out.String(), "**不对**") || !strings.Contains(out.String(), "有 2 页不一样") {
		t.Errorf("wrong pages must stand out:\n%s", out.String())
	}
}
