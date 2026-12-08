package httpx

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"
)

// Timeout 给请求的 context 设截止时间 d：到点以后，还在等 MySQL、Redis 的调用会收到
// context.DeadlineExceeded，请求不会一直挂着，占着的连接和 goroutine 也会放开。
// skip 返回 true 的请求不设（推送连接、上传这类本来就要很久的请求）；d <= 0 表示都不设。
//
// 截止时间只放在里面的处理函数用的 context 上：c.Next() 返回后（包括 panic 往外传的时候）把原来的请求放回去。
// 外层的中间件（访问日志、指标、panic 恢复）看到的仍是原来的 context，它只在客户端断开时才会被取消；
// 不放回去的话，这里 defer 的 cancel 会让每个请求在外层看来都“被取消了”。
func Timeout(d time.Duration, skip func(*gin.Context) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if d <= 0 || (skip != nil && skip(c)) {
			c.Next()
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		original := c.Request
		defer func() { c.Request = original }()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
