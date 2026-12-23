package httpx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/redis/go-redis/v9"
)

// AssetArchive 在 Redis 里留着每个版本的页面文件（脚本和样式），这样任何一个实例都拿得出别的版本的。
//
// 滚动发布时新旧两个版本同时在线：页面是新实例给的，它要的脚本却可能问到旧实例，旧实例没有，打开就是白页。
// 发布前就打开着的页面也一样：之后点进详情页，要的是旧版本的文件。文件名里带着内容的哈希，不同版本不会重名，
// 放在一起就行。一个版本不到 200 KB，平时没有人来读：实例自己有的文件从自己的磁盘上给。
type AssetArchive struct {
	Client *redis.Client
	TTL    time.Duration // 最后一次 Save 以后再留多久
}

const assetKey = "gostream:web:asset:v1:"

// Save 把 dir 里的文件都存进 Redis；已经有的内容一样，等于续期。
func (a *AssetArchive) Save(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("读取页面文件失败: %w", err)
	}
	pipe := a.Client.Pipeline()
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return fmt.Errorf("读取页面文件失败: %w", err)
		}
		pipe.Set(ctx, assetKey+entry.Name(), data, a.TTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("保存页面文件失败: %w", err)
	}
	return nil
}

// Load 取出一个文件；没有时返回 nil，不算出错。
func (a *AssetArchive) Load(ctx context.Context, name string) ([]byte, error) {
	data, err := a.Client.Get(ctx, assetKey+name).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取存档的页面文件失败: %w", err)
	}
	return data, nil
}
