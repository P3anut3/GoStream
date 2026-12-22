package main

import (
	"context"
	"encoding/json"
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
// and counts who asked. It leaves out the video hidden, which makes its pages wrong.
type followingAPI struct {
	t      *testing.T
	secret []byte
	data   mysqltest.Database
	hidden uint64

	mu    sync.Mutex
	asked map[uint64]int
}

func (f *followingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	rows, err := f.data.DB.QueryContext(r.Context(), `SELECT v.id FROM videos v JOIN follows f ON f.followee_id = v.author_id
		WHERE f.follower_id = ? AND v.id <> ? ORDER BY v.created_at DESC, v.id DESC LIMIT ? OFFSET ?`, user, f.hidden, limit, offset)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	videos := []map[string]uint64{}
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			f.t.Error(err)
		}
		videos = append(videos, map[string]uint64{"id": id})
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
	api := &followingAPI{t: t, secret: secret, data: database, asked: map[uint64]int{}}
	server := httptest.NewServer(api)
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	stats, user, _ := apiConnection(t, database, true)
	cfg := &followingConfig{meter: meter{stats: stats, schema: database.Name, mysqlUser: user}, api: server.URL, redis: client, data: database.DB,
		secret: secret, groups: []int{2, 5}, readers: 3, concurrency: []int{1, 4}, limit: 10, duration: 50 * time.Millisecond, rounds: 2,
		checkReaders: 2, checkPages: 3, seed: 1}
	run, err := cfg.run(ctx, server.Client(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.results) != 2*2*2 {
		t.Fatalf("2 rounds of 2 groups at 2 numbers of requests at once: %d results", len(run.results))
	}
	for _, r := range run.results {
		if r.summary.count == 0 || r.summary.errors != 0 {
			t.Errorf("round %d, group %d, %d at once: %+v", r.round, r.follows, r.concurrency, r.summary)
		}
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

// The CPU time of the API comes from its /metrics and that of Redis from INFO; what cannot be read is not a number.
func TestFollowingCPUTimes(t *testing.T) {
	body := "# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total 12.5\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
	defer server.Close()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), MaxRetries: -1})
	defer client.Close()
	cfg := &followingConfig{meter: meter{metrics: server.URL}, redis: client}
	if api, redisServer := cfg.cpuTimes(context.Background(), server.Client()); api != 12500 || !math.IsNaN(redisServer) {
		t.Fatalf("12.5 seconds of the API, and nothing from a Redis that does not tell: %v, %v", api, redisServer)
	}
	cfg.metrics = ""
	if api, _ := cfg.cpuTimes(context.Background(), server.Client()); !math.IsNaN(api) {
		t.Fatalf("without /metrics the API's CPU is unknown, got %v", api)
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
		rounds: 2, checkReaders: 20, checkPages: 3}
	loop := func(follows, workers, round, count, errors int, p50 time.Duration) followingResult {
		r := followingResult{follows: follows, concurrency: workers, round: round, elapsed: 2 * time.Second, apiCPU: float64(count) / 4, redisCPU: math.NaN(),
			summary: summary{count: count, errors: errors, p50: p50, p99: 2 * p50}}
		if errors > 0 {
			r.summary.errorKinds = map[string]int{"status 500": errors}
		}
		r.status = map[string]float64{rowsRead: float64(270 * count)}
		r.digests = []digestStat{{count: int64(count), cpu: time.Duration(count) * 500 * time.Microsecond}}
		return r
	}
	run := &followingRun{checked: 120, results: []followingResult{
		loop(20, 1, 1, 1000, 0, time.Millisecond), loop(20, 1, 2, 1200, 0, 2*time.Millisecond),
		loop(20, 64, 1, 8000, 0, 5*time.Millisecond), loop(20, 64, 2, 8000, 0, 5*time.Millisecond),
		loop(200, 1, 1, 400, 0, 3*time.Millisecond), loop(200, 1, 2, 400, 0, 3*time.Millisecond),
		loop(200, 64, 1, 4000, 100, 9*time.Millisecond), loop(200, 64, 2, 4000, 100, 9*time.Millisecond),
	}}
	var out strings.Builder
	writeFollowingReport(&out, cfg, run)
	report := out.String()
	for _, want := range []string{
		"| 20 | 1 | 550（500～600） | 1.50（1.00～2.00） | 3.00（2.00～4.00） | 0 | 270 | 0.50 | 0.25 | — |",
		"| 200 | 64 | 1950 | 9.00 | 18.0 | 100 | 270 | 0.50 | 0.25 | — |",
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
