package config

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

func (cfg Config) Validate() error {
	if strings.TrimSpace(cfg.HTTP.Addr) == "" {
		return errors.New("HTTP 监听地址不能为空")
	}

	_, port, err := net.SplitHostPort(cfg.HTTP.Addr)
	if err != nil {
		return errors.New("HTTP 监听地址必须使用 host:port 格式")
	}

	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return errors.New("HTTP 端口必须为 1～65535")
	}

	// 调试端口可以不开（空字符串）；开了就必须是 host:port，而且不能和 HTTP 用同一个端口。
	// 只有空白也算写错：宁可启动失败，也不能让人以为开了其实没开。
	if cfg.Debug.Addr != "" {
		_, debugPort, err := net.SplitHostPort(cfg.Debug.Addr)
		if err != nil {
			return errors.New("调试端口地址必须使用 host:port 格式")
		}
		debugPortNumber, err := strconv.Atoi(debugPort)
		if err != nil || debugPortNumber < 1 || debugPortNumber > 65535 {
			return errors.New("调试端口必须为 1～65535")
		}
		if debugPortNumber == portNumber {
			return errors.New("调试端口不能和 HTTP 端口相同")
		}
	}

	if strings.TrimSpace(cfg.Storage.VideoDir) == "" {
		return errors.New("视频保存目录不能为空")
	}

	if strings.TrimSpace(cfg.Storage.CoverDir) == "" {
		return errors.New("封面保存目录不能为空")
	}

	// 分片目录为空时，分片会写进当前目录，取消上传时还可能删错地方，所以也必须配置。
	if strings.TrimSpace(cfg.Storage.ChunkDir) == "" {
		return errors.New("分片保存目录不能为空")
	}

	// Redis 可以不配置；一旦配置了地址，就必须是可连接的 host:port。
	if strings.TrimSpace(cfg.Redis.Addr) != "" {
		_, redisPort, err := net.SplitHostPort(cfg.Redis.Addr)
		if err != nil {
			return errors.New("Redis 地址必须使用 host:port 格式")
		}
		redisPortNumber, err := strconv.Atoi(redisPort)
		if err != nil || redisPortNumber < 1 || redisPortNumber > 65535 {
			return errors.New("Redis 端口必须为 1～65535")
		}
	}

	// RabbitMQ 也可以不配置；配置了就必须写对：写错时启动失败，不悄悄退回直接写库。
	if cfg.AMQP.URL != "" {
		if err := checkAMQPURL(cfg.AMQP.URL); err != nil {
			return err
		}
	}

	if strings.TrimSpace(cfg.Database.DSN) == "" {
		return errors.New("请配置 GOSTREAM_DSN")
	}

	// 连接池：最大连接数和两个时长写 0 表示不限。空闲连接至少留 1 个（database/sql 里设 0 是一个都不留），
	// 也不能比最大连接数多（多了 database/sql 会悄悄改小，配置就和实际不一样了）。
	if cfg.Database.MaxOpenConns < 0 {
		return errors.New("数据库最大连接数（GOSTREAM_DB_MAX_OPEN_CONNS）不能小于 0，0 表示不限")
	}
	if cfg.Database.MaxIdleConns < 1 {
		return errors.New("数据库空闲连接数（GOSTREAM_DB_MAX_IDLE_CONNS）至少为 1")
	}
	if cfg.Database.MaxOpenConns > 0 && cfg.Database.MaxIdleConns > cfg.Database.MaxOpenConns {
		return errors.New("数据库空闲连接数（GOSTREAM_DB_MAX_IDLE_CONNS）不能比最大连接数多")
	}
	if cfg.Database.ConnMaxLifetime < 0 || cfg.Database.ConnMaxIdleTime < 0 {
		return errors.New("数据库连接的最长使用时间和最长空闲时间不能小于 0，0 表示不限")
	}

	if len(cfg.Auth.JWTSecret) < 32 ||
		strings.TrimSpace(cfg.Auth.JWTSecret) == "" {
		return errors.New("JWT_SECRET 至少需要 32 字节且不能全为空白")
	}

	if len(cfg.Auth.FeedCursorSecret) < 32 ||
		strings.TrimSpace(cfg.Auth.FeedCursorSecret) == "" {
		return errors.New("GOSTREAM_FEED_CURSOR_SECRET 至少需要 32 字节且不能全为空白")
	}

	// 只接受明确的写法：写成 TRUE、1 之类时宁可启动失败，也不能悄悄关掉 HTTPS 保护。
	if cfg.Auth.SecureCookie != "" && cfg.Auth.SecureCookie != "true" && cfg.Auth.SecureCookie != "false" {
		return errors.New("GOSTREAM_SECURE_COOKIE 只能是 true 或 false")
	}

	return nil
}

// checkAMQPURL 检查 GOSTREAM_AMQP_URL 的格式，API 和 worker 共用。
// 地址里有密码：格式不对时只说哪个变量有问题，不把地址本身放进错误信息。
func checkAMQPURL(address string) error {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "amqp" && u.Scheme != "amqps") || u.Hostname() == "" {
		return errors.New("GOSTREAM_AMQP_URL 格式不正确，应为 amqp://用户名:密码@主机:端口/（密码里的特殊字符要做 URL 编码）")
	}
	return nil
}
