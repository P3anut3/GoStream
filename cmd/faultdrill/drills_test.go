package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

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
	empty := map[string]queueDepth{"gostream.notifications": {}, "gostream.notifications.dead": {}, "other": {ready: 5}}
	if !queuesEmpty(empty) {
		t.Error("empty queues are not empty")
	}
	for name, depths := range map[string]map[string]queueDepth{
		"waiting":   {"gostream.notifications": {ready: 1}, "gostream.notifications.dead": {}},
		"unacked":   {"gostream.notifications": {unacked: 1}, "gostream.notifications.dead": {}},
		"dead":      {"gostream.notifications": {}, "gostream.notifications.dead": {ready: 1}},
		"no queues": {},
	} {
		if queuesEmpty(depths) {
			t.Errorf("%s: counted as empty", name)
		}
	}
	if got := formatQueues(map[string]queueDepth{"gostream.notifications": {ready: 2, unacked: 3}}, nil); got !=
		"gostream.notifications 待消费 2、未确认 3；gostream.notifications.dead 不存在" {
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
