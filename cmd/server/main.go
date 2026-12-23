package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"gostream/internal/config"
	"gostream/internal/health"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gostream/internal/auth"
	"gostream/internal/breaker"
	"gostream/internal/database"
	"gostream/internal/feed"
	"gostream/internal/follow"
	"gostream/internal/httpx"
	"gostream/internal/notification"
	"gostream/internal/observe"
	"gostream/internal/ratelimit"
	"gostream/internal/user"
	"gostream/internal/video"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func main() {
	// 本地可以使用 .env；没有这个文件时，允许使用进程环境变量
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatal("加载 .env 失败")
	}
	// 日志写成 JSON（一行一条），级别来自 GOSTREAM_LOG_LEVEL；设成默认以后，log.Printf 写的也会变成 JSON。
	logger, err := observe.NewJSONLogger(os.Stdout, os.Getenv("GOSTREAM_LOG_LEVEL"))
	if err != nil {
		log.Fatal(err)
	}
	slog.SetDefault(logger)
	// 使用 目前实际保存的 YAML路径
	cfg, err := config.Load("internal/config/config.yaml")
	if err != nil {
		log.Fatal(err)
	}
	secret := []byte(cfg.Auth.JWTSecret)

	feedCursor, err := feed.NewCursorCodec([]byte(cfg.Auth.FeedCursorSecret))
	if err != nil {
		log.Fatal("初始化 Feed 游标失败")
	}
	db, err := database.OpenGORM(cfg.Database.DSN, databasePool(cfg.Database))
	if err != nil {
		log.Fatal("连接数据库失败，请检查配置和 MySQL 服务")
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	// 本进程的指标仓库：HTTP 指标由路由上的 Metrics 中间件记录，最新流时间线的指标由 Feed 服务记录，
	// Redis 熔断器、连接池、Go 运行时和进程的指标由仓库自己收集，都从调试端口的 /metrics 读出去。
	registry := observe.NewRegistry()
	redisClient := openRedis(cfg.Redis, registry)
	if redisClient != nil {
		defer redisClient.Close()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 听通知要听到最后：收到停止信号以后还要处理一会儿请求，推送连接也还开着。
	listening, stopListening := context.WithCancel(context.Background())
	defer stopListening()
	self := newInstance(listening, redisClient)
	if self.objects, err = openObjects(listening, cfg.Storage.Objects); err != nil {
		log.Fatal(err)
	}
	// 点赞队列到最后才关：收到停止信号以后，还在处理的点赞请求要用它。
	likes, closeLikes := newLikeQueue(cfg.AMQP, registry)
	defer closeLikes()
	router := newRouter(db, secret, feedCursor, cfg.Storage, redisClient, cfg.Auth.SecureCookie == "true", self, likes, newAppMetrics(registry, sqlDB))
	// 只有从网关来的请求，才相信它说的客户端 IP。限流和访问日志都要用。
	if err := router.SetTrustedProxies(cfg.HTTP.TrustedProxies); err != nil {
		log.Fatal("网关地址（GOSTREAM_TRUSTED_PROXIES）不正确")
	}
	keepAssets(listening, redisClient, webRoot)
	server := newServer(cfg.HTTP.Addr, router, self.hub)
	debugServer, err := startDebugServer(cfg.Debug.Addr, observe.NewDebugHandler(registry))
	if err != nil {
		log.Fatal(err)
	}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.Printf("GoStream Gin HTTP 服务监听 %s", cfg.HTTP.Addr)
	select {
	case err := <-failed:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP 服务停止: %v", err)
		}
	case <-ctx.Done():
		stop() // 等不及的话，再按一次 Ctrl+C 就直接退出
		drain(server, &self.gate, cfg.HTTP)
		// 调试端口最后关：停机的这段时间里，还能用它看进程在做什么。
		if debugServer != nil {
			debugServer.Close()
		}
	}
}

// appMetrics 是路由要用的指标：HTTP 请求的（中间件记录）、最新流时间线和关注流收件箱的（Feed 服务记录）、
// 点赞的（点赞服务记录）。
type appMetrics struct {
	http     *observe.HTTPMetrics
	timeline *observe.TimelineMetrics
	inboxes  *observe.InboxMetrics
	likes    *observe.LikeMetrics
}

// observe 的实现要满足 feed、video 定义的接口；写错方法名时在这里编译失败，而不是到运行时。
var (
	_ feed.TimelineMetrics = (*observe.TimelineMetrics)(nil)
	_ feed.InboxMetrics    = (*observe.InboxMetrics)(nil)
	_ video.LikeMetrics    = (*observe.LikeMetrics)(nil)
)

// newAppMetrics 在 reg 上建 HTTP、最新流时间线、关注流收件箱和点赞的指标。db 不为 nil 时再加连接池的统计（go_sql_*，标签
// db_name="gostream"）：打开、使用中、空闲的连接数，排队等连接的次数和时间，以及因为空闲已满、空闲太久、
// 用够时长而关掉的连接数。
func newAppMetrics(reg prometheus.Registerer, db *sql.DB) *appMetrics {
	if db != nil {
		reg.MustRegister(collectors.NewDBStatsCollector(db, "gostream"))
	}
	return &appMetrics{
		http:     observe.NewHTTPMetrics(reg),
		timeline: observe.NewTimelineMetrics(reg),
		inboxes:  observe.NewInboxMetrics(reg),
		likes:    observe.NewLikeMetrics(reg),
	}
}

// databasePool 把配置里的连接池参数交给 database 包。
func databasePool(cfg config.DatabaseConfig) database.Pool {
	return database.Pool{MaxOpen: cfg.MaxOpenConns, MaxIdle: cfg.MaxIdleConns, MaxLifetime: cfg.ConnMaxLifetime, MaxIdleTime: cfg.ConnMaxIdleTime}
}

// startDebugServer 在 addr 上开调试端口（/metrics 和 /debug/pprof）；addr 为空表示不开，返回 nil。
// 先 Listen 再到后台 Serve：端口被占用时启动直接失败，不会出现"以为开了其实没开"。
// 写超时 30 秒，用来限住读得很慢的客户端。pprof 按 ?seconds= 采样时（CPU、trace、差值 profile），
// 会自己把这次响应的写截止时间延长 seconds 秒，所以采样时长不受写超时限制。
func startDebugServer(addr string, handler http.Handler) (*http.Server, error) {
	if addr == "" {
		return nil, nil
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("调试端口 %s 打不开: %w", addr, err)
	}
	server := &http.Server{
		Addr:              listener.Addr().String(), // 实际监听的地址（端口写 0 时由系统分配）
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("调试端口停止", "error", err)
		}
	}()
	slog.Info("调试端口已打开（/metrics 和 /debug/pprof），只应对本机或受信任的网络开放", "addr", server.Addr)
	return server, nil
}

// openRedis 创建可选的 Redis 客户端（缓存、限流计数、登录会话、新通知提示和分片上传会话）：未配置时返回 nil，限流和会话改存本进程内存；
// 连不上只记录日志，之后各功能分别降级：缓存直接读 MySQL，限流单机计数，登录、刷新、退出和分片上传返回 503，新通知等 Redis 恢复后补发提示。
// 客户端装了熔断器（指标注册在 reg 上）：Redis 连续出错以后，一段时间内不再访问它，请求不用每次都等满超时。
func openRedis(cfg config.RedisConfig, reg prometheus.Registerer) *redis.Client {
	if cfg.Addr == "" {
		log.Printf("未配置 Redis：缓存关闭，限流计数和登录会话只存在本进程内存里（API 重启后需要重新登录），新通知不实时推送，没有分片上传")
		return nil
	}
	client := newRedisClient(cfg.Addr, cfg.Password)
	client.AddHook(breaker.RedisHook{Breaker: newRedisBreaker(reg)})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		log.Printf("Redis 暂不可用：缓存直接读 MySQL，限流改为单机计数，登录、刷新、退出和分片上传会返回 503: %v", err)
	} else {
		log.Printf("已连接 Redis %s（缓存、限流计数、登录会话、新通知提示和分片上传会话）", cfg.Addr)
	}
	return client
}

// newRedisClient 的配置原则：缓存不能比直接查数据库更慢，超时要短、失败不重试，出问题就尽快降级。
func newRedisClient(addr, password string) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     password,
		DialTimeout:  time.Second,
		ReadTimeout:  300 * time.Millisecond,
		WriteTimeout: 300 * time.Millisecond,
		MaxRetries:   -1, // 命令失败不重试
		// 建连失败也只试一次：默认会试 5 次、每次间隔 100ms，Redis 停掉时每次缓存操作要多等约 0.4 秒。
		// 这个字段 <= 0 都按默认 5 次处理，所以要明确写 1。
		DialerRetries: 1,
	})
}

// requestTimeout 是普通请求的截止时间。正常情况下这些请求几毫秒就完成，碰到 10 秒只会是依赖卡住了：
// 到点放弃，占着的数据库连接和 goroutine 就放开了，不会越积越多。
const requestTimeout = 10 * time.Second

// longRequests 是不设截止时间的路由：推送连接要一直开着；上传要等客户端把文件传完，慢的网络上会超过 10 秒；
// 合并有自己的超时（video.ChunkMergeTimeout），而且故意不随请求取消。
var longRequests = map[string]bool{
	"/notifications/stream":               true,
	"/uploads/videos":                     true,
	"/uploads/covers":                     true,
	"/uploads/sessions/:id/chunks/:index": true,
	"/uploads/sessions/:id/complete":      true,
}

// longRequest 说明一个请求要不要跳过截止时间：上面这些路由，以及 /media 下的视频、封面文件（大文件下载可能很久）。
func longRequest(c *gin.Context) bool {
	route := c.FullPath()
	return longRequests[route] || strings.HasPrefix(route, "/media/")
}

// webRoot 是编译好的页面。
const webRoot = "web/dist"

// newRouter 注册所有路由。没有 Redis 时不注册分片上传；self 里没有 hub（没有 Redis）时不注册推送连接，前端得到 404 后只轮询；
// self 里有对象存储时上传的文件都放进去，没有时放在 storage 的目录里；
// likes 为 nil（没有配置 RabbitMQ）时点赞直接写 MySQL；metrics 为 nil（多数测试）时不记指标。
// /metrics 和 /debug/pprof 不在这里：它们只在调试端口上。
func newRouter(db *gorm.DB, secret []byte, feedCursor *feed.CursorCodec, storage config.StorageConfig, redisClient *redis.Client, secureCookie bool, self *instance, likes video.LikeQueue, metrics *appMetrics) *gin.Engine {
	router := gin.New()
	if self == nil {
		self = &instance{}
	}
	// 顺序要紧：请求 ID 最先，后面每一层（包括日志）才拿得到；访问日志和指标在 panic 恢复外面，
	// panic 变成的 500 也会被记下来、被计数。日志用 slog 的默认 logger，main 里已经设成 JSON。
	logger := slog.Default()
	router.Use(observe.RequestID(), observe.AccessLog(logger))
	// 同 videoCache：不记指标时要传无类型的 nil 接口，不能把 nil 指针装进去。
	var timelineMetrics feed.TimelineMetrics
	var inboxMetrics feed.InboxMetrics
	var likeMetrics video.LikeMetrics
	if metrics != nil {
		router.Use(observe.Metrics(metrics.http))
		timelineMetrics = metrics.timeline
		inboxMetrics = metrics.inboxes
		likeMetrics = metrics.likes
	}
	router.Use(observe.Recovery(logger))
	router.SetTrustedProxies(nil)
	router.MaxMultipartMemory = 8 * 1024 * 1024
	// 截止时间要在请求体限制外面：Timeout 在请求结束时把原来的请求放回去，BodyLimit 要在这之前，
	// 用它看到的那个请求删掉 multipart 的临时文件。
	router.Use(httpx.Timeout(requestTimeout, longRequest))
	router.Use(httpx.BodyLimit(101 * 1024 * 1024))

	// 登录会话：有 Redis 时存进 Redis（所有实例共用，重启不丢）；没有 Redis 时存在本进程内存（重启后要重新登录）。
	var sessions auth.SessionStore = auth.NewMemorySessionStore()
	if redisClient != nil {
		sessions = &auth.RedisSessionStore{Client: redisClient}
	}
	userRepository := &user.GORMRepository{DB: db}
	userService := user.NewUserService(userRepository)
	users := &user.UserHandler{
		JWTSecret:    secret,
		Service:      userService,
		Sessions:     sessions,
		SecureCookie: secureCookie,
	}
	// 没有 Redis 时必须传"无类型的 nil"接口；把 nil 指针装进接口会让 cache != nil 成立。
	var videoCache video.VideoCache
	var latestTimeline feed.LatestTimeline
	if redisClient != nil {
		if self.videos == nil {
			self.videos = newVideoCache(redisClient) // 测试里没有经过 newInstance，听不到别的实例的通知
		}
		videoCache = self.videos
		// 首页时间线：缓存最新 500 条。作品发布时加进去、删除时删掉；1 分钟过期后整条重建，纠正偏差。
		latestTimeline = &feed.RedisTimeline{Client: redisClient, Size: 500, TTL: time.Minute}
	}
	feedRepository := &feed.GORMRepository{DB: db}
	feedService := feed.NewService(feedRepository, feedCursor, latestTimeline, timelineMetrics)
	// 关注流：关注的人多的读者从 Redis 收件箱读，worker 负责往里推；关注新的人以后删掉收件箱。
	var followingFeed follow.FollowingFeed
	if redisClient != nil {
		inboxes := feed.NewInboxes(feedRepository, feed.NewRedisInbox(redisClient), inboxMetrics)
		feedService.UseInboxes(inboxes)
		followingFeed = inboxes
	}
	feedHandler := feed.NewHandler(feedService)
	videoService := video.NewVideoService(&video.GORMVideoRepository{DB: db}, videoCache)
	var assets *httpx.AssetArchive
	if redisClient != nil {
		videoService.UseNotices(&video.RedisNotices{Client: redisClient})
		assets = newAssetArchive(redisClient)
	}
	videos := &video.Handler{DB: db, UploadDir: storage.VideoDir, CoverDir: storage.CoverDir,
		CommentService: video.NewCommentService(&video.SQLCommentRepository{DB: db}),
		// 点赞前先查视频在不在，用的是和详情页一样的缓存
		LikeService:  video.NewLikeService(&video.SQLLikeRepository{DB: db}, videoService, likes, likeMetrics),
		VideoService: videoService,
		LatestFeed:   latestFeed{service: feedService}, // 发布、删除作品后增量更新首页时间线
	}
	if self.objects != nil {
		videos.Files = video.ObjectFiles{Objects: self.objects}
	}
	followRepository := &follow.GORMRepository{DB: db}
	followService := follow.NewService(followRepository, followingFeed)
	followHandler := follow.NewHandler(followService)
	// 通知由 worker 写入，这里只读和标记已读；每个请求只能看到、改动当前登录用户自己的通知。
	notifications := notification.NewHandler(notification.NewService(&notification.GORMRepository{DB: db}))
	// 每个需要登录的请求都要验签名，并确认会话还在：退出登录后，这个会话签发的 access token 立刻失效。
	jwt := auth.JWTAuth(secret, sessions)
	// 限流：有 Redis 时所有实例共用计数，Redis 出错就降级为单机计数；没有 Redis 时只做单机计数。
	var limiter ratelimit.Limiter = ratelimit.NewLocalLimiter()
	if redisClient != nil {
		limiter = &ratelimit.FailoverLimiter{Primary: &ratelimit.RedisLimiter{Client: redisClient}, Fallback: limiter}
	}
	loginLimit := ratelimit.Middleware(limiter, ratelimit.Rule{Name: "login", Limit: 10, Window: time.Minute}, ratelimit.ByIP)
	registerLimit := ratelimit.Middleware(limiter, ratelimit.Rule{Name: "register", Limit: 10, Window: time.Hour}, ratelimit.ByIP)
	// 写操作共用一个额度，并且要排在 jwt 后面：按 jwt 放进上下文的用户 ID 计数。
	writeLimit := ratelimit.Middleware(limiter, ratelimit.Rule{Name: "write", Limit: 60, Window: time.Minute}, ratelimit.ByUser)
	// 正常每个标签页约 15 分钟刷新一次；这个上限只挡住拿 refresh token 来回猜的请求。
	refreshLimit := ratelimit.Middleware(limiter, ratelimit.Rule{Name: "refresh", Limit: 30, Window: time.Minute}, ratelimit.ByIP)
	router.GET("/healthz", health.Live)
	router.GET("/healthz/mysql", health.MySQL(db))
	router.GET("/readyz", self.gate.Ready)
	router.GET("/feed", auth.OptionalJWTAuth(secret, sessions), feedHandler.ListLatest)
	router.GET("/feed/following", jwt, feedHandler.ListFollowing)
	router.POST("/users", registerLimit, users.CreateUser)
	router.POST("/login", loginLimit, users.Login)
	router.POST("/auth/refresh", refreshLimit, users.Refresh)
	router.POST("/auth/logout", users.Logout)
	router.GET("/me", jwt, users.Me)
	router.POST("/videos", jwt, writeLimit, videos.Publish)
	router.GET("/videos", videos.List)
	router.GET("/videos/:id", videos.GetByID)
	router.GET("/me/videos", jwt, videos.ListMine)
	router.DELETE("/videos/:id", jwt, writeLimit, videos.Delete)
	router.POST("/uploads/videos", jwt, writeLimit, videos.Upload)
	router.POST("/uploads/covers", jwt, writeLimit, videos.UploadCover)
	if redisClient != nil {
		// 分片上传的会话存在 Redis 里（所有实例共用，到期自动删除）。合并好的视频在 uploads 表里记一条 pending 记录，
		// 之后和普通上传一样发布。没有 Redis 就不提供分片上传，页面只用上面的普通上传。
		sessions, uploads := &video.RedisChunkStore{Client: redisClient}, &video.SQLUploadRepository{DB: db}
		// 分片单独一个额度：和写操作共用每分钟 60 次的话，传一个 1 GiB 的文件（205 片）至少要 3 分半钟，期间也点不了赞。
		chunkLimit := ratelimit.Middleware(limiter, ratelimit.Rule{Name: "chunk", Limit: 300, Window: time.Minute}, ratelimit.ByUser)
		var chunkUploads *video.ChunkHandler
		if self.objects != nil {
			// 页面要到每一片的上传地址，直接传给对象存储，视频的内容不经过 API。
			chunkUploads = video.NewDirectUploadHandler(video.NewDirectUploadService(sessions, uploads, self.objects))
			router.POST("/uploads/sessions/:id/parts/:index", jwt, chunkLimit, chunkUploads.SignChunk)
		} else {
			// 分片传给 API，存在 storage.ChunkDir，合并好的视频放进 storage.VideoDir。
			chunkUploads = video.NewChunkHandler(video.NewChunkService(sessions, uploads, storage.ChunkDir, storage.VideoDir))
		}
		router.POST("/uploads/sessions", jwt, writeLimit, chunkUploads.Start)
		router.GET("/uploads/sessions/:id", jwt, chunkUploads.Status)
		router.PUT("/uploads/sessions/:id/chunks/:index", jwt, chunkLimit, chunkUploads.UploadChunk)
		router.DELETE("/uploads/sessions/:id", jwt, writeLimit, chunkUploads.Cancel)
		// 合并用写操作额度：每个上传只需要合并一次。
		router.POST("/uploads/sessions/:id/complete", jwt, writeLimit, chunkUploads.Complete)
	}
	router.PUT("/videos/:id/like", jwt, writeLimit, videos.Like)
	router.GET("/videos/:id/like", jwt, videos.GetLikeStatus)
	router.DELETE("/videos/:id/like", jwt, writeLimit, videos.UnLike)
	router.POST("/videos/:id/comments", jwt, writeLimit, videos.CreateComment)
	router.GET("/videos/:id/comments", videos.ListComments)
	router.DELETE("/comments/:id", jwt, writeLimit, videos.DeleteComment)
	router.PUT("/users/:id/follow", jwt, writeLimit, followHandler.Follow)
	router.GET("/users/:id/follow", jwt, followHandler.GetStatus)
	router.DELETE("/users/:id/follow", jwt, writeLimit, followHandler.Unfollow)
	router.GET("/notifications", jwt, notifications.List)
	router.GET("/notifications/unread-count", jwt, notifications.UnreadCount)
	if self.hub != nil {
		// 推送连接一直不结束：有新通知时写一行提示，页面再来查未读数；心跳时复查会话。
		router.GET("/notifications/stream", jwt, notification.NewStreamHandler(self.hub, sessions).Stream)
	}
	router.PUT("/notifications/read", jwt, writeLimit, notifications.MarkAllRead)
	router.PUT("/notifications/:id/read", jwt, writeLimit, notifications.MarkRead)
	httpx.RegisterWeb(router, webRoot, assets)
	if self.objects == nil { // 有对象存储时，网关把 /media/ 直接转给它
		httpx.RegisterMedia(router, "/media/videos", videos.UploadDir)
		httpx.RegisterMedia(router, "/media/covers", videos.CoverDir)
	}
	return router
}
