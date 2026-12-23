package httpx

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Vue uses hash routes, so unknown API paths keep their real 404 responses.
// Only compiled files are served; source code and node_modules stay private.
//
// archive has the files of other versions, see AssetArchive; nil means only this version's.
func RegisterWeb(router *gin.Engine, root string, archive *AssetArchive) {
	index := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.File(filepath.Join(root, "index.html"))
	}
	router.GET("/", index)
	router.HEAD("/", index)
	asset := serveAsset(filepath.Join(root, "assets"), archive)
	router.GET("/assets/*filepath", asset)
	router.HEAD("/assets/*filepath", asset)
	router.StaticFile("/cover.svg", filepath.Join(root, "cover.svg"))
}

// serveAsset 先给自己这个版本的文件，没有再去存档里找别的版本的。
// 文件名带着内容的哈希，同一个名字的内容永远不变，所以让浏览器存一年，不用再来问；找不到的回答不能存，
// 否则浏览器会一直以为它不存在。
func serveAsset(dir string, archive *AssetArchive) gin.HandlerFunc {
	return func(c *gin.Context) {
		name := strings.TrimPrefix(c.Param("filepath"), "/")
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			assetNotFound(c)
			return
		}
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
			c.File(path)
			return
		}
		if archive == nil {
			assetNotFound(c)
			return
		}
		data, err := archive.Load(c.Request.Context(), name)
		if err != nil {
			slog.WarnContext(c.Request.Context(), "找不到别的版本的页面文件", "error", err)
		}
		if data == nil {
			assetNotFound(c)
			return
		}
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(c.Writer, c.Request, name, time.Time{}, bytes.NewReader(data))
	}
}

func assetNotFound(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusNotFound)
}
