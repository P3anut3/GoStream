package observe

import "github.com/prometheus/client_golang/prometheus"

// LikeMetrics 数收下了多少个点赞和取消点赞，各走的哪条路。
// 它实现 video.LikeMetrics：video 包只依赖自己定义的接口，不 import Prometheus。
type LikeMetrics struct{ accepted *prometheus.CounterVec }

// NewLikeMetrics 创建计数器并注册到 reg。两个标签值都先建出来（值为 0），从启动起就能查到。
func NewLikeMetrics(reg prometheus.Registerer) *LikeMetrics {
	m := &LikeMetrics{accepted: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gostream_likes_accepted_total",
		Help: "成功收下的点赞和取消点赞：queue（存进 RabbitMQ，由 worker 写库）、direct（RabbitMQ 用不了，API 直接写进 MySQL）。",
	}, []string{"path"})}
	reg.MustRegister(m.accepted)
	for _, path := range []string{"queue", "direct"} {
		m.accepted.WithLabelValues(path)
	}
	return m
}

// Accepted 记下一次；path 只会是 video 包定义的两个值之一。
func (m *LikeMetrics) Accepted(path string) { m.accepted.WithLabelValues(path).Inc() }
