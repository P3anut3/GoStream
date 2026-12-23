package video

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"time"
)

// MediaFiles 保存视频和封面的文件。
//
//   - DiskFiles 放在本机磁盘上：只有一个 API 实例时用。
//   - ObjectFiles 放进对象存储：几个实例都能用，实例可以随时增减、替换，文件不受影响。
type MediaFiles interface {
	// Save 保存一个文件，返回给它起的名字：32 个随机的十六进制字符加扩展名。src 要停在文件开头。
	Save(ctx context.Context, fileType, extension string, src io.ReadSeeker) (string, error)
	// Remove 删除 upload 记着的文件，upload 的状态必须是 deleting；文件本来就不在也算成功。
	Remove(ctx context.Context, upload Upload) error
}

// 编译期检查：两个实现的方法签名对不上时，这里直接编译失败。
var (
	_ MediaFiles = DiskFiles{}
	_ MediaFiles = ObjectFiles{}
)

// DiskFiles 把文件放在本机的两个目录里。
type DiskFiles struct {
	VideoDir string
	CoverDir string
}

func (f DiskFiles) Save(_ context.Context, fileType, extension string, src io.ReadSeeker) (string, error) {
	switch fileType {
	case "video":
		return saveMedia(src, f.VideoDir, extension)
	case "cover":
		return saveMedia(src, f.CoverDir, extension)
	}
	return "", errors.New("不支持的上传文件类型")
}

func (f DiskFiles) Remove(_ context.Context, upload Upload) error {
	return removeUploadedFile(upload, f.VideoDir, f.CoverDir)
}

// ObjectWriter 是 ObjectFiles 要用的操作；objectstore.Store 实现它。
type ObjectWriter interface {
	Put(ctx context.Context, key, contentType string, body io.ReadSeeker) error
	Delete(ctx context.Context, key string) error
}

// ObjectFiles 把文件放进对象存储。对象名是 videos/ 或 covers/ 加上文件名，所以地址 /media/videos/xxx.mp4 不用变，
// 由网关转给存储。
type ObjectFiles struct {
	Objects ObjectWriter
}

func (f ObjectFiles) Save(ctx context.Context, fileType, extension string, src io.ReadSeeker) (string, error) {
	contentType, err := mediaContentType(extension)
	if err != nil {
		return "", err
	}
	name, err := newMediaName(extension)
	if err != nil {
		return "", err
	}
	if err := f.Objects.Put(ctx, objectKey(fileType, name), contentType, src); err != nil {
		return "", err
	}
	return name, nil
}

func (f ObjectFiles) Remove(ctx context.Context, upload Upload) error {
	if err := checkDeletable(upload); err != nil {
		return err
	}
	return f.Objects.Delete(ctx, objectKey(upload.FileType, upload.SavedName))
}

// MediaObject 返回一个已有的文件在对象存储里的名字和 Content-Type；名字不像系统起的那种时返回错误。
// 把磁盘上的文件搬进对象存储时用（cmd/copy-media）。
func MediaObject(fileType, savedName string) (key, contentType string, err error) {
	if err := checkDeletable(Upload{FileType: fileType, SavedName: savedName, Status: "deleting"}); err != nil {
		return "", "", err
	}
	contentType, err = mediaContentType(filepath.Ext(savedName))
	return objectKey(fileType, savedName), contentType, err
}

// objectKey 是一个上传的文件在桶里的名字，比如 videos/0123….mp4。
func objectKey(fileType, savedName string) string {
	return fileType + "s/" + savedName
}

// mediaContentType 按扩展名决定存储回答这个文件时的 Content-Type。扩展名是服务端检查过内容以后定的，不是客户端说的。
func mediaContentType(extension string) (string, error) {
	switch extension {
	case ".mp4":
		return "video/mp4", nil
	case ".jpg":
		return "image/jpeg", nil
	case ".png":
		return "image/png", nil
	}
	return "", errors.New("不支持的文件扩展名")
}

// files 是保存上传文件的地方；没有单独配置时放在 UploadDir 和 CoverDir。
func (h *Handler) files() MediaFiles {
	if h.Files != nil {
		return h.Files
	}
	return DiskFiles{VideoDir: h.UploadDir, CoverDir: h.CoverDir}
}

// discardFile 删掉刚保存、但是没能记进数据库的文件：没有记录，清理命令以后也找不到它。
// 请求可能已经被取消了，所以不跟着请求的 ctx 结束。
func (h *Handler) discardFile(ctx context.Context, fileType, savedName string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := h.files().Remove(ctx, Upload{FileType: fileType, SavedName: savedName, Status: "deleting"}); err != nil {
		slog.ErrorContext(ctx, "清理没有记录的上传文件失败", "file_type", fileType, "error", err)
	}
}
