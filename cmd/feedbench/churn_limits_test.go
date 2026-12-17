package main

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func validLimitsConfig() *limitsConfig {
	return &limitsConfig{churnConfig: churnConfig{api: "http://api:8080", metrics: "http://api:6060/metrics", schema: "gostream",
		limit: 10, checkVideos: 500, step: 20 * time.Second, warmup: 3 * time.Second, pause: 3 * time.Second, maxInFlight: 4000},
		stopP99: time.Second, stopErrors: 0.01, minShare: 0.95}
}

const (
	defaultReadLadders    = "0,50,200,800"
	defaultReadSteps      = "2000,4000,6000,8000,10000,12000,14000,16000"
	defaultPublishLadders = "2000"
	defaultPublishSteps   = "50,100,200,400,800,1200,1600,2000,2400"
)

func TestChurnLimitsCheck(t *testing.T) {
	cfg := validLimitsConfig()
	if err := cfg.check("redis:6379", defaultReadLadders, defaultReadSteps, defaultPublishLadders, defaultPublishSteps, "100ms, 20ms"); err != nil {
		t.Fatalf("the defaults must pass: %v", err)
	}
	// The busiest step publishes 2400 a second: each publisher may write 60 times a minute and uses
	// at most half of that, so it takes 4800 of them.
	if !slices.Equal(cfg.readLadders, []int{0, 50, 200, 800}) || len(cfg.readSteps) != 8 || !slices.Equal(cfg.publishLadders, []int{2000}) ||
		len(cfg.publishSteps) != 9 || cfg.publishers != 4800 || !slices.Equal(cfg.slos, []time.Duration{20 * time.Millisecond, 100 * time.Millisecond}) {
		t.Fatalf("parsed %v %v %v %v, %d publishers, slos %v", cfg.readLadders, cfg.readSteps, cfg.publishLadders, cfg.publishSteps, cfg.publishers, cfg.slos)
	}
	// Read ladders alone: the busiest is the highest publish rate of a read ladder.
	cfg = validLimitsConfig()
	if err := cfg.check("redis:6379", "0,25", "1000", "", "nonsense, not read", "20ms"); err != nil || cfg.publishers != 50 || cfg.publishLadders != nil {
		t.Fatalf("read ladders alone: %d publishers, %v, %v", cfg.publishers, cfg.publishLadders, err)
	}
	// Publish ladders alone; read ladders at publish rate 0 need one publisher, who never publishes.
	cfg = validLimitsConfig()
	if err := cfg.check("redis:6379", " ", "nonsense", "500", "10,30", "20ms"); err != nil || cfg.publishers != 60 || cfg.readLadders != nil {
		t.Fatalf("publish ladders alone: %d publishers, %v, %v", cfg.publishers, cfg.readLadders, err)
	}
	cfg = validLimitsConfig()
	if err := cfg.check("redis:6379", "0", "1000", "", "", "20ms"); err != nil || cfg.publishers != 1 {
		t.Fatalf("no publishes at all: %d publishers, %v", cfg.publishers, err)
	}
	// Publishers given: enough is fine, too few is refused with how many are needed.
	cfg = validLimitsConfig()
	cfg.publishers = 4800
	if err := cfg.check("redis:6379", defaultReadLadders, defaultReadSteps, defaultPublishLadders, defaultPublishSteps, "20ms"); err != nil || cfg.publishers != 4800 {
		t.Fatalf("4800 publishers: %d, %v", cfg.publishers, err)
	}
	cfg = validLimitsConfig()
	cfg.publishers = 4799
	if err := cfg.check("redis:6379", defaultReadLadders, defaultReadSteps, defaultPublishLadders, defaultPublishSteps, "20ms"); err == nil || !strings.Contains(err.Error(), "-publishers 4800") {
		t.Fatalf("4799 publishers must be refused for 2400 a second, naming how many are needed: %v", err)
	}
	for _, tc := range []struct {
		name                                         string
		change                                       func(*limitsConfig)
		readLadders, readSteps, publishLadders, slos string
	}{
		{"no_api", func(c *limitsConfig) { c.api = "" }, "0", "1000", "", "20ms"},
		{"no_metrics", func(c *limitsConfig) { c.metrics = "" }, "0", "1000", "", "20ms"},
		{"negative_publishers", func(c *limitsConfig) { c.publishers = -1 }, "0", "1000", "", "20ms"},
		{"no_stop_p99", func(c *limitsConfig) { c.stopP99 = 0 }, "0", "1000", "", "20ms"},
		{"stop_errors_one", func(c *limitsConfig) { c.stopErrors = 1 }, "0", "1000", "", "20ms"},
		{"negative_stop_errors", func(c *limitsConfig) { c.stopErrors = -0.1 }, "0", "1000", "", "20ms"},
		{"no_min_share", func(c *limitsConfig) { c.minShare = 0 }, "0", "1000", "", "20ms"},
		{"min_share_above_one", func(c *limitsConfig) { c.minShare = 1.01 }, "0", "1000", "", "20ms"},
		{"no_ladders", nil, "", "1000", "", "20ms"},
		{"read_ladders_going_down", nil, "50,0", "1000", "", "20ms"},
		{"read_ladder_twice", nil, "50,50", "1000", "", "20ms"},
		{"negative_read_ladder", nil, "-1", "1000", "", "20ms"},
		{"read_steps_going_down", nil, "0", "2000,1000", "", "20ms"},
		{"read_step_zero", nil, "0", "0,1000", "", "20ms"},
		{"publish_ladder_without_reads", nil, "", "", "0", "20ms"},
		{"bad_slo", nil, "0", "1000", "", "20ms,fast"},
		{"zero_slo", nil, "0", "1000", "", "0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validLimitsConfig()
			if tc.change != nil {
				tc.change(cfg)
			}
			if err := cfg.check("redis:6379", tc.readLadders, tc.readSteps, tc.publishLadders, "10", tc.slos); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
	cfg = validLimitsConfig()
	if err := cfg.check("redis:6379", "", "", "2000", "100,50", "20ms"); err == nil {
		t.Fatal("publish steps going down must be refused")
	}
}

// fakeStep makes a step that went the way the API at the given rates would: here reads slow down past
// 4000 a second once anything is published, and are too much at 8000; publishes are too much past 300.
func fakeStep(readRate, publishRate int) churnStep {
	s := churnStep{readRate: readRate, publishRate: publishRate, elapsed: time.Second,
		reads:     summary{count: readRate, p99: 5 * time.Millisecond},
		publishes: summary{count: publishRate, p99: 10 * time.Millisecond}}
	if publishRate > 0 && readRate > 4000 {
		s.reads.p99 = 50 * time.Millisecond
	}
	if readRate >= 8000 {
		s.reads.p99 = 2 * time.Second
	}
	if publishRate > 300 {
		s.publishes.errors = publishRate / 2
	}
	return s
}

func TestChurnLimitsLadders(t *testing.T) {
	cfg := validLimitsConfig()
	if err := cfg.check("redis:6379", "0,100", "2000,4000,6000,8000,10000", "3000", "100,200,400,800", "20ms,100ms"); err != nil {
		t.Fatal(err)
	}
	var ran []string
	rests := 0
	ladders, err := cfg.runLadders(func(readRate, publishRate int) (churnStep, error) {
		ran = append(ran, fmt.Sprintf("%d/%d", readRate, publishRate))
		s := fakeStep(readRate, publishRate)
		s.overload = cfg.overloaded(s)
		return s, nil
	}, func() { rests++ })
	if err != nil {
		t.Fatal(err)
	}
	// Each ladder stops at its first step that is too much; the read ladders go first.
	want := []string{"2000/0", "4000/0", "6000/0", "8000/0", "2000/100", "4000/100", "6000/100", "8000/100", "3000/100", "3000/200", "3000/400"}
	if !slices.Equal(ran, want) || rests != 3 || len(ladders) != 3 {
		t.Fatalf("ran %v with %d rests and %d ladders, want %v", ran, rests, len(ladders), want)
	}
	for i, w := range []struct {
		raising string
		fixed   int
		limits  []string
	}{
		{raisingReads, 0, []string{"6000", "6000"}},
		{raisingReads, 100, []string{"4000", "6000"}},
		{raisingPublishes, 3000, []string{"200", "200"}},
	} {
		l := ladders[i]
		got := []string{cfg.limitCell(l, 20*time.Millisecond), cfg.limitCell(l, 100*time.Millisecond)}
		if l.raising != w.raising || l.fixed != w.fixed || !slices.Equal(got, w.limits) {
			t.Errorf("ladder %d: %s at %d, limits %v; want %s at %d, %v", i, l.raising, l.fixed, got, w.raising, w.fixed, w.limits)
		}
	}
	// A step that fails stops the run, saying where.
	_, err = cfg.runLadders(func(readRate, publishRate int) (churnStep, error) {
		if readRate == 4000 {
			return churnStep{}, errors.New("metrics went away")
		}
		return fakeStep(readRate, publishRate), nil
	}, func() {})
	if err == nil || !strings.Contains(err.Error(), "4000 reads and 0 publishes a second: metrics went away") {
		t.Fatalf("a failing step: %v", err)
	}
}

func TestChurnLimitsJudgeSteps(t *testing.T) {
	cfg := validLimitsConfig()
	cfg.slos = []time.Duration{20 * time.Millisecond, 100 * time.Millisecond}
	ok := func() churnStep {
		return churnStep{readRate: 1000, publishRate: 100, elapsed: time.Second,
			reads: summary{count: 1000, p99: 10 * time.Millisecond}, publishes: summary{count: 100, p99: 30 * time.Millisecond}}
	}
	for _, tc := range []struct {
		name     string
		change   func(*churnStep)
		overload string
		verdict  string
	}{
		{"fine", func(s *churnStep) {}, "", "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒"},
		{"reads_at_20ms", func(s *churnStep) { s.reads.p99 = 20 * time.Millisecond }, "", "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒"},
		{"reads_slower", func(s *churnStep) { s.reads.p99 = 21 * time.Millisecond }, "", "满足 p99 ≤ 100 毫秒"},
		{"reads_slow", func(s *churnStep) { s.reads.p99 = time.Second }, "", "撑住了，但不满足延迟目标"},
		{"reads_too_slow", func(s *churnStep) { s.reads.p99 = 1001 * time.Millisecond }, "首页 p99 1001 毫秒，超过 1s", ""},
		{"one_read_failed", func(s *churnStep) { s.reads.errors = 1 }, "", "撑住了，但不满足延迟目标"},
		{"reads_failing", func(s *churnStep) { s.reads.errors = 11 }, "首页失败 11 个，超过 1.0%", ""},
		{"reads_behind", func(s *churnStep) { s.reads.count = 949 }, "首页每秒只成功 949 个，不到目标的 95%", ""},
		{"reads_just_keep_up", func(s *churnStep) { s.reads.count = 950 }, "", "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒"},
		{"publishes_slow", func(s *churnStep) { s.publishes.p99 = 900 * time.Millisecond }, "", "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒"},
		{"publishes_too_slow", func(s *churnStep) { s.publishes.p99 = 1100 * time.Millisecond }, "发布 p99 1100 毫秒，超过 1s", ""},
		{"one_publish_failed", func(s *churnStep) { s.publishes.errors = 1 }, "", "撑住了，但不满足延迟目标"},
		{"publishes_failing", func(s *churnStep) { s.publishes.errors = 2 }, "发布失败 2 个，超过 1.0%", ""},
		{"publishes_behind", func(s *churnStep) { s.publishes.count = 94 }, "发布每秒只成功 94 个，不到目标的 95%", ""},
		{"no_publishes_due", func(s *churnStep) { s.publishRate, s.publishes = 0, summary{} }, "", "满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒"},
		{"both_too_much", func(s *churnStep) { s.reads.p99, s.publishes.errors = 2*time.Second, 50 },
			"首页 p99 2000 毫秒，超过 1s；发布失败 50 个，超过 1.0%；发布每秒只成功 50 个，不到目标的 95%", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ok()
			tc.change(&s)
			s.overload = cfg.overloaded(s)
			if s.overload != tc.overload {
				t.Fatalf("overload %q, want %q", s.overload, tc.overload)
			}
			want := tc.verdict
			if tc.overload != "" {
				want = "撑不住：" + tc.overload
			}
			if got := cfg.verdict(s); got != want {
				t.Fatalf("verdict %q, want %q", got, want)
			}
		})
	}
}

func TestChurnLimitsLimitCell(t *testing.T) {
	cfg := validLimitsConfig()
	slo := 20 * time.Millisecond
	step := func(readRate int, p99 time.Duration, overload string) churnStep {
		return churnStep{readRate: readRate, elapsed: time.Second, reads: summary{count: readRate, p99: p99}, overload: overload}
	}
	for _, tc := range []struct {
		name  string
		steps []churnStep
		want  string
	}{
		{"none", nil, "—"},
		{"lowest_missed", []churnStep{step(2000, 30*time.Millisecond, ""), step(4000, 5*time.Millisecond, "")}, "不到 2000"},
		{"stops_at_first_miss", []churnStep{step(2000, 5*time.Millisecond, ""), step(4000, 30*time.Millisecond, ""), step(6000, 5*time.Millisecond, ""), step(8000, 2*time.Second, "x")}, "2000"},
		{"ran_out", []churnStep{step(2000, 5*time.Millisecond, ""), step(4000, 5*time.Millisecond, "")}, "至少 4000（最高一级也满足）"},
		{"last_too_much", []churnStep{step(2000, 5*time.Millisecond, ""), step(4000, 5*time.Millisecond, "x")}, "4000"},
	} {
		if got := cfg.limitCell(limitLadder{raising: raisingReads, steps: tc.steps}, slo); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// A publish ladder counts its publishes.
	publishes := limitLadder{raising: raisingPublishes, fixed: 2000, steps: []churnStep{
		{readRate: 2000, publishRate: 100, elapsed: time.Second, reads: summary{count: 2000, p99: 5 * time.Millisecond}, publishes: summary{count: 100}},
		{readRate: 2000, publishRate: 200, elapsed: time.Second, reads: summary{count: 2000, p99: 50 * time.Millisecond}, publishes: summary{count: 200}},
	}}
	if got := cfg.limitCell(publishes, slo); got != "100" {
		t.Errorf("a publish ladder: %q, want 100", got)
	}
}

func TestWriteLimitsReport(t *testing.T) {
	cfg := validLimitsConfig()
	if err := cfg.check("redis:6379", "50", "2000,4000,6000", "2000", "100,200", "20ms,100ms"); err != nil {
		t.Fatal(err)
	}
	cpu := map[string]cpuStat{"api": {mean: 350, readings: 9}, "mysql": {mean: 120, readings: 9}, "redis": {mean: 30, readings: 9}}
	reads := limitLadder{raising: raisingReads, fixed: 50, steps: []churnStep{
		{readRate: 2000, publishRate: 50, elapsed: 20 * time.Second, reads: summary{count: 40000, p50: time.Millisecond, p90: 2 * time.Millisecond, p99: 3 * time.Millisecond},
			publishes: summary{count: 1000, p50: 9 * time.Millisecond, p99: 15 * time.Millisecond}, readLagP99: time.Millisecond, peakReads: 20,
			timeline: map[string]float64{"hit": 39000, "rebuilt": 1000}, rebuilds: map[string]float64{"ok": 1000}, newest: "一致", cpu: cpu},
		{readRate: 4000, publishRate: 50, elapsed: 20 * time.Second, reads: summary{count: 80000, p50: 4 * time.Millisecond, p90: 20 * time.Millisecond, p99: 60 * time.Millisecond},
			publishes: summary{count: 1000, p50: 9 * time.Millisecond, p99: 15 * time.Millisecond}, readLagP99: 30 * time.Millisecond, peakReads: 900,
			timeline: map[string]float64{"hit": 60000, "fallback": 20000}, newest: "漏了 2 个", poolWaits: 400, poolWaitSeconds: 0.8},
		{readRate: 6000, publishRate: 50, elapsed: 20 * time.Second, reads: summary{count: 120000, errors: 3000, errorKinds: map[string]int{"status 503": 3000}, p99: 1500 * time.Millisecond},
			publishes: summary{count: 1000}, readLagP99: 900 * time.Millisecond, peakReads: 4000, newest: "没查成：status 503"},
	}}
	for i := range reads.steps {
		reads.steps[i].overload = cfg.overloaded(reads.steps[i])
	}
	publishes := limitLadder{raising: raisingPublishes, fixed: 2000, steps: []churnStep{
		{readRate: 2000, publishRate: 100, elapsed: 20 * time.Second, reads: summary{count: 40000, p99: 3 * time.Millisecond}, publishes: summary{count: 2000, p50: 9 * time.Millisecond, p99: 20 * time.Millisecond}},
		{readRate: 2000, publishRate: 200, elapsed: 20 * time.Second, reads: summary{count: 40000, p99: 30 * time.Millisecond}, publishes: summary{count: 4000, p50: 9 * time.Millisecond, p99: 40 * time.Millisecond}},
	}}
	var out bytes.Buffer
	writeLimitsReport(&out, cfg, []limitLadder{reads, publishes}, limitsEnv{goVersion: "go1.test", cpus: 16, videosAfter: 12345}, true)
	report := out.String()
	for _, want := range []string{
		"- 发布：400 个登录用户轮流发",
		"测完 videos 表一共 12345 行",
		"每级 20s，之前用同样的速率预热 3s（不计入）",
		"首页或发布的 p99 超过 1s，或者失败超过 1.0%，或者每秒成功的不到目标的 95%",
		"延迟目标（只看首页）：p99 ≤ 20 毫秒、p99 ≤ 100 毫秒",
		"取最新的 500 个视频",
		"go1.test，看到 16 个 CPU",
		"## 一、首页读的极限",
		"| 每秒发布 | p99 ≤ 20 毫秒 | p99 ≤ 100 毫秒 | 第一个撑不住的一级 |",
		"| 50 | 2000 | 4000 | 首页每秒 6000 次：首页 p99 1500 毫秒，超过 1s；首页失败 3000 个，超过 1.0% |",
		"## 二、发布的极限",
		"| 首页每秒读 | p99 ≤ 20 毫秒 | p99 ≤ 100 毫秒 | 第一个撑不住的一级 |",
		"| 2000 | 100 | 至少 200（最高一级也满足） | 没有（每秒发布 200 个也撑住了） |",
		"### 每秒发布 50 个，首页读逐级加压",
		"| 2000 | 2000 | 1.00 | 2.00 | 3.00 | 0 | 1.00 | 39000（97.5%） | 1000（2.5%） | 0 | 0 | 1000 | 一致 | 满足 p99 ≤ 20 毫秒、p99 ≤ 100 毫秒 |",
		"| 4000 | 4000 | 4.00 | 20.0 | 60.0 | 0 | 30.0 | 60000（75.0%） | 0 | 20000（25.0%） | 0 | 0 | 漏了 2 个 | 满足 p99 ≤ 100 毫秒 |",
		"| 2000 | 50 | 9.00 | 15.0 | 0 / 1000 | 0 | — | 3.50 | 1.20 | 0.30 |",
		"| 4000 | 50 | 9.00 | 15.0 | 0 / 1000 | 400 | 2.00 | — | — | — |",
		"首页每秒 6000 次那一级，首页的失败：status 503 3000 个\n\n### 首页每秒读 2000 次，发布逐级加压",
		"首页每秒 4000 次那一级，压测程序发首页请求的 p99 晚了 30.0 毫秒",
		"### 首页每秒读 2000 次，发布逐级加压",
		"| 每秒发布 | 首页每秒成功 |",
		"| 200 | 2000 | 0.00 | 0.00 | 30.0 | 0 | 0.00 |",
		"| 200 | 200 | 9.00 | 40.0 | 0 / 4000 | 0 | — |",
		"时间线的四列来自 API 的 `gostream_feed_timeline_reads_total{result}`",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	// The overloaded step was at its limit of requests in flight: the API was slow, not the generator.
	if strings.Contains(report, "首页每秒 6000 次那一级，压测程序") {
		t.Errorf("no lag note for a step at its limit of requests in flight:\n%s", report)
	}
}
