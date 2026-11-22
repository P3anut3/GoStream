package video

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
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
