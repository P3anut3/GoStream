package main

import (
	"fmt"
	"log/slog"
	"time"

	"gostream/internal/breaker"

	"github.com/prometheus/client_golang/prometheus"
)

// Redis 熔断器的参数：连续 5 次调用失败（连不上、超时、连接断开）就打开，之后 5 秒内不访问 Redis，
// 各功能直接降级（缓存查 MySQL、限流单机计数、会话只按签名检查、登录、刷新、退出和分片上传返回 503）；5 秒后放
// 一个调用去试探。冷却时间越短，Redis 回来后越快用上，但 Redis 卡住期间试探越多，每次试探都要等满超时。
const (
	redisBreakerFailures = 5
	redisBreakerCooldown = 5 * time.Second
)

// redisBreakerStates 是熔断器的三种状态，也是下面两个指标的标签值。
var redisBreakerStates = []breaker.State{breaker.Closed, breaker.Open, breaker.HalfOpen}

// newRedisBreaker 创建 API 的 Redis 熔断器。状态变化记日志，并在 reg 上导出三个指标：
// gostream_redis_breaker_state{state}（现在的状态为 1，其余为 0）、gostream_redis_breaker_rejected_total
// （拒绝的调用数）和 gostream_redis_breaker_transitions_total{to}（变成各个状态的次数）。
func newRedisBreaker(reg prometheus.Registerer) *breaker.Breaker {
	transitions := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gostream_redis_breaker_transitions_total",
		Help: "Redis 熔断器变成各个状态的次数。",
	}, []string{"to"})
	for _, state := range redisBreakerStates {
		transitions.WithLabelValues(state.String()) // 从 0 开始导出，第一次变化前也能看到
	}
	b := breaker.New(breaker.Settings{
		Failures: redisBreakerFailures,
		Cooldown: redisBreakerCooldown,
		OnChange: func(from, to breaker.State) {
			transitions.WithLabelValues(to.String()).Inc()
			logRedisBreaker(from, to)
		},
	})
	reg.MustRegister(transitions)
	for _, state := range redisBreakerStates {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "gostream_redis_breaker_state",
			Help:        "Redis 熔断器现在的状态：对应的 state 为 1，其余为 0。",
			ConstLabels: prometheus.Labels{"state": state.String()},
		}, func() float64 {
			if b.State() == state {
				return 1
			}
			return 0
		}))
	}
	reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "gostream_redis_breaker_rejected_total",
		Help: "Redis 熔断器拒绝的调用数：这些调用没有访问 Redis，直接按失败降级。",
	}, func() float64 { return float64(b.Rejected()) }))
	return b
}

// logRedisBreaker 记下熔断器的状态变化：打开是 WARN（Redis 不可用，各功能在降级），其余是 INFO。
// 它在熔断器的锁里执行，只写一行日志。
func logRedisBreaker(from, to breaker.State) {
	switch to {
	case breaker.Open:
		reason := fmt.Sprintf("连续 %d 次调用失败", redisBreakerFailures)
		if from == breaker.HalfOpen {
			reason = "试探失败"
		}
		slog.Warn("Redis 熔断打开：暂时不访问 Redis，各功能直接降级", "reason", reason, "cooldown", redisBreakerCooldown.String())
	case breaker.HalfOpen:
		slog.Info("Redis 熔断半开：放一个调用去试探")
	case breaker.Closed:
		slog.Info("Redis 熔断关闭：试探成功，恢复访问 Redis")
	}
}
