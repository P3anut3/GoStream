package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gostream/internal/mq"
)

func TestSlowRequests(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	samples := []sample{
		{kind: kindGuestFeed, start: at(1), latency: ms(2)},
		{kind: kindGuestFeed, start: at(2), latency: ms(300)},
		{kind: kindGuestFeed, start: at(3), latency: ms(250)},
		{kind: kindGuestFeed, start: at(9), latency: ms(900)}, // after the window
		{kind: kindDetail, start: at(4), latency: ms(249)},
	}
	got := slowRequests(samples, []string{kindGuestFeed, kindDetail, kindMe}, at(0), at(5), ms(250))
	if want := "游客首页 2/3、视频详情 0/1、我的信息 /me 0/0"; got != want {
		t.Errorf("slowRequests = %q, want %q", got, want)
	}
}

func TestCloseState(t *testing.T) {
	for _, c := range []struct {
		with     bool
		closedAt time.Time
		err      error
		want     string
	}{
		{false, time.Time{}, nil, "API 没有熔断的指标"},
		{true, time.Time{}, errors.New("not within 10s"), "没有关闭（not within 10s）"},
		{true, at(32.5), nil, "Redis 回来后 2.5 秒关闭"},
		{true, at(29), nil, "Redis 回来后 0.0 秒关闭"}, // closed before the drill saw Redis back
	} {
		if got := closeState(c.with, c.closedAt, at(30), c.err); got != c.want {
			t.Errorf("closeState(%v, %v, %v) = %q, want %q", c.with, c.closedAt, c.err, got, c.want)
		}
	}
}

func TestResentState(t *testing.T) {
	entries := []logEntry{
		{at: at(33.2), level: "INFO", msg: "补发了 1 个新通知的提示"},
		{at: at(40), level: "INFO", msg: "补发了 2 个新通知的提示"},
	}
	for _, c := range []struct {
		entries []logEntry
		err     error
		want    string
	}{
		{entries, nil, "2 轮共 3 个，第一轮在 +33.2 s"},
		{nil, nil, "没有"},
		{nil, errors.New("docker compose logs failed"), "日志没读到：docker compose logs failed"},
	} {
		if got := resentState(c.entries, c.err, at(0), at(50)); got != c.want {
			t.Errorf("resentState(%v, %v) = %q, want %q", c.entries, c.err, got, c.want)
		}
	}
}

// breakerMetrics is /metrics with the breaker in state.
func breakerMetrics(state string) string {
	text := "# TYPE gostream_redis_breaker_state gauge\n"
	for _, s := range []string{"closed", "open", "half_open"} {
		value := 0
		if s == state {
			value = 1
		}
		text += fmt.Sprintf("gostream_redis_breaker_state{state=%q} %d\n", s, value)
	}
	return text
}

// metricsEnv returns a drill environment whose /metrics answers with what body returns.
func metricsEnv(t *testing.T, body func() string) *drillEnv {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body()) }))
	t.Cleanup(server.Close)
	return &drillEnv{metrics: &metricsClient{url: server.URL, client: server.Client()}}
}

func TestWaitBreakerClosed(t *testing.T) {
	ctx := context.Background()
	var reads atomic.Int32
	opening := metricsEnv(t, func() string {
		if reads.Add(1) <= 3 {
			return breakerMetrics("open")
		}
		return breakerMetrics("closed")
	})
	closedAt, with, err := opening.waitBreakerClosed(ctx, 5*time.Second)
	if !with || err != nil || closedAt.IsZero() || reads.Load() != 4 {
		t.Fatalf("got %v, %v, %v after %d reads, want the moment it closed, on the 4th read", closedAt, with, err, reads.Load())
	}

	old := metricsEnv(t, func() string { return metricsBefore })
	if closedAt, with, err := old.waitBreakerClosed(ctx, 5*time.Second); with || err != nil || !closedAt.IsZero() {
		t.Fatalf("an API without a breaker: %v, %v, %v", closedAt, with, err)
	}

	stuck := metricsEnv(t, func() string { return breakerMetrics("half_open") })
	if _, with, err := stuck.waitBreakerClosed(ctx, 300*time.Millisecond); !with || err == nil {
		t.Fatalf("a breaker that stays half open: %v, %v, want a timeout", with, err)
	}
}

func TestExpectAll(t *testing.T) {
	r := drillResult{samples: []sample{
		{kind: kindLike, start: at(1), outcome: "204"},
		{kind: kindLike, start: at(2), outcome: "204"},
		{kind: kindLike, start: at(3), outcome: "429"},
		{kind: kindMe, start: at(2), outcome: "200"},
	}}
	r.expectAll(kindLike, at(0), at(2.5), "204", "两次都成功")
	r.expectAll(kindLike, at(0), at(10), "204", "三次都成功")
	r.expectAll(kindDetail, at(0), at(10), "200", "没有请求不算通过")
	want := []check{
		{true, "两次都成功", "204×2"},
		{false, "三次都成功", "204×2、429×1"},
		{false, "没有请求不算通过", "没有请求"},
	}
	for i, c := range want {
		if r.checks[i] != c {
			t.Errorf("check %d = %+v, want %+v", i, r.checks[i], c)
		}
	}
}

func TestFormatPointsTakesOnePerStep(t *testing.T) {
	var points []point
	for i := 0; i <= 25; i++ {
		points = append(points, point{at: at(float64(i)), value: i})
	}
	got := formatPoints(points, at(0), 10*time.Second)
	if want := "+0.0 s 0，+10.0 s 10，+20.0 s 20，+25.0 s 25"; got != want {
		t.Errorf("formatPoints = %q, want %q", got, want)
	}
	if got := formatPoints(nil, at(0), time.Second); got != "没有读数" {
		t.Errorf("no points: %q", got)
	}
}

func TestQueues(t *testing.T) {
	names := []string{mq.LikesQueue, mq.NotificationsQueue, mq.LikeCountsQueue, mq.FeedInboxQueue, mq.DeadLetterQueue}
	if !slices.Equal(workerQueues, names) {
		t.Fatalf("the drills watch %v, the worker uses %v", workerQueues, names)
	}
	// with returns empty queues, except that one of them has the given depth.
	with := func(name string, depth queueDepth) map[string]queueDepth {
		depths := map[string]queueDepth{"other": {ready: 5}}
		for _, n := range names {
			depths[n] = queueDepth{}
		}
		if name != "" {
			depths[name] = depth
		}
		return depths
	}
	if !queuesEmpty(with("", queueDepth{})) {
		t.Error("empty queues are not empty")
	}
	if queuesEmpty(map[string]queueDepth{}) {
		t.Error("queues that do not exist: counted as empty")
	}
	for _, name := range names {
		if queuesEmpty(with(name, queueDepth{ready: 1})) || queuesEmpty(with(name, queueDepth{unacked: 1})) {
			t.Errorf("a message in %s: counted as empty", name)
		}
	}
	if got := formatQueues(map[string]queueDepth{"gostream.notifications": {ready: 2, unacked: 3}}, nil); got !=
		"gostream.likes 不存在；gostream.notifications 待消费 2、未确认 3；gostream.like-counts 不存在；gostream.feed-inbox 不存在；gostream.notifications.dead 不存在" {
		t.Errorf("formatQueues = %q", got)
	}
	if got := formatQueues(nil, errors.New("rabbitmqctl failed")); !strings.Contains(got, "rabbitmqctl failed") {
		t.Errorf("formatQueues with an error = %q", got)
	}
}

func TestStates(t *testing.T) {
	if got := streamState(time.Time{}, "", at(0)); got != "没有断开" {
		t.Errorf("open stream: %q", got)
	}
	if got := streamState(at(12.5), "连接断开", at(10)); got != "在 +2.5 s 断开（连接断开）" {
		t.Errorf("ended stream: %q", got)
	}
	if got := eventDelay(time.Time{}, at(0)); got != "没有收到" {
		t.Errorf("no event: %q", got)
	}
	if got := eventDelay(at(1.5), at(1)); got != "在 0.5 秒后收到" {
		t.Errorf("event: %q", got)
	}
	if got := drainState(at(3), at(4), at(1), nil); got != "2.0 秒发完，3.0 秒写完" {
		t.Errorf("drainState = %q", got)
	}
	if got := countsState(eventCounts{pending: 0, likes: 70, notifications: 70}, nil); got != "点赞事件 70 条，通知 70 条，没有通知的事件 0 条，待发送 0 条" {
		t.Errorf("countsState = %q", got)
	}
	if got := miscountedState(eventCounts{miscounted: 2}, nil); got != "对不上的视频 2 个" {
		t.Errorf("miscountedState = %q", got)
	}
	if got := miscountedState(eventCounts{}, errors.New("no answer")); !strings.Contains(got, "no answer") {
		t.Errorf("miscountedState with an error = %q", got)
	}
	if got := storedState(eventCounts{stored: 70}, 71, nil); got != "到这时一共收下 71 个，MySQL 里有 70 个" {
		t.Errorf("storedState = %q", got)
	}
	if got := storedState(eventCounts{}, 1, errors.New("no answer")); !strings.Contains(got, "no answer") {
		t.Errorf("storedState with an error = %q", got)
	}
	if got := reconnectState(at(4.5), at(1), nil); got != "RabbitMQ 回来后 3.5 秒 API 连上" {
		t.Errorf("reconnectState = %q", got)
	}
	if got := reconnectState(time.Time{}, at(1), errors.New("not within 15s")); !strings.Contains(got, "not within 15s") {
		t.Errorf("reconnectState with an error = %q", got)
	}
	if got := workerState(serviceState{State: "exited", ExitCode: 137}, nil); got != "杀掉 3 秒后：exited，退出码 137" {
		t.Errorf("workerState = %q", got)
	}
	if got := clearState(at(2), at(1), nil); got != "1.0 秒后清空" {
		t.Errorf("clearState = %q", got)
	}
	if got := cleanupState(at(1.4), at(1), nil, 20, 60, 21); got != "0.4 秒后回到；goroutine 20 → 60 → 21" {
		t.Errorf("cleanupState = %q", got)
	}
}

func TestZeroState(t *testing.T) {
	cases := []struct {
		zeroAt time.Time
		want   string
	}{
		{time.Time{}, "没有清零"},
		{at(16), "解锁（+15.0 s）以后才清零"},
		{at(15), "解锁（+15.0 s）以后才清零"}, // at the unlock itself is not before it
		{at(13.5), "在 +13.5 s 清零，+15.0 s 才解锁"},
	}
	for _, c := range cases {
		if got := zeroState(c.zeroAt, at(15), at(0)); got != c.want {
			t.Errorf("zeroState(%v) = %q, want %q", c.zeroAt, got, c.want)
		}
	}
}
