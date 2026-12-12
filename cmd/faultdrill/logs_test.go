package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseLogLine(t *testing.T) {
	skew := 250 * time.Millisecond
	cases := []struct {
		name string
		line string
		want logEntry
	}{
		{
			name: "slog warning",
			line: `2026-12-07T12:00:01.25Z {"time":"2026-12-07T20:00:01.2+08:00","level":"WARN","msg":"读取视频缓存失败，改为查询数据库","request_id":"ab","error":"dial tcp: lookup redis on 127.0.0.11:53: no such host"}`,
			want: logEntry{at: at(1), level: "WARN", msg: "读取视频缓存失败，改为查询数据库", err: "dial tcp: lookup redis on 127.0.0.11:53: no such host"},
		},
		{
			name: "access log",
			line: `2026-12-07T12:00:02.25Z {"level":"ERROR","msg":"request","method":"GET","route":"/feed","path":"/feed","status":500,"bytes":61}`,
			want: logEntry{at: at(2), level: "ERROR", msg: "request", request: "GET /feed 500"},
		},
		{
			name: "standard log of a library",
			line: `2026-12-07T12:00:03.25Z redis: 2026/12/07 20:00:03 pubsub.go:168: redis: discarding bad PubSub connection: EOF`,
			want: logEntry{at: at(3), text: "redis: pubsub.go:168: redis: discarding bad PubSub connection: EOF"},
		},
		{
			name: "MySQL driver",
			line: `2026-12-07T12:00:04.25Z [mysql] 2026/12/07 20:00:04.123456 packets.go:58: unexpected EOF`,
			want: logEntry{at: at(4), text: "[mysql] packets.go:58: unexpected EOF"},
		},
		{
			name: "broken JSON is text",
			line: `2026-12-07T12:00:05.25Z {"level":"INFO"`,
			want: logEntry{at: at(5), text: `{"level":"INFO"`},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseLogLine(c.line, skew)
			if !ok {
				t.Fatal("not parsed")
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
	for _, line := range []string{"", "no time stamp here", "2026-12-07 12:00:00 text"} {
		if _, ok := parseLogLine(line, 0); ok {
			t.Errorf("parsed %q", line)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"read tcp 172.18.0.5:41234->172.18.0.3:6379: i/o timeout": "read tcp 172.18.0.5:*->172.18.0.3:6379: i/o timeout",
		"dial amqp://gostream:secret@rabbitmq:5672/ failed":       "dial amqp://***@rabbitmq:5672/ failed",
		"处理事件 123 失败: x，1s 后重试":                                   "处理事件 N 失败: x，1s 后重试",
		"a `quoted` word": "a 'quoted' word",
	}
	for in, want := range cases {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProblemGroupsKeepsWarningsErrorsAndText(t *testing.T) {
	entries := []logEntry{
		{at: at(1), level: "INFO", msg: "request", request: "GET /feed 200"},
		{at: at(2), level: "WARN", msg: "读时间线失败", err: "read tcp 10.0.0.1:5000->10.0.0.2:6379: i/o timeout"},
		{at: at(3), level: "WARN", msg: "读时间线失败", err: "read tcp 10.0.0.1:5001->10.0.0.2:6379: i/o timeout"},
		{at: at(4), level: "ERROR", msg: "request", request: "GET /feed 500"},
		{at: at(5), text: "[mysql] packets.go:58: unexpected EOF"},
		{at: at(-0.1), level: "ERROR", msg: "just before the window"},
		{at: at(10), level: "ERROR", msg: "at the end of the window"},
		{at: at(20), level: "ERROR", msg: "outside the window"},
	}
	got := problemGroups(entries, at(0), at(10), 10)
	want := []logGroup{
		{text: "WARN 读时间线失败：read tcp 10.0.0.1:*->10.0.0.2:6379: i/o timeout", count: 2},
		{text: "ERROR request（GET /feed 500）", count: 1},
		{text: "非 JSON：[mysql] packets.go:58: unexpected EOF", count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if got := problemGroups(entries, at(0), at(10), 1); len(got) != 1 || got[0].count != 2 {
		t.Errorf("limit 1: %+v", got)
	}
}

func TestTimelineLinesMergesRepeats(t *testing.T) {
	entries := []logEntry{
		{at: at(9), level: "INFO", msg: "before the window"},
		{at: at(10.5), level: "INFO", msg: "消费通知队列中断: EOF，1s 后重连"},
		{at: at(11.6), level: "INFO", msg: "处理事件 7 失败: x，1s 后重试"},
		{at: at(12.6), level: "INFO", msg: "处理事件 8 失败: x，1s 后重试"},
		{at: at(14.6), level: "INFO", msg: "处理事件 9 失败: x，1s 后重试"},
		{at: at(15), level: "INFO", msg: "已发送 3 条事件"},
	}
	got := timelineLines(entries, at(10), at(10), at(20), 10)
	want := []string{
		"+0.5 s `INFO 消费通知队列中断: EOF，1s 后重连`",
		"+1.6 s `INFO 处理事件 N 失败: x，1s 后重试`（连续 3 次，到 +4.6 s）",
		"+5.0 s `INFO 已发送 3 条事件`",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	limited := timelineLines(entries, at(10), at(10), at(20), 2)
	if len(limited) != 3 || !strings.Contains(limited[2], "后面还有 1 条") {
		t.Errorf("limit 2: %q", limited)
	}
}

func TestResentSignals(t *testing.T) {
	entries := []logEntry{
		{at: at(-1), level: "INFO", msg: "补发了 9 个新通知的提示"}, // before the window
		{at: at(1), level: "INFO", msg: "提示 API 有新通知失败，等 Redis 恢复后补发: 熔断中：这次没有访问 Redis"},
		{at: at(33.2), level: "INFO", msg: "补发了 1 个新通知的提示"},
		{at: at(34), level: "INFO", msg: "又补发了 5 个新通知的提示"},
		{at: at(34.5), level: "INFO", msg: "补发了 6 个新通知的提示吗"},
		{at: at(35), level: "INFO", msg: "补发了 12 个新通知的提示"},
		{at: at(50), level: "INFO", msg: "补发了 7 个新通知的提示"}, // at the end of the window
	}
	rounds, signals, first := resentSignals(entries, at(0), at(50))
	if rounds != 2 || signals != 13 || !first.Equal(at(33.2)) {
		t.Errorf("resentSignals = %d rounds, %d signals, first at %v; want 2, 13, %v", rounds, signals, first, at(33.2))
	}
	if rounds, signals, first := resentSignals(entries, at(0), at(30)); rounds != 0 || signals != 0 || !first.IsZero() {
		t.Errorf("without resends: %d rounds, %d signals, first at %v", rounds, signals, first)
	}
}

func TestOffset(t *testing.T) {
	if got := offset(at(1.25), at(0)); got != "+1.2 s" && got != "+1.3 s" {
		t.Errorf("offset = %q", got)
	}
	if got := offset(at(0), at(10)); got != "-10.0 s" {
		t.Errorf("offset = %q", got)
	}
}
