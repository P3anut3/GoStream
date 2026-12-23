// Package health 回答三个不同的问题：进程活着吗（Live）、还接不接新请求（Gate）、连得上 MySQL 吗（MySQL）。
package health

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Live 是 GET /healthz：进程还能回答请求就是 200，不查任何依赖，停机期间也是 200。
func Live(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
	})
}

// Gate 记着这个实例还接不接新请求，GET /readyz 就是它的回答。网关每秒来问一次，答 200 的实例才分到新请求。
//
// 它故意不查 MySQL：MySQL 是所有实例共用的，它一卡住，每个实例都答不上来，网关会把它们全部摘掉，
// 本来不靠 MySQL 也能做的事（看缓存里的视频、点赞进队列、推送连接）跟着一起断。实测 MySQL 卡住 10 秒：
// 查的话，370 次看视频、185 次点赞失败，20 条推送连接全断；不查，一次都没有失败
// （docs/learning/28_multiple_instances.md 第 4 节）。
//
// 零值就能用，表示接新请求；nil 也可以，永远接。
type Gate struct{ closed atomic.Bool }

// Close 让 /readyz 从此回答 503：准备停机了，别再给新请求。已经在处理的请求不受影响。
func (g *Gate) Close() { g.closed.Store(true) }

// Ready 处理 GET /readyz。
func (g *Gate) Ready(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if g != nil && g.closed.Load() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "draining"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// MySQL 是 GET /healthz/mysql：这个实例现在连不连得上 MySQL，最多等 1 秒。给人和监控看，网关不看它（见 Gate）。
func MySQL(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")

		if db == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "not_ready",
			})
			return
		}

		pool, err := db.DB()
		if err != nil || pool == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "not_ready",
			})
			return
		}

		ctx, cancel := context.WithTimeout(
			c.Request.Context(),
			time.Second,
		)
		defer cancel()

		if err := pool.PingContext(ctx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": "not_ready",
			})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"status": "ok",
		})
	}
}
