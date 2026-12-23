package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func validConfigFixture() Config {
	http := defaultHTTP()
	http.Addr = "127.0.0.1:8080"
	database := defaultDatabase()
	database.DSN = "test-user:config-private-marker@tcp(127.0.0.1:13306)/config_test"
	return Config{
		HTTP:     http,
		Storage:  StorageConfig{VideoDir: "test-media/videos", CoverDir: "test-media/covers", ChunkDir: "test-media/chunks"},
		Database: database,
		Auth:     AuthConfig{JWTSecret: strings.Repeat("j", 32), FeedCursorSecret: strings.Repeat("f", 32)},
	}
}

func validObjects() ObjectStorageConfig {
	return ObjectStorageConfig{Endpoint: "http://storage:8333", Region: "us-east-1", Bucket: "media", AccessKey: "api", SecretKey: "private-marker"}
}

func TestValidateConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"合法配置", func(c *Config) {}, ""},
		{"容器监听地址", func(c *Config) { c.HTTP.Addr = ":8080" }, ""},
		{"IPv6监听地址", func(c *Config) { c.HTTP.Addr = "[::1]:8080" }, ""},
		{"最小端口", func(c *Config) { c.HTTP.Addr = "127.0.0.1:1" }, ""},
		{"最大端口", func(c *Config) { c.HTTP.Addr = "127.0.0.1:65535" }, ""},
		{"空监听地址", func(c *Config) { c.HTTP.Addr = " \t" }, "监听地址不能为空"},
		{"缺少端口", func(c *Config) { c.HTTP.Addr = "localhost" }, "host:port"},
		{"非数字端口", func(c *Config) { c.HTTP.Addr = "localhost:http" }, "端口"},
		{"零端口", func(c *Config) { c.HTTP.Addr = "localhost:0" }, "端口"},
		{"负数端口", func(c *Config) { c.HTTP.Addr = "localhost:-1" }, "端口"},
		{"端口超限", func(c *Config) { c.HTTP.Addr = "localhost:65536" }, "端口"},
		{"空视频目录", func(c *Config) { c.Storage.VideoDir = " \t" }, "视频保存目录"},
		{"空封面目录", func(c *Config) { c.Storage.CoverDir = " \t" }, "封面保存目录"},
		{"空分片目录", func(c *Config) { c.Storage.ChunkDir = " \t" }, "分片保存目录"},
		{"空数据库配置", func(c *Config) { c.Database.DSN = " \t" }, "GOSTREAM_DSN"},
		{"短JWT密钥", func(c *Config) { c.Auth.JWTSecret = strings.Repeat("j", 31) }, "JWT_SECRET"},
		{"空白JWT密钥", func(c *Config) { c.Auth.JWTSecret = strings.Repeat(" ", 32) }, "JWT_SECRET"},
		{"短游标签名密钥", func(c *Config) { c.Auth.FeedCursorSecret = "private-marker" }, "GOSTREAM_FEED_CURSOR_SECRET"},
		{"空白游标签名密钥", func(c *Config) { c.Auth.FeedCursorSecret = strings.Repeat(" ", 32) }, "GOSTREAM_FEED_CURSOR_SECRET"},
		{"HTTPS部署打开安全Cookie", func(c *Config) { c.Auth.SecureCookie = "true" }, ""},
		{"本地开发关闭安全Cookie", func(c *Config) { c.Auth.SecureCookie = "false" }, ""},
		{"大写TRUE不被接受", func(c *Config) { c.Auth.SecureCookie = "TRUE" }, "GOSTREAM_SECURE_COOKIE"},
		{"数字1不被接受", func(c *Config) { c.Auth.SecureCookie = "1" }, "GOSTREAM_SECURE_COOKIE"},
		{"未配置Redis表示不启用缓存", func(c *Config) { c.Redis = RedisConfig{} }, ""},
		{"容器内Redis地址", func(c *Config) { c.Redis = RedisConfig{Addr: "redis:6379", Password: "private-marker"} }, ""},
		{"Redis缺少端口", func(c *Config) { c.Redis.Addr = "private-marker" }, "Redis 地址"},
		{"Redis端口超限", func(c *Config) { c.Redis.Addr = "redis:65536" }, "Redis 端口"},
		{"不限最大连接数", func(c *Config) { c.Database.MaxOpenConns = 0 }, ""},
		{"不限最大连接数时空闲可以很多", func(c *Config) { c.Database.MaxOpenConns, c.Database.MaxIdleConns = 0, 500 }, ""},
		{"空闲连接数等于最大连接数", func(c *Config) { c.Database.MaxOpenConns, c.Database.MaxIdleConns = 10, 10 }, ""},
		{"只留一个空闲连接", func(c *Config) { c.Database.MaxIdleConns = 1 }, ""},
		{"两个时长都不限", func(c *Config) { c.Database.ConnMaxLifetime, c.Database.ConnMaxIdleTime = 0, 0 }, ""},
		{"负数最大连接数", func(c *Config) { c.Database.MaxOpenConns = -1 }, "GOSTREAM_DB_MAX_OPEN_CONNS"},
		{"不留空闲连接", func(c *Config) { c.Database.MaxIdleConns = 0 }, "GOSTREAM_DB_MAX_IDLE_CONNS"},
		{"负数空闲连接数", func(c *Config) { c.Database.MaxIdleConns = -2 }, "GOSTREAM_DB_MAX_IDLE_CONNS"},
		{"空闲连接比最大连接数多", func(c *Config) { c.Database.MaxOpenConns, c.Database.MaxIdleConns = 10, 11 }, "不能比最大连接数多"},
		{"负数最长使用时间", func(c *Config) { c.Database.ConnMaxLifetime = -time.Nanosecond }, "最长使用时间"},
		{"负数最长空闲时间", func(c *Config) { c.Database.ConnMaxIdleTime = -time.Second }, "最长空闲时间"},
		{"网关的IP和网段", func(c *Config) {
			c.HTTP.TrustedProxies = []string{"10.0.0.5", "172.16.0.0/12", "fd00::/8", "::1"}
		}, ""},
		{"网关地址不能是名字", func(c *Config) { c.HTTP.TrustedProxies = []string{"private-marker"} }, "GOSTREAM_TRUSTED_PROXIES"},
		{"网关网段的长度超限", func(c *Config) { c.HTTP.TrustedProxies = []string{"10.0.0.0/8", "10.0.0.0/33"} }, "GOSTREAM_TRUSTED_PROXIES"},
		{"信任所有IPv4地址", func(c *Config) { c.HTTP.TrustedProxies = []string{"0.0.0.0/0"} }, "不能是所有地址"},
		{"信任所有IPv6地址", func(c *Config) { c.HTTP.TrustedProxies = []string{"::1", "::/0"} }, "不能是所有地址"},
		{"停机前等网关一分钟", func(c *Config) { c.HTTP.DrainDelay = time.Minute }, ""},
		{"停机前等网关太久", func(c *Config) { c.HTTP.DrainDelay = time.Minute + 1 }, "GOSTREAM_DRAIN_DELAY"},
		{"停机前等负数时间", func(c *Config) { c.HTTP.DrainDelay = -1 }, "GOSTREAM_DRAIN_DELAY"},
		{"停机时不等请求做完", func(c *Config) { c.HTTP.ShutdownTimeout = 0 }, "GOSTREAM_SHUTDOWN_TIMEOUT"},
		{"对象存储", func(c *Config) { c.Storage.Objects = validObjects() }, ""},
		{"公网上的对象存储", func(c *Config) {
			c.Storage.Objects = validObjects()
			c.Storage.Objects.Endpoint = "https://s3.example.com/"
		}, ""},
		{"没有地址就不看别的", func(c *Config) { c.Storage.Objects = ObjectStorageConfig{Bucket: "b", AccessKey: "private-marker"} }, ""},
		{"对象存储地址没写协议", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.Endpoint = "storage:8333" }, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储地址不是HTTP", func(c *Config) {
			c.Storage.Objects = validObjects()
			c.Storage.Objects.Endpoint = "ftp://private-marker"
		}, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储地址带路径", func(c *Config) {
			c.Storage.Objects = validObjects()
			c.Storage.Objects.Endpoint = "http://storage:8333/private-marker"
		}, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储地址带密码", func(c *Config) {
			c.Storage.Objects = validObjects()
			c.Storage.Objects.Endpoint = "http://a:private-marker@storage:8333"
		}, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储地址带参数", func(c *Config) {
			c.Storage.Objects = validObjects()
			c.Storage.Objects.Endpoint = "http://storage:8333?private-marker"
		}, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储地址没有主机", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.Endpoint = "http://:8333" }, "GOSTREAM_S3_ENDPOINT"},
		{"对象存储没写桶", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.Bucket = "" }, "GOSTREAM_S3_BUCKET"},
		{"对象存储没写区域", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.Region = "" }, "GOSTREAM_S3_REGION"},
		{"对象存储没有账号", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.AccessKey = " " }, "GOSTREAM_S3_ACCESS_KEY"},
		{"对象存储没有密钥", func(c *Config) { c.Storage.Objects = validObjects(); c.Storage.Objects.SecretKey = "" }, "GOSTREAM_S3_SECRET_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfigFixture()
			tc.change(&cfg)
			before := cfg
			before.HTTP.TrustedProxies = append([]string(nil), cfg.HTTP.TrustedProxies...)
			err := cfg.Validate()
			if !reflect.DeepEqual(cfg, before) {
				t.Fatal("校验不应修改配置或密钥")
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("合法配置不应被拒绝: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("无效配置应被拒绝")
			}
			if strings.Contains(err.Error(), "private-marker") {
				t.Fatal("校验错误不得包含实际配置值")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误应指明配置项 %s，实际: %v", tc.want, err)
			}
		})
	}
}

func TestLoadValidatesFinalEnvironmentValues(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"空地址覆盖有效YAML", "GOSTREAM_HTTP_ADDR", ""},
		{"无效端口覆盖有效YAML", "GOSTREAM_HTTP_ADDR", "127.0.0.1:65536"},
		{"空视频目录覆盖有效YAML", "GOSTREAM_VIDEO_DIR", ""},
		{"空封面目录覆盖有效YAML", "GOSTREAM_COVER_DIR", ""},
		{"空分片目录覆盖有效YAML", "GOSTREAM_CHUNK_DIR", ""},
		{"缺少DSN", "GOSTREAM_DSN", ""},
		{"短JWT密钥", "JWT_SECRET", "private-marker"},
		{"短游标签名密钥", "GOSTREAM_FEED_CURSOR_SECRET", "private-marker"},
		{"无效Redis地址", "GOSTREAM_REDIS_ADDR", "private-marker"},
		{"最大连接数不是整数", "GOSTREAM_DB_MAX_OPEN_CONNS", "private-marker"},
		{"空的最大连接数", "GOSTREAM_DB_MAX_OPEN_CONNS", ""},
		{"负数最大连接数", "GOSTREAM_DB_MAX_OPEN_CONNS", "-1"},
		{"空闲连接数为0", "GOSTREAM_DB_MAX_IDLE_CONNS", "0"},
		{"空闲连接数是小数", "GOSTREAM_DB_MAX_IDLE_CONNS", "2.5"},
		{"空闲连接比默认上限多", "GOSTREAM_DB_MAX_IDLE_CONNS", "51"},
		{"使用时长没写单位", "GOSTREAM_DB_CONN_MAX_LIFETIME", "180"},
		{"负数使用时长", "GOSTREAM_DB_CONN_MAX_LIFETIME", "-3m"},
		{"空闲时长写错", "GOSTREAM_DB_CONN_MAX_IDLE_TIME", "private-marker"},
		{"网关地址写错", "GOSTREAM_TRUSTED_PROXIES", "private-marker"},
		{"停机前的等待没写单位", "GOSTREAM_DRAIN_DELAY", "3"},
		{"停机时限写错", "GOSTREAM_SHUTDOWN_TIMEOUT", "private-marker"},
		{"停机时限为0", "GOSTREAM_SHUTDOWN_TIMEOUT", "0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfigFixture()
			t.Setenv("GOSTREAM_HTTP_ADDR", cfg.HTTP.Addr)
			t.Setenv("GOSTREAM_VIDEO_DIR", cfg.Storage.VideoDir)
			t.Setenv("GOSTREAM_COVER_DIR", cfg.Storage.CoverDir)
			t.Setenv("GOSTREAM_CHUNK_DIR", cfg.Storage.ChunkDir)
			t.Setenv("GOSTREAM_DSN", cfg.Database.DSN)
			t.Setenv("JWT_SECRET", cfg.Auth.JWTSecret)
			t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", cfg.Auth.FeedCursorSecret)
			t.Setenv(tc.key, tc.value)
			got, err := Load(writeConfigFixture(t, `http:
  addr: "127.0.0.1:8080"
storage:
  video_dir: "original/videos"
  cover_dir: "original/covers"
  chunk_dir: "original/chunks"
`))
			if err == nil {
				t.Fatal("覆盖后的无效配置应被 Load 拒绝")
			}
			if !isEmpty(got) {
				t.Fatal("Load 不应返回部分有效配置")
			}
			if strings.Contains(err.Error(), "private-marker") {
				t.Fatal("Load 错误不得泄漏配置值")
			}
		})
	}
}
