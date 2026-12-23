package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// streamServer answers /notifications/stream like the API: ": connected", then an event for every
// value sent on events, and it ends the stream when end is closed.
func streamServer(t *testing.T, events <-chan struct{}, end <-chan struct{}) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, ": connected\n\n")
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-end:
				return
			case <-events:
				io.WriteString(w, "event: notification\ndata: {}\n\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamCountsEventsAndNoticesTheEnd(t *testing.T) {
	events, end := make(chan struct{}), make(chan struct{})
	server := streamServer(t, events, end)
	api := newAPIClient(server.URL + "/")
	start := time.Now()
	s, status, err := api.openStream("good")
	if err != nil || status != http.StatusOK || s == nil {
		t.Fatalf("openStream = %v, %d, %v", s, status, err)
	}
	events <- struct{}{}
	events <- struct{}{}
	eventually(t, "two events", func() bool { return s.eventsBetween(start, time.Now().Add(time.Hour)) == 2 })
	if first := s.firstEventAfter(start); first.IsZero() {
		t.Error("no first event")
	}
	if at, _ := s.ended(); !at.IsZero() {
		t.Fatal("ended while open")
	}
	close(end)
	eventually(t, "the end", func() bool { at, _ := s.ended(); return !at.IsZero() })
	if _, by := s.ended(); by != "连接断开" {
		t.Errorf("ended by %q", by)
	}
	s.close()
}

func TestStreamClosedByUsIsNotAnEnd(t *testing.T) {
	server := streamServer(t, nil, nil)
	s, _, err := newAPIClient(server.URL).openStream("good")
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	if at, by := s.ended(); !at.IsZero() {
		t.Errorf("our own close counted as the server's end: %v", by)
	}
}

func TestOpenStreamReturnsOtherStatuses(t *testing.T) {
	server := streamServer(t, nil, nil)
	s, status, err := newAPIClient(server.URL).openStream("bad")
	if s != nil || status != http.StatusUnauthorized || err != nil {
		t.Errorf("openStream = %v, %d, %v", s, status, err)
	}
}

func TestOpenStreamNeedsConnected(t *testing.T) {
	saved := connectTimeout
	connectTimeout = 100 * time.Millisecond
	t.Cleanup(func() { connectTimeout = saved })
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(silent.Close)
	if s, _, err := newAPIClient(silent.URL).openStream("good"); s != nil || err == nil {
		t.Errorf("silent stream: %v, %v", s, err)
	}
	ended := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, ": ping\n\n")
	}))
	t.Cleanup(ended.Close)
	if s, _, err := newAPIClient(ended.URL).openStream("good"); s != nil || err == nil {
		t.Errorf("stream ended early: %v, %v", s, err)
	}
}

func TestDoSendsJSONAndDecodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Authorization") != "Bearer t" || r.Header.Get("X-Request-Id") != "abc" || string(body) != `{"username":"u"}` {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":42}`)
	}))
	t.Cleanup(server.Close)
	var out struct {
		ID uint64 `json:"id"`
	}
	status, err := newAPIClient(server.URL).do(context.Background(), call{method: http.MethodPost, path: "/users", token: "t",
		body: map[string]string{"username": "u"}, out: &out, header: http.Header{"X-Request-Id": {"abc"}}})
	if err != nil || status != http.StatusCreated || out.ID != 42 {
		t.Errorf("do = %d, %v, id %d", status, err, out.ID)
	}
}

func TestDoSendsAndReadsRawBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "" {
			http.Error(w, "a type nobody gave", http.StatusBadRequest)
			return
		}
		io.Copy(w, r.Body)
	}))
	t.Cleanup(server.Close)
	var out []byte
	status, err := newAPIClient(server.URL).do(context.Background(), call{method: http.MethodPut, path: "/", body: []byte("\x00 not \"JSON\""), out: &out})
	if err != nil || status != http.StatusOK || string(out) != "\x00 not \"JSON\"" {
		t.Errorf("do = %d, %v, %q", status, err, out)
	}
}

func TestDoReportsTimeoutsAndRefusals(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	_, err := newAPIClient(slow.URL).get(context.Background(), "/", "", 50*time.Millisecond)
	if got := outcomeOf(0, err); got != "超时" {
		t.Errorf("slow server: %q (%v)", got, err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	_, err = newAPIClient("http://"+address).get(context.Background(), "/", "", time.Second)
	if got := outcomeOf(0, err); got != "连接被拒" {
		t.Errorf("closed port: %q (%v)", got, err)
	}
	if got := outcomeOf(204, nil); got != "204" {
		t.Errorf("outcomeOf(204) = %q", got)
	}
}

func TestErrorKind(t *testing.T) {
	cases := map[error]string{
		context.DeadlineExceeded:                     "超时",
		fmt.Errorf("like: %w", errNoPairs):           "没有可点赞的视频",
		errors.New("read: connection reset by peer"): "连接断开",
		io.ErrUnexpectedEOF:                          "连接断开",
		errors.New("wsarecv: forcibly closed"):       "连接断开",
		errors.New("dial tcp: connect: refused"):     "连接被拒",
		errors.New("tls: something nobody expected"): "其他错误",
	}
	for err, want := range cases {
		if got := errorKind(err); got != want {
			t.Errorf("errorKind(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestProberRecordsEveryRequest(t *testing.T) {
	p := newProber(100)
	var sent atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	p.every(ctx, kindGuestFeed, 5*time.Millisecond, func() (int, error) {
		sent.Add(1)
		return http.StatusOK, nil
	})
	eventually(t, "a few requests", func() bool { return sent.Load() >= 3 })
	cancel()
	if got := p.once(kindLogin, func() (int, error) { return http.StatusServiceUnavailable, nil }); got != "503" {
		t.Errorf("once = %q", got)
	}
	samples := p.wait()
	if int64(len(samples)) != sent.Load()+1 {
		t.Errorf("%d samples for %d requests and one more", len(samples), sent.Load())
	}
	for _, s := range samples {
		if s.start.IsZero() || s.latency < 0 {
			t.Errorf("sample %+v", s)
		}
	}
}

func TestProberDropsWhenFull(t *testing.T) {
	p := newProber(1)
	release := make(chan struct{})
	p.fire(kindDetail, func() (int, error) { <-release; return http.StatusOK, nil })
	p.fire(kindDetail, func() (int, error) { return http.StatusOK, nil })
	close(release)
	if samples := p.wait(); len(samples) != 1 || p.dropped.Load() != 1 {
		t.Errorf("%d samples, %d dropped", len(samples), p.dropped.Load())
	}
}

func TestWaitForAndSampler(t *testing.T) {
	calls := 0
	if _, err := waitFor(context.Background(), time.Second, time.Millisecond, func(context.Context) bool { calls++; return calls == 3 }); err != nil || calls != 3 {
		t.Errorf("waitFor: %v after %d calls", err, calls)
	}
	if _, err := waitFor(context.Background(), 20*time.Millisecond, 5*time.Millisecond, func(context.Context) bool { return false }); err == nil {
		t.Error("waitFor never gave up")
	}
	var n atomic.Int64
	s := startSampler(time.Millisecond, func(context.Context) (int, error) {
		if n.Add(1)%2 == 0 {
			return 0, errors.New("every other read fails")
		}
		return int(n.Load()), nil
	})
	eventually(t, "readings", func() bool { return n.Load() >= 6 })
	points := s.finish()
	if len(points) < 3 {
		t.Fatalf("%d points", len(points))
	}
	for _, p := range points {
		if p.value%2 == 0 {
			t.Errorf("kept a failed read: %+v", p)
		}
	}
}
