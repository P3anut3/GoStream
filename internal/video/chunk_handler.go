package video

import (
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// ChunkHandler 提供分片上传的接口；这些路由都要挂在 JWT 中间件后面。
type ChunkHandler struct {
	service *ChunkService
}

func NewChunkHandler(service *ChunkService) *ChunkHandler {
	return &ChunkHandler{service: service}
}

// Start 处理 POST /uploads/sessions：{"filename","size","md5"} → 201 和新建的会话。
func (h *ChunkHandler) Start(c *gin.Context) {
	userID, ok := currentUserID(c)
	if !ok {
		return
	}
	var req struct {
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
		MD5      string `json:"md5"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误"})
		return
	}
	session, err := h.service.Start(c.Request.Context(), userID, req.Filename, req.Size, req.MD5)
	switch {
	case errors.Is(err, ErrInvalidFilename), errors.Is(err, ErrInvalidFileSize), errors.Is(err, ErrInvalidMD5):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, ErrTooManyChunkSessions):
		c.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
	case err != nil:
		// 剩下的错误来自 Redis（连不上、超时）：不把内部错误告诉客户端，让它稍后再试。
		log.Printf("创建上传会话失败: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.JSON(http.StatusCreated, chunkSessionJSON(session))
	}
}

// Status 处理 GET /uploads/sessions/:id：会话和已经收到的分片，页面刷新后靠它续传。
func (h *ChunkHandler) Status(c *gin.Context) {
	userID, ok := currentUserID(c)
	if !ok {
		return
	}
	noStore(c)
	session, err := h.service.Status(c.Request.Context(), userID, c.Param("id"))
	switch {
	case errors.Is(err, ErrChunkSessionNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case err != nil:
		log.Printf("查询上传会话失败: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.JSON(http.StatusOK, chunkSessionJSON(session))
	}
}

// chunkSessionJSON 是返回给客户端的会话：不带用户 ID，过期时间统一写成 UTC 的 RFC 3339。
func chunkSessionJSON(session ChunkSession) gin.H {
	received := session.Received
	if received == nil { // nil 切片会编码成 null，前端要的是 []
		received = []int{}
	}
	return gin.H{
		"session_id": session.ID,
		"filename":   session.Filename,
		"size":       session.Size,
		"chunk_size": session.ChunkSize,
		"chunks":     session.Chunks,
		"md5":        session.MD5,
		"received":   received,
		"state":      session.State,
		"expires_at": session.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

// currentUserID 取出 JWT 中间件放进上下文的用户 ID；返回 false 时错误响应已经写好。
func currentUserID(c *gin.Context) (uint64, bool) {
	value, exists := c.Get("userID")
	userID, ok := value.(uint64)
	if !exists || !ok || userID == 0 {
		// 走到这里说明路由漏挂了 JWT 中间件，是服务端的问题，所以返回 500 而不是 401
		c.JSON(http.StatusInternalServerError, gin.H{"error": "请求中缺少有效的用户身份"})
		return 0, false
	}
	return userID, true
}

// noStore：同一个地址，不同的人看到的内容不同，不能被共享缓存保存。
func noStore(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Vary", "Authorization")
}
