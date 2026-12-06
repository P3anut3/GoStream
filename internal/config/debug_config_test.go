package config

import (
	"os"
	"strings"
	"testing"
)

func TestValidateDebugAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		addr string
		want string
	}{
		{"不开调试端口", "", ""},
		{"本机调试端口", "127.0.0.1:6060", ""},
		{"容器里监听所有网卡", "0.0.0.0:6060", ""},
		{"IPv6本机", "[::1]:6060", ""},
		{"只有空白", "  ", "host:port"},
		{"缺少端口", "localhost", "host:port"},
		{"非数字端口", "127.0.0.1:pprof", "调试端口必须"},
		{"零端口", "127.0.0.1:0", "调试端口必须"},
		{"端口超限", "127.0.0.1:65536", "调试端口必须"},
		{"和HTTP同一个端口", "127.0.0.1:8080", "不能和 HTTP 端口相同"},
		{"换个主机也是同一个端口", "0.0.0.0:8080", "不能和 HTTP 端口相同"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfigFixture()
			cfg.Debug.Addr = tc.addr
			err := cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("调试端口 %q 应该合法: %v", tc.addr, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("调试端口 %q 应该报错（含 %q），得到 %v", tc.addr, tc.want, err)
			}
		})
	}
}

// unsetEnv clears variables for the test and restores them afterwards.
func unsetEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
}

func TestLoadDebugAddress(t *testing.T) {
	const withDebug = `http:
  addr: "127.0.0.1:8080"
debug:
  addr: "127.0.0.1:6060"
storage:
  video_dir: "test-media/videos"
  cover_dir: "test-media/covers"
  chunk_dir: "test-media/chunks"
`
	withoutDebug := strings.Replace(withDebug, "debug:\n  addr: \"127.0.0.1:6060\"\n", "", 1)
	for _, tc := range []struct {
		name, yaml string
		env        *string
		want       string
	}{
		{"YAML没写就不开", withoutDebug, nil, ""},
		{"YAML打开", withDebug, nil, "127.0.0.1:6060"},
		{"环境变量覆盖YAML", withDebug, ptr("0.0.0.0:6061"), "0.0.0.0:6061"},
		{"环境变量设成空就关掉", withDebug, ptr(""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsetEnv(t, "GOSTREAM_HTTP_ADDR", "GOSTREAM_VIDEO_DIR", "GOSTREAM_COVER_DIR", "GOSTREAM_CHUNK_DIR", "GOSTREAM_REDIS_ADDR", "GOSTREAM_DEBUG_ADDR")
			setRequiredEnv(t)
			if tc.env != nil {
				t.Setenv("GOSTREAM_DEBUG_ADDR", *tc.env)
			}
			cfg, err := Load(writeConfigFixture(t, tc.yaml))
			if err != nil || cfg.Debug.Addr != tc.want {
				t.Fatalf("调试端口应为 %q，得到 %q（%v）", tc.want, cfg.Debug.Addr, err)
			}
		})
	}
	t.Run("环境变量写错时启动失败", func(t *testing.T) {
		unsetEnv(t, "GOSTREAM_HTTP_ADDR", "GOSTREAM_VIDEO_DIR", "GOSTREAM_COVER_DIR", "GOSTREAM_CHUNK_DIR", "GOSTREAM_REDIS_ADDR")
		setRequiredEnv(t)
		t.Setenv("GOSTREAM_DEBUG_ADDR", "localhost")
		if _, err := Load(writeConfigFixture(t, withoutDebug)); err == nil || !strings.Contains(err.Error(), "调试端口") {
			t.Fatalf("写错的调试端口必须让加载失败，得到 %v", err)
		}
	})
}

// The shipped config.yaml keeps the debug port off: it opens only when GOSTREAM_DEBUG_ADDR says so.
func TestShippedConfigKeepsTheDebugPortOff(t *testing.T) {
	unsetEnv(t, "GOSTREAM_HTTP_ADDR", "GOSTREAM_VIDEO_DIR", "GOSTREAM_COVER_DIR", "GOSTREAM_CHUNK_DIR", "GOSTREAM_REDIS_ADDR", "GOSTREAM_DEBUG_ADDR")
	setRequiredEnv(t)
	cfg, err := Load("config.yaml")
	if err != nil || cfg.Debug.Addr != "" {
		t.Fatalf("config.yaml 不应默认打开调试端口，得到 %q（%v）", cfg.Debug.Addr, err)
	}
}

func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GOSTREAM_DSN", "test-user:test-password@tcp(127.0.0.1:13306)/config_test")
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", strings.Repeat("f", 32))
}

func ptr(s string) *string { return &s }
