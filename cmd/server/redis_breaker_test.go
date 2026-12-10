package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gostream/internal/breaker"
	"gostream/internal/config"
	"gostream/internal/observe"

	"github.com/prometheus/client_golang/prometheus"
)

// captureLogs makes the default slog logger write JSON into the returned buffer for this test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger, err := observe.NewJSONLogger(&buf, "")
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func checkMetrics(t *testing.T, registry *prometheus.Registry, want ...string) {
	t.Helper()
	text := scrape(registry)
	for _, line := range want {
		if !strings.Contains(text, line+"\n") {
			t.Errorf("/metrics has no line %q", line)
		}
	}
}

// fail reports n failed calls to b.
func fail(b *breaker.Breaker, n int) {
	for range n {
		if done, ok := b.Allow(); ok {
			done(breaker.Failure)
		}
	}
}

// The API's breaker exports its state, its rejections and its changes, all from 0, and logs every
// change: WARN with the reason when it opens, INFO when it probes or closes.
func TestRedisBreakerMetricsAndLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		registry := prometheus.NewRegistry()
		b := newRedisBreaker(registry)
		checkMetrics(t, registry,
			`gostream_redis_breaker_state{state="closed"} 1`, `gostream_redis_breaker_state{state="open"} 0`,
			`gostream_redis_breaker_state{state="half_open"} 0`, `gostream_redis_breaker_rejected_total 0`,
			`gostream_redis_breaker_transitions_total{to="open"} 0`, `gostream_redis_breaker_transitions_total{to="half_open"} 0`,
			`gostream_redis_breaker_transitions_total{to="closed"} 0`)

		fail(b, redisBreakerFailures)
		if _, ok := b.Allow(); ok {
			t.Fatalf("%d failures must open the breaker", redisBreakerFailures)
		}
		checkMetrics(t, registry, `gostream_redis_breaker_state{state="open"} 1`, `gostream_redis_breaker_state{state="closed"} 0`,
			`gostream_redis_breaker_rejected_total 1`, `gostream_redis_breaker_transitions_total{to="open"} 1`)

		time.Sleep(redisBreakerCooldown)
		fail(b, 1) // the probe fails
		time.Sleep(redisBreakerCooldown)
		if done, ok := b.Allow(); ok {
			done(breaker.Success)
		}
		checkMetrics(t, registry, `gostream_redis_breaker_state{state="closed"} 1`, `gostream_redis_breaker_transitions_total{to="open"} 2`,
			`gostream_redis_breaker_transitions_total{to="half_open"} 2`, `gostream_redis_breaker_transitions_total{to="closed"} 1`)

		var got []string
		for _, line := range decodeLogLines(t, logs) {
			entry := line["level"].(string) + " " + line["msg"].(string)
			if reason, ok := line["reason"].(string); ok {
				entry += " (" + reason + ", " + line["cooldown"].(string) + ")"
			}
			got = append(got, entry)
		}
		want := []string{
			"WARN Redis 熔断打开：暂时不访问 Redis，各功能直接降级 (连续 5 次调用失败, 5s)",
			"INFO Redis 熔断半开：放一个调用去试探",
			"WARN Redis 熔断打开：暂时不访问 Redis，各功能直接降级 (试探失败, 5s)",
			"INFO Redis 熔断半开：放一个调用去试探",
			"INFO Redis 熔断关闭：试探成功，恢复访问 Redis",
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("logs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

// refusedRedisAddr returns an address that refuses every connection.
func refusedRedisAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	return addr
}

// openRedis hooks the breaker into the client it returns: its own PING at startup is the first
// failure, and after the fifth the calls fail with breaker.ErrOpen. Without Redis there is neither a
// client nor a breaker.
func TestOpenRedisAddsTheBreaker(t *testing.T) {
	writer := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(writer) })
	captureLogs(t)
	registry := prometheus.NewRegistry()
	client := openRedis(config.RedisConfig{Addr: refusedRedisAddr(t)}, registry)
	defer client.Close()
	ctx := context.Background()
	for i := 1; i < redisBreakerFailures; i++ {
		if err := client.Get(ctx, "k").Err(); err == nil || errors.Is(err, breaker.ErrOpen) {
			t.Fatalf("call %d: %v, want the refused connection", i, err)
		}
	}
	if err := client.Get(ctx, "k").Err(); !errors.Is(err, breaker.ErrOpen) {
		t.Fatalf("after %d failures: %v, want breaker.ErrOpen", redisBreakerFailures, err)
	}
	checkMetrics(t, registry, `gostream_redis_breaker_state{state="open"} 1`, `gostream_redis_breaker_rejected_total 1`)

	empty := prometheus.NewRegistry()
	if openRedis(config.RedisConfig{}, empty) != nil {
		t.Fatal("without an address there must be no client")
	}
	if strings.Contains(scrape(empty), "gostream_redis_breaker") {
		t.Fatal("without Redis there must be no breaker metrics")
	}
}
