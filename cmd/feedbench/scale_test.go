package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// scaleStep is a mixed step in which every kind of read took readP99 and every kind of write writeP99.
func scaleStep(target int, readP99, writeP99 time.Duration, failed int) mixStep {
	m := mixStep{ladderStep: ladderStep{target: target, elapsed: time.Second, summary: summary{count: target, errors: failed, p99: readP99}}}
	for _, kind := range mixKinds {
		p99 := readP99
		if kind.write {
			p99 = writeP99
		}
		m.kinds = append(m.kinds, summary{count: 1, p99: p99})
	}
	return m
}

func TestMixCapacity(t *testing.T) {
	cfg := &capacityConfig{minShare: 0.95}
	const slo = 100 * time.Millisecond
	results := []mixStep{
		scaleStep(1000, 10*time.Millisecond, 50*time.Millisecond, 0),
		scaleStep(2000, 20*time.Millisecond, 150*time.Millisecond, 0),
		scaleStep(3000, 200*time.Millisecond, 50*time.Millisecond, 0),
		scaleStep(4000, 10*time.Millisecond, 50*time.Millisecond, 0), // after a step that missed it, so it does not count
	}
	if reads, all := cfg.mixCapacity(results, slo, false), cfg.mixCapacity(results, slo, true); reads != 2000 || all != 1000 {
		t.Errorf("reads %d, all %d; want 2000 and 1000", reads, all)
	}
	if got := cfg.mixCapacity(results, time.Millisecond, false); got != 0 {
		t.Errorf("an objective nobody meets: %d", got)
	}
	if got := cfg.mixCapacity([]mixStep{scaleStep(1000, 0, 0, 1)}, slo, false); got != 0 {
		t.Errorf("a step with a failure: %d", got)
	}
	if got := scaleStep(1, 3, 5, 0); got.slowestKind(false) != 3 || got.slowestKind(true) != 5 {
		t.Errorf("slowest read %v, slowest write %v", got.slowestKind(false), got.slowestKind(true))
	}
}

func TestWriteScaleSection(t *testing.T) {
	cfg := &capacityConfig{minShare: 0.95, stopP99: time.Second, stopErrors: 0.01, slos: []time.Duration{100 * time.Millisecond}, maxInFlight: 10}
	good := scaleStep(1000, 10*time.Millisecond, 50*time.Millisecond, 0)
	good.cpu = map[string]cpuStat{"api": {mean: 90, readings: 1}, "gateway": {mean: 25, readings: 1}}
	bad := scaleStep(2000, 3*time.Second, time.Second, 0)
	bad.overload = "p99 太慢"
	var out strings.Builder
	writeScaleSection(&out, cfg, "三个实例", 3, []mixStep{good, bad})
	for _, want := range []string{
		"### 三个实例",
		"- p99 ≤ 100 毫秒：只看读请求 1000，算上写请求 1000",
		"- 第一个撑不住的一级：每秒 2000 个（p99 太慢）",
		"| 1000 | 1000 | ", " | 2.70 | 0.25 | ", // three instances with 0.9 CPUs each
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
}

func TestCompareWaysTakesTurns(t *testing.T) {
	var mu sync.Mutex
	var order []string
	server := func(name string, status int) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if !strings.HasPrefix(r.URL.Path, "/videos/") {
				t.Errorf("%s %s", r.Method, r.URL.Path)
			}
			if len(order) == 0 || order[len(order)-1] != name {
				order = append(order, name)
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := server("a", http.StatusOK), server("b", http.StatusTeapot)
	cfg := &capacityConfig{meter: meter{}, step: 100 * time.Millisecond, warmup: 20 * time.Millisecond, maxInFlight: 50}
	results := compareWays(context.Background(), cfg, http.DefaultClient, [][2]string{{"直接", a.URL}, {"网关", b.URL}}, []int{100, 200}, 2,
		newPopularity([]uint64{1, 2, 3}, 1.1, 1), io.Discard)
	if len(results) != 4 {
		t.Fatalf("%d results", len(results))
	}
	for i, want := range []struct {
		rate, count, failed int
		way                 string
	}{{100, 20, 0, "直接"}, {100, 20, 20, "网关"}, {200, 40, 0, "直接"}, {200, 40, 40, "网关"}} {
		s := summarize(results[i].samples)
		if r := results[i]; r.rate != want.rate || r.way != want.way || s.count != want.count || s.errors != want.failed || len(r.windows) != 2 {
			t.Errorf("result %d: %d/s %s, %d requests, %d failed, %d windows; want %+v", i, r.rate, r.way, s.count, s.errors, len(r.windows), want)
		}
	}
	// Within a rate the second round starts with the other way: a b, b a.
	if got := strings.Join(order, ""); got != "ababa" {
		t.Errorf("the ways took turns as %s", got)
	}
}

func TestCPUInWindows(t *testing.T) {
	reading := func(second int64, percent float64) cpuSample {
		return cpuSample{at: time.Unix(second, 0), service: "gateway", percent: percent}
	}
	window := func(from, to int64) [2]time.Time { return [2]time.Time{time.Unix(from, 0), time.Unix(to, 0)} }
	samples := []cpuSample{reading(8, 1000), reading(10, 10), reading(14, 1000), reading(20, 30), reading(30, 1000)}
	got := cpuInWindows(samples, [][2]time.Time{window(10, 14), window(20, 24)})["gateway"]
	if got.mean != 20 || got.readings != 2 {
		t.Errorf("%+v, want the mean of the two readings inside the windows", got)
	}
}
