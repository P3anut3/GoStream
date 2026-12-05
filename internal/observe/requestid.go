// Package observe 让 HTTP 请求可以被追查：给每个请求一个请求 ID，把日志写成带字段的 JSON，
// 每个请求结束时写一行访问日志，handler 里的 panic 也记下来、变成 500。
package observe

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/gin-gonic/gin"
)

// HeaderRequestID 是带请求 ID 的请求头和响应头。
const HeaderRequestID = "X-Request-ID"

// requestIDKey 是请求 ID 在 context 里的 key。类型不导出，别的包造不出同一个 key，也就不会相互覆盖。
type requestIDKey struct{}

// RequestID 给每个请求一个 ID：请求头里带了合法的 X-Request-ID 就沿用，否则生成一个。
// ID 写响应头，并放进请求的 context，后面的中间件、handler 和日志都从那里取。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader(HeaderRequestID)
		if !validRequestID(id) {
			id = newRequestID()
		}
		c.Header(HeaderRequestID, id)
		c.Request = c.Request.WithContext(WithRequestID(c.Request.Context(), id))
		c.Next()
	}
}

// WithRequestID 返回带着请求 ID 的 context。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFrom 取出 ctx 里的请求 ID；没有时返回空字符串。
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID 判断外面传来的 ID 能不能直接用：1～64 个字符，只有字母、数字和 - _ .。
// 不合法就换成自己生成的，防止有人往日志里塞换行、引号或者超长的内容（日志注入）。
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// newRequestID 用 16 字节随机数生成 ID（32 个十六进制字符），和会话 ID 的格式一样。
func newRequestID() string {
	b := make([]byte, 16)
	rand.Read(b) // Go 1.24 起 crypto/rand.Read 不会返回错误
	return hex.EncodeToString(b)
}
