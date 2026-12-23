package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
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

	// 网关的地址写错时不能悄悄忽略：忽略了，所有人看起来就都是网关那一个 IP，会一起被限流。
	// 也不能信任所有地址，那样谁都能自己编一个 X-Forwarded-For 来躲开限流。
	for _, proxy := range cfg.HTTP.TrustedProxies {
		network, err := netip.ParsePrefix(proxy)
		if err != nil {
			address, addrErr := netip.ParseAddr(proxy)
			if addrErr != nil {
				return errors.New("网关地址（GOSTREAM_TRUSTED_PROXIES）必须是 IP 或网段，比如 10.0.0.5 或 172.16.0.0/12")
			}
			network = netip.PrefixFrom(address, address.BitLen())
		}
		if network.Bits() == 0 {
			return errors.New("网关地址（GOSTREAM_TRUSTED_PROXIES）不能是所有地址")
		}
	}
	if cfg.HTTP.DrainDelay < 0 || cfg.HTTP.DrainDelay > time.Minute {
		return errors.New("停机前等网关的时间（GOSTREAM_DRAIN_DELAY）必须是 0～1 分钟")
	}
	if cfg.HTTP.ShutdownTimeout <= 0 {
		return errors.New("停机时等请求做完的时间（GOSTREAM_SHUTDOWN_TIMEOUT）必须大于 0")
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

	// 对象存储可以不配置；配置了地址，别的也必须配齐：缺了哪一项，都要等到第一个人上传才会发现。
	if objects := cfg.Storage.Objects; objects.Endpoint != "" {
		endpoint, err := url.Parse(objects.Endpoint)
		if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" ||
			endpoint.User != nil || strings.Trim(endpoint.Path, "/") != "" || endpoint.RawQuery != "" {
			return errors.New("对象存储的地址（GOSTREAM_S3_ENDPOINT）应该像 http://storage:8333，不带路径")
		}
		if objects.Region == "" || objects.Bucket == "" {
			return errors.New("用对象存储时要配置区域（GOSTREAM_S3_REGION）和桶（GOSTREAM_S3_BUCKET）")
		}
		if strings.TrimSpace(objects.AccessKey) == "" || strings.TrimSpace(objects.SecretKey) == "" {
			return errors.New("用对象存储时要配置 GOSTREAM_S3_ACCESS_KEY 和 GOSTREAM_S3_SECRET_KEY")
		}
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
