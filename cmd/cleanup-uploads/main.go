package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"gostream/internal/config"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"gostream/internal/database"
	"gostream/internal/objectstore"
	"gostream/internal/video"

	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

type previewRepository interface {
	ListDeleting(context.Context, int) ([]video.Upload, error)
	ListExpiredPending(context.Context, time.Time, int) ([]video.Upload, error)
}

type cleanupRunner interface {
	RunOnce(context.Context, time.Time, int) (video.CleanupReport, error)
}

// chunkCleaner 找出并删除已经结束的分片上传留下的分片：磁盘上的目录用 video.ChunkCleanupService，
// 对象存储里的用 video.DirectCleanupService。
type chunkCleaner interface {
	FindLeftovers(ctx context.Context, now time.Time, limit int) ([]video.ChunkLeftover, error)
	RunOnce(ctx context.Context, now time.Time, limit int) (video.CleanupReport, error)
}

type cleanupRuntime struct {
	repository previewRepository
	runner     cleanupRunner
	// chunks 为 nil 表示没配 Redis：不知道哪些分片上传还在进行，就不碰留下的分片。
	chunks    chunkCleaner
	chunkNoun string // 留下的分片叫什么：分片目录，或者对象存储里的分片上传
	close     func()
}

const (
	noRedisMessage = "\n未配置 Redis：不知道哪些分片上传还在进行，跳过残留的%s。\n"
	chunkDirs      = "分片目录"
	objectUploads  = "分片上传（对象存储）"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, openRuntime)
	stop()
	os.Exit(code)
}

// run parses arguments before opening MySQL. The factory allows command tests
// to verify preview/execute selection without touching application data.
func run(parent context.Context, args []string, out, errOut io.Writer, open func() (cleanupRuntime, error)) int {
	flags := flag.NewFlagSet("cleanup-uploads", flag.ContinueOnError)
	flags.SetOutput(errOut)
	execute := flags.Bool("execute", false, "实际执行一轮清理；默认仅预览")
	limit := flags.Int("limit", 100, "每类上限（1～1000），一轮最多处理三倍此数量")
	timeout := flags.Duration("timeout", 30*time.Second, "本轮查询和清理的超时时间，例如 30s、2m")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *limit < 1 || *limit > 1000 || *timeout <= 0 {
		fmt.Fprintln(errOut, "参数错误：不接受位置参数，limit 必须为 1～1000，timeout 必须大于 0")
		return 2
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	runtime, err := open()
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	defer runtime.close()
	now := time.Now()
	before := now.Add(-24 * time.Hour)
	fmt.Fprintf(out, "过期截止时间：%s；每类上限：%d\n", before.Format(time.RFC3339), *limit)

	if *execute {
		fmt.Fprintf(out, "执行模式：先重试 deleting，再清理过期 pending，最后删除残留的%s。\n", runtime.chunkNoun)
		report, err := runtime.runner.RunOnce(ctx, before, *limit)
		fmt.Fprintf(out, "清理结果：成功=%d 跳过=%d 失败=%d\n", report.Succeeded, report.Skipped, report.Failed)
		failed := err != nil
		if err != nil {
			fmt.Fprintln(errOut, err)
		}
		// 分片和上传记录互不依赖：上传记录没清理成功，分片照样清理。
		if runtime.chunks == nil {
			fmt.Fprintf(out, noRedisMessage, runtime.chunkNoun)
		} else {
			chunkReport, err := runtime.chunks.RunOnce(ctx, now, *limit)
			fmt.Fprintf(out, "%s：删除=%d 失败=%d\n", runtime.chunkNoun, chunkReport.Succeeded, chunkReport.Failed)
			if err != nil {
				fmt.Fprintln(errOut, err)
				failed = true
			}
		}
		if failed {
			return 1
		}
		return 0
	}

	fmt.Fprintln(out, "预览模式：不修改状态、不删除文件。实际执行需显式传入 --execute。")
	retries, err := runtime.repository.ListDeleting(ctx, *limit)
	if err != nil {
		fmt.Fprintf(errOut, "查询待重试记录失败: %v\n", err)
		return 1
	}
	candidates, err := runtime.repository.ListExpiredPending(ctx, before, *limit)
	if err != nil {
		fmt.Fprintf(errOut, "查询过期候选失败: %v\n", err)
		return 1
	}
	printUploads(out, "待重试记录", retries)
	printUploads(out, "过期上传候选", candidates)
	if runtime.chunks == nil {
		fmt.Fprintf(out, noRedisMessage, runtime.chunkNoun)
		return 0
	}
	leftovers, err := runtime.chunks.FindLeftovers(ctx, now, *limit)
	printChunkLeftovers(out, runtime.chunkNoun, leftovers)
	if err != nil {
		fmt.Fprintf(errOut, "查找残留%s失败: %v\n", runtime.chunkNoun, err)
		return 1
	}
	return 0
}

func printUploads(out io.Writer, title string, uploads []video.Upload) {
	fmt.Fprintf(out, "\n%s：%d 条\n", title, len(uploads))
	for _, upload := range uploads {
		fmt.Fprintf(out, "ID=%d 类型=%s 状态=%s 文件=%s 上传时间=%s\n", upload.ID,
			upload.FileType, upload.Status, upload.SavedName, upload.CreatedAt.Format(time.RFC3339))
	}
}

func printChunkLeftovers(out io.Writer, noun string, leftovers []video.ChunkLeftover) {
	fmt.Fprintf(out, "\n残留%s（%d 分钟内有改动的不算）：%d 个\n", noun, int(video.ChunkCleanupGrace/time.Minute), len(leftovers))
	for _, leftover := range leftovers {
		fmt.Fprintf(out, "会话=%s 原因=%s 最后改动=%s\n", leftover.ID, leftover.Reason, leftover.ModTime.Format(time.RFC3339))
	}
}

func openRuntime() (cleanupRuntime, error) {
	if err := godotenv.Load(); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return cleanupRuntime{}, errors.New("加载 .env 失败")
	}

	// 使用与 API 相同的配置加载规则。
	cfg, err := config.Load("internal/config/config.yaml")
	if err != nil {
		return cleanupRuntime{}, err
	}

	// 文件在哪里，和 API 一样看配置：配了对象存储就在那里，没配就在本机的目录里。
	files, objects, chunkDir, err := openFiles(cfg.Storage)
	if err != nil {
		return cleanupRuntime{}, err
	}

	db, err := database.OpenGORM(cfg.Database.DSN, databasePool(cfg.Database))
	if err != nil {
		return cleanupRuntime{}, errors.New(
			"连接数据库失败，请检查配置和 MySQL 服务",
		)
	}

	repository := &video.SQLUploadRepository{DB: db}
	runtime := cleanupRuntime{
		repository: repository,
		runner:     video.NewUploadCleanupService(repository, files),
		chunkNoun:  chunkDirs,
	}
	// 分片上传的会话在 API 用的 Redis 里。创建客户端时还不连接；Redis 连不上时，
	// 查第一个会话就会失败，一个分片都不删。
	var redisClient *redis.Client
	if objects != nil {
		runtime.chunkNoun = objectUploads
	}
	if cfg.Redis.Addr != "" {
		redisClient = newRedisClient(cfg.Redis)
		sessions := &video.RedisChunkStore{Client: redisClient}
		if objects != nil {
			runtime.chunks = video.NewDirectCleanupService(sessions, objects)
		} else {
			runtime.chunks = video.NewChunkCleanupService(sessions, chunkDir)
		}
	}
	runtime.close = func() {
		if redisClient != nil {
			redisClient.Close()
		}
		pool, _ := db.DB()
		pool.Close()
	}
	return runtime, nil
}

// openFiles 按配置返回保存文件的地方：对象存储，或者本机的目录（这时 objects 是 nil，chunkDir 是分片目录）。
func openFiles(storage config.StorageConfig) (files video.MediaFiles, objects *objectstore.Store, chunkDir string, err error) {
	if cfg := storage.Objects; cfg.Endpoint != "" {
		objects, err = objectstore.New(objectstore.Config{Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey})
		if err != nil {
			return nil, nil, "", err
		}
		return video.ObjectFiles{Objects: objects}, objects, "", nil
	}
	// 将配置中的目录转换为绝对路径。
	videoDir, err := filepath.Abs(storage.VideoDir)
	if err != nil {
		return nil, nil, "", errors.New("无法解析视频上传目录")
	}
	coverDir, err := filepath.Abs(storage.CoverDir)
	if err != nil {
		return nil, nil, "", errors.New("无法解析封面上传目录")
	}
	chunkDir, err = filepath.Abs(storage.ChunkDir)
	if err != nil {
		return nil, nil, "", errors.New("无法解析分片目录")
	}
	return video.DiskFiles{VideoDir: videoDir, CoverDir: coverDir}, nil, chunkDir, nil
}

// databasePool 把配置里的连接池参数交给 database 包；清理命令一次只跑一条语句，用和 API 相同的配置就行。
func databasePool(cfg config.DatabaseConfig) database.Pool {
	return database.Pool{MaxOpen: cfg.MaxOpenConns, MaxIdle: cfg.MaxIdleConns, MaxLifetime: cfg.ConnMaxLifetime, MaxIdleTime: cfg.ConnMaxIdleTime}
}

// newRedisClient 连接 API 用的同一个 Redis，只用来读上传会话：超时短、失败不重试，
// Redis 出问题时这一轮尽快放弃分片目录。
func newRedisClient(cfg config.RedisConfig) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         cfg.Addr,
		Password:     cfg.Password,
		DialTimeout:  time.Second,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
		MaxRetries:   -1, // 命令失败不重试
		// 建连失败也只试一次；这个字段 <= 0 都按默认 5 次处理，所以要明确写 1。
		DialerRetries: 1,
	})
}
