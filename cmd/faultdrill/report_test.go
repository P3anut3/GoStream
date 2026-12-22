package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func sampleResults() []drillResult {
	passed := drillResult{
		name: "redis-stop", title: "Redis 停止 30 秒", intro: "停掉 Redis。",
		start: at(0), origin: at(10), end: at(60),
		phases: []phase{{"故障前", at(0)}, {"故障中", at(10)}, {"恢复后", at(40)}},
		events: []event{{at(40), "docker compose start redis"}, {at(10), "docker compose stop redis"}},
		samples: []sample{
			{kind: kindLogin, start: at(20), latency: 5 * time.Millisecond, outcome: "503"},
			{kind: kindGuestFeed, start: at(1), latency: 2 * time.Millisecond, outcome: "200"},
			{kind: kindGuestFeed, start: at(11), latency: 4 * time.Millisecond, outcome: "200"},
			{kind: "别的请求", start: at(12), latency: time.Millisecond, outcome: "200"},
		},
		checks: []check{{true, "游客首页在故障中都是 200", "200×1"}},
		notes:  []string{"时间线读取：……"},
		logs:   []string{"API 的 WARN：", "  - `WARN x` ×3"},
	}
	failed := drillResult{
		name: "mysql-lock", title: "MySQL 的表被锁住 8 秒", intro: "锁表。", start: at(100), origin: at(100),
		checks: []check{{true, "a", "ok"}, {false, "解锁后游客首页恢复（200）", "500"}},
	}
	unfinished := drillResult{name: "sse-cleanup", title: "推送连接", intro: "开连接。", err: errors.New("open the author's stream: status 401")}
	return []drillResult{passed, failed, unfinished}
}

func TestWriteReport(t *testing.T) {
	var out bytes.Buffer
	writeReport(&out, setupInfo{users: 7, videos: 60, skew: 3 * time.Millisecond, d: normalDurations}, sampleResults())
	report := out.String()
	for _, want := range []string{
		"注册 7 个用户（1 个作者、5 个粉丝、1 个关注流的读者）",
		"读者关注了作者和另外 119 个人",
		"Docker 的时钟比本机快 3.0 ms",
		"| 1. Redis 停止 30 秒 | 1/1 通过 | 通过 |",
		"| 2. MySQL 的表被锁住 8 秒 | 1/2 通过 | 有检查没通过 |",
		"| 3. 推送连接 | 0/0 通过 | 没做完 |",
		"## 演练 1：Redis 停止 30 秒",
		"| 游客首页 | 故障前（-10.0 s 起） | 1 | 200×1 | 2.0 ms | 2.0 ms | 2.0 ms |",
		"| 登录 | 故障中（+0.0 s 起） | 1 | 503×1 | 5.0 ms | 5.0 ms | 5.0 ms |",
		"| 别的请求 | 故障中（+0.0 s 起） | 1 |",
		"- ✅ 游客首页在故障中都是 200：200×1",
		"- ❌ 解锁后游客首页恢复（200）：500",
		"- ❌ 演练没有做完：open the author's stream: status 401",
		"- API 的 WARN：\n  - `WARN x` ×3",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	stop := strings.Index(report, "+0.0 s docker compose stop redis")
	start := strings.Index(report, "+30.0 s docker compose start redis")
	if stop < 0 || start < 0 || stop > start {
		t.Errorf("events not in time order:\n%s", report)
	}
	// The table lists the known kinds in their order, before others.
	guest, login, other := strings.Index(report, "| 游客首页 |"), strings.Index(report, "| 登录 |"), strings.Index(report, "| 别的请求 |")
	if guest > login || login > other {
		t.Errorf("table rows out of order: %d %d %d", guest, login, other)
	}
}

func TestWriteReportWithoutSkew(t *testing.T) {
	var out bytes.Buffer
	writeReport(&out, setupInfo{users: 6, videos: 60, skewErr: errors.New("not found"), d: quickDurations}, nil)
	if !strings.Contains(out.String(), "没估出 Docker 和本机的时钟差（not found）") {
		t.Errorf("report:\n%s", out.String())
	}
}

func TestFailed(t *testing.T) {
	results := sampleResults()
	if results[0].failed() || !results[1].failed() || !results[2].failed() {
		t.Errorf("failed() = %v %v %v", results[0].failed(), results[1].failed(), results[2].failed())
	}
}
