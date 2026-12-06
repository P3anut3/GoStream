package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenLoopSendsOnSchedule(t *testing.T) {
	var mu sync.Mutex
	var sent []time.Time
	send := func(context.Context) error {
		mu.Lock()
		sent = append(sent, time.Now())
		mu.Unlock()
		return nil
	}
	begin := time.Now()
	samples := openLoop(context.Background(), send, 200, 250*time.Millisecond, 100)
	if len(samples) != 50 {
		t.Fatalf("200 per second for 250 ms is 50 requests, got %d", len(samples))
	}
	slices.SortFunc(sent, time.Time.Compare)
	if span := sent[len(sent)-1].Sub(sent[0]); span < 220*time.Millisecond || time.Since(begin) < 240*time.Millisecond {
		t.Fatalf("the requests must be spread over the duration, not sent at once: %v", span)
	}
	for _, s := range samples {
		if s.err != nil || s.lag > 100*time.Millisecond {
			t.Fatalf("an instant server and a sender that keeps up: %+v", s)
		}
	}
}

// One request at a time, due every 10 ms, each taking 30 ms: the requests fall behind. Measured from
// the moment each was due, the last waited about 400 ms; measured from sending, all would look like
// 30 ms, which is what hides a stalled server (coordinated omission).
func TestOpenLoopCountsTheWaitInTheLatency(t *testing.T) {
	send := func(context.Context) error {
		time.Sleep(30 * time.Millisecond)
		return nil
	}
	s := summarize(openLoop(context.Background(), send, 100, 200*time.Millisecond, 1))
	if s.count != 20 || s.max < 300*time.Millisecond || s.p50 < 100*time.Millisecond {
		t.Fatalf("the waiting must count in the latency: %+v", s)
	}
	if s.maxLag < 250*time.Millisecond {
		t.Fatalf("the report must show the sender fell behind: lag %v", s.maxLag)
	}
}

func TestClosedLoopKeepsEveryWorkerBusy(t *testing.T) {
	var inFlight, peak atomic.Int64
	send := func(context.Context) error {
		n := inFlight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		inFlight.Add(-1)
		return nil
	}
	samples, elapsed := closedLoop(context.Background(), send, 4, 100*time.Millisecond)
	if peak.Load() != 4 {
		t.Fatalf("4 workers must have 4 requests open at once, peak %d", peak.Load())
	}
	if len(samples) < 20 || len(samples) > 100 || elapsed < 100*time.Millisecond {
		t.Fatalf("4 workers sending back to back for 100 ms: %d requests in %v", len(samples), elapsed)
	}
}

func TestSequentialRunsBeforeAheadOfEveryRequest(t *testing.T) {
	var events []string
	before := func(context.Context) error { events = append(events, "before"); return nil }
	send := func(context.Context) error { events = append(events, "send"); return nil }
	samples, err := sequential(context.Background(), send, 3, before)
	if err != nil || len(samples) != 3 || !slices.Equal(events, []string{"before", "send", "before", "send", "before", "send"}) {
		t.Fatalf("before, then the request, three times: %v %v", events, err)
	}
	if _, err := sequential(context.Background(), send, 3, func(context.Context) error { return errors.New("redis down") }); err == nil {
		t.Fatal("when the timeline cannot be deleted the scenario must stop")
	}
}

// Every request of a burst waits until all of them have arrived: they only finish if they were sent
// together.
func TestBurstReleasesEveryRequestTogether(t *testing.T) {
	const size = 10
	var arrived atomic.Int64
	all := make(chan struct{})
	send := func(context.Context) error {
		if arrived.Add(1) == size {
			close(all)
		}
		select {
		case <-all:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("the requests were not sent together")
		}
	}
	deleted := false
	samples, err := burst(context.Background(), send, size, func(context.Context) error { deleted = true; return nil })
	if err != nil || !deleted || len(samples) != size {
		t.Fatalf("delete first, then %d requests: %v %v %d", size, err, deleted, len(samples))
	}
	if s := summarize(samples); s.errors != 0 {
		t.Fatalf("all requests of a burst must be in flight together: %+v", s)
	}
	if _, err := burst(context.Background(), send, size, func(context.Context) error { return errors.New("redis down") }); err == nil {
		t.Fatal("when the timeline cannot be deleted the burst must not run")
	}
}

func TestGetterChecksTheStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"videos":[]}`))
	}))
	defer server.Close()
	if err := getter(server.Client(), server.URL+"/feed")(context.Background()); err != nil {
		t.Fatalf("200 is a success: %v", err)
	}
	if err := getter(server.Client(), server.URL+"/fail")(context.Background()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("a 500 is a failure: %v", err)
	}
}
