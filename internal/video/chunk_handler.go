package video

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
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
		slog.ErrorContext(c.Request.Context(), "创建上传会话失败", "error", err)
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
		slog.ErrorContext(c.Request.Context(), "查询上传会话失败", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.JSON(http.StatusOK, chunkSessionJSON(session))
	}
}

// UploadChunk 处理 PUT /uploads/sessions/:id/chunks/:index：请求体是这一片的原始字节，
// 请求头 X-Chunk-MD5 是这一片的 MD5。成功返回 204，同一片再传一次也是 204。
func (h *ChunkHandler) UploadChunk(c *gin.Context) {
	userID, ok := currentUserID(c)
	if !ok {
		return
	}
	index, err := strconv.Atoi(c.Param("index"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": ErrInvalidChunkIndex.Error()})
		return
	}
	err = h.service.UploadChunk(c.Request.Context(), userID, c.Param("id"), index, c.GetHeader("X-Chunk-MD5"), c.Request.Body)
	switch {
	case errors.Is(err, ErrChunkSessionNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, ErrChunkSessionNotUploading):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, ErrInvalidChunkIndex), errors.Is(err, ErrInvalidMD5), errors.Is(err, ErrInvalidChunkSize), errors.Is(err, ErrChunkMD5Mismatch):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case err != nil:
		// 剩下的错误来自 Redis 或磁盘：原始错误只写进日志，客户端稍后重传这一片。
		slog.ErrorContext(c.Request.Context(), "保存分片失败", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.Status(http.StatusNoContent)
	}
}

// Cancel 处理 DELETE /uploads/sessions/:id：删掉会话和已经收到的分片，空出名额。成功返回 204。
func (h *ChunkHandler) Cancel(c *gin.Context) {
	userID, ok := currentUserID(c)
	if !ok {
		return
	}
	err := h.service.Cancel(c.Request.Context(), userID, c.Param("id"))
	switch {
	case errors.Is(err, ErrChunkSessionNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, ErrChunkSessionNotUploading):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case err != nil:
		slog.ErrorContext(c.Request.Context(), "取消上传失败", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.Status(http.StatusNoContent)
	}
}

// Complete 处理 POST /uploads/sessions/:id/complete: 把分片合并成视频，返回和普通上传一样的结果，之后照常发布
// 已经合并好的会话再调用一次，返回同样的结果。
func (h *ChunkHandler) Complete(c *gin.Context) {
	userID, ok := currentUserID(c)
	if !ok {
		return
	}
	merged, err := h.service.Complete(c.Request.Context(), userID, c.Param("id"))
	switch {
	case errors.Is(err, ErrChunkSessionNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, ErrChunksMissing), errors.Is(err, ErrChunkSessionMerging):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, ErrMergedFileMismatch):
		// 哪一片、差多少只写进日志；客户端能做的只有重新上传。
		slog.InfoContext(c.Request.Context(), "合并出来的文件没有通过校验", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": ErrMergedFileMismatch.Error()})
	case errors.Is(err, ErrNotMP4):
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": ErrNotMP4.Error()})
	case err != nil:
		// 剩下的错误来自 Redis、磁盘或 MySQL：原始错误只写进日志，会话已经放回 uploading，客户端稍后再试。
		slog.ErrorContext(c.Request.Context(), "合并分片失败", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "上传服务暂时不可用，请稍后再试"})
	default:
		c.JSON(http.StatusOK, gin.H{
			"filename":   merged.Filename,
			"saved_name": merged.SavedName,
			"size":       merged.Size,
			"play_url":   "/media/videos/" + merged.SavedName,
		})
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
