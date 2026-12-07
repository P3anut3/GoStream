package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

var poolEnvironment = []string{"GOSTREAM_DB_MAX_OPEN_CONNS", "GOSTREAM_DB_MAX_IDLE_CONNS", "GOSTREAM_DB_CONN_MAX_LIFETIME", "GOSTREAM_DB_CONN_MAX_IDLE_TIME"}

// loadWithPool loads the YAML in body with valid secrets and without any pool variable set, then
// applies the variables in env.
func loadWithPool(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	t.Setenv("GOSTREAM_DSN", "test-user:test-password@tcp(127.0.0.1:13306)/config_test")
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", strings.Repeat("f", 32))
	for _, key := range append(poolEnvironment, "GOSTREAM_HTTP_ADDR", "GOSTREAM_VIDEO_DIR", "GOSTREAM_COVER_DIR", "GOSTREAM_CHUNK_DIR") {
		t.Setenv(key, "temporary")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	base := "http:\n  addr: \"127.0.0.1:8080\"\nstorage:\n  video_dir: \"v\"\n  cover_dir: \"c\"\n  chunk_dir: \"k\"\n"
	return Load(writeConfigFixture(t, base+body))
}

func TestLoadUsesThePoolDefaultsWithoutADatabaseSection(t *testing.T) {
	cfg, err := loadWithPool(t, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := DatabaseConfig{DSN: cfg.Database.DSN, MaxOpenConns: 50, MaxIdleConns: 50, ConnMaxLifetime: 3 * time.Minute, ConnMaxIdleTime: time.Minute}
	if cfg.Database != want {
		t.Fatalf("an older YAML without the section gets the defaults: %+v", cfg.Database)
	}
}

func TestLoadReadsThePoolFromYAML(t *testing.T) {
	cfg, err := loadWithPool(t, "database:\n  max_open_conns: 20\n  max_idle_conns: 10\n  conn_max_lifetime: 90s\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Database
	// What the YAML leaves out keeps its default: the idle time is still one minute.
	if d.MaxOpenConns != 20 || d.MaxIdleConns != 10 || d.ConnMaxLifetime != 90*time.Second || d.ConnMaxIdleTime != time.Minute {
		t.Fatalf("the YAML's values over the defaults: %+v", d)
	}
}

func TestLoadPoolEnvironmentOverridesYAML(t *testing.T) {
	// The settings database/sql has when nothing is set; the benchmark measures them this way.
	cfg, err := loadWithPool(t, "database:\n  max_open_conns: 20\n  max_idle_conns: 20\n  conn_max_lifetime: 90s\n  conn_max_idle_time: 30s\n", map[string]string{
		"GOSTREAM_DB_MAX_OPEN_CONNS": "0", "GOSTREAM_DB_MAX_IDLE_CONNS": " 2 ", "GOSTREAM_DB_CONN_MAX_LIFETIME": "0", "GOSTREAM_DB_CONN_MAX_IDLE_TIME": "0s",
	})
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Database
	if d.MaxOpenConns != 0 || d.MaxIdleConns != 2 || d.ConnMaxLifetime != 0 || d.ConnMaxIdleTime != 0 {
		t.Fatalf("the variables win over the YAML: %+v", d)
	}
	cfg, err = loadWithPool(t, "", map[string]string{"GOSTREAM_DB_CONN_MAX_LIFETIME": "2m30s", "GOSTREAM_DB_MAX_OPEN_CONNS": "100"})
	if err != nil || cfg.Database.ConnMaxLifetime != 150*time.Second || cfg.Database.MaxOpenConns != 100 || cfg.Database.MaxIdleConns != 50 {
		t.Fatalf("one variable changes only its own setting: %+v, %v", cfg.Database, err)
	}
}

func TestLoadRejectsAPoolVariableWithoutNamingItsValue(t *testing.T) {
	for _, key := range poolEnvironment {
		t.Run(key, func(t *testing.T) {
			cfg, err := loadWithPool(t, "", map[string]string{key: "private-marker"})
			if err == nil || cfg != (Config{}) {
				t.Fatalf("a value that is not a number or a duration stops the start: %v", err)
			}
			if !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private-marker") {
				t.Fatalf("the error names the variable, not its value: %v", err)
			}
		})
	}
}

func TestLoadKeepsTheDSNOutOfYAML(t *testing.T) {
	cfg, err := loadWithPool(t, "database:\n  dsn: \"user:private-marker@tcp(db:3306)/x\"\n", nil)
	if err == nil || cfg != (Config{}) {
		t.Fatal("the DSN holds the password and is read from GOSTREAM_DSN only")
	}
	if strings.Contains(err.Error(), "private-marker") {
		t.Fatalf("the error must not echo the YAML: %v", err)
	}
}

// The shipped config.yaml loads with the same pool as the defaults.
func TestRepositoryConfigUsesThePoolDefaults(t *testing.T) {
	t.Setenv("GOSTREAM_DSN", "test-user:test-password@tcp(127.0.0.1:13306)/config_test")
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", strings.Repeat("f", 32))
	for _, key := range poolEnvironment {
		t.Setenv(key, "temporary")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultDatabase()
	want.DSN = cfg.Database.DSN
	if cfg.Database != want {
		t.Fatalf("config.yaml and defaultDatabase disagree: %+v", cfg.Database)
	}
}
