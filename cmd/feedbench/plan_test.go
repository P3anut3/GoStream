package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const timelineIDsKey = "gostream:feed:latest:v1:ids"

// fakeAPI stands in for an API. GET /feed answers 200; with Redis it behaves like the timeline: a
// missing key is a rebuild (which puts the key back), a present one a hit. GET /metrics serves the
// counts in the text format, like the real /metrics; with pool also its connection pool's, as if
// every request closed one connection and waited twice, 3 ms each time, and every rebuild outlived one.
type fakeAPI struct {
	redis    *miniredis.Miniredis // nil: the API without Redis
	pool     bool                 // false: an image from before the go_sql_ metrics
	mu       sync.Mutex
	requests int
	reads    map[string]int
	rebuilds int
}

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.URL.Path {
	case "/feed":
		a.requests++
		if a.redis != nil {
			if a.redis.Exists(timelineIDsKey) {
				a.reads["hit"]++
			} else {
				a.reads["rebuilt"]++
				a.rebuilds++
				a.redis.Set(timelineIDsKey, "rebuilt")
			}
		}
		w.Write([]byte(`{"videos":[]}`))
	case "/metrics":
		feed := `{method="GET",route="/feed"`
		fmt.Fprintf(w, "gostream_http_request_duration_seconds_bucket%s,le=\"0.001\"} 0\n", feed)
		fmt.Fprintf(w, "gostream_http_request_duration_seconds_bucket%s,le=\"0.0025\"} %d\n", feed, a.requests)
		fmt.Fprintf(w, "gostream_http_request_duration_seconds_bucket%s,le=\"+Inf\"} %d\n", feed, a.requests)
		fmt.Fprintf(w, "gostream_http_request_duration_seconds_sum%s} %g\n", feed, 0.002*float64(a.requests))
		if a.redis != nil {
			for _, result := range []string{"hit", "rebuilt", "fallback", "error"} {
				fmt.Fprintf(w, "gostream_feed_timeline_reads_total{result=%q} %d\n", result, a.reads[result])
			}
			fmt.Fprintf(w, "gostream_feed_timeline_rebuilds_total{result=\"ok\"} %d\n", a.rebuilds)
			fmt.Fprintf(w, "gostream_feed_timeline_rebuilds_total{result=\"error\"} 0\n")
		}
		if a.pool {
			fmt.Fprintf(w, "go_sql_max_open_connections{db_name=\"gostream\"} 50\n")
			fmt.Fprintf(w, "go_sql_max_idle_closed_total{db_name=\"gostream\"} %d\n", a.requests)
			fmt.Fprintf(w, "go_sql_max_idle_time_closed_total{db_name=\"gostream\"} 0\n")
			fmt.Fprintf(w, "go_sql_max_lifetime_closed_total{db_name=\"gostream\"} %d\n", a.rebuilds)
			fmt.Fprintf(w, "go_sql_wait_count_total{db_name=\"gostream\"} %d\n", 2*a.requests)
			fmt.Fprintf(w, "go_sql_wait_duration_seconds_total{db_name=\"gostream\"} %g\n", 0.006*float64(a.requests))
		}
	default:
		http.NotFound(w, r)
	}
}

// runFakePlan runs a short plan against two fake APIs: two rounds of every scenario.
func runFakePlan(t *testing.T) (config, []result, string) {
	t.Helper()
	redisServer := miniredis.RunT(t)
	cached := httptest.NewServer(&fakeAPI{redis: redisServer, pool: true, reads: map[string]int{}})
	t.Cleanup(cached.Close)
	direct := httptest.NewServer(&fakeAPI{reads: map[string]int{}})
	t.Cleanup(direct.Close)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { client.Close() })
	cfg := config{
		api: cached.URL, nocache: direct.URL, apiMetrics: cached.URL + "/metrics", nocacheMetrics: direct.URL + "/metrics",
		redis: client, schema: "gostream", limit: 10, rate: 200, duration: 100 * time.Millisecond, warmup: 20 * time.Millisecond,
		rounds: 2, sequential: 5, burstSize: 6, bursts: 3, concurrency: 2, throughputDuration: 50 * time.Millisecond, maxInFlight: 100,
	}
	var progress bytes.Buffer
	results, err := runPlan(context.Background(), cfg, &http.Client{Timeout: 5 * time.Second}, &progress)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, results, progress.String()
}

func TestRunPlanMeasuresEveryScenario(t *testing.T) {
	_, results, progress := runFakePlan(t)
	order := []string{scenarioNoCache, scenarioHit, scenarioMiss, scenarioBurst, scenarioThroughputNoCache, scenarioThroughputHit}
	if len(results) != 2*len(order) || strings.Count(progress, "\n") != len(results) {
		t.Fatalf("two rounds of %d scenarios, each with a progress line: %d results\n%s", len(order), len(results), progress)
	}
	// Each line starts with the wall-clock times of its round, to line it up with samples taken elsewhere.
	line := regexp.MustCompile(`^\d{2}:\d{2}:\d{2}-\d{2}:\d{2}:\d{2} round [12] \S+ +\d+ requests, 0 errors`)
	for _, l := range strings.Split(strings.TrimSuffix(progress, "\n"), "\n") {
		if !line.MatchString(l) {
			t.Fatalf("a progress line needs the round's start and end time: %q", l)
		}
	}
	for i, r := range results {
		if r.scenario != order[i%len(order)] || r.round != i/len(order)+1 {
			t.Fatalf("result %d is round %d of %s: the scenarios take turns within a round", i, r.round, r.scenario)
		}
		if r.summary.errors != 0 || !r.hasServer || r.hasStatements {
			t.Fatalf("%s: no errors, the server's numbers, no MySQL: %+v", r.scenario, r)
		}
		// The warm-up comes before the first read of /metrics, so the API saw exactly the measured requests.
		if r.server.total() != float64(r.summary.count) {
			t.Fatalf("%s round %d: the client sent %d requests, the server counted %v", r.scenario, r.round, r.summary.count, r.server.total())
		}
		reads := func(result string) float64 { return r.reads[result] }
		// The API with Redis exports its pool, the one without plays an older image that does not.
		if withPool := r.scenario != scenarioNoCache && r.scenario != scenarioThroughputNoCache; r.hasPool != withPool {
			t.Fatalf("%s: pool statistics only from the API that has them: %+v", r.scenario, r)
		}
		if n := float64(r.summary.count); r.hasPool && (r.poolMaxOpen != 50 || r.pool[poolIdleClosed] != n || r.pool[poolWaits] != 2*n ||
			math.Abs(r.pool[poolWaitSeconds]-0.006*n) > 1e-9 || r.pool[poolLifetimeClose] != total(r.rebuilds) || r.pool[poolIdleTimeClose] != 0) {
			t.Fatalf("%s round %d: the round's increase of every pool counter: %v (limit %v)", r.scenario, r.round, r.pool, r.poolMaxOpen)
		}
		switch r.scenario {
		case scenarioNoCache:
			if r.summary.count != 20 || len(r.reads) != 0 {
				t.Fatalf("200 per second for 100 ms against the API without a timeline: %+v", r)
			}
		case scenarioHit:
			if r.summary.count != 20 || reads("hit") != 20 || reads("rebuilt") != 0 || total(r.rebuilds) != 0 {
				t.Fatalf("after the warm-up every request hits: %v %v", r.reads, r.rebuilds)
			}
		case scenarioMiss:
			if r.summary.count != 5 || reads("rebuilt") != 5 || total(r.rebuilds) != 5 {
				t.Fatalf("the timeline is deleted before every request: %v %v", r.reads, r.rebuilds)
			}
		case scenarioBurst:
			if r.summary.count != 18 || total(r.rebuilds) != 3 || reads("rebuilt") != 3 || reads("hit") != 15 {
				t.Fatalf("3 bursts of 6 after deleting the timeline: %v %v", r.reads, r.rebuilds)
			}
		case scenarioThroughputNoCache, scenarioThroughputHit:
			if r.summary.count == 0 || r.elapsed < 50*time.Millisecond {
				t.Fatalf("2 workers for 50 ms: %+v", r)
			}
		}
	}
	if q := results[1].server.quantile(0.5); math.Abs(q-0.00175) > 1e-9 {
		t.Fatalf("the server's median from the round's buckets: %v", q)
	}
}

func TestWriteReportShowsEveryScenario(t *testing.T) {
	cfg, results, _ := runFakePlan(t)
	var out bytes.Buffer
	writeReport(&out, cfg, reportEnv{goVersion: "go-test", cpus: 4, hasData: true, users: 1000, videos: 10000, likes: 30000}, results)
	report := out.String()
	for _, want := range []string{
		"## 参数", "`GET /feed?limit=10`", "每秒 200 个", "users 1000 行，videos 10000 行，video_likes 30000 行",
		"## 固定速率：不开缓存和缓存命中", "| 缓存命中（api） | 20 | 0 |", "| 不开缓存（api-nocache） | 20 | 0 |",
		"## 缓存未命中", "| 5 | 0 |", "| 1.00 |",
		"## 并发冷启动：删掉时间线后同时放出 6 个请求", "| 3 | 18 | 0 |", "| 3 | rebuilt 3，hit 15 |",
		"## 最大吞吐：闭环，2 个并发", "| 场景 | 吞吐（成功的请求/秒） |", "## 失败的请求\n\n所有请求都成功了。",
		"## 时间线读取结果", "| 缓存未命中 | 2 | 0 | 5 | 0 | 0 | 5 | 0 |", "## 每一轮",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report must contain %q:\n%s", want, report)
		}
	}
	// Without MySQL there is no statement table, and the server's estimate comes from the buckets.
	if strings.Contains(report, "## 数据库") || !strings.Contains(report, "| 1.75 |") {
		t.Fatalf("no SQL sections without MySQL, and the server's p50 of 1.75 ms:\n%s", report)
	}
	// The pool table has the API with Redis only: per round the hit closed 20 and waited 40 times,
	// 3 ms on average; every miss also outlived one connection.
	_, pool, _ := strings.Cut(report, "## API 的连接池")
	pool, _, _ = strings.Cut(pool, "## 每一轮")
	for _, want := range []string{"| 缓存命中（api） | 50 | 20 | 0 | 0 | 40 | 3.00 |", "| 缓存未命中 | 50 | 5 | 0 | 5 | 10 | 3.00 |", "| 并发冷启动 | 50 | 18 | 0 | 3 | 36 | 3.00 |"} {
		if !strings.Contains(pool, want) {
			t.Fatalf("the pool table must contain %q:\n%s", want, pool)
		}
	}
	if strings.Contains(pool, "api-nocache") {
		t.Fatalf("the API without pool metrics has no row:\n%s", pool)
	}
}

func TestReportListsTheFailures(t *testing.T) {
	// Two throughput rounds without the cache, 4 of their 200 requests failed in two ways; the cache
	// hit had no failures and gets no row.
	results := []result{
		{scenario: scenarioThroughputNoCache, round: 1, elapsed: 2 * time.Second,
			summary: summary{count: 100, errors: 2, errorKinds: map[string]int{"status 500": 2}}},
		{scenario: scenarioThroughputNoCache, round: 2, elapsed: time.Second,
			summary: summary{count: 100, errors: 2, errorKinds: map[string]int{"status 500": 1, "dial tcp: a|b`c": 1}}},
		{scenario: scenarioHit, round: 1, elapsed: time.Second, summary: summary{count: 50}},
	}
	var out bytes.Buffer
	writeReport(&out, config{rounds: 2}, reportEnv{}, results)
	report := out.String()
	for _, want := range []string{
		// The kinds of all rounds added up, the most frequent first; a | would end the table cell.
		"| 最大吞吐：不开缓存（api-nocache） | 200 | 4 | 2.00% | `status 500` 3；`dial tcp: a\\|bc` 1 |",
		// Only what succeeded counts: 98 in 2 s and 98 in 1 s are 49 and 98 per second, median 73.5.
		"| 不开缓存（api-nocache） | 74 |",
		"| 最大吞吐：不开缓存（api-nocache） | 1 | 100 | 2 | 49 |",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report must contain %q:\n%s", want, report)
		}
	}
	_, failures, _ := strings.Cut(report, "## 失败的请求")
	failures, _, _ = strings.Cut(failures, "## 时间线读取结果")
	if strings.Contains(failures, "所有请求都成功了") || strings.Contains(failures, "缓存命中") {
		t.Fatalf("a scenario without failures has no row in the failures:\n%s", failures)
	}
}

func TestReportFormatting(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{{1.234, "1.23"}, {12.34, "12.3"}, {123.4, "123"}, {math.NaN(), "—"}} {
		if got := formatMS(tc.value); got != tc.want {
			t.Fatalf("formatMS(%v): want %q, got %q", tc.value, tc.want, got)
		}
	}
	rs := []result{{summary: summary{p50: 3 * time.Millisecond}}, {summary: summary{p50: time.Millisecond}}, {summary: summary{p50: 2 * time.Millisecond}}}
	if got := median(rs, p50); got != 2 {
		t.Fatalf("the median of 3, 1 and 2 ms is 2, got %v", got)
	}
	if got := median(rs[:2], p50); got != 2 {
		t.Fatalf("the median of two is their mean, got %v", got)
	}
	if got := spread(rs, p50); got != "2.00（1.00～3.00）" {
		t.Fatalf("median with the lowest and highest round: %q", got)
	}
	// The database table: queries are executions plus text statements; preparing and closing are not.
	r := result{summary: summary{count: 2}, hasStatements: true, statements: []statementCount{
		{event: "statement/com/Prepare", count: 6, total: 2 * time.Millisecond},
		{event: "statement/com/Execute", count: 6, total: 6 * time.Millisecond},
		{event: "statement/com/Close stmt", count: 6},
		{event: "statement/sql/select", count: 2, total: 2 * time.Millisecond},
	}}
	if got := queriesPerRequest(r); got != 4 {
		t.Fatalf("6 executions and 2 text queries over 2 requests are 4 queries per request, got %v", got)
	}
	if got := perRequest(every, true)(r); got != 5 {
		t.Fatalf("10 ms in MySQL over 2 requests, got %v", got)
	}
	if got := perRequest(isText, false)(r); got != 1 {
		t.Fatalf("1 text query per request, got %v", got)
	}
	if !math.IsNaN(queriesPerRequest(result{summary: summary{count: 2}})) {
		t.Fatal("without MySQL there is no count")
	}
	// A digest goes into a code span on one line: no backticks, at most 100 characters and an ellipsis.
	if got := shortDigest("SELECT `id` FROM `videos` WHERE `id` > ?"); got != "SELECT id FROM videos WHERE id > ?" {
		t.Fatalf("backticks removed: %q", got)
	}
	long := strings.Repeat("视", 120)
	if got := shortDigest(long); got != strings.Repeat("视", 100)+"…" {
		t.Fatalf("cut after 100 characters, not bytes: %q", got)
	}
	if got := shortDigest(strings.Repeat("a", 100)); got != strings.Repeat("a", 100) {
		t.Fatalf("100 characters fit: %q", got)
	}
	// An image without the pool metrics has no pool numbers, and a round without waits no wait time.
	if !math.IsNaN(poolCount(poolWaits)(result{})) || !math.IsNaN(poolWaitMS(result{hasPool: true, pool: map[string]float64{}})) {
		t.Fatal("no pool metrics, no numbers; no waits, no average wait")
	}
	if got := poolWaitMS(result{hasPool: true, pool: map[string]float64{poolWaits: 4, poolWaitSeconds: 0.002}}); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("4 waits in 2 ms are 0.5 ms each, got %v", got)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(scenarioNames)), []string{scenarioBurst, scenarioHit, scenarioMiss, scenarioNoCache, scenarioThroughputHit, scenarioThroughputNoCache}) {
		t.Fatal("every scenario needs a name in the report")
	}
}
