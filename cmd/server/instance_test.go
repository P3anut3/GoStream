package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"gostream/internal/config"
	"gostream/internal/health"
	"gostream/internal/notification"
	"gostream/internal/video"
)

// silenceLogs keeps the expected log lines of a test out of its output.
func silenceLogs(t *testing.T) {
	t.Helper()
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
}

// stoppingServer is a running server that can be told to stop, as SIGTERM does.
type stoppingServer struct {
	gate    *health.Gate
	base    string
	started chan struct{} // one value for each GET /slow that has started
	finish  chan struct{} // closing it lets every GET /slow answer
	stopped chan struct{} // closed when drain has returned
	stop    func()
}

func startStoppingServer(t *testing.T, cfg config.HTTPConfig) *stoppingServer {
	t.Helper()
	s := &stoppingServer{gate: &health.Gate{}, started: make(chan struct{}, 10), finish: make(chan struct{}), stopped: make(chan struct{})}
	router := newRouter(nil, []byte("drain-test-secret-at-least-32-bytes-long"), newTestFeedCursor(t), newTestStorage(t), nil, false, &instance{}, nil, nil)
	mux := http.NewServeMux()
	mux.Handle("/", router)
	mux.HandleFunc("/quick", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "quick") })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		s.started <- struct{}{}
		select {
		case <-s.finish:
			io.WriteString(w, "finished")
		case <-r.Context().Done():
		}
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(listener.Addr().String(), mux, nil)
	s.base = "http://" + listener.Addr().String()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the server must stop with ErrServerClosed, got %v", err)
		}
	})
	s.stop = func() {
		go func() {
			defer close(s.stopped)
			drain(server, s.gate, cfg)
		}()
	}
	return s
}

// ask makes one request on a new connection, as a client that arrives just now does.
func (s *stoppingServer) ask(path string) (string, error) {
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	response, err := client.Get(s.base + path)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

// TestDrainKeepsRequestsWhole is what makes a release invisible: requests that arrive before the gateway has
// noticed are still answered, the port closes only afterwards, and a request that is being handled is finished.
func TestDrainKeepsRequestsWhole(t *testing.T) {
	silenceLogs(t)
	const delay = 700 * time.Millisecond
	s := startStoppingServer(t, config.HTTPConfig{DrainDelay: delay, ShutdownTimeout: 10 * time.Second})
	type answer struct {
		body string
		err  error
	}
	slow := make(chan answer, 1)
	go func() {
		body, err := s.ask("/slow")
		slow <- answer{body, err}
	}()
	<-s.started
	began := time.Now()
	s.stop()
	served := 0
	for {
		body, err := s.ask("/quick")
		if err != nil {
			break
		}
		if body != "quick" {
			t.Fatalf("a request before the port closed: %q", body)
		}
		served++
	}
	if took := time.Since(began); took < delay || took > delay+3*time.Second {
		t.Fatalf("the port must stay open for %v so that the gateway can notice, it closed after %v", delay, took)
	}
	if served < 3 {
		t.Fatalf("only %d requests were answered while waiting for the gateway", served)
	}
	select {
	case <-s.stopped:
		t.Fatal("the process must not end while a request is being handled")
	case got := <-slow:
		t.Fatalf("the request in progress was cut off: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	close(s.finish)
	if got := <-slow; got.err != nil || got.body != "finished" {
		t.Fatalf("the request in progress must be finished: %+v", got)
	}
	select {
	case <-s.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("with nothing left to do the process must end")
	}
}

// TestDrainTellsTheGatewayFirst: /readyz says no from the first moment, while everything else still works.
func TestDrainTellsTheGatewayFirst(t *testing.T) {
	silenceLogs(t)
	self := &instance{}
	router := newRouter(nil, []byte("drain-test-secret-at-least-32-bytes-long"), newTestFeedCursor(t), newTestStorage(t), nil, false, self, nil, nil)
	requestProbe(t, router, "/readyz", http.StatusOK, "ok")
	server := newServer("127.0.0.1:0", router, nil)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		drain(server, &self.gate, config.HTTPConfig{DrainDelay: 500 * time.Millisecond, ShutdownTimeout: time.Second})
	}()
	time.Sleep(100 * time.Millisecond)
	requestProbe(t, router, "/readyz", http.StatusServiceUnavailable, "draining")
	requestProbe(t, router, "/healthz", http.StatusOK, "ok") // the process is fine, nobody should kill it
	select {
	case <-stopped:
		t.Fatal("drain must wait for the gateway")
	default:
	}
	<-stopped
}

// TestDrainGivesUpInTheEnd: a request that never ends must not keep the process alive for ever, and without
// a gateway there is no wait before the port closes.
func TestDrainGivesUpInTheEnd(t *testing.T) {
	silenceLogs(t)
	s := startStoppingServer(t, config.HTTPConfig{ShutdownTimeout: 500 * time.Millisecond})
	failed := make(chan error, 1)
	go func() {
		_, err := s.ask("/slow")
		failed <- err
	}()
	<-s.started
	began := time.Now()
	s.stop()
	waitFor(t, "the port closes at once", func() bool { _, err := s.ask("/quick"); return err != nil })
	if took := time.Since(began); took > 400*time.Millisecond {
		t.Fatalf("without a gateway nothing waits, the port closed after %v", took)
	}
	select {
	case <-s.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the shutdown timeout must end the wait")
	}
	if took := time.Since(began); took < 500*time.Millisecond || took > 3*time.Second {
		t.Fatalf("the request gets the shutdown timeout, not %v", took)
	}
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("the request that never ends must be cut off")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection must be closed")
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// TestInstancesHearEachOther wires two instances to one Redis as main does: each listens for notifications
// and for changed videos, and a video one of them deletes leaves the other's process cache.
func TestInstancesHearEachOther(t *testing.T) {
	redisServer := miniredis.RunT(t)
	client := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listening := func(channel string) int { return redisServer.PubSubNumSub(channel)[channel] }
	first, second := newInstance(ctx, client), newInstance(ctx, client)
	waitFor(t, "both instances listen to both channels", func() bool {
		return listening(notification.SignalChannel) == 2 && listening(video.NoticeChannel) == 2
	})
	stored := video.Video{ID: 42, AuthorID: 7, Title: "a video"}
	for _, self := range []*instance{first, second} {
		if self.hub == nil || self.videos == nil {
			t.Fatal("with Redis an instance has streams and a video cache")
		}
	}
	inRedis := &video.RedisVideoCache{Client: client, TTL: time.Minute, MissingTTL: time.Minute}
	if _, err := inRedis.Set(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if got, hit, err := second.videos.Get(ctx, 42); err != nil || !hit || got == nil {
		t.Fatalf("the second instance reads the video: %v, %v, %v", got, hit, err)
	}
	if err := first.videos.SetMissing(ctx, 42); err != nil { // what a delete on the first instance does
		t.Fatal(err)
	}
	if err := (&video.RedisNotices{Client: client}).VideoChanged(ctx, 42); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	waitFor(t, "the second instance has forgotten it", func() bool {
		got, hit, err := second.videos.Get(ctx, 42)
		return err == nil && hit && got == nil
	})
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("that is the 5-second expiry, not the notice: %v", took)
	}
	cancel()
	waitFor(t, "nobody listens any more", func() bool {
		return listening(notification.SignalChannel) == 0 && listening(video.NoticeChannel) == 0
	})
	if without := newInstance(context.Background(), nil); without.hub != nil || without.videos != nil {
		t.Fatal("without Redis there is nothing to listen to")
	}
}

// TestKeepAssetsSharesThePageFiles: when keepAssets returns, another instance can serve this one's scripts.
func TestKeepAssetsSharesThePageFiles(t *testing.T) {
	silenceLogs(t)
	redisServer := miniredis.RunT(t)
	client := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { client.Close() })
	mine := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mine, webRoot, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mine, webRoot, "assets", "index-new.js"), []byte("new script"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepAssets(ctx, client, filepath.Join(mine, webRoot))
	if ttl := redisServer.TTL("gostream:web:asset:v1:index-new.js"); ttl != 30*24*time.Hour {
		t.Fatalf("the file must be there for 30 days, TTL %v", ttl)
	}
	t.Chdir(t.TempDir()) // the other instance has no such file
	router := newRouter(nil, []byte("assets-test-secret-at-least-32-bytes-long"), newTestFeedCursor(t), newTestStorage(t), client, false, nil, nil, nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/index-new.js", nil))
	if response.Code != http.StatusOK || response.Body.String() != "new script" {
		t.Fatalf("the other instance must have it: %d %q", response.Code, response.Body)
	}
	// Neither Redis being down nor missing files may stop the start.
	keepAssets(ctx, client, t.TempDir())
	redisServer.Close()
	keepAssets(ctx, client, filepath.Join(mine, webRoot))
	keepAssets(ctx, nil, filepath.Join(mine, webRoot))
}

// TestRateLimitsBehindAGateway: every connection comes from the gateway, so without its X-Forwarded-For all
// clients would share one allowance (measured: 12 people logging in once each, 2 of them got a 429).
func TestRateLimitsBehindAGateway(t *testing.T) {
	const gateway, stranger = "172.20.0.5:40000", "203.0.113.9:40000"
	redisServer := miniredis.RunT(t)
	client := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { client.Close() })
	router := newRouter(nil, []byte("gateway-test-secret-at-least-32-bytes-long"), newTestFeedCursor(t), newTestStorage(t), client, false, nil, nil, nil)
	login := func(remote string, headers map[string]string) int {
		request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("not json"))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = remote
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response.Code
	}
	// Not configured: nobody is believed, not even the gateway.
	for i := range 10 {
		if code := login(gateway, map[string]string{"X-Forwarded-For": "198.51.100." + string(rune('0'+i))}); code != http.StatusBadRequest {
			t.Fatalf("login %d reaches the handler, got %d", i, code)
		}
	}
	if code := login(gateway, map[string]string{"X-Forwarded-For": "198.51.100.200"}); code != http.StatusTooManyRequests {
		t.Fatalf("without the setting all clients share the gateway's allowance, got %d", code)
	}
	if err := router.SetTrustedProxies([]string{"172.16.0.0/12"}); err != nil {
		t.Fatal(err)
	}
	for client := range 3 {
		address := map[string]string{"X-Forwarded-For": "198.51.100.10" + string(rune('0'+client)), "X-Real-IP": "192.0.2.77"}
		for i := range 10 {
			if code := login(gateway, address); code != http.StatusBadRequest {
				t.Fatalf("client %d, login %d has an allowance of its own, got %d", client, i, code)
			}
		}
		if code := login(gateway, address); code != http.StatusTooManyRequests {
			t.Fatalf("client %d must be stopped after 10, got %d", client, code)
		}
	}
	// Someone who reaches the API without the gateway cannot choose an address.
	for i := range 10 {
		if code := login(stranger, map[string]string{"X-Forwarded-For": "198.51.100.3" + string(rune('0'+i))}); code != http.StatusBadRequest {
			t.Fatalf("login %d from outside, got %d", i, code)
		}
	}
	if code := login(stranger, map[string]string{"X-Forwarded-For": "198.51.100.250"}); code != http.StatusTooManyRequests {
		t.Fatalf("a made-up header must not give a new allowance, got %d", code)
	}
	if !redisServer.Exists("gostream:ratelimit:v1:login:ip:203.0.113.9") || !redisServer.Exists("gostream:ratelimit:v1:login:ip:198.51.100.101") {
		t.Fatalf("the counters are kept per client: %v", redisServer.Keys())
	}
}
