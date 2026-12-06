package observe

import (
	"net/http"
	"net/http/pprof"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewDebugHandler 返回调试端口的路由：/metrics 给 Prometheus 拉指标，/debug/pprof/ 给 go tool pprof 采样。
// 它只能挂在调试端口上，不能出现在公开端口：pprof 会给出启动命令行、代码结构和所有 goroutine 的调用栈，
// 采 CPU 和 trace 的那几秒还有额外开销。
//
// 这里用自己新建的 ServeMux。import net/http/pprof 时，它会把同样的路由注册到全局的 http.DefaultServeMux，
// 谁用 DefaultServeMux 起服务（比如 http.ListenAndServe(addr, nil)），pprof 就跟着暴露出去。
func NewDebugHandler(gatherer prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))
	// Index 列出所有 profile，也负责按名字取的那些（/debug/pprof/heap、/debug/pprof/goroutine 等）；
	// 下面四个不是按名字取的 profile，要单独注册。
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}
