package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gostream/internal/auth"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestClaimLoopGivesOutEveryIndexOnce(t *testing.T) {
	var mu sync.Mutex
	seen := map[int]int{}
	send := func(_ context.Context, i int) error {
		mu.Lock()
		seen[i]++
		mu.Unlock()
		time.Sleep(time.Millisecond)
		return nil
	}
	begin := time.Now()
	samples, _, ranOut := claimLoop(context.Background(), send, 40, 8, 5*time.Second)
	if len(samples) != 40 || !ranOut || len(seen) != 40 {
		t.Fatalf("40 indexes for 8 workers: %d samples, ran out %v, %d indexes", len(samples), ranOut, len(seen))
	}
	for i := range 40 {
		if seen[i] != 1 {
			t.Fatalf("index %d was sent %d times, want once", i, seen[i])
		}
	}
	if time.Since(begin) > 2*time.Second {
		t.Fatal("the loop must stop when the indexes run out, not wait for the duration")
	}
}

func TestClaimLoopStopsAtTheDuration(t *testing.T) {
	send := func(context.Context, int) error { time.Sleep(5 * time.Millisecond); return nil }
	samples, elapsed, ranOut := claimLoop(context.Background(), send, math.MaxInt, 2, 50*time.Millisecond)
	if ranOut || elapsed < 50*time.Millisecond || len(samples) < 4 || len(samples) > 30 {
		t.Fatalf("2 workers, 5 ms a request, for 50 ms: %d samples in %v, ran out %v", len(samples), elapsed, ranOut)
	}
}

func TestOpenLoopNSpreadsTheRequestsByIndex(t *testing.T) {
	var mu sync.Mutex
	sentAt := map[int]time.Duration{}
	begin := time.Now()
	send := func(_ context.Context, i int) error {
		mu.Lock()
		sentAt[i] = time.Since(begin)
		mu.Unlock()
		if i == 3 {
			return errors.New("status 500")
		}
		return nil
	}
	samples := openLoopN(context.Background(), send, 10, 100*time.Millisecond, 100, begin)
	if len(samples) != 10 || len(sentAt) != 10 {
		t.Fatalf("10 requests, each index once: %d samples, %d indexes", len(samples), len(sentAt))
	}
	for i, s := range samples {
		if s.due != time.Duration(i)*10*time.Millisecond {
			t.Fatalf("request %d fell due at %v, want %v", i, s.due, time.Duration(i)*10*time.Millisecond)
		}
		if sentAt[i] < s.due {
			t.Fatalf("request %d went out at %v, before it fell due at %v", i, sentAt[i], s.due)
		}
		if (s.err != nil) != (i == 3) {
			t.Fatalf("request %d: error %v", i, s.err)
		}
	}
	if got := summarize(samplesOf(samples)); got.count != 10 || got.errors != 1 {
		t.Fatalf("samplesOf keeps every sample: %+v", got)
	}
}

func TestRequestSendsTheTokenAndChecksTheStatus(t *testing.T) {
	var mu sync.Mutex
	var headers []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer b" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	like := request(server.Client(), http.MethodPut, server.URL, []string{"a", "b"}, http.StatusNoContent)
	if err := like(context.Background(), 0); err != nil {
		t.Fatalf("fan 0 carries token a and gets 204: %v", err)
	}
	if err := like(context.Background(), 1); err == nil || err.Error() != "status 500" {
		t.Fatalf("fan 1 carries token b and gets 500: %v", err)
	}
	if err := like(context.Background(), 2); err != nil {
		t.Fatalf("index 2 wraps around to token a: %v", err)
	}
	guest := request(server.Client(), http.MethodGet, server.URL, nil, http.StatusOK)
	if err := guest(context.Background(), 5); err == nil || err.Error() != "status 204" {
		t.Fatalf("a guest wanting 200 gets 204: %v", err)
	}
	want := []string{"PUT Bearer a", "PUT Bearer b", "PUT Bearer a", "GET "}
	if strings.Join(headers, "|") != strings.Join(want, "|") {
		t.Fatalf("method and Authorization of every request: %q, want %q", headers, want)
	}
}

func TestBucketizeSortsByWhenTheRequestFellDue(t *testing.T) {
	at := func(due, latency time.Duration, err error) timedSample {
		return timedSample{sample: sample{latency: latency, err: err}, due: due}
	}
	likes := []timedSample{
		at(0, time.Millisecond, nil), at(time.Second, 3*time.Millisecond, nil), at(4900*time.Millisecond, 2*time.Millisecond, errors.New("status 500")),
		at(5*time.Second, 10*time.Millisecond, nil), at(9990*time.Millisecond, 20*time.Millisecond, nil),
		at(12*time.Second, 7*time.Millisecond, nil), // past the end: the last slice keeps it
	}
	feeds := []timedSample{at(6*time.Second, 4*time.Millisecond, nil)}
	buckets := bucketize(likes, feeds, 5*time.Second, 12*time.Second)
	if len(buckets) != 3 {
		t.Fatalf("12 seconds in slices of 5: 3 slices, got %d", len(buckets))
	}
	first, second, last := buckets[0], buckets[1], buckets[2]
	if first.from != 0 || first.to != 5*time.Second || first.likes != 3 || first.likeErrors != 1 ||
		first.likeP50 != time.Millisecond || first.likeP99 != 3*time.Millisecond || first.feeds != 0 {
		t.Fatalf("first slice: %+v", first)
	}
	if second.likes != 2 || second.likeP99 != 20*time.Millisecond || second.feeds != 1 || second.feedP50 != 4*time.Millisecond {
		t.Fatalf("second slice: %+v", second)
	}
	if last.from != 10*time.Second || last.to != 12*time.Second || last.likes != 1 {
		t.Fatalf("the last slice is shorter and keeps what fell due at the very end: %+v", last)
	}
}

func TestCPUReadings(t *testing.T) {
	if got := serviceOf("gostream-hot-0a1b2c3d4e5f-mysql-1"); got != "mysql" {
		t.Fatalf("service of a Compose container: %q", got)
	}
	input := strings.Join([]string{
		"100 gostream-hot-ab-mysql-1 150.00%",
		"100 gostream-hot-ab-api-1 50.5%",
		"101 gostream-hot-ab-worker-1 --",     // starting: no number yet
		"oops gostream-hot-ab-mysql-1 10.00%", // no time
		"102 gostream-hot-ab-mysql-1 250.00%",
		"103 gostream-hot-ab-api-1 7", // no percent sign: not a reading
		"102",
		"104 gostream-hot-ab-mysql-1 200.00%",
		"110 gostream-hot-ab-mysql-1 900.00%",
	}, "\n")
	samples, err := parseCPUSamples(strings.NewReader(input))
	if err != nil || len(samples) != 5 {
		t.Fatalf("5 readable lines: %d, %v", len(samples), err)
	}
	// A reading counts a second after its time stamp: those stamped 100, 102 and 104 fall in 100.6 to
	// 105, the one stamped 110 does not. The highest is not the last.
	stats := cpuBetween(samples, time.Unix(100, 600_000_000), time.Unix(105, 0))
	if mysql := stats["mysql"]; mysql.readings != 3 || mysql.mean != 200 || mysql.peak != 250 {
		t.Fatalf("mysql from 100.6 to 105: %+v", mysql)
	}
	if only := cpuBetween(samples, time.Unix(101, 0), time.Unix(101, 500_000_000))["mysql"]; only.readings != 1 || only.mean != 150 {
		t.Fatalf("the reading stamped 100 stands for second 101: %+v", only)
	}
	if api := stats["api"]; api.readings != 1 || api.mean != 50.5 {
		t.Fatalf("api: %+v", api)
	}
	if _, ok := stats["worker"]; ok {
		t.Fatal("a reading without a number must be left out")
	}
	if got := cores(stats, "mysql"); got != 2 {
		t.Fatalf("200%% is 2 CPUs, got %v", got)
	}
	if !math.IsNaN(cores(stats, "redis")) || !math.IsNaN(peakCores(stats, "redis")) {
		t.Fatal("no readings must show as no value, not as 0")
	}
}

func TestLoadCPUWithoutAFile(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing.txt")} {
		if samples, err := loadCPU(path); samples != nil || err != nil {
			t.Fatalf("%q: no readings and no error, got %v, %v", path, samples, err)
		}
	}
	path := filepath.Join(t.TempDir(), "stats.txt")
	if err := os.WriteFile(path, []byte("7 p-api-1 12.5%\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if samples, err := loadCPU(path); err != nil || len(samples) != 1 || samples[0].service != "api" {
		t.Fatalf("one reading: %v, %v", samples, err)
	}
}

func TestSessionsAndTokensLogTheFansIn(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	users := []uint64{11, 12, 13, 14, 15}
	sessions, err := createSessions(context.Background(), client, users)
	if err != nil || len(sessions) != len(users) {
		t.Fatalf("a session per user: %v, %v", sessions, err)
	}
	store := &auth.RedisSessionStore{Client: client}
	distinct := map[string]bool{}
	for _, session := range sessions {
		if exists, err := store.Exists(context.Background(), session); err != nil || !exists {
			t.Fatalf("session %q must be in Redis: %v, %v", session, exists, err)
		}
		distinct[session] = true
	}
	if len(distinct) != len(users) {
		t.Fatal("every fan must have a session of their own")
	}
	secret := []byte("test-secret")
	tokens, err := signTokens(users, sessions, secret)
	if err != nil {
		t.Fatal(err)
	}
	for i, token := range tokens {
		user, session, err := auth.ParseToken(token, secret)
		if err != nil || user != users[i] || session != sessions[i] {
			t.Fatalf("token %d: user %d, session %q, %v", i, user, session, err)
		}
	}
	server.Close()
	if _, err := createSessions(context.Background(), client, users); err == nil {
		t.Fatal("a Redis that is gone must fail the setup")
	}
}

func TestHotConfigCheck(t *testing.T) {
	valid := func() *hotConfig {
		return &hotConfig{meter: meter{schema: "gostream"}, api: "http://api:8080", fans: 100, limit: 10, rate: 1, concurrency: 1, rounds: 1,
			writeRounds: 1, replayLikes: 100, replayFeedRate: 1, maxInFlight: 1, duration: time.Second, throughputDuration: time.Second,
			writeDuration: time.Second, replayDuration: time.Second, bucket: time.Second}
	}
	cfg := valid()
	if err := cfg.check("redis:6379", "read, replay", "0,10,100", "16,64"); err != nil {
		t.Fatal(err)
	}
	if !cfg.phases[phaseRead] || cfg.phases[phaseWrite] || !cfg.phases[phaseReplay] || len(cfg.levels) != 3 || cfg.writeConcurrency[1] != 64 {
		t.Fatalf("parsed: %+v", cfg)
	}
	for name, bad := range map[string]func(*hotConfig) error{
		"no redis":                  func(c *hotConfig) error { return c.check("", "read", "0", "1") },
		"unknown phase":             func(c *hotConfig) error { return c.check("r", "read,drain", "0", "1") },
		"levels going down":         func(c *hotConfig) error { return c.check("r", "read", "10,0", "1") },
		"a level twice":             func(c *hotConfig) error { return c.check("r", "read", "0,10,10", "1") },
		"more likes than fans":      func(c *hotConfig) error { return c.check("r", "read", "0,101", "1") },
		"not a count":               func(c *hotConfig) error { return c.check("r", "read", "0,ten", "1") },
		"negative":                  func(c *hotConfig) error { return c.check("r", "read", "-1", "1") },
		"nobody liking":             func(c *hotConfig) error { return c.check("r", "read", "0", "0,16") },
		"replay beyond the fans":    func(c *hotConfig) error { c.replayLikes = 101; return c.check("r", "read", "0", "1") },
		"a bad schema":              func(c *hotConfig) error { c.schema = "x;y"; return c.check("r", "read", "0", "1") },
		"no duration":               func(c *hotConfig) error { c.writeDuration = 0; return c.check("r", "read", "0", "1") },
		"a negative warm-up":        func(c *hotConfig) error { c.warmup = -time.Second; return c.check("r", "read", "0", "1") },
		"no requests in flight":     func(c *hotConfig) error { c.maxInFlight = 0; return c.check("r", "read", "0", "1") },
		"no feed during the replay": func(c *hotConfig) error { c.replayFeedRate = 0; return c.check("r", "read", "0", "1") },
	} {
		if err := bad(valid()); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	if perSecond(200, 1500*time.Millisecond) != 300 || perSecond(200, 0) != 0 {
		t.Fatal("200 per second is 300 in 1.5 seconds and none in 0")
	}
}

func TestDrainTimesAndWatch(t *testing.T) {
	second := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	points := []drainPoint{
		{at: 0, pending: 10, written: 0},
		{at: second(1), pending: 10, written: 0}, // the worker is still starting
		{at: second(2), pending: 6, written: 1},
		{at: second(3), pending: 0, written: 7},
		{at: second(5), pending: 0, written: 10},
	}
	began, published, written := drainTimes(points, 10)
	if began != second(1) || published != second(3) || written != second(5) {
		t.Fatalf("began %v, published %v, written %v", began, published, written)
	}
	if began, published, written := drainTimes(points[:3], 10); began != second(1) || published != -1 || written != -1 {
		t.Fatalf("not done yet: %v %v %v", began, published, written)
	}
	if began, _, _ := drainTimes(points[2:], 10); began != 0 {
		t.Fatalf("moving before the first look begins at 0: %v", began)
	}
	if began, _, _ := drainTimes(points[:2], 10); began != second(1) {
		t.Fatalf("nothing moved: the last look is still the beginning, got %v", began)
	}
	if got := pointAt(points, second(2.5)); got.at != second(2) {
		t.Fatalf("the look at or before 2.5 s: %+v", got)
	}

	// Everything is sent after the second look, but written only after the third: the watch goes on
	// until both are done.
	looks := 0
	watched, err := watchDrain(context.Background(), func(context.Context) (int, int, error) {
		looks++
		return max(0, 2-looks), min(looks, 3), nil
	}, 3, time.Millisecond, time.Minute)
	if err != nil || len(watched) != 3 || watched[1].pending != 0 || watched[2].written != 3 {
		t.Fatalf("stop once nothing is pending and every notification is written: %+v, %v", watched, err)
	}
	watched, err = watchDrain(context.Background(), func(context.Context) (int, int, error) { return 5, 0, nil }, 5, time.Millisecond, 20*time.Millisecond)
	if err != nil || len(watched) < 2 || watched[len(watched)-1].at < 20*time.Millisecond {
		t.Fatalf("a worker that never moves: watch until the time-out, %d looks, %v", len(watched), err)
	}
	if _, err := watchDrain(context.Background(), func(context.Context) (int, int, error) { return 0, 0, errors.New("gone") }, 1, time.Millisecond, time.Minute); err == nil {
		t.Fatal("a failed look must fail the watch")
	}
}

func TestWriteDrainReport(t *testing.T) {
	start := time.Unix(1000, 0)
	points := []drainPoint{
		{at: 0, pending: 100}, {at: 2 * time.Second, pending: 100},
		{at: 4 * time.Second, pending: 40, written: 10}, {at: 7 * time.Second, pending: 0, written: 60},
		{at: 12 * time.Second, pending: 0, written: 100},
	}
	cpu := []cpuSample{{at: time.Unix(1005, 0), service: "worker", percent: 80}, {at: time.Unix(1005, 0), service: "mysql", percent: 120}}
	var out bytes.Buffer
	syncs := map[string]fileSync{redoLogFile: {count: 100, total: 300 * time.Millisecond}, binaryLogFile: {count: 50, total: 400 * time.Millisecond}}
	writeDrainReport(&out, 100, start, points, syncs, cpu, time.Second, 5*time.Second, time.Minute)
	report := out.String()
	for _, want := range []string{
		"一个 worker 追上 100 条通知",
		"第 2.0 秒，worker 开始有进展",
		"全部发到 RabbitMQ（发件箱里没有待发送的了）：5.0 秒，平均每秒 20 条",
		"全部写成通知：10.0 秒，平均每秒 10 条",
		// From the beginning (2 s) to 7 s: all 100 sent, 60 written; the worker's reading is at 5 s.
		"| 0.0～5.0 | 0 | 60 | 100 | 60 | 0.80 | 1.20 | — |",
		"| 5.0～10.0 | 0 | 100 | 0 | 40 | — | — | — |",
		"redo 日志 100 次、每次平均 3.00 毫秒；binlog 50 次、每次平均 8.00 毫秒",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report must contain %q:\n%s", want, report)
		}
	}
	out.Reset()
	// Cut off at 4 s: 10 written in the 2 s since the beginning, 5 a second, so the other 90 take
	// another 18 s, 20 s in all.
	writeDrainReport(&out, 100, start, points[:3], nil, nil, time.Second, 5*time.Second, time.Minute)
	if report := out.String(); !strings.Contains(report, "发件箱里还有 40 条没发出去") || !strings.Contains(report, "只写了 10 条通知") ||
		!strings.Contains(report, "按这段的平均速度（每秒 5 条），全部写完大约要 20 秒（推算，没有等到）") {
		t.Fatalf("a drain cut off by the time-out:\n%s", report)
	}
	if formatSpan(150*time.Second) != "2.5 分钟" {
		t.Fatalf("from two minutes on in minutes: %q", formatSpan(150*time.Second))
	}
	out.Reset()
	writeDrainReport(&out, 0, start, nil, nil, nil, time.Second, 5*time.Second, time.Minute)
	if !strings.Contains(out.String(), "发件箱里没有事件") {
		t.Fatalf("nothing to drain:\n%s", out.String())
	}
}

// hotReportFixture is a run with every phase, with numbers that are easy to check.
func hotReportFixture() (*hotConfig, *hotRun) {
	cfg := &hotConfig{phases: map[string]bool{phaseRead: true, phaseWrite: true, phaseReplay: true}, levels: []int{0, 1000},
		writeConcurrency: []int{16}, limit: 10, rate: 100, duration: 10 * time.Second, warmup: time.Second, concurrency: 32,
		throughputDuration: 10 * time.Second, rounds: 1, writeDuration: 10 * time.Second, writeRounds: 2, replayLikes: 600,
		replayDuration: time.Minute, replayFeedRate: 10, bucket: 30 * time.Second, maxInFlight: 100}
	read := func(scenario string, level, count int, p50 time.Duration) hotResult {
		return hotResult{phase: phaseRead, scenario: scenario, level: level, round: 1, elapsed: 10 * time.Second,
			summary: summary{count: count, p50: p50, p99: 2 * p50},
			observation: observation{
				statements: []statementCount{{event: "statement/sql/select", count: int64(count), total: time.Duration(count) * time.Millisecond}},
				digests:    []digestStat{{digest: "SELECT `video_id` , COUNT ( * ) FROM `video_likes`", count: int64(count), total: time.Duration(count) * time.Millisecond, cpu: time.Duration(count) * 500 * time.Microsecond, rowsExamined: int64(count * level)}},
			},
			cpu: map[string]cpuStat{"mysql": {mean: 150, peak: 200, readings: 5}},
		}
	}
	write := func(round, stored int, errorsSeen int) hotResult {
		var kinds map[string]int
		if errorsSeen > 0 {
			kinds = map[string]int{"status 500": errorsSeen}
		}
		return hotResult{phase: phaseWrite, scenario: scenarioLike, level: 16, round: round, elapsed: 10 * time.Second, stored: stored,
			settled: time.Duration(round) * 250 * time.Millisecond,
			summary: summary{count: 5000 + errorsSeen, errors: errorsSeen, errorKinds: kinds, p50: 3 * time.Millisecond, p99: 9 * time.Millisecond},
			observation: observation{
				statements: []statementCount{{event: "statement/sql/insert", count: 10000, total: 5 * time.Second}},
				status:     map[string]float64{rowLockWaits: 0, redoFsyncs: 1250, redoBytes: 5000 * 600},
				syncs: map[string]fileSync{redoLogFile: {count: 1250, total: 1250 * 4 * time.Millisecond},
					binaryLogFile: {count: 1000, total: 1000 * 6 * time.Millisecond}},
				hasPool: true, poolMaxOpen: 50, pool: map[string]float64{poolWaits: 2500, poolWaitSeconds: 5},
				likePaths: map[string]float64{"queue": 4990, "direct": 10},
			},
			ranOut: round == 2,
		}
	}
	replay := &replayResult{
		elapsed: 61 * time.Second, stored: 590, events: 590, settled: 1500 * time.Millisecond,
		observation: observation{status: map[string]float64{rowLockWaits: 0, redoFsyncs: 59, redoBytes: 590 * 1000}},
		buckets: []replayBucket{
			{from: 0, to: 30 * time.Second, likes: 300, likeP50: time.Millisecond, likeP99: 4 * time.Millisecond, feeds: 300, feedP50: 2 * time.Millisecond, feedP99: 5 * time.Millisecond},
			{from: 30 * time.Second, to: time.Minute, likes: 300, likeErrors: 10, likeP50: 2 * time.Millisecond, likeP99: 8 * time.Millisecond, feeds: 300, feedP50: 3 * time.Millisecond, feedP99: 9 * time.Millisecond},
		},
	}
	for i := range 600 {
		var err error
		if i >= 590 {
			err = errors.New("status 500")
		}
		replay.likes = append(replay.likes, timedSample{sample: sample{latency: time.Millisecond, err: err}, due: time.Duration(i) * 100 * time.Millisecond})
	}
	run := &hotRun{hot: hotVideo{id: 10001, author: 1001}, fans: 1000, hasCPU: true,
		env: hotEnv{goVersion: "go1.27.1", cpus: 16, users: 2001, videos: 10001, likes: 30000, setup: 3 * time.Second,
			settings: mysqlSettings{version: "8.4.9", flushAtCommit: 1, syncBinlog: 1, logBin: true, bufferPool: 128 << 20, isolation: "REPEATABLE-READ"}},
		reads: []hotResult{
			read(scenarioFeedRate, 0, 1000, 2*time.Millisecond), read(scenarioFeedThroughput, 0, 30000, 3*time.Millisecond), read(scenarioStatusRate, 0, 1000, time.Millisecond),
			read(scenarioFeedRate, 1000, 1000, 9*time.Millisecond), read(scenarioFeedThroughput, 1000, 9000, 30*time.Millisecond), read(scenarioStatusRate, 1000, 1000, 6*time.Millisecond),
		},
		writes: []hotResult{write(1, 5000, 0), write(2, 4999, 1000)},
		replay: replay,
	}
	return cfg, run
}

func TestWriteHotReport(t *testing.T) {
	cfg, run := hotReportFixture()
	var out bytes.Buffer
	writeHotReport(&out, cfg, run)
	report := out.String()
	for _, want := range []string{
		"users 2001 行（其中粉丝 1000 个，热点视频的作者 1 个）",
		"MySQL 8.4.9：innodb_flush_log_at_trx_commit=1，sync_binlog=1，binlog 打开，缓冲池 128 MiB，隔离级别 REPEATABLE-READ",
		"热点视频的赞依次是 0、1000 个",
		// Fixed rate at 1000 likes: 1 ms of MySQL, 0.5 ms of CPU and 1000 rows per request, 1.5 CPUs.
		"| 1000 | 9.00 | 18.0 | 0 | 1.00 | 0.50 | 1000 | 1.50 |",
		// Closed loop at 1000 likes: 9000 requests in 10 s.
		"| 1000 | 900 | 30.0 | 60.0 | 0 | 1.00 | 1.50 | — |",
		"### 最费时的语句（1000 个赞那一档，第 1 轮）",
		"| 详情页的点赞数 | `SELECT video_id , COUNT ( * ) FROM video_likes` | 1.00 | 1.00 | 0.50 | 1000 |",
		// Writing: 5000 likes in 10 s in both rounds, failures left out of the rate; the second round
		// failed 1000 more and lost a like it answered for.
		"| 16 | 500 | 3.00 | 9.00 | 500（0～1000） | 第 2 轮成功 5000、表里 4999 | 0.38（0.25～0.50） 秒 | — | — |",
		"走的哪条路：存进 RabbitMQ 9980 个，API 直接写 MySQL 20 个",
		// The replay's API did not export the paths.
		"走的哪条路：没读到（API 没有这个指标）",
		// Per like: 1 ms in MySQL, 2 statements, half a wait of 2 ms, no row lock waits.
		"| 16 | 1.00 | 2.0 | 0.50 | 2.00 | 0 |",
		// 0.25 redo syncs of 4 ms, 0.2 binlog syncs of 6 ms and 600 bytes of redo per like.
		"| 16 | 0.250 | 4.00 | 0.200 | 6.00 | 600 |",
		"16 个并发的第 2 轮：粉丝用完了",
		"计划 600 个（约每秒 10 个），成功 590 个，失败 10 个（`status 500` 10）",
		"最后一个回复以后 1.50 秒，热点视频在表里有 590 个赞（成功 590 个），发件箱里有 590 个事件",
		"redo 落盘 59 次（每个成功的赞 0.100 次）",
		"| 30～60 | 300 | 10 | 2.00 | 8.00 | 3.00 | 9.00 | 0 | — | — |",
		// The replay read no syncs: no value, not 0.
		"落盘：redo 每次平均 — 毫秒；binlog 0 次（每个成功的赞 — 次），每次平均 — 毫秒",
		"write，16，点赞，第 2 轮：`status 500` 1000",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report must contain %q", want)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
}

func TestSyncsSince(t *testing.T) {
	before := map[string]fileSync{redoLogFile: {count: 10, total: 30 * time.Millisecond}}
	after := map[string]fileSync{redoLogFile: {count: 14, total: 50 * time.Millisecond}, binaryLogFile: {count: 2, total: 8 * time.Millisecond}}
	d := syncsSince(after, before)
	if d[redoLogFile] != (fileSync{count: 4, total: 20 * time.Millisecond}) || d[binaryLogFile] != (fileSync{count: 2, total: 8 * time.Millisecond}) {
		t.Fatalf("only what happened in between: %+v", d)
	}
	if d[redoLogFile].mean() != 5 || !math.IsNaN(fileSync{}.mean()) {
		t.Fatalf("4 syncs in 20 ms are 5 ms each, and none have no mean: %v", d[redoLogFile].mean())
	}
}

func TestSpreadAndMedian(t *testing.T) {
	values := []float64{3, math.NaN(), 1, 2}
	f := func(v float64) float64 { return v }
	if got := medianBy(values, f); got != 2 {
		t.Fatalf("the median leaves NaN out: %v", got)
	}
	if got := spreadBy(values, f, decimals(0)); got != "2（1～3）" {
		t.Fatalf("median with the lowest and highest: %q", got)
	}
	if got := spreadBy([]float64{5, 5}, f, decimals(0)); got != "5" {
		t.Fatalf("no range when every round agrees: %q", got)
	}
	if got := spreadBy([]float64{math.NaN()}, f, decimals(0)); got != "—" {
		t.Fatalf("no value: %q", got)
	}
	if !math.IsNaN(per(1, 0)) || per(6, 3) != 2 {
		t.Fatal("per divides, and gives no value for nothing")
	}
}

// TestWatchCounts: the watch goes on after the last like until every like is counted, or until the
// time-out when nobody counts.
func TestWatchCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := make(chan struct{})
		time.AfterFunc(2*time.Second, func() { close(done) })
		// 100 likes a second for two seconds; the count is a second behind.
		look := func(context.Context) (countPoint, error) {
			at := time.Now()
			likes := func(d time.Duration) int { return int(100 * min(max(d, 0), 2*time.Second).Seconds()) }
			return countPoint{at: at, likes: likes(at.Sub(start)), counted: likes(at.Sub(start) - time.Second)}, nil
		}
		points, err := watchCounts(t.Context(), look, done, 500*time.Millisecond, 10*time.Second)
		if err != nil || len(points) != 7 {
			t.Fatalf("%d looks, %v; want one every 0.5 s until the count is complete after 3 s", len(points), err)
		}
		if got, want := countSummary(points, start, start.Add(2*time.Second), 100),
			"点赞数（worker 同时在跑）：看了 5 次，计数表比实际最多少 100 个赞（约 1.0 秒的量），平均少 70 个；最后一个赞以后 1.0 秒数齐"; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := make(chan struct{})
		close(done)
		nobodyCounts := func(context.Context) (countPoint, error) { return countPoint{at: time.Now(), likes: 5}, nil }
		points, err := watchCounts(t.Context(), nobodyCounts, done, time.Second, 10*time.Second)
		if err != nil || time.Since(start) != 10*time.Second {
			t.Fatalf("gave up after %v, %v", time.Since(start), err)
		}
		if got := countSummary(points, start, start, 1); !strings.HasSuffix(got, "最后一个赞以后 10 秒还没数齐，差 5 个") {
			t.Fatalf("got %s", got)
		}
	})
	failure := errors.New("no such table")
	if _, err := watchCounts(t.Context(), func(context.Context) (countPoint, error) { return countPoint{}, failure }, nil, time.Second, time.Second); !errors.Is(err, failure) {
		t.Fatalf("a failing look must end the watch, got %v", err)
	}
}

// TestWaitForQueue: the benchmark starts once the API is connected to RabbitMQ; an API without the metric
// has nothing to wait for, and one that never connects is an error.
func TestWaitForQueue(t *testing.T) {
	var asked atomic.Int64
	for _, tc := range []struct {
		name    string
		body    func(n int64) string
		timeout time.Duration
		reads   int64
		fails   bool
	}{
		{name: "connected_on_the_third_look", timeout: 10 * time.Second, reads: 3, body: func(n int64) string {
			if n < 3 {
				return likeQueueConnected + " 0\n"
			}
			return likeQueueConnected + " 1\n"
		}},
		{name: "an_older_api", timeout: 10 * time.Second, reads: 1, body: func(int64) string { return "go_goroutines 10\n" }},
		{name: "never", timeout: 300 * time.Millisecond, reads: 3, fails: true, body: func(int64) string { return likeQueueConnected + " 0\n" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked.Store(0)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.body(asked.Add(1)))
			}))
			defer server.Close()
			err := waitForQueue(t.Context(), server.Client(), server.URL, tc.timeout)
			if (err != nil) != tc.fails || asked.Load() != tc.reads {
				t.Fatalf("got %v after %d looks, want %d", err, asked.Load(), tc.reads)
			}
		})
	}
}
