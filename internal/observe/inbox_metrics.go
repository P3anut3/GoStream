package observe

import "github.com/prometheus/client_golang/prometheus"

// InboxMetrics 是关注流收件箱的两个计数器：每一页从哪里来，以及后台建收件箱的结果。
// 它实现 feed.InboxMetrics：feed 包只依赖自己定义的接口，不 import Prometheus。
type InboxMetrics struct {
	pages  *prometheus.CounterVec
	builds *prometheus.CounterVec
}

// NewInboxMetrics 创建两个计数器并注册到 reg。每个标签值都先建出来（值为 0），从启动起就能查到。
func NewInboxMetrics(reg prometheus.Registerer) *InboxMetrics {
	m := &InboxMetrics{
		pages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gostream_feed_following_pages_total",
			Help: "关注流的每一页从哪里来：inbox（收件箱）；其余都是查 MySQL，原因分别是 light（关注得少）、missing（还没有收件箱）、beyond（翻到收件箱以外）、stale（推送没跟上）、error（读收件箱出错）。",
		}, []string{"source"}),
		builds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gostream_feed_inbox_builds_total",
			Help: "后台建收件箱的结果：ok（建好了）、light（关注得少，不用建）、lost（建好之前又关注了别人，或者别的进程先建好了）、error（出错）。",
		}, []string{"result"}),
	}
	reg.MustRegister(m.pages, m.builds)
	for _, source := range []string{"inbox", "light", "missing", "beyond", "stale", "error"} {
		m.pages.WithLabelValues(source)
	}
	for _, result := range []string{"ok", "light", "lost", "error"} {
		m.builds.WithLabelValues(result)
	}
	return m
}

// Page 记下关注流的一页从哪里来；source 只会是 feed 包定义的六个值之一。
func (m *InboxMetrics) Page(source string) { m.pages.WithLabelValues(source).Inc() }

// Build 记下一次建收件箱的结果；result 只会是 feed 包定义的四个值之一。
func (m *InboxMetrics) Build(result string) { m.builds.WithLabelValues(result).Inc() }
