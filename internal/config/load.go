package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

func applyEnv(cfg *Config) error {
	if value, exists := os.LookupEnv("GOSTREAM_HTTP_ADDR"); exists {
		cfg.HTTP.Addr = value
	}

	if value, exists := os.LookupEnv("GOSTREAM_TRUSTED_PROXIES"); exists {
		cfg.HTTP.TrustedProxies = nil
		for _, proxy := range strings.Split(value, ",") {
			if proxy = strings.TrimSpace(proxy); proxy != "" {
				cfg.HTTP.TrustedProxies = append(cfg.HTTP.TrustedProxies, proxy)
			}
		}
	}

	if value, exists := os.LookupEnv("GOSTREAM_DEBUG_ADDR"); exists {
		cfg.Debug.Addr = value
	}

	if value, exists := os.LookupEnv("GOSTREAM_VIDEO_DIR"); exists {
		cfg.Storage.VideoDir = value
	}

	if value, exists := os.LookupEnv("GOSTREAM_COVER_DIR"); exists {
		cfg.Storage.CoverDir = value
	}

	if value, exists := os.LookupEnv("GOSTREAM_CHUNK_DIR"); exists {
		cfg.Storage.ChunkDir = value
	}

	if value, exists := os.LookupEnv("GOSTREAM_S3_ENDPOINT"); exists {
		cfg.Storage.Objects.Endpoint = strings.TrimSpace(value)
	}

	if value, exists := os.LookupEnv("GOSTREAM_S3_REGION"); exists {
		cfg.Storage.Objects.Region = strings.TrimSpace(value)
	}

	if value, exists := os.LookupEnv("GOSTREAM_S3_BUCKET"); exists {
		cfg.Storage.Objects.Bucket = strings.TrimSpace(value)
	}

	if value, exists := os.LookupEnv("GOSTREAM_REDIS_ADDR"); exists {
		cfg.Redis.Addr = value
	}

	cfg.Storage.Objects.AccessKey = os.Getenv("GOSTREAM_S3_ACCESS_KEY")
	cfg.Storage.Objects.SecretKey = os.Getenv("GOSTREAM_S3_SECRET_KEY")
	cfg.Redis.Password = os.Getenv("GOSTREAM_REDIS_PASSWORD")
	cfg.AMQP.URL = strings.TrimSpace(os.Getenv("GOSTREAM_AMQP_URL"))
	cfg.Database.DSN = os.Getenv("GOSTREAM_DSN")
	cfg.Auth.JWTSecret = os.Getenv("JWT_SECRET")
	cfg.Auth.FeedCursorSecret = os.Getenv("GOSTREAM_FEED_CURSOR_SECRET")
	cfg.Auth.SecureCookie = os.Getenv("GOSTREAM_SECURE_COOKIE")

	// 停机的两个时长和连接池的参数，设了就必须写对：写错时启动失败，不悄悄退回默认值。
	if err := envDuration("GOSTREAM_DRAIN_DELAY", &cfg.HTTP.DrainDelay); err != nil {
		return err
	}
	if err := envDuration("GOSTREAM_SHUTDOWN_TIMEOUT", &cfg.HTTP.ShutdownTimeout); err != nil {
		return err
	}
	if err := envInt("GOSTREAM_DB_MAX_OPEN_CONNS", &cfg.Database.MaxOpenConns); err != nil {
		return err
	}
	if err := envInt("GOSTREAM_DB_MAX_IDLE_CONNS", &cfg.Database.MaxIdleConns); err != nil {
		return err
	}
	if err := envDuration("GOSTREAM_DB_CONN_MAX_LIFETIME", &cfg.Database.ConnMaxLifetime); err != nil {
		return err
	}
	return envDuration("GOSTREAM_DB_CONN_MAX_IDLE_TIME", &cfg.Database.ConnMaxIdleTime)
}

// envInt 在环境变量 name 设了时，把它当整数写进 dst。错误信息只说哪个变量写错了，不带它的值。
func envInt(name string, dst *int) error {
	value, exists := os.LookupEnv(name)
	if !exists {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("%s 必须是整数", name)
	}
	*dst = n
	return nil
}

// envDuration 在环境变量 name 设了时，把它当时长（3m、90s）写进 dst。
func envDuration(name string, dst *time.Duration) error {
	value, exists := os.LookupEnv(name)
	if !exists {
		return nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("%s 必须是时长，比如 3m 或 90s", name)
	}
	*dst = d
	return nil
}

// 读取 YAML → 环境变量覆盖 → 校验最终配置 → 返回 Config
func Load(path string) (Config, error) {
	// 先放默认值：YAML 里写了的覆盖它，环境变量再覆盖 YAML。
	cfg := Config{HTTP: defaultHTTP(), Database: defaultDatabase()}

	// 1. 读取文件，得到文件内容的字节切片。
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("读取配置文件失败: %w", err)
	}

	// 2. 解析 YAML，把数据填入 cfg。
	err = yaml.UnmarshalWithOptions(data, &cfg, yaml.Strict())
	if err != nil {
		return Config{}, errors.New("YAML 配置格式错误或存在未知字段")
	}

	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	// 3. 返回填好数据的配置对象。
	return cfg, nil
}
