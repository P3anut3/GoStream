package observe

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// unmatchedRoute 是没匹配到任何路由的请求（404）的 route 标签：扫描器乱试再多路径，也只多这一条时间序列。
const unmatchedRoute = "unmatched"

// durationBuckets 是请求耗时直方图的桶上界（秒），从 0.5 毫秒到 10 秒。
// 这个服务的请求大多在 1～10 毫秒：1～2.5 毫秒每 0.25 毫秒一格，再往上逐渐放宽，才分得出缓存命中和不开缓存。
// 原来这一段只有一个 1～2.5 毫秒的桶，两者的服务端 p50 都估成 1.75 毫秒（docs/learning/14_feed_cache_benchmark.md 第 6 节）。
var durationBuckets = []float64{0.0005, 0.001, 0.00125, 0.0015, 0.00175, 0.002, 0.0025, 0.003, 0.004, 0.005, 0.0075, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// HTTPMetrics 是 HTTP 请求的三个指标，对应 RED 方法：请求数（算速率和错误率）、耗时分布、正在处理的请求数。
type HTTPMetrics struct {
	requests *prometheus.CounterVec   // 按方法、路由模板、状态码计数
	duration *prometheus.HistogramVec // 按方法、路由模板记录耗时
	inFlight prometheus.Gauge         // 正在处理的请求数
}

// NewHTTPMetrics 创建这三个指标并注册到 reg。同一个 reg 注册两次会 panic：那是装配写错了，启动时就该暴露出来。
func NewHTTPMetrics(reg prometheus.Registerer) *HTTPMetrics {
	m := &HTTPMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gostream_http_requests_total",
			Help: "HTTP 请求数，按方法、路由模板和状态码分。",
		}, []string{"method", "route", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gostream_http_request_duration_seconds",
			Help:    "HTTP 请求从进来到处理完的耗时（秒），按方法和路由模板分。",
			Buckets: durationBuckets,
		}, []string{"method", "route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gostream_http_requests_in_flight",
			Help: "正在处理的 HTTP 请求数，包括还开着的推送连接。",
		}),
	}
	reg.MustRegister(m.requests, m.duration, m.inFlight)
	return m
}

// Metrics 记录每个请求的指标。它要放在 Recovery 外面，panic 变成的 500 才会被计数。
// 标签值必须只有有限的几种：每种标签组合都是一条时间序列，Prometheus 要为每一条占内存。
// 所以 route 用路由模板（/videos/:id）而不是实际路径（/videos/42）；method 由客户端决定，
// 标准方法以外的一律记成 OTHER，否则有人换着花样发请求，就能让时间序列无限增长。
// 客户端已经断开、处理失败（5xx）的请求记成 499（和访问日志一样），不算进服务器的错误率。
func Metrics(m *HTTPMetrics) gin.HandlerFunc {
	return func(c *gin.Context) {
		m.inFlight.Inc()
		defer m.inFlight.Dec()
		start := time.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = unmatchedRoute
		}
		status := c.Writer.Status()
		if status >= 500 && ClientClosed(c.Request.Context()) {
			status = StatusClientClosedRequest
		}
		method := metricMethod(c.Request.Method)
		m.requests.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
		m.duration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
	}
}

// metricMethod 把请求方法换成有限的几个标签值：标准方法原样保留，其余的都是 OTHER。
func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "OTHER"
}
