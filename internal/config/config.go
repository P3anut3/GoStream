package config

type Config struct {
	HTTP     HTTPConfig     `yaml:"http"`
	Debug    DebugConfig    `yaml:"debug"`
	Storage  StorageConfig  `yaml:"storage"`
	Redis    RedisConfig    `yaml:"redis"`
	Database DatabaseConfig `yaml:"-"`
	Auth     AuthConfig     `yaml:"-"`
}

type HTTPConfig struct {
	Addr string `yaml:"addr"`
}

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
}

// RedisConfig 是可选的缓存连接：Addr 为空表示不启用缓存，业务直接读写 MySQL。
// 密码只从环境变量读取，不能写进 YAML。
type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"-"`
}

type DatabaseConfig struct {
	DSN string
}

type AuthConfig struct {
	JWTSecret        string
	FeedCursorSecret string
	// SecureCookie 来自 GOSTREAM_SECURE_COOKIE，只能是 "true"、"false" 或不设置（等于 false）。
	// 为 true 时 refresh token 的 Cookie 只通过 HTTPS 发送；本地 http 开发保持 false，上线 HTTPS 必须打开。
	SecureCookie string
}
