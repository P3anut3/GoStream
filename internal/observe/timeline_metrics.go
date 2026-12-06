package observe

import "github.com/prometheus/client_golang/prometheus"

// TimelineMetrics 是最新流时间线的两个计数器：每个请求的这一页从哪里来，以及真正执行了几次重建。
// 它实现 feed.TimelineMetrics：feed 包只依赖自己定义的接口，不 import Prometheus。
type TimelineMetrics struct {
	reads    *prometheus.CounterVec
	rebuilds *prometheus.CounterVec
}

// NewTimelineMetrics 创建两个计数器并注册到 reg。每个标签值都先建出来（值为 0）：
// 这样从启动起就能查到每一种结果，"0 次"和"没有这条序列"不会混在一起，rate() 也不会缺开头的数据。
func NewTimelineMetrics(reg prometheus.Registerer) *TimelineMetrics {
	m := &TimelineMetrics{
		reads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gostream_feed_timeline_reads_total",
			Help: "最新流每个请求的这一页从哪里来：hit（Redis）、rebuilt（重建后从 Redis）、fallback（改查 MySQL）、error（出错后改查 MySQL）。",
		}, []string{"result"}),
		rebuilds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gostream_feed_timeline_rebuilds_total",
			Help: "最新流时间线真正执行的重建次数（同时发生的重建由 singleflight 合并成一次），按成功和失败分。",
		}, []string{"result"}),
	}
	reg.MustRegister(m.reads, m.rebuilds)
	for _, result := range []string{"hit", "rebuilt", "fallback", "error"} {
		m.reads.WithLabelValues(result)
	}
	for _, result := range []string{"ok", "error"} {
		m.rebuilds.WithLabelValues(result)
	}
	return m
}

// Read 记下一个请求的读取结果；result 只会是 feed 包定义的四个值之一。
func (m *TimelineMetrics) Read(result string) {
	m.reads.WithLabelValues(result).Inc()
}

// Rebuild 记下一次真正执行的重建，成功记 ok，失败记 error。
func (m *TimelineMetrics) Rebuild(err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.rebuilds.WithLabelValues(result).Inc()
}
