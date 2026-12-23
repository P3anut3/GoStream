package main

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"gostream/internal/config"
	"gostream/internal/health"
	"gostream/internal/httpx"
	"gostream/internal/notification"
	"gostream/internal/objectstore"
	"gostream/internal/video"

	"github.com/redis/go-redis/v9"
)

// instance 是只属于这个 API 进程的东西，别的实例看不见：还接不接新请求、打开的推送连接、进程内的视频缓存。
// 其余的状态都在 MySQL、Redis 和 RabbitMQ 里，上传的文件在对象存储里，所以可以同时跑几个实例，随时换掉哪一个。
//
// nil 也能用（多数测试）：一直接新请求，没有推送连接，上传的文件放在本机磁盘上。
type instance struct {
	gate   health.Gate
	hub    *notification.Hub      // 没有 Redis 时是 nil：不开推送，页面每 60 秒查一次未读数
	videos *video.LocalVideoCache // 没有 Redis 时是 nil：不缓存视频
	// objects 是连到对象存储的客户端，里面的文件所有实例共用；没有配置对象存储时是 nil，文件放在本机磁盘上。
	objects *objectstore.Store
}

// newInstance 创建这个进程自己的东西，并开始从 Redis 听两件事，直到 ctx 结束：worker 说"谁有新通知"，
// 别的实例说"哪个视频刚发布或刚删除"。
func newInstance(ctx context.Context, redisClient *redis.Client) *instance {
	self := &instance{}
	if redisClient == nil {
		return self
	}
	self.hub = notification.NewHub()
	go (&notification.RedisSignals{Client: redisClient}).Listen(ctx, self.hub)
	self.videos = newVideoCache(redisClient)
	go (&video.RedisNotices{Client: redisClient}).Listen(ctx, self.videos)
	return self
}

// openObjects 准备好对象存储的客户端；没有配置时返回 nil。
// 桶在后台检查、不存在就建：存储暂时连不上时 API 照样启动，这段时间里只有上传不能用，别的功能不受影响。
func openObjects(ctx context.Context, cfg config.ObjectStorageConfig) (*objectstore.Store, error) {
	if cfg.Endpoint == "" {
		slog.Info("未配置对象存储：上传的视频和封面放在本机磁盘上，只适合一个 API 实例")
		return nil, nil
	}
	store, err := objectstore.New(objectstore.Config{Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey})
	if err != nil {
		return nil, err
	}
	go func() {
		for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
			err := store.EnsureBucket(ctx)
			if err == nil {
				slog.Info("对象存储可以用了", "endpoint", cfg.Endpoint, "bucket", cfg.Bucket)
				return
			}
			slog.Warn("对象存储暂不可用，上传会返回 503", "retry_in", wait.String(), "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
	return store, nil
}

// newVideoCache 返回两层的视频缓存：进程内 5 秒挡住热点，Redis 10 分钟；"不存在"标记只保留 30 秒。
func newVideoCache(redisClient *redis.Client) *video.LocalVideoCache {
	redisCache := &video.RedisVideoCache{Client: redisClient, TTL: 10 * time.Minute, Jitter: time.Minute, MissingTTL: 30 * time.Second}
	return video.NewLocalVideoCache(redisCache, 5*time.Second)
}

// newAssetArchive 返回各个版本页面文件的存档；最后一次续期以后再留 30 天。
func newAssetArchive(redisClient *redis.Client) *httpx.AssetArchive {
	return &httpx.AssetArchive{Client: redisClient, TTL: 30 * 24 * time.Hour}
}

// keepAssets 把 root 里这个版本的脚本和样式存进 Redis，以后每小时续一次期，直到 ctx 结束。
// 第一次存完（或者失败）才返回：开始接请求以后，页面随时可能向别的实例要这些文件。
// 存不进去只记日志：同一个版本的实例之间不靠它，只是发布期间可能有人打开页面时缺文件，刷新一次就好。
func keepAssets(ctx context.Context, redisClient *redis.Client, root string) {
	if redisClient == nil {
		return
	}
	archive := newAssetArchive(redisClient)
	save := func() {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := archive.Save(ctx, filepath.Join(root, "assets")); err != nil {
			slog.Warn("没能把这个版本的页面文件存进 Redis", "error", err)
		}
	}
	save()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				save()
			}
		}
	}()
}

// newServer 创建 HTTP 服务。Shutdown 只等连接空闲，而推送连接永远不会空闲，
// 所以关闭时先关掉 hub：每条推送连接看到槽被关闭就结束，Shutdown 才能很快完成。
func newServer(addr string, handler http.Handler, hub *notification.Hub) *http.Server {
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	if hub != nil {
		server.RegisterOnShutdown(hub.Close)
	}
	return server
}

// drain 让 server 停下来，不打断正在处理的请求。顺序要紧：
//  1. gate 先说"不接了"，/readyz 变成 503。网关每秒问一次，问到以后不再把新请求转过来；
//  2. 等 DrainDelay。网关发现之前，新请求还会来，照常处理。直接关端口的话，这一两秒里来的请求就失败了；
//  3. Shutdown：关端口，断开推送连接（页面会自己连到别的实例），其余的请求等它做完，最多等 ShutdownTimeout，
//     比如传到一半的分片、正在合并的视频。
func drain(server *http.Server, gate *health.Gate, cfg config.HTTPConfig) {
	gate.Close()
	if cfg.DrainDelay > 0 {
		slog.Info("准备停机：/readyz 已经改成 503，等网关不再转来新请求", "wait", cfg.DrainDelay.String())
		time.Sleep(cfg.DrainDelay)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		slog.Error("还有请求没做完，强行关闭", "waited", cfg.ShutdownTimeout.String(), "error", err)
		server.Close()
	}
}
