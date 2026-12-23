package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gostream/internal/gateway"
)

func TestGatewayViews(t *testing.T) {
	one := gateway.Server{Address: "10.0.0.2:8080", Status: "UP"}
	two := gateway.Server{Address: "10.0.0.3:8080", Status: "UP"}
	gone := gateway.Server{Address: "10.0.0.2:8080", Status: "DOWN"}
	w := &gatewayWatch{views: []gatewayView{
		{at: at(0), servers: []gateway.Server{one, two}},
		{at: at(1), servers: []gateway.Server{gone, two}},
		{at: at(2), servers: []gateway.Server{two}}, // its address has left Docker's DNS
		{at: at(3), servers: []gateway.Server{one, two}},
	}}
	for name, c := range map[string]struct {
		from time.Time
		ok   func([]gateway.Server) bool
		want time.Time
	}{
		"both from the start":         {at(0), up(2), at(0)},
		"both again":                  {at(0.5), up(2), at(3)},
		"the first one out":           {at(0), serving("10.0.0.2", false), at(1)},
		"the first one still out":     {at(1.5), serving("10.0.0.2", false), at(2)},
		"the first one back":          {at(1), serving("10.0.0.2", true), at(3)},
		"the second one is never out": {at(0), serving("10.0.0.3", false), time.Time{}},
		"three never":                 {at(0), up(3), time.Time{}},
	} {
		if got := w.first(c.from, c.ok); !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestStreamSummary(t *testing.T) {
	open, lost, longest := streamSummary([]*keeper{
		{open: true},
		{open: true, lost: []time.Time{at(1), at(5)}, gaps: []time.Duration{time.Second, 3 * time.Second}},
		{open: false, lost: []time.Time{at(2)}},
	})
	if open != 2 || lost != 3 || longest != 3*time.Second {
		t.Fatalf("%d open, %d lost, longest %v", open, lost, longest)
	}
}

func TestStreamsLost(t *testing.T) {
	keepers := []*keeper{{lost: []time.Time{at(1), at(5)}}, {}, {lost: []time.Time{at(8)}}, {lost: []time.Time{at(4)}}}
	if got := streamsLost(keepers, at(4), at(8)); got != 2 {
		t.Fatalf("%d streams lost from second 4 to second 8, want 2: the one at 8 is too late", got)
	}
}

func TestKeepStreamReconnects(t *testing.T) {
	var mu sync.Mutex
	var connections int
	end := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		connections++
		n := connections
		mu.Unlock()
		if n == 2 { // while the instance is being replaced
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		w.(http.Flusher).Flush()
		if n == 1 {
			<-end
			return
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	e := &drillEnv{api: newAPIClient(server.URL)}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var wg sync.WaitGroup
	k := e.keepStream(ctx, &wg, &account{token: "t"})
	isOpen := func(want int) bool {
		open, lost, _ := streamSummary([]*keeper{k})
		return open == 1 && lost == want
	}
	eventually(t, "the first stream", func() bool { return isOpen(0) })
	close(end)
	eventually(t, "another stream after the first one ended and one refusal", func() bool { return isOpen(1) })
	stop()
	wg.Wait()
	open, lost, longest := streamSummary([]*keeper{k})
	if open != 1 || lost != 1 || longest < 2*reconnectDelay || longest > streamGap {
		t.Fatalf("%d open, %d lost, longest %v; the drill's own end is not a loss", open, lost, longest)
	}
}

func TestSummarizeReads(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	got := summarizeReads([]sample{
		{kind: kindGuestFeed, start: at(1), latency: ms(3), outcome: "200"},
		{kind: kindDetail, start: at(1), latency: ms(12000), outcome: "200"},
		{kind: kindMe, start: at(2), latency: ms(501), outcome: "504"},
		{kind: kindUserFeed, start: at(2), latency: ms(500), outcome: "连接断开"},
		{kind: kindMe, start: at(9), latency: ms(20000), outcome: "超时"},   // later
		{kind: kindLike, start: at(1), latency: ms(20000), outcome: "超时"}, // not a read
	}, at(0), at(5))
	want := readSummary{total: 4, failed: map[string]int{kindMe + " 504": 1, kindUserFeed + " 连接断开": 1}, slow: 2, slowest: 12 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
}

func TestSummarizeWrites(t *testing.T) {
	samples := []sample{
		{kind: kindLike, start: at(1), outcome: "204"},
		{kind: kindLike, start: at(10), outcome: "503"},
		{kind: kindComment, start: at(1), outcome: "201"},
		{kind: kindComment, start: at(9.5), outcome: "502"},                                   // sent just before the fault
		{kind: kindComment, start: at(10).Add(noticeTime), outcome: "504"},                    // the last that may go to it
		{kind: kindComment, start: at(10).Add(noticeTime + time.Millisecond), outcome: "504"}, // the gateway knew
		{kind: kindComment, start: at(8.9), outcome: "502"},                                   // before anything happened
		{kind: kindComment, start: at(40), outcome: "502"},                                    // after the drill
		{kind: kindGuestFeed, start: at(10), outcome: "502"},                                  // not a write
	}
	got := summarizeWrites(samples, at(0), at(30), at(10))
	want := writeSummary{failed: map[string]int{kindLike + " 503": 1, kindComment + " 502": 2, kindComment + " 504": 2}, likes: 1, comments: 4, elsewhere: 2, accepted: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
}

func TestReplaced(t *testing.T) {
	a, b, c, d := instance{id: "a"}, instance{id: "b"}, instance{id: "c"}, instance{id: "d"}
	for name, c := range map[string]struct {
		before, after []instance
		want          bool
	}{
		"both":         {[]instance{a, b}, []instance{c, d}, true},
		"only one":     {[]instance{a, b}, []instance{b, c}, false},
		"none":         {[]instance{a, b}, []instance{a, b}, false},
		"one is short": {[]instance{a, b}, []instance{c}, false},
		"one too many": {[]instance{a}, []instance{c, d}, false},
	} {
		if got := replaced(c.before, c.after); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestInstanceStates(t *testing.T) {
	before := []instance{{name: "x-api-1", image: "sha256:0123456789abcdef"}}
	after := []instance{{name: "x-api-2", image: "sha256:fedcba"}}
	if got := outcomeState(nil, before, after); got != "x-api-1（0123456789ab） → x-api-2（fedcba）" {
		t.Errorf("outcomeState = %q", got)
	}
	if got := outcomeState(errors.New("exit status 1"), before, before); !strings.HasPrefix(got, "exit status 1；x-api-1") {
		t.Errorf("outcomeState with an error = %q", got)
	}
	if got := delay(at(1.4), at(1)); got != "0.4 秒后" {
		t.Errorf("delay = %q", got)
	}
	if got := delay(time.Time{}, at(1)); got != "没有等到" {
		t.Errorf("delay of what did not happen = %q", got)
	}
	if got := errorSuffix(nil) + errorSuffix(errors.New("no answer")); got != "（no answer）" {
		t.Errorf("errorSuffix = %q", got)
	}
}

func TestGatewayGroups(t *testing.T) {
	line := func(second float64, rest string) string { return at(second).Format(time.RFC3339Nano) + " " + rest }
	const cut = `{"msg":"gateway","method":"GET","path":"/videos/17","status":200,"retries":1,"termination":"--"}`
	lines := []string{
		line(1, cut),
		line(2, strings.Replace(cut, "/17", "/18", 1)),
		line(2, `{"msg":"gateway","method":"POST","path":"/videos/9/comments","status":502,"retries":0,"termination":"SH"}`),
		line(2, `{"msg":"gateway","method":"GET","path":"/media/videos/0123456789abcdef0123456789abcdef.mp4","status":503,"retries":0,"termination":"SC"}`),
		line(3, `{"msg":"gateway","method":"GET","path":"/media/videos/9999456789abcdef0123456789abcdef.mp4","status":503,"retries":0,"termination":"SC"}`),
		line(2, `{"msg":"gateway","method":"GET","path":"/assets/12ab.js","status":503,"retries":0,"termination":"SC"}`),
		line(2, "Server api/api1 is DOWN"), // not about a request
		line(2, `{"broken`),
		line(9, cut), // after the drill
		"no time at all",
	}
	got := gatewayGroups(lines, 0, at(0), at(5))
	want := []logGroup{{text: "GET /media/videos/:id.mp4 → 503，SC", count: 2}, {text: "GET /videos/:id → 200，重试过，--", count: 2},
		{text: "GET /assets/12ab.js → 503，SC", count: 1}, {text: "POST /videos/:id/comments → 502，SH", count: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if got := gatewayGroups(lines, 5*time.Second, at(3), at(5)); len(got) != 1 || got[0].count != 1 {
		t.Errorf("with a clock that is 5 seconds ahead: %+v", got)
	}
}

// On a connection that was used before, net/http repeats a GET by itself; the instance drills must see the failure.
func TestFreshConnectionsShowACutRequest(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n%2 == 0 {
			connection, _, _ := w.(http.Hijacker).Hijack()
			connection.Close()
		}
	}))
	defer server.Close()
	shared := newAPIClient(server.URL)
	ctx := t.Context()
	if status, err := shared.get(ctx, "/1", "", 0); err != nil || status != 200 {
		t.Fatalf("first request: %d, %v", status, err)
	}
	if status, err := shared.get(ctx, "/2", "", 0); err != nil || status != 200 || requests != 3 {
		t.Fatalf("the shared client repeats a cut GET: %d, %v after %d requests", status, err, requests)
	}
	fresh := shared.freshConnections(time.Second)
	if _, err := fresh.get(ctx, "/4", "", 0); err == nil || outcomeOf(0, err) != "连接断开" {
		t.Fatalf("a client with fresh connections must report the cut: %v", err)
	}
	if status, err := fresh.get(ctx, "/5", "", 0); err != nil || status != 200 || requests != 5 {
		t.Fatalf("and go on: %d, %v after %d requests", status, err, requests)
	}
	if fresh.timeout != time.Second || shared.timeout != requestTimeout {
		t.Fatalf("timeouts: %v and %v", fresh.timeout, shared.timeout)
	}
}
