package config

import "time"

type Config struct {
	HTTP     HTTPConfig     `yaml:"http"`
	Debug    DebugConfig    `yaml:"debug"`
	Storage  StorageConfig  `yaml:"storage"`
	Redis    RedisConfig    `yaml:"redis"`
	AMQP     AMQPConfig     `yaml:"-"`
	Database DatabaseConfig `yaml:"database"`
	Auth     AuthConfig     `yaml:"-"`
}

type HTTPConfig struct {
	Addr string `yaml:"addr"`
	// TrustedProxies 是前面网关的 IP 或网段。只有从这些地址来的请求，才相信它的 X-Forwarded-For 说的客户端 IP；
	// 空表示前面没有网关，直接用连接的地址。GOSTREAM_TRUSTED_PROXIES 可以覆盖，多个用逗号分开。
	TrustedProxies []string `yaml:"trusted_proxies"`
	// DrainDelay 是收到停止信号、/readyz 改成 503 以后，再过多久才关端口：要够网关发现。没有网关时是 0。
	DrainDelay time.Duration `yaml:"drain_delay"`
	// ShutdownTimeout 是关端口以后，最多等正在处理的请求多久。
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
}

// defaultHTTP 是两个停机时长的默认值，YAML 里没写时用。
func defaultHTTP() HTTPConfig { return HTTPConfig{ShutdownTimeout: 5 * time.Second} }

// DebugConfig 是调试端口（/metrics 和 /debug/pprof）：Addr 为空表示不开。
// 它只能开在本机或受信任的网络里：本机开发用 127.0.0.1:6060；Compose 里监听 0.0.0.0:6060，但只映射到宿主机的 127.0.0.1。
type DebugConfig struct {
	Addr string `yaml:"addr"`
}

type StorageConfig struct {
	VideoDir string `yaml:"video_dir"`
	CoverDir string `yaml:"cover_dir"`
	// ChunkDir 存放分片上传还没合并的分片，每个上传会话一个子目录；没有对外访问的路由。
	ChunkDir string `yaml:"chunk_dir"`
	// Objects 是对象存储。配置了，视频、封面和分片就都放进去，上面三个目录不再使用。
	Objects ObjectStorageConfig `yaml:"objects"`
}

// ObjectStorageConfig 是可选的对象存储（S3 协议）：Endpoint 为空表示不用，上传的文件放在本机磁盘上，只适合一个 API 实例。
// 两个密钥只从环境变量读（GOSTREAM_S3_ACCESS_KEY、GOSTREAM_S3_SECRET_KEY），不能写进 YAML。
type ObjectStorageConfig struct {
	Endpoint  string `yaml:"endpoint"`
	Region    string `yaml:"region"`
	Bucket    string `yaml:"bucket"`
	AccessKey string `yaml:"-"`
	SecretKey string `yaml:"-"`
}

// RedisConfig 是可选的缓存连接：Addr 为空表示不启用缓存，业务直接读写 MySQL。
// 密码只从环境变量读取，不能写进 YAML。
type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"-"`
}

// AMQPConfig 是可选的 RabbitMQ 地址，和 worker 用同一个变量 GOSTREAM_AMQP_URL；里面有密码，不能写进 YAML。
// 配置了，点赞就先存进队列、由 worker 写库，所以 worker 也要在跑；为空时点赞由 API 直接写 MySQL。
type AMQPConfig struct {
	URL string
}

// DatabaseConfig 是 MySQL 的连接。DSN 里有密码，只从 GOSTREAM_DSN 读，不能写进 YAML；
// 连接池的四个参数（见 database.Pool）写在 YAML 的 database 一节，可以用环境变量覆盖，都没写时用 defaultDatabase 的值。
type DatabaseConfig struct {
	DSN             string        `yaml:"-"`
	MaxOpenConns    int           `yaml:"max_open_conns"`     // 最多同时打开的连接，0 表示不限
	MaxIdleConns    int           `yaml:"max_idle_conns"`     // 最多留几个空闲连接，至少 1
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime"`  // 一个连接最多用多久，0 表示不限
	ConnMaxIdleTime time.Duration `yaml:"conn_max_idle_time"` // 一个连接最多空闲多久，0 表示不限
}

// defaultDatabase 是连接池的默认值，和 config.yaml 里写的相同（理由见那里的注释）。
// YAML 里没有 database 一节或少写了某一项时用它，旧的配置文件因此照样能用。
func defaultDatabase() DatabaseConfig {
	return DatabaseConfig{MaxOpenConns: 50, MaxIdleConns: 50, ConnMaxLifetime: 3 * time.Minute, ConnMaxIdleTime: time.Minute}
}

type AuthConfig struct {
	JWTSecret        string
	FeedCursorSecret string
	// SecureCookie 来自 GOSTREAM_SECURE_COOKIE，只能是 "true"、"false" 或不设置（等于 false）。
	// 为 true 时 refresh token 的 Cookie 只通过 HTTPS 发送；本地 http 开发保持 false，上线 HTTPS 必须打开。
	SecureCookie string
}
