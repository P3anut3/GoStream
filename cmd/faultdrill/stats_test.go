package main

import (
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func at(seconds float64) time.Time {
	return t0.Add(time.Duration(seconds * float64(time.Second)))
}

func TestPhaseOf(t *testing.T) {
	phases := []phase{{"故障前", at(0)}, {"故障中", at(10)}, {"恢复后", at(40)}}
	cases := []struct {
		t    time.Time
		want int
	}{
		{at(-1), -1}, {at(0), 0}, {at(9.9), 0}, {at(10), 1}, {at(39.9), 1}, {at(40), 2}, {at(1000), 2},
	}
	for _, c := range cases {
		if got := phaseOf(phases, c.t); got != c.want {
			t.Errorf("phaseOf(%v) = %d, want %d", c.t.Sub(t0), got, c.want)
		}
	}
}

func TestSummarizeSortsByKindAndPhase(t *testing.T) {
	phases := []phase{{"故障前", at(0)}, {"故障中", at(10)}}
	samples := []sample{
		{kind: kindGuestFeed, start: at(1), latency: 3 * time.Millisecond, outcome: "200"},
		{kind: kindGuestFeed, start: at(2), latency: 1 * time.Millisecond, outcome: "200"},
		{kind: kindGuestFeed, start: at(11), latency: 5 * time.Millisecond, outcome: "200"},
		{kind: kindLogin, start: at(12), latency: 9 * time.Millisecond, outcome: "503"},
		{kind: kindLogin, start: at(-5), latency: time.Second, outcome: "200"}, // before the first phase: left out
	}
	cells := summarize(samples, phases)
	guest := cells[kindGuestFeed]
	if len(guest) != 2 || guest[0].count() != 2 || guest[1].count() != 1 {
		t.Fatalf("guest cells = %+v", guest)
	}
	if want := []time.Duration{time.Millisecond, 3 * time.Millisecond}; !reflect.DeepEqual(guest[0].latencies, want) {
		t.Errorf("latencies not sorted: %v", guest[0].latencies)
	}
	login := cells[kindLogin]
	if login[0] != nil || login[1].outcomes["503"] != 1 || login[1].count() != 1 {
		t.Errorf("login cells = %+v %+v", login[0], login[1])
	}
}

func TestBetweenAndOutcomes(t *testing.T) {
	samples := []sample{
		{kind: kindLike, start: at(1), outcome: "204"},
		{kind: kindLike, start: at(5), outcome: "204"},
		{kind: kindLike, start: at(6), outcome: "超时"},
		{kind: kindMe, start: at(5), outcome: "200"},
		{kind: kindLike, start: at(10), outcome: "204"}, // at the end: left out
	}
	kept := between(samples, kindLike, at(5), at(10))
	if len(kept) != 2 {
		t.Fatalf("between kept %d samples, want 2", len(kept))
	}
	if got := outcomes(kept); !reflect.DeepEqual(got, map[string]int{"204": 1, "超时": 1}) {
		t.Errorf("outcomes = %v", got)
	}
}

func TestPercentileIsNearestRank(t *testing.T) {
	var sorted []time.Duration
	for i := 1; i <= 100; i++ {
		sorted = append(sorted, time.Duration(i)*time.Millisecond)
	}
	cases := map[float64]time.Duration{0.5: 50 * time.Millisecond, 0.99: 99 * time.Millisecond, 1: 100 * time.Millisecond, 0: time.Millisecond}
	for p, want := range cases {
		if got := percentile(sorted, p); got != want {
			t.Errorf("percentile(%v) = %v, want %v", p, got, want)
		}
	}
	if got := percentile([]time.Duration{7 * time.Millisecond}, 0.99); got != 7*time.Millisecond {
		t.Errorf("one sample: %v", got)
	}
	if got := percentile(nil, 0.5); got != 0 {
		t.Errorf("no samples: %v", got)
	}
}

func TestFormatOutcomesPutsStatusCodesFirst(t *testing.T) {
	got := formatOutcomes(map[string]int{"超时": 2, "503": 3, "200": 95, "连接断开": 1})
	if want := "200×95、503×3、超时×2、连接断开×1"; got != want {
		t.Errorf("formatOutcomes = %q, want %q", got, want)
	}
	if got := formatOutcomes(nil); got != "没有请求" {
		t.Errorf("empty = %q", got)
	}
}

func TestFormatLatencyAndSeconds(t *testing.T) {
	latencies := map[time.Duration]string{
		800 * time.Microsecond: "0.8 ms", 9940 * time.Microsecond: "9.9 ms", 12 * time.Millisecond: "12 ms",
		999 * time.Millisecond: "999 ms", 1234 * time.Millisecond: "1.23 s",
	}
	for d, want := range latencies {
		if got := formatLatency(d); got != want {
			t.Errorf("formatLatency(%v) = %q, want %q", d, got, want)
		}
	}
	seconds := map[time.Duration]string{400 * time.Millisecond: "0.4 秒", 9 * time.Second: "9.0 秒", 30 * time.Second: "30 秒", 2 * time.Minute: "120 秒"}
	for d, want := range seconds {
		if got := formatSeconds(d); got != want {
			t.Errorf("formatSeconds(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestPeak(t *testing.T) {
	if _, ok := peak(nil); ok {
		t.Error("peak of nothing is ok")
	}
	p, ok := peak([]point{{at(0), 3}, {at(1), 9}, {at(2), 9}, {at(3), 1}})
	if !ok || p.value != 9 || !p.at.Equal(at(1)) {
		t.Errorf("peak = %+v, %v", p, ok)
	}
}
