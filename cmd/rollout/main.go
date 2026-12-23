// Command rollout 发布 API 的新版本，不中断服务：一次换一个实例，先加一个新的，确认它没问题，再停一个旧的。
// 任何时候接请求的实例都不比平时少；新版本有问题时旧的还在，把新的撤掉就行，用户几乎感觉不到。
//
//	go run ./cmd/rollout                 构建镜像，换上新版本
//	go run ./cmd/rollout -build=false    不构建，发布镜像标签现在指着的版本
//	go run ./cmd/rollout -rollback       退回上一个版本；再退一次就又回到这个版本
//
// 镜像有三个标签：gostream-api:dev 是要发布的版本（构建出来就是它），:running 是正在运行的，:previous 是上一个。
// 发布成功以后，后两个才往前挪一格。
//
// 它只用 docker 和 docker compose 的命令，不碰数据。表结构要改的话，先迁移，再发布：发布的这段时间新旧两个版本
// 同时在跑，所以迁移必须让旧版本也能继续工作（docs/learning/28_multiple_instances.md 第 7 节）。
//
// 中途按 Ctrl+C，剩下的不换了，已经换好的和还没换的都在正常工作；再运行一次会接着做。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gostream/internal/gateway"
)

func main() {
	envFile := flag.String("env-file", ".env.compose", "docker compose 的 --env-file")
	build := flag.Bool("build", true, "先构建镜像；false 时发布镜像标签现在指着的版本")
	rollback := flag.Bool("rollback", false, "退回上一个版本")
	ready := flag.Duration("ready", time.Minute, "新实例最多用多久准备好")
	observe := flag.Duration("observe", 10*time.Second, "新实例开始接请求以后，看多久才停旧的")
	maxBad := flag.Float64("max-bad", 0.01, "观察期间出错的请求超过这个比例，就撤掉新实例")
	flag.Parse()
	if flag.NArg() != 0 || *ready <= 0 || *observe < 0 || *maxBad < 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	compose := []string{"compose", "--env-file", *envFile}
	r := &rollout{
		docker:  runDocker,
		build:   func(ctx context.Context) error { return buildImage(ctx, compose) },
		servers: gatewayReader(compose),
		say:     stopwatch(time.Now()),
		compose: compose,
		ready:   *ready,
		observe: *observe,
		maxBad:  *maxBad,
	}
	if !*build {
		r.build = nil
	}
	if err := r.run(ctx, *rollback); err != nil {
		r.say("%v", err)
		stop()
		os.Exit(1)
	}
}

// stopwatch 每行前面写上开始以后过了多少秒。
func stopwatch(began time.Time) func(string, ...any) {
	return func(format string, args ...any) {
		fmt.Printf("[%5.1fs] %s\n", time.Since(began).Seconds(), fmt.Sprintf(format, args...))
	}
}

// runDocker 运行一条 docker 命令，返回它的标准输出。出错时带上标准错误的最后一行。
func runDocker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		reason := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if lines := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n"); lines[len(lines)-1] != "" {
				reason = lines[len(lines)-1]
			}
		}
		return "", fmt.Errorf("docker %s 失败: %s", command(args), reason)
	}
	return strings.TrimSpace(string(out)), nil
}

// command 说明是哪条命令，不带它的参数。
func command(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "compose":
		case "--env-file":
			i++
		default:
			return args[i]
		}
	}
	return ""
}

// buildImage 构建要几分钟，过程直接显示出来。
func buildImage(ctx context.Context, compose []string) error {
	cmd := exec.CommandContext(ctx, "docker", append(append([]string{}, compose...), "build", "api")...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("构建镜像失败，什么都没有换: %w", err)
	}
	return nil
}

// gatewayReader 从网关的管理端口读每个实例的状态和计数。
func gatewayReader(compose []string) func(context.Context) ([]gateway.Server, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	var address string
	return func(ctx context.Context) ([]gateway.Server, error) {
		if address == "" {
			found, err := runDocker(ctx, append(append([]string{}, compose...), "port", "gateway", "8404")...)
			if err != nil || found == "" {
				return nil, errors.New("网关没有在运行。第一次用网关时先运行 docker compose --env-file .env.compose up -d --build")
			}
			address = found
		}
		return gateway.Read(ctx, client, address)
	}
}
