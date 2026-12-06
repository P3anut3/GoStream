package main

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPercentileIsTheNearestRank(t *testing.T) {
	sorted := make([]time.Duration, 100)
	for i := range sorted {
		sorted[i] = time.Duration(i+1) * time.Millisecond
	}
	for _, tc := range []struct {
		q    float64
		want time.Duration
	}{
		{0.001, time.Millisecond}, {0.5, 50 * time.Millisecond}, {0.9, 90 * time.Millisecond},
		{0.99, 99 * time.Millisecond}, {1, 100 * time.Millisecond},
	} {
		if got := percentile(sorted, tc.q); got != tc.want {
			t.Fatalf("p%v of 1..100 ms: want %v, got %v", tc.q*100, tc.want, got)
		}
	}
	// Three samples: the median is the second, p99 the third; nothing is interpolated.
	if three := []time.Duration{1, 2, 3}; percentile(three, 0.5) != 2 || percentile(three, 0.99) != 3 {
		t.Fatal("the nearest rank of three samples is wrong")
	}
	if percentile([]time.Duration{7}, 0.99) != 7 || percentile(nil, 0.5) != 0 {
		t.Fatal("one sample is every percentile, none is 0")
	}
}

func TestSummarizeLeavesFailuresOutOfTheLatencies(t *testing.T) {
	samples := []sample{
		{latency: 10 * time.Millisecond, lag: time.Millisecond},
		{latency: 30 * time.Millisecond},
		{latency: time.Microsecond, lag: 5 * time.Millisecond, err: errors.New("connection refused")},
		{latency: 20 * time.Millisecond},
	}
	s := summarize(samples)
	if s.count != 4 || s.errors != 1 {
		t.Fatalf("4 requests, 1 failed: got %+v", s)
	}
	// The fast refusal must not pull the latencies down: they are 10, 20 and 30 ms.
	if s.p50 != 20*time.Millisecond || s.p99 != 30*time.Millisecond || s.max != 30*time.Millisecond {
		t.Fatalf("latencies of the successful requests only: got %+v", s)
	}
	if s.maxLag != 5*time.Millisecond {
		t.Fatalf("how late a request was sent counts for every request: got %v", s.maxLag)
	}
	if !maps.Equal(s.errorKinds, map[string]int{"connection refused": 1}) {
		t.Fatalf("the failure is counted by kind: got %v", s.errorKinds)
	}
	if !reflect.DeepEqual(summarize(nil), summary{}) {
		t.Fatal("no samples, empty summary")
	}
}

func TestErrorKindsLeaveOutWhatDiffersPerRequest(t *testing.T) {
	reset := func(port int) error {
		return &url.Error{Op: "Get", URL: "http://api:8080/feed?limit=10",
			Err: fmt.Errorf("read tcp 172.18.0.6:%d->172.18.0.5:8080: read: connection reset by peer", port)}
	}
	samples := []sample{
		{err: fmt.Errorf("status %d", 500)},
		{err: errors.New("status 500")},
		{err: reset(41234)},
		{err: reset(50000)},
		{err: errors.New(strings.Repeat("错", 150))},
		{latency: time.Millisecond},
	}
	want := map[string]int{
		"status 500": 2,
		// Without the URL and the client's port, two connections that were reset are one kind.
		"read tcp 172.18.0.6:*->172.18.0.5:8080: read: connection reset by peer": 2,
		// A long message is cut after 100 characters, not in the middle of one.
		strings.Repeat("错", 100): 1,
	}
	if got := summarize(samples).errorKinds; !maps.Equal(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}
