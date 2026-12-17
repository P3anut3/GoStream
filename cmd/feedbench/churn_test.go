package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gostream/internal/auth"
)

func validChurnConfig() *churnConfig {
	return &churnConfig{api: "http://api:8080", metrics: "http://api:6060/metrics", schema: "gostream", publishers: 300,
		limit: 10, checkVideos: 500, readRate: 2000, step: 20 * time.Second, warmup: 3 * time.Second, pause: 2 * time.Second, maxInFlight: 4000}
}

func TestChurnCheck(t *testing.T) {
	cfg := validChurnConfig()
	if err := cfg.check("redis:6379", "0, 1,5,20,50"); err != nil || !slices.Equal(cfg.publishRates, []int{0, 1, 5, 20, 50}) {
		t.Fatalf("the defaults must pass: %v %v", cfg.publishRates, err)
	}
	for _, tc := range []struct {
		name         string
		change       func(*churnConfig)
		redis, rates string
	}{
		{"no_api", func(c *churnConfig) { c.api = "" }, "redis:6379", "0,1"},
		{"no_metrics", func(c *churnConfig) { c.metrics = "" }, "redis:6379", "0,1"},
		{"no_redis", nil, "", "0,1"},
		{"bad_schema", func(c *churnConfig) { c.schema = "x;y" }, "redis:6379", "0,1"},
		{"no_publishers", func(c *churnConfig) { c.publishers = 0 }, "redis:6379", "0,1"},
		{"no_reads", func(c *churnConfig) { c.readRate = 0 }, "redis:6379", "0,1"},
		{"no_page", func(c *churnConfig) { c.limit = 0 }, "redis:6379", "0,1"},
		{"negative_check", func(c *churnConfig) { c.checkVideos = -1 }, "redis:6379", "0,1"},
		{"no_step", func(c *churnConfig) { c.step = 0 }, "redis:6379", "0,1"},
		{"negative_warmup", func(c *churnConfig) { c.warmup = -time.Second }, "redis:6379", "0,1"},
		{"negative_rate", nil, "redis:6379", "0,-1"},
		{"rates_going_down", nil, "redis:6379", "5,1"},
		{"rate_twice", nil, "redis:6379", "1,1"},
		{"not_a_rate", nil, "redis:6379", "1,x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validChurnConfig()
			if tc.change != nil {
				tc.change(cfg)
			}
			if err := cfg.check(tc.redis, tc.rates); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
	// Each publisher may write 60 times a minute; the busiest step uses at most half of that, so
	// 50 publishes a second need 100 publishers.
	cfg = validChurnConfig()
	cfg.publishers = 100
	if err := cfg.check("redis:6379", "0,50"); err != nil {
		t.Fatalf("100 publishers keep up 50 a second: %v", err)
	}
	cfg.publishers = 99
	if err := cfg.check("redis:6379", "0,50"); err == nil || !strings.Contains(err.Error(), "-publishers 100") {
		t.Fatalf("99 publishers must be refused for 50 a second, naming how many are needed: %v", err)
	}
}

// churnAPI fakes the API for a step: guest reads of the first page, publishes (each must carry the
// token of the upload's owner and the default cover), and /metrics with the timeline's counters and
// the pool's waits. Every read counts as a hit and as a tenth of a wait of 1 ms, every publish as a
// rebuild, so the step's counts can be checked.
type churnAPI struct {
	secret      []byte
	owner       func(upload string) uint64
	reads, hits atomic.Int64
	mu          sync.Mutex
	published   []string
	refused     []string
}

func (f *churnAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/feed":
		if r.URL.Query().Get("limit") != "10" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.reads.Add(1)
		f.hits.Add(1)
	case r.Method == http.MethodPost && r.URL.Path == "/videos":
		user, _, err := auth.ParseToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), f.secret)
		var body map[string]string
		if err == nil {
			err = json.NewDecoder(r.Body).Decode(&body)
		}
		name := strings.TrimPrefix(body["play_url"], "/media/videos/")
		owner := f.owner(name)
		f.mu.Lock()
		defer f.mu.Unlock()
		if err != nil || owner == 0 || owner != user || body["cover_url"] != "/cover.svg" || body["title"] == "" {
			f.refused = append(f.refused, name)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.published = append(f.published, name)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && r.URL.Path == "/metrics":
		f.mu.Lock()
		published := len(f.published)
		f.mu.Unlock()
		reads := f.reads.Load()
		fmt.Fprintf(w, "# HELP x\ngostream_feed_timeline_reads_total{result=\"hit\"} %d\n", f.hits.Load())
		fmt.Fprintf(w, "gostream_feed_timeline_rebuilds_total{result=\"ok\"} %d\n", published)
		fmt.Fprintf(w, "go_sql_wait_count_total{db_name=\"gostream\"} %g\n", float64(reads)/10)
		fmt.Fprintf(w, "go_sql_wait_duration_seconds_total{db_name=\"gostream\"} %g\n", float64(reads)/10000)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestChurnStepMeasuresOnlyTheStep(t *testing.T) {
	secret := []byte("churn-test-secret-at-least-32-bytes-long")
	publishers := []uint64{11, 12, 13}
	tokens, err := signTokens(publishers, []string{"s1", "s2", "s3"}, secret)
	if err != nil {
		t.Fatal(err)
	}
	uploads := make([]string, 30)
	owners := map[string]uint64{}
	for i := range uploads {
		uploads[i] = fmt.Sprintf("churn-1-%07d.mp4", i)
		owners[uploads[i]] = publishers[i%len(publishers)]
	}
	api := &churnAPI{secret: secret, owner: func(name string) uint64 { return owners[name] }}
	server := httptest.NewServer(api)
	defer server.Close()
	client := server.Client()
	cfg := &churnConfig{api: server.URL, metrics: server.URL + "/metrics", limit: 10, checkVideos: 500,
		warmup: 100 * time.Millisecond, step: 500 * time.Millisecond, maxInFlight: 100}
	publish := cfg.publish(client, tokens, uploads)
	ctx := context.Background()

	// Warm-up: 20 reads and 2 publishes, not counted. Step: 100 reads and 10 publishes.
	before := time.Now()
	step, err := cfg.runStep(ctx, client, 200, 20, publish)
	if err != nil {
		t.Fatal(err)
	}
	if step.readRate != 200 || step.publishRate != 20 || step.reads.count != 100 || step.reads.errors != 0 || step.publishes.count != 10 || step.publishes.errors != 0 {
		t.Fatalf("rates %d/%d, reads %+v, publishes %+v", step.readRate, step.publishRate, step.reads, step.publishes)
	}
	if step.timeline["hit"] != 100 || step.rebuilds["ok"] != 10 || step.poolWaits != 10 || step.poolWaitSeconds < 0.0099 || step.poolWaitSeconds > 0.0101 {
		t.Fatalf("the counters must cover the measured step only: timeline %v, rebuilds %v, waits %v (%v s)", step.timeline, step.rebuilds, step.poolWaits, step.poolWaitSeconds)
	}
	if !step.start.After(before.Add(90*time.Millisecond)) || step.end.Sub(step.start) != step.elapsed || step.elapsed < 490*time.Millisecond || step.peakReads < 1 {
		t.Fatalf("the measured part: %s to %s (%s), %d reads in flight at most", step.start, step.end, step.elapsed, step.peakReads)
	}
	if step.newest != "" {
		t.Fatalf("without MySQL the newest videos are not checked, got %q", step.newest)
	}
	if api.reads.Load() != 120 {
		t.Fatalf("the warm-up reads too: %d reads in all", api.reads.Load())
	}
	// The publishes took the uploads in order, each as its owner.
	api.mu.Lock()
	published, refused := slices.Clone(api.published), slices.Clone(api.refused)
	api.mu.Unlock()
	slices.Sort(published)
	if len(refused) != 0 || !slices.Equal(published, uploads[:12]) {
		t.Fatalf("published %v (refused %v), want the first 12 uploads", published, refused)
	}

	// Without publishes, only reads go out.
	quiet, err := cfg.runStep(ctx, client, 200, 0, publish)
	if err != nil || quiet.publishes.count != 0 || quiet.reads.count != 100 || len(api.published) != 12 {
		t.Fatalf("a step without publishes: reads %d, publishes %d, %v", quiet.reads.count, quiet.publishes.count, err)
	}

	// Once the uploads run out, the publishes fail instead of reusing one.
	empty, err := cfg.runStep(ctx, client, 200, 20, cfg.publish(client, tokens, nil))
	if err != nil || empty.publishes.count != 10 || empty.publishes.errors != 10 || empty.publishes.errorKinds["no upload left"] != 10 {
		t.Fatalf("publishes without uploads must fail: %+v, %v", empty.publishes, err)
	}
}

func TestNewestCheckString(t *testing.T) {
	for _, tc := range []struct {
		check newestCheck
		want  string
	}{
		{newestCheck{inOrder: true}, "一致"},
		{newestCheck{}, "顺序不一样"},
		{newestCheck{missing: 2, extra: 2}, "漏了 2 个"},
		{newestCheck{missing: 3, extra: 1}, "漏了 3 个、多了 1 个"},
	} {
		if got := tc.check.String(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.check, got, tc.want)
		}
	}
}

func TestWriteChurnReport(t *testing.T) {
	cfg := &churnConfig{publishers: 300, limit: 10, checkVideos: 500, readRate: 2000, warmup: 3 * time.Second, step: 20 * time.Second, maxInFlight: 4000}
	steps := []churnStep{
		{publishRate: 0, reads: summary{count: 40000, p50: 2 * time.Millisecond, p90: 3 * time.Millisecond, p99: 5 * time.Millisecond},
			timeline: map[string]float64{"hit": 40000}, rebuilds: map[string]float64{}, newest: "一致"},
		{publishRate: 50, reads: summary{count: 40000, errors: 2, errorKinds: map[string]int{"status 500": 2}, p50: 6 * time.Millisecond, p90: 12 * time.Millisecond, p99: 40 * time.Millisecond},
			publishes: summary{count: 1000, p50: 8 * time.Millisecond, p99: 20 * time.Millisecond},
			timeline:  map[string]float64{"hit": 29998, "rebuilt": 10000}, rebuilds: map[string]float64{"ok": 950, "error": 50},
			readLagP99: 15 * time.Millisecond, peakReads: 300},
		{publishRate: 100, reads: summary{count: 40000, p50: 2 * time.Millisecond}, timeline: map[string]float64{"hit": 40000},
			readLagP99: 15 * time.Millisecond, peakReads: 4000, newest: "漏了 1 个"},
	}
	var out bytes.Buffer
	writeChurnReport(&out, cfg, steps)
	for _, want := range []string{
		"游客每秒读 2000 次首页第一页（`GET /feed?limit=10`）",
		"300 个登录用户轮流发",
		"| 测完前 500 个和 MySQL |",
		"| 0 | 2.00 | 3.00 | 5.00 | 0 / 40000 | 40000（100.0%） | 0 | 0 | 0 | 0 | - | - | 0 / 0 | 一致 |",
		"| 50 | 6.00 | 12.0 | 40.0 | 2 / 40000 | 29998（75.0%） | 10000（25.0%） | 0 | 0 | 1000 | 8.00 | 20.0 | 0 / 1000 | 没查 |",
		"| 100 | 2.00 | 0.00 | 0.00 | 0 / 40000 | 40000（100.0%） | 0 | 0 | 0 | 0 | - | - | 0 / 0 | 漏了 1 个 |",
		"取最新的 500 个视频，和 MySQL 里按发布时间、ID 倒序的前 500 个逐个比对",
		"每秒发布 50 那一档，首页的失败：status 500 2 个",
		"每秒发布 50 那一档，压测程序发首页请求的 p99 晚了 15.0 毫秒",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
	for _, unwanted := range []string{"每秒发布 0 那一档", "每秒发布 100 那一档"} {
		// No failures and no lag; or a lag while the loop was at its limit of requests in flight,
		// which is the API being slow, not the load generator.
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("no note for %q:\n%s", unwanted, out.String())
		}
	}
}
