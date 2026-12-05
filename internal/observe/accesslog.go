package observe

import (
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
)

// AccessLog 在每个请求结束时写一行访问日志：方法、路由模板、实际路径、状态码、响应字节数、耗时、
// 客户端 IP、用户 ID，以及 ContextHandler 从 ctx 里加上的请求 ID。5xx 记 ERROR，其余记 INFO。
//   - 不记请求头、查询串和请求体：里面可能有 token、Cookie 和密码。
//   - 健康检查成功的请求不记：Compose 每隔几秒探测一次，全记下来会把别的日志淹没；失败的照样记。
func AccessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		path := c.Request.URL.Path // 只有路径，不带 ? 后面的查询串
		if (path == "/healthz" || path == "/readyz") && status < 300 {
			return
		}
		level := slog.LevelInfo
		if status >= 500 {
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
		logger.LogAttrs(c.Request.Context(), level, "request", attrs...)
	}
}
