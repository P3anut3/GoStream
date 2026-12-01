package video

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

// chunkFileName 是第 index 片在会话目录里的文件名，比如 3.part。
func chunkFileName(index int) string {
	return strconv.Itoa(index) + ".part"
}

// saveChunk 把第 index 片保存进会话目录 dir：先写临时文件，边写边算 MD5；
// 长度正好是 size、MD5 等于 digest，才改名成正式文件。改名是原子的：
// 任何时候 3.part 要么是完整的旧版本，要么是完整的新版本，不会是写了一半的。
func saveChunk(dir string, index int, size int64, digest string, body io.Reader) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("创建分片目录失败: %w", err)
	}
	// 临时文件和正式文件放在同一个目录：改名只有在同一个文件系统里才是原子的。
	// 名字带随机后缀，两个请求同时传同一片，也不会写进同一个临时文件。
	tmp, err := os.CreateTemp(dir, strconv.Itoa(index)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时分片失败: %w", err)
	}
	// 改名成功以后临时文件已经不在了，这里删除什么也不做；失败的时候由它清掉临时文件。
	defer os.Remove(tmp.Name())

	hash := md5.New()
	// 最多读 size+1 字节：读到第 size+1 个字节就知道太长了，不用把整个请求体读完。
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, size+1))
	// 不管写没写成功都先关掉文件：Windows 上打开着的文件删不掉，也改不了名。
	closeErr := tmp.Close()
	if copyErr != nil {
		return fmt.Errorf("接收分片失败: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("写入分片失败: %w", closeErr)
	}
	if written != size {
		return fmt.Errorf("%w：第 %d 片应该正好是 %d 字节", ErrInvalidChunkSize, index, size)
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return ErrChunkMD5Mismatch
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, chunkFileName(index))); err != nil {
		return fmt.Errorf("保存分片失败: %w", err)
	}
	return nil
}

// sniffMP4 读文件开头最多512 字节， 用和普通上传一样的办法判断是不是MP4；不是则返回 ErrNotMP4。
func sniffMP4(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("打开第 0 片失败: %w", err)
	}
	defer file.Close()
	header := make([]byte, 512)
	n, err := io.ReadFull(file, header)
	// 文件不到 512 字节时 ReadFull 返回 EOF 或 ErrUnexpectedEOF，这不算错，只检查读到的部分。
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return fmt.Errorf("读取文件头失败: %w", err)
	}
	if http.DetectContentType(header[:n]) != "video/mp4" {
		return ErrNotMP4
	}
	return nil
}

// appendChunk 把 path 这一片接到 w 后面。和保存分片时一样，最多读 length +1 字节；
// 读到 length +1 个字节就知道这一片太长了。长度不是 length 时返回 ErrMergedFileMismatch。
func appendChunk(w io.Writer, path string, length int64) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("分片打开失败: %w", err)
	}
	defer file.Close()
	n, err := io.Copy(w, io.LimitReader(file, length+1))
	if err != nil {
		return fmt.Errorf("分片读取失败: %w", err)
	}
	if n != length {
		return fmt.Errorf("%w：%s 有 %d 字节，应该是 %d 字节", ErrMergedFileMismatch, filepath.Base(path), n, length)
	}
	return nil
}

// mergeChunks 把会话目录 dir 里的 0.part、1.part ... 按顺序拼进同一个目录里的临时文件，边写边算 MD5, 返回临时文件的路径。
// 第 0 片的开头能识别成 MP4，每一片长度和整个文件的 MD5 都要和 会话里记的一样
// 否则 删掉临时文件、返回错误。ctx 结束时(合并超时) 在两片之间停下。
func mergeChunks(ctx context.Context, dir string, session ChunkSession) (string, error) {
	//先看文件头：不是MP4 就不用把整个文件拼一遍
	if err := sniffMP4(filepath.Join(dir, chunkFileName(0))); err != nil {
		return "", err
	}
	// 临时文件放到会话自己的目录，不放视频目录：/media/videos 会返回视频目录里的任何文件。
	tmp, err := os.CreateTemp(dir, "merge-*.tmp")
	if err != nil {
		return "", fmt.Errorf("创建合并文件失败: %w", err)
	}
	merged := false
	defer func() {
		if !merged { // 失败时关掉并删掉这个临时文件；Windows 上要先关掉才删的掉
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	hash := md5.New()
	w := io.MultiWriter(tmp, hash)
	for index := range session.Chunks {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("合并没有做完: %w", err)
		}
		if err := appendChunk(w, filepath.Join(dir, chunkFileName(index)), chunkLength(session, index)); err != nil {
			return "", err
		}
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("写入合并文件失败: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != session.MD5 {
		return "", fmt.Errorf("%w：整个文件的 MD5 不一样", ErrMergedFileMismatch)
	}
	merged = true
	return tmp.Name(), nil
}
