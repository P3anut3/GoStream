package observe

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
)

// StatusClientClosedRequest 是 nginx 的惯例：客户端在响应之前就断开了连接。它不是标准状态码，
// 只用在日志和指标里；客户端已经走了，实际写出去的响应它看不到。
const StatusClientClosedRequest = 499

// ClientClosed 判断请求的 context 是不是因为客户端断开而被取消的。Go 的 HTTP 服务器在连接断开时
// 取消请求的 context；截止时间到了是 context.DeadlineExceeded，不算客户端断开。
func ClientClosed(ctx context.Context) bool {
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

// AccessLog 在每个请求结束时写一行访问日志：方法、路由模板、实际路径、状态码、响应字节数、耗时、
// 客户端 IP、用户 ID，以及 ContextHandler 从 ctx 里加上的请求 ID。5xx 记 ERROR，其余记 INFO。
//   - 不记请求头、查询串和请求体：里面可能有 token、Cookie 和密码。
//   - 健康检查成功的请求不记：全记下来会把别的日志淹没；失败的照样记。/readyz 一律不记：网关每秒问一次，
//     它答 503 只说明正在停机，不是出错。
//   - 客户端已经断开的请求带上 client_closed；如果处理失败（5xx），状态记成 499、级别记 WARN：
//     失败是因为客户端走了、操作被取消，不是服务器出错，不该拉高 5xx 错误率、触发告警。
func AccessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		path := c.Request.URL.Path // 只有路径，不带 ? 后面的查询串
		if path == "/readyz" || (path == "/healthz" || path == "/healthz/mysql") && status < 300 {
			return
		}
		ctx := c.Request.Context()
		closed := ClientClosed(ctx)
		level := slog.LevelInfo
		switch {
		case closed && status >= 500:
			status = StatusClientClosedRequest
			level = slog.LevelWarn
		case status >= 500:
			level = slog.LevelError
		}
		attrs := []slog.Attr{
			slog.String("method", c.Request.Method),
			slog.String("route", c.FullPath()), // 路由模板，比如 /videos/:id；没有匹配的路由时为空
			slog.String("path", path),
			slog.Int("status", status),
			slog.Int("bytes", max(c.Writer.Size(), 0)), // 一个字节都没写时 gin 返回 -1
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("client_ip", c.ClientIP()),
		}
		// JWT 中间件验证通过后才有 userID；游客的请求没有这个字段。
		if userID, ok := c.Get("userID"); ok {
			attrs = append(attrs, slog.Any("user_id", userID))
		}
		if closed {
			attrs = append(attrs, slog.Bool("client_closed", true))
		}
		logger.LogAttrs(ctx, level, "request", attrs...)
	}
}
