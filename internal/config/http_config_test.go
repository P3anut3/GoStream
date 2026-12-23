package config

import (
	"os"
	"reflect"
	"testing"
	"time"
)

// loadHTTP loads the YAML with body under http:, and without any of the variables of this section
// except those in env.
func loadHTTP(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	for _, key := range []string{"GOSTREAM_TRUSTED_PROXIES", "GOSTREAM_DRAIN_DELAY", "GOSTREAM_SHUTDOWN_TIMEOUT"} {
		t.Setenv(key, "temporary")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	cfg := validConfigFixture()
	t.Setenv("GOSTREAM_DSN", cfg.Database.DSN)
	t.Setenv("JWT_SECRET", cfg.Auth.JWTSecret)
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", cfg.Auth.FeedCursorSecret)
	for key, value := range env {
		t.Setenv(key, value)
	}
	return Load(writeConfigFixture(t, "http:\n  addr: \"127.0.0.1:8080\"\n"+body+"storage:\n  video_dir: \"v\"\n  cover_dir: \"c\"\n  chunk_dir: \"k\"\n"))
}

// TestLoadHTTPDefaults: without a gateway no address is trusted and there is nobody to wait for.
func TestLoadHTTPDefaults(t *testing.T) {
	cfg, err := loadHTTP(t, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.HTTP.TrustedProxies) != 0 || cfg.HTTP.DrainDelay != 0 || cfg.HTTP.ShutdownTimeout != 5*time.Second {
		t.Fatalf("the defaults without a gateway: %+v", cfg.HTTP)
	}
}

func TestLoadHTTPFromYAMLAndEnvironment(t *testing.T) {
	body := "  trusted_proxies: [\"10.1.2.3\", \"172.16.0.0/12\"]\n  drain_delay: 2s\n  shutdown_timeout: 40s\n"
	cfg, err := loadHTTP(t, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := HTTPConfig{Addr: "127.0.0.1:8080", TrustedProxies: []string{"10.1.2.3", "172.16.0.0/12"}, DrainDelay: 2 * time.Second, ShutdownTimeout: 40 * time.Second}
	if cfg.HTTP.Addr = want.Addr; !reflect.DeepEqual(cfg.HTTP, want) {
		t.Fatalf("the YAML's values: %+v", cfg.HTTP)
	}
	cfg, err = loadHTTP(t, body, map[string]string{"GOSTREAM_TRUSTED_PROXIES": " 192.168.0.0/16 ,, fd00::/8,", "GOSTREAM_DRAIN_DELAY": "3s", "GOSTREAM_SHUTDOWN_TIMEOUT": "1m"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.HTTP.TrustedProxies, []string{"192.168.0.0/16", "fd00::/8"}) || cfg.HTTP.DrainDelay != 3*time.Second || cfg.HTTP.ShutdownTimeout != time.Minute {
		t.Fatalf("the variables replace the YAML's values: %+v", cfg.HTTP)
	}
	// An empty variable means "no gateway", also when the YAML names one.
	cfg, err = loadHTTP(t, body, map[string]string{"GOSTREAM_TRUSTED_PROXIES": ""})
	if err != nil || len(cfg.HTTP.TrustedProxies) != 0 || cfg.HTTP.DrainDelay != 2*time.Second {
		t.Fatalf("an empty variable trusts nobody and leaves the rest: %+v, %v", cfg.HTTP, err)
	}
}

// TestShippedConfigTrustsNobody: the YAML in the repository is for running the API directly.
func TestShippedConfigTrustsNobody(t *testing.T) {
	cfg := validConfigFixture()
	t.Setenv("GOSTREAM_DSN", cfg.Database.DSN)
	t.Setenv("JWT_SECRET", cfg.Auth.JWTSecret)
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", cfg.Auth.FeedCursorSecret)
	for _, key := range []string{"GOSTREAM_TRUSTED_PROXIES", "GOSTREAM_DRAIN_DELAY", "GOSTREAM_SHUTDOWN_TIMEOUT"} {
		t.Setenv(key, "temporary")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	shipped, err := Load("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipped.HTTP.TrustedProxies) != 0 || shipped.HTTP.DrainDelay != 0 || shipped.HTTP.ShutdownTimeout != 5*time.Second {
		t.Fatalf("config.yaml: %+v", shipped.HTTP)
	}
}
