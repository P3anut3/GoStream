// copy-media 把磁盘上已有的视频和封面复制到对象存储：上传的文件从"放在磁盘上"换成"放在对象存储里"的时候跑一次。
//
//	copy-media              只看不改：磁盘上有多少文件，还有多少没有复制
//	copy-media --execute    复制
//
// 可以重复运行：存储里已经有、大小也一样的跳过，所以中途断了再跑一次就行。磁盘上的文件不删，确认没有问题以后自己删。
// 配置和 API 一样；在 Compose 里：docker compose --env-file .env.compose exec api /app/gostream-copy-media --execute
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"

	"gostream/internal/config"
	"gostream/internal/objectstore"
	"gostream/internal/video"

	"github.com/joho/godotenv"
)

// objects 是复制要用的操作；objectstore.Store 实现它。
type objects interface {
	EnsureBucket(ctx context.Context) error
	Size(ctx context.Context, key string) (int64, error)
	Put(ctx context.Context, key, contentType string, body io.ReadSeeker) error
}

// source 是磁盘上的一个目录和里面放的是什么。
type source struct {
	fileType, title, dir string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, open)
	stop()
	os.Exit(code)
}

// open 读配置，返回要复制的目录和对象存储。
func open() ([]source, objects, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, errors.New("加载 .env 失败")
	}
	cfg, err := config.Load("internal/config/config.yaml")
	if err != nil {
		return nil, nil, err
	}
	storage := cfg.Storage.Objects
	if storage.Endpoint == "" {
		return nil, nil, errors.New("没有配置对象存储（GOSTREAM_S3_ENDPOINT）")
	}
	store, err := objectstore.New(objectstore.Config{Endpoint: storage.Endpoint, Region: storage.Region, Bucket: storage.Bucket, AccessKey: storage.AccessKey, SecretKey: storage.SecretKey})
	if err != nil {
		return nil, nil, err
	}
	return []source{{"video", "视频", cfg.Storage.VideoDir}, {"cover", "封面", cfg.Storage.CoverDir}}, store, nil
}

func run(ctx context.Context, args []string, out, errOut io.Writer, open func() ([]source, objects, error)) int {
	flags := flag.NewFlagSet("copy-media", flag.ContinueOnError)
	flags.SetOutput(errOut)
	execute := flags.Bool("execute", false, "实际复制；默认只看不改")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(errOut, "参数错误：不接受位置参数")
		return 2
	}
	sources, store, err := open()
	if err == nil && *execute {
		err = store.EnsureBucket(ctx)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	if !*execute {
		fmt.Fprintln(out, "只看不改。实际复制需显式传入 --execute。")
	}
	code := 0
	for _, s := range sources {
		sum, err := copyDir(ctx, s, store, *execute)
		if *execute {
			fmt.Fprintf(out, "%s：复制了 %d 个，已经有 %d 个，名字不认识 %d 个，失败 %d 个\n", s.title, sum.copied, sum.present, sum.foreign, sum.failed)
		} else {
			fmt.Fprintf(out, "%s：要复制 %d 个，已经有 %d 个，名字不认识 %d 个，没查到 %d 个\n", s.title, sum.copied, sum.present, sum.foreign, sum.failed)
		}
		if err != nil {
			fmt.Fprintln(errOut, err)
			code = 1
		}
	}
	return code
}

type summary struct {
	copied, present, foreign, failed int
}

// copyDir 复制一个目录里的文件；execute 为 false 时只数一数。一个文件出错就记下来继续复制别的。
func copyDir(ctx context.Context, s source, store objects, execute bool) (summary, error) {
	var sum summary
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return sum, nil // 从来没有上传过
	}
	if err != nil {
		return sum, fmt.Errorf("读取%s目录失败: %w", s.title, err)
	}
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return sum, errors.Join(append(failures, err)...)
		}
		key, contentType, err := video.MediaObject(s.fileType, entry.Name())
		if err != nil || !entry.Type().IsRegular() {
			sum.foreign++ // 不是上传的文件
			continue
		}
		done, err := copyFile(ctx, filepath.Join(s.dir, entry.Name()), key, contentType, store, execute)
		switch {
		case err != nil:
			sum.failed++
			failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
		case done:
			sum.copied++
		default:
			sum.present++
		}
	}
	return sum, errors.Join(failures...)
}

// copyFile 复制一个文件，返回 false 表示存储里已经有了。
func copyFile(ctx context.Context, path, key, contentType string, store objects, execute bool) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	size, err := store.Size(ctx, key)
	if err == nil && size == info.Size() {
		return false, nil
	}
	if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		return false, err
	}
	if !execute {
		return true, nil
	}
	return true, store.Put(ctx, key, contentType, file)
}
