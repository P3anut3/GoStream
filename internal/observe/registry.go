package observe

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// NewRegistry 创建本进程的指标仓库，带上 Go 运行时（goroutine 数、堆内存、GC 停顿）和进程（CPU 时间、
// 常驻内存、打开的文件数）的指标。
//
// 不用库里全局的 prometheus.DefaultRegisterer：仓库作为参数传给要注册指标的地方，
// 每个测试都能拿到一个干净的仓库，不会重复注册，计数也不会互相串。
func NewRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return registry
}
