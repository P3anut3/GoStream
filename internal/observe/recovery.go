package observe

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/gin-gonic/gin"
)

// Recovery 接住 handler 里的 panic：记一条 ERROR（带请求 ID、panic 的值和调用栈），返回 500。
// 它放在 AccessLog 里面一层：panic 变成的 500 照样会被访问日志记下来，进程也不会因为一个请求崩掉。
func Recovery(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			// http.ErrAbortHandler 表示故意中止这个响应：原样抛给 net/http，它会悄悄断开连接，不打印调用栈。
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			logger.ErrorContext(c.Request.Context(), "panic", "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			if c.Writer.Written() {
				c.Abort() // 响应已经开始发了，状态码改不了，只能停下后面的处理
				return
			}
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "服务器内部错误"})
		}()
		c.Next()
	}
}
