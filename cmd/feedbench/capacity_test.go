package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLikePairNeverRepeats(t *testing.T) {
	const visitors, videos = 7, 11
	seen := map[[2]int]bool{}
	perVideo := make([]int, videos)
	for i := range visitors * videos {
		visitor, video := likePair(i, visitors, videos)
		if visitor < 0 || visitor >= visitors || video < 0 || video >= videos {
			t.Fatalf("like %d: visitor %d, video %d out of range", i, visitor, video)
		}
		if seen[[2]int{visitor, video}] {
			t.Fatalf("like %d repeats the pair (%d, %d)", i, visitor, video)
		}
		seen[[2]int{visitor, video}] = true
		perVideo[video]++
	}
	for video, n := range perVideo {
		if n != visitors {
			t.Fatalf("video %d got %d likes, want one from every visitor", video, n)
		}
	}
	// One round of visitors spreads over as many videos, not all on one.
	videosOfRound := map[int]bool{}
	for i := range visitors {
		_, video := likePair(i, visitors, videos)
		videosOfRound[video] = true
	}
	if len(videosOfRound) != visitors {
		t.Fatalf("the first round of visitors liked %d videos, want %d", len(videosOfRound), visitors)
	}
}

func TestPopularityPicks(t *testing.T) {
	videos := make([]uint64, 100)
	for i := range videos {
		videos[i] = uint64(1000 + i)
	}
	pop := newPopularity(videos, 1.1, 7)
	if sorted := slices.Sorted(slices.Values(pop.order)); !slices.Equal(sorted, videos) {
		t.Fatal("the popularity order must be a shuffle of the videos")
	}
	if slices.Equal(pop.order, videos) {
		t.Fatal("the order must be shuffled, not the videos' own order")
	}
	picks := pop.picks(20000, 3)
	if !slices.Equal(picks, pop.picks(20000, 3)) || slices.Equal(picks, pop.picks(20000, 4)) {
		t.Fatal("the same seed must pick the same videos, another seed others")
	}
	counts := map[uint64]int{}
	for _, video := range picks {
		if video < 1000 || video >= 1100 {
			t.Fatalf("picked %d, which is not one of the videos", video)
		}
		counts[video]++
	}
	if counts[pop.order[0]] < 5*counts[pop.order[50]] || counts[pop.order[0]] < 2000 {
		t.Fatalf("the most popular video must get far more views than one in the middle: %d against %d",
			counts[pop.order[0]], counts[pop.order[50]])
	}
}

func TestMakeMixPlan(t *testing.T) {
	data := capacityData{visitors: make([]uint64, 50), authors: []uint64{7, 8, 9}, videos: []uint64{100, 101, 102, 103}}
	pop := newPopularity(data.videos, 1.2, 1)
	likes := 40
	plan := makeMixPlan(100000, 9, data, pop, &likes)
	counts := make([]int, len(mixKinds))
	next := 40
	for _, r := range plan {
		counts[r.kind]++
		if r.visitor < 0 || r.visitor >= 50 || !slices.Contains(data.authors, r.author) || !slices.Contains(data.videos, r.video) {
			t.Fatalf("out of range: %+v", r)
		}
		if mixKinds[r.kind].key == "like" {
			if r.like != next {
				t.Fatalf("likes take consecutive numbers: got %d, want %d", r.like, next)
			}
			next++
		}
	}
	if likes != next {
		t.Fatalf("the like counter must move on past the plan's likes: %d, want %d", likes, next)
	}
	for k, kind := range mixKinds {
		share := float64(counts[k]) / float64(len(plan))
		if math.Abs(share-float64(kind.perMille)/1000) > 0.005 {
			t.Errorf("%s: %.4f of the requests, want %.3f", kind.key, share, float64(kind.perMille)/1000)
		}
	}
	total := 0
	for _, kind := range mixKinds {
		total += kind.perMille
	}
	if total != 1000 {
		t.Fatalf("the shares must add up to 1000 per mille, got %d", total)
	}
}

func TestMixCalls(t *testing.T) {
	cfg := &capacityConfig{api: "http://api", limit: 10}
	data := capacityData{visitors: []uint64{1, 2, 3}, videos: []uint64{70, 71, 72}}
	tokens := []string{"t0", "t1", "t2"}
	plan := make([]mixRequest, len(mixKinds))
	for k := range mixKinds {
		plan[k] = mixRequest{kind: k, visitor: 1, video: 71, author: 9, like: 4}
	}
	calls := cfg.mixCalls(tokens, data, plan)
	// like 4 of 3 visitors and 3 videos: visitor 1, video (1 + 1) mod 3 = 2.
	want := map[string]mixCall{
		"feed-guest":  {http.MethodGet, "http://api/feed?limit=10", "", nil, http.StatusOK},
		"feed-user":   {http.MethodGet, "http://api/feed?limit=10", "t1", nil, http.StatusOK},
		"detail":      {http.MethodGet, "http://api/videos/71", "", nil, http.StatusOK},
		"following":   {http.MethodGet, "http://api/feed/following?limit=10", "t1", nil, http.StatusOK},
		"like-status": {http.MethodGet, "http://api/videos/71/like", "t1", nil, http.StatusOK},
		"comments":    {http.MethodGet, "http://api/videos/71/comments?page=1&page_size=10", "", nil, http.StatusOK},
		"unread":      {http.MethodGet, "http://api/notifications/unread-count", "t1", nil, http.StatusOK},
		"like":        {http.MethodPut, "http://api/videos/72/like", "t1", nil, http.StatusNoContent},
		"comment":     {http.MethodPost, "http://api/videos/71/comments", "t1", []byte(`{"content":"bench comment"}`), http.StatusCreated},
		"follow":      {http.MethodPut, "http://api/users/9/follow", "t1", nil, http.StatusNoContent},
	}
	for k, kind := range mixKinds {
		got, w := calls[k], want[kind.key]
		if got.method != w.method || got.url != w.url || got.token != w.token || !bytes.Equal(got.body, w.body) || got.want != w.want {
			t.Errorf("%s: got %+v, want %+v", kind.key, got, w)
		}
	}
}

func TestCallSendsMethodBodyAndToken(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, fmt.Sprintf("%s %s %q %q %q", r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body))
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	ctx := context.Background()
	if err := call(ctx, server.Client(), http.MethodPost, server.URL+"/c", "tok", []byte(`{"a":1}`), http.StatusCreated); err != nil {
		t.Fatal(err)
	}
	if err := call(ctx, server.Client(), http.MethodGet, server.URL+"/g", "", nil, http.StatusOK); err == nil || err.Error() != "status 201" {
		t.Fatalf("201 where 200 is wanted must fail: %v", err)
	}
	want := []string{`POST /c "Bearer tok" "application/json" "{\"a\":1}"`, `GET /g "" "" ""`}
	if !slices.Equal(seen, want) {
		t.Fatalf("requests: %q, want %q", seen, want)
	}
}

func TestLagPercentile(t *testing.T) {
	samples := make([]timedSample, 100)
	for i := range samples {
		samples[i].lag = time.Duration(100-i) * time.Millisecond // 100 ms down to 1 ms: unsorted
	}
	if p99, p50 := lagPercentile(samples, 0.99), lagPercentile(samples, 0.5); p99 != 99*time.Millisecond || p50 != 50*time.Millisecond {
		t.Fatalf("p99 %v, p50 %v; want 99 ms and 50 ms", p99, p50)
	}
	if samples[0].lag != 100*time.Millisecond {
		t.Fatal("the samples must stay in their order")
	}
}

func TestCountedKeepsThePeak(t *testing.T) {
	var peak atomic.Int64
	release := make(chan struct{})
	send := counted(func(context.Context, int) error { <-release; return nil }, &peak)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() { send(context.Background(), i) })
	}
	for peak.Load() < 5 {
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	send(context.Background(), 9)
	if peak.Load() != 5 {
		t.Fatalf("5 requests were open at once, peak %d", peak.Load())
	}
}

func TestWatchRuntimeKeepsTheHighestReadings(t *testing.T) {
	var reads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The second reading is the highest of all three gauges: neither the first nor the last.
		if n := reads.Add(1); n == 2 {
			fmt.Fprint(w, "go_goroutines 50\ngo_memstats_heap_inuse_bytes 99\nprocess_resident_memory_bytes 1000\n")
		} else {
			fmt.Fprintf(w, "go_goroutines %d\ngo_memstats_heap_inuse_bytes 1\nprocess_resident_memory_bytes 10\n", n)
		}
	}))
	defer server.Close()
	stop := make(chan struct{})
	done := make(chan runtimePeaks)
	go func() {
		done <- watchRuntime(context.Background(), server.Client(), server.URL, 5*time.Millisecond, stop)
	}()
	for reads.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	close(stop)
	peaks := <-done
	if peaks.readings < 3 || peaks.goroutines != 50 || peaks.heap != 99 || peaks.resident != 1000 {
		t.Fatalf("the highest of each reading: %+v", peaks)
	}
	if none := watchRuntime(context.Background(), server.Client(), "", time.Millisecond, stop); none.readings != 0 {
		t.Fatal("without /metrics there are no readings")
	}
}

// testCapacityConfig is a capacity configuration with the defaults of the flags.
func testCapacityConfig() *capacityConfig {
	return &capacityConfig{api: "http://api:8080", visitors: 100, follows: 20, comments: 3, limit: 10, zipfS: 1.1,
		step: 10 * time.Second, warmup: 2 * time.Second, maxInFlight: 4000, stopP99: time.Second, stopErrors: 0.01, minShare: 0.95,
		slos: []time.Duration{20 * time.Millisecond, 100 * time.Millisecond}}
}

func TestOverloadedAndMeets(t *testing.T) {
	cfg := testCapacityConfig()
	ok := summary{count: 10000, p99: 5 * time.Millisecond}
	if why := cfg.overloaded(1000, ok, 10*time.Second); why != "" {
		t.Fatalf("1000 a second, all fine: %q", why)
	}
	slow := summary{count: 10000, errors: 101, p99: 1500 * time.Millisecond}
	if why := cfg.overloaded(1000, slow, 10*time.Second); why != "p99 1500 毫秒，超过 1s；失败 101 个，超过 1.0%" {
		t.Fatalf("slow and failing: %q", why)
	}
	// 10000 requests due in 10 s, but the last came back after 20 s: 500 a second.
	if why := cfg.overloaded(1000, ok, 20*time.Second); why != "每秒只成功 500 个，不到目标的 95%" {
		t.Fatalf("falling behind: %q", why)
	}
	if !cfg.meets(ok, 1000, 10*time.Second, 20*time.Millisecond) || cfg.meets(ok, 1000, 10*time.Second, 4*time.Millisecond) {
		t.Fatal("a p99 of 5 ms meets 20 ms and not 4 ms")
	}
	if cfg.meets(summary{count: 10000, errors: 1, p99: time.Millisecond}, 1000, 10*time.Second, time.Second) {
		t.Fatal("a failure misses every objective")
	}
	if cfg.meets(ok, 1000, 11*time.Second, time.Second) {
		t.Fatal("909 a second is less than 95% of 1000")
	}
	if cfg.meets(summary{}, 1000, 10*time.Second, time.Second) {
		t.Fatal("no requests meet nothing")
	}
}

func TestCapacityAtCountsFromTheBottom(t *testing.T) {
	steps := []ladderStep{{target: 100}, {target: 200}, {target: 400}, {target: 800, overload: "too much"}}
	met := map[int]bool{100: true, 200: true, 400: false, 800: true}
	meets := func(s ladderStep) bool { return met[s.target] }
	if best := capacityAt(steps, meets); best != 200 || capacityCell(best, steps) != "200" {
		t.Fatalf("200, the last before the first miss: %d", best)
	}
	if best := capacityAt(steps, func(ladderStep) bool { return false }); capacityCell(best, steps) != "不到 100" {
		t.Fatalf("missed from the first step: %q", capacityCell(best, steps))
	}
	held := steps[:3]
	if best := capacityAt(held, func(ladderStep) bool { return true }); capacityCell(best, held) != "至少 400（最高一级也满足）" {
		t.Fatalf("every step met it and the ladder ran out: %q", capacityCell(best, held))
	}
	if best := capacityAt(steps, func(ladderStep) bool { return true }); capacityCell(best, steps) != "800" {
		t.Fatalf("the last step met it but was too much: %q", capacityCell(best, steps))
	}
	if capacityCell(0, nil) != "—" {
		t.Fatal("no steps")
	}
}

func TestStepVerdict(t *testing.T) {
	cfg := testCapacityConfig()
	step := func(p99 time.Duration) ladderStep {
		return ladderStep{target: 100, elapsed: 10 * time.Second, summary: summary{count: 1000, p99: p99}}
	}
	if got := cfg.rampHeld(step(5 * time.Millisecond)); got != "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒" {
		t.Fatalf("both: %q", got)
	}
	if got := cfg.rampHeld(step(50 * time.Millisecond)); got != "满足 p99 ≤ 100 毫秒" {
		t.Fatalf("one: %q", got)
	}
	if got := cfg.rampHeld(step(500 * time.Millisecond)); got != "撑住了，但不满足延迟目标" {
		t.Fatalf("none: %q", got)
	}
	if got := cfg.stepVerdict(ladderStep{}, "满足 p99 ≤ 20 毫秒"); got != "满足 p99 ≤ 20 毫秒" {
		t.Fatalf("held: %q", got)
	}
	if got := cfg.stepVerdict(ladderStep{overload: "p99 太慢"}, "满足 p99 ≤ 20 毫秒"); got != "撑不住：p99 太慢" {
		t.Fatalf("too much: %q", got)
	}
	lagging := ladderStep{lagP99: 20 * time.Millisecond, peakInFlight: 10}
	if got := cfg.stepVerdict(lagging, "满足"); got != "满足；压测程序自己落后了" {
		t.Fatalf("the generator lagged without hitting its limit: %q", got)
	}
	queued := ladderStep{lagP99: 20 * time.Millisecond, peakInFlight: 4000}
	if got := cfg.stepVerdict(queued, "满足"); got != "满足" {
		t.Fatalf("lagging at the limit of requests in flight is the server's doing: %q", got)
	}
}

func TestMeetsMix(t *testing.T) {
	cfg := testCapacityConfig()
	mix := func(read, write time.Duration) mixStep {
		m := mixStep{ladderStep: ladderStep{target: 100, elapsed: 10 * time.Second, summary: summary{count: 1000, p99: read}},
			kinds: make([]summary, len(mixKinds))}
		for k, kind := range mixKinds {
			m.kinds[k] = summary{count: 100, p99: read}
			if kind.write {
				m.kinds[k].p99 = write
			}
		}
		return m
	}
	m := mix(5*time.Millisecond, 30*time.Millisecond)
	if !cfg.meetsMix(m, 20*time.Millisecond, false) || cfg.meetsMix(m, 20*time.Millisecond, true) || !cfg.meetsMix(m, 100*time.Millisecond, true) {
		t.Fatal("reads of 5 ms meet 20 ms on their own; with writes of 30 ms only 100 ms")
	}
	if got := cfg.mixHeld(m); got != "读请求满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒；算上写请求，满足 p99 ≤ 100 毫秒" {
		t.Fatalf("held: %q", got)
	}
	if got := cfg.mixHeld(mix(5*time.Millisecond, 300*time.Millisecond)); got != "读请求满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒；算上写请求，哪个目标都不满足" {
		t.Fatalf("slow writes: %q", got)
	}
	if got := cfg.mixHeld(mix(300*time.Millisecond, 300*time.Millisecond)); got != "撑住了，但不满足延迟目标" {
		t.Fatalf("slow reads: %q", got)
	}
	slowRead := mix(5*time.Millisecond, 5*time.Millisecond)
	slowRead.kinds[3].p99 = 50 * time.Millisecond // the following feed
	if cfg.meetsMix(slowRead, 20*time.Millisecond, false) {
		t.Fatal("every kind of read must meet the objective")
	}
	failed := mix(5*time.Millisecond, 5*time.Millisecond)
	failed.summary.errors = 1
	if cfg.meetsMix(failed, time.Second, false) {
		t.Fatal("a failure of any kind misses every objective")
	}
	behind := mix(5*time.Millisecond, 5*time.Millisecond)
	behind.elapsed = 11 * time.Second
	if cfg.meetsMix(behind, time.Second, false) {
		t.Fatal("91 a second is less than 95% of 100")
	}
	if cfg.meetsMix(mixStep{ladderStep: ladderStep{target: 100, elapsed: time.Second}, kinds: make([]summary, len(mixKinds))}, time.Second, false) {
		t.Fatal("no requests meet nothing")
	}
	writes := 0
	for _, kind := range mixKinds {
		if kind.write {
			writes += kind.perMille
		}
	}
	if writes != 50 {
		t.Fatalf("likes, comments and follows are the writes, 5%% of the requests: %d per mille", writes)
	}
}

func TestCapacityFlagsCheck(t *testing.T) {
	parse := func(args ...string) (*capacityConfig, error) {
		cfg := &capacityConfig{step: time.Second}
		flags, redisAddr, slos := capacityFlags("ramp", cfg)
		flags.SetOutput(io.Discard)
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		return cfg, cfg.check(*redisAddr, *slos)
	}
	cfg, err := parse("-api", "http://api:8080", "-redis", "redis:6379", "-slos", "100ms, 20ms")
	if err != nil || cfg.visitors != 10000 || cfg.zipfS != 1.1 || !slices.Equal(cfg.slos, []time.Duration{20 * time.Millisecond, 100 * time.Millisecond}) {
		t.Fatalf("defaults and sorted objectives: %+v, %v", cfg, err)
	}
	for name, args := range map[string][]string{
		"no api":           {"-redis", "r"},
		"bad schema":       {"-api", "a", "-redis", "r", "-database", "a;b"},
		"zipf of 1":        {"-api", "a", "-redis", "r", "-zipf", "1"},
		"no visitors":      {"-api", "a", "-redis", "r", "-visitors", "0"},
		"bad objective":    {"-api", "a", "-redis", "r", "-slos", "20ms,soon"},
		"zero objective":   {"-api", "a", "-redis", "r", "-slos", "0s,20ms"},
		"share of 0":       {"-api", "a", "-redis", "r", "-min-share", "0"},
		"all errors":       {"-api", "a", "-redis", "r", "-stop-errors", "1"},
		"negative warm-up": {"-api", "a", "-redis", "r", "-warmup", "-1s"},
	} {
		if _, err := parse(args...); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	if steps, err := parseSteps("-x", "250,500,1000"); err != nil || !slices.Equal(steps, []int{250, 500, 1000}) {
		t.Fatalf("steps: %v, %v", steps, err)
	}
	for _, bad := range []string{"0,100", "500,250", "100,100", "100,x"} {
		if _, err := parseSteps("-x", bad); err == nil {
			t.Errorf("steps %q must be refused", bad)
		}
	}
	if endpoints, err := parseEndpoints("like, feed"); err != nil || !slices.Equal(endpoints, []string{"like", "feed"}) {
		t.Fatalf("endpoints in the order given: %v, %v", endpoints, err)
	}
	for _, bad := range []string{"feed,feed", "feed,upload"} {
		if _, err := parseEndpoints(bad); err == nil {
			t.Errorf("endpoints %q must be refused", bad)
		}
	}
}

func TestKindSummaries(t *testing.T) {
	plan := []mixRequest{{kind: 0}, {kind: 7}, {kind: 0}, {kind: 7}}
	samples := []timedSample{
		{sample: sample{latency: time.Millisecond}}, {sample: sample{latency: 20 * time.Millisecond}},
		{sample: sample{latency: 3 * time.Millisecond}}, {sample: sample{err: errors.New("status 500")}},
	}
	kinds := kindSummaries(samples, plan)
	if len(kinds) != len(mixKinds) || kinds[0].count != 2 || kinds[0].p99 != 3*time.Millisecond || kinds[7].count != 2 || kinds[7].errors != 1 || kinds[1].count != 0 {
		t.Fatalf("by kind: %+v", kinds)
	}
}

// rampFixture is a ramp with numbers that are easy to check: the feed is too much at 4000 a second,
// the likes held every step.
func rampFixture(cfg *capacityConfig) []rampLadder {
	step := func(target, count, errs int, p99, elapsed time.Duration) ladderStep {
		s := ladderStep{target: target, elapsed: elapsed, lagP99: time.Millisecond, peakInFlight: 12,
			summary: summary{count: count, errors: errs, p50: 2 * time.Millisecond, p90: 3 * time.Millisecond, p99: p99, max: 2 * p99},
			cpu:     map[string]cpuStat{"api": {mean: 150, peak: 160, readings: 5}, "mysql": {mean: 50, peak: 60, readings: 5}},
			peaks:   runtimePeaks{goroutines: 120, resident: 100 * mib, readings: 10},
			observation: observation{
				statements: []statementCount{{event: "statement/sql/select", count: int64(count), total: time.Duration(count) * 300 * time.Microsecond}},
				digests:    []digestStat{{digest: "SELECT …", count: int64(count), rowsExamined: int64(5 * count)}},
				hasPool:    true, pool: map[string]float64{poolWaits: 0}, gcCount: 20, gcSeconds: 0.01,
			}}
		if errs > 0 {
			s.summary.errorKinds = map[string]int{"status 500": errs}
		}
		s.overload = cfg.overloaded(target, s.summary, elapsed)
		return s
	}
	like := []ladderStep{step(100, 1000, 0, 10*time.Millisecond, 10*time.Second), step(200, 2000, 0, 15*time.Millisecond, 10*time.Second)}
	like[1].lagP99, like[1].peakInFlight = 20*time.Millisecond, 5
	return []rampLadder{
		{endpoint: endpointFeed, steps: []ladderStep{
			step(1000, 10000, 0, 5*time.Millisecond, 10*time.Second),
			step(2000, 20000, 0, 30*time.Millisecond, 10*time.Second),
			step(4000, 40000, 1000, 1500*time.Millisecond, 10*time.Second),
		}},
		{endpoint: endpointLike, steps: like},
	}
}

func testEnv() capacityEnv {
	return capacityEnv{goVersion: "go1.27.1", cpus: 16, setup: 2 * time.Second, users: 1100, videos: 10000, likes: 30000, follows: 2000, comments: 30000,
		settings: mysqlSettings{version: "8.4.9", flushAtCommit: 1, syncBinlog: 1, logBin: true, bufferPool: 128 << 20, isolation: "REPEATABLE-READ",
			timeZone: "SYSTEM", systemTimeZone: "UTC"}}
}

func TestWriteRampReport(t *testing.T) {
	cfg := testCapacityConfig()
	var out bytes.Buffer
	writeRampReport(&out, cfg, testEnv(), rampFixture(cfg), true)
	report := out.String()
	for _, want := range []string{
		"users 1100 行（其中访客 100 个）",
		"隔离级别 REPEATABLE-READ，time_zone=SYSTEM（系统时区 UTC）",
		"延迟目标：p99 ≤ 20 毫秒、p99 ≤ 100 毫秒",
		"| 接口 | p99 ≤ 20 毫秒 | p99 ≤ 100 毫秒 | 第一个撑不住的一级 |",
		// 1000 meets 20 ms, 2000 only 100 ms, 4000 is too much.
		"| 首页最新流（游客）`GET /feed?limit=10` | 1000 | 2000 | 每秒 4000 个：p99 1500 毫秒，超过 1s；失败 1000 个，超过 1.0% |",
		"| 点赞 `PUT /videos/:id/like`（每次一对新的访客和视频） | 至少 200（最高一级也满足） | 至少 200（最高一级也满足） | 没有（最高每秒 200 个也撑住了） |",
		"| 1000 | 1000 | 2.00 | 3.00 | 5.00 | 10.0 | 0 | 1.00 | 12 | 满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒 |",
		"| 2000 | 2000 | 2.00 | 3.00 | 30.0 | 60.0 | 0 | 1.00 | 12 | 满足 p99 ≤ 100 毫秒 |",
		"| 4000 | 3900 | 2.00 | 3.00 | 1500 | 3000 | 1000 | 1.00 | 12 | 撑不住：p99 1500 毫秒，超过 1s；失败 1000 个，超过 1.0% |",
		"满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒；压测程序自己落后了",
		// 0.3 ms of MySQL and 5 rows a request, no waits, 120 goroutines, 100 MiB, 2 collections and 1 ms
		// of pauses a second.
		"| 1000 | 1.50 | 0.50 | — | 0.30 | 5 | 0.00 | 120 | 100 | 2.0 | 1.0 |",
		"- 每秒 4000 个那一级：`status 500` 1000",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report must contain %q", want)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
}

func TestWriteMixReport(t *testing.T) {
	cfg := testCapacityConfig()
	kinds := func(p50, p99 time.Duration) []summary {
		k := make([]summary, len(mixKinds))
		for i := range k {
			k[i] = summary{count: 100, p50: p50, p99: p99}
		}
		return k
	}
	first := mixStep{ladderStep: ladderStep{target: 500, elapsed: 10 * time.Second, summary: summary{count: 5000, p50: 2 * time.Millisecond, p99: 8 * time.Millisecond}},
		kinds: kinds(time.Millisecond, 5*time.Millisecond), pending: 3, events: 160, notifications: 150}
	first.kinds[7] = summary{count: 150, p50: 20 * time.Millisecond, p99: 40 * time.Millisecond} // likes
	first.kinds[8] = summary{}                                                                   // no comment in this step
	second := mixStep{ladderStep: ladderStep{target: 1000, elapsed: 10 * time.Second,
		summary: summary{count: 10000, errors: 200, p50: 3 * time.Millisecond, p99: 1200 * time.Millisecond}},
		kinds: kinds(3*time.Millisecond, 50*time.Millisecond), events: 300, notifications: 100}
	second.kinds[7] = summary{count: 300, errors: 200, errorKinds: map[string]int{"status 500": 200}, p50: 600 * time.Millisecond, p99: 1500 * time.Millisecond}
	second.overload = joinReasons(cfg.overloaded(1000, second.summary, second.elapsed), "点赞的 p99 1500 毫秒")
	var out bytes.Buffer
	writeMixReport(&out, cfg, testEnv(), []mixStep{first, second}, true)
	report := out.String()
	for _, want := range []string{
		"| 首页最新流（游客） | 25.0% | 200 |",
		"| 点赞 | 3.0% | 204 |",
		"| 发评论 | 1.5% | 201 |",
		// The reads' p99 of 5 ms meets 20 ms at 500 a second, the likes' 40 ms only 100 ms; 1000 a second is
		// too much.
		"| 延迟目标 | 只看读请求 | 算上写请求 |",
		"| p99 ≤ 20 毫秒 | 500 | 不到 500 |",
		"| p99 ≤ 100 毫秒 | 500 | 500 |",
		"| 500 | 500 | 2.00 | 8.00 | 点赞（p99 40.0） | 0 | 0.00 | 3 | 10 | 读请求满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒；算上写请求，满足 p99 ≤ 100 毫秒 |",
		"撑不住：p99 1200 毫秒，超过 1s；失败 200 个，超过 1.0%；点赞的 p99 1500 毫秒",
		"| 点赞 | 40.0 | 1500 |",
		"| 发评论 | — | 50.0 |",
		"- 每秒 1000 个那一级，点赞：`status 500` 200",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report must contain %q", want)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
	out.Reset()
	writeMixReport(&out, cfg, testEnv(), nil, false)
	if !strings.Contains(out.String(), "一级也没跑。") || !strings.Contains(out.String(), "没有 CPU 读数") {
		t.Fatalf("an empty mix:\n%s", out.String())
	}
}
