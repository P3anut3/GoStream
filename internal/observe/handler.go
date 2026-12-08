package observe

import (
	"context"
	"log/slog"
)

// ContextHandler 包在另一个 slog.Handler 外面：写日志时，ctx 里有请求 ID，就给这条日志加一个 request_id 字段。
// 代码里只要写 slog.ErrorContext(ctx, ...)，同一个请求的日志就自动带上同一个 ID，不用每处手写。
type ContextHandler struct {
	slog.Handler // 真正输出日志的 Handler；Enabled 直接用它的
}

// NewContextHandler 返回包着 next 的 ContextHandler。
func NewContextHandler(next slog.Handler) *ContextHandler {
	return &ContextHandler{Handler: next}
}

// Handle 先加上 request_id，再交给下一层输出。
// 客户端已经断开时，请求里的操作多半是因为 context 被取消才失败的，不是服务器出了错：
// 这时把 ERROR 降成 WARN，并加上 client_closed，免得用户关掉页面也触发错误告警。
// 截止时间到了（context.DeadlineExceeded）仍记 ERROR：那是服务器太慢，要告警。
func (h *ContextHandler) Handle(ctx context.Context, record slog.Record) error {
	if id := RequestIDFrom(ctx); id != "" {
		record.AddAttrs(slog.String("request_id", id))
	}
	if record.Level >= slog.LevelError && ClientClosed(ctx) {
		record.Level = slog.LevelWarn
		record.AddAttrs(slog.Bool("client_closed", true))
	}
	return h.Handler.Handle(ctx, record)
}

// WithAttrs 和 WithGroup 也要把结果包起来：如果直接用嵌入的方法，返回的是里面那一层，
// 之后通过 logger.With(...) 写的日志就不带 request_id 了。
func (h *ContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ContextHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h *ContextHandler) WithGroup(name string) slog.Handler {
	return &ContextHandler{Handler: h.Handler.WithGroup(name)}
}
