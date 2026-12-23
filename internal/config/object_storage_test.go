package config

import (
	"os"
	"strings"
	"testing"
)

// loadObjects loads the YAML with body under storage.objects:, and only the variables in env.
func loadObjects(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	for _, name := range []string{"ENDPOINT", "REGION", "BUCKET", "ACCESS_KEY", "SECRET_KEY"} {
		t.Setenv("GOSTREAM_S3_"+name, "temporary")
		if err := os.Unsetenv("GOSTREAM_S3_" + name); err != nil {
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
	return Load(writeConfigFixture(t, "http:\n  addr: \"127.0.0.1:8080\"\nstorage:\n  video_dir: \"v\"\n  cover_dir: \"c\"\n  chunk_dir: \"k\"\n"+body))
}

func TestLoadObjectStorage(t *testing.T) {
	// Without it the files stay on the disk.
	cfg, err := loadObjects(t, "", nil)
	if err != nil || cfg.Storage.Objects != (ObjectStorageConfig{}) {
		t.Fatalf("not configured: %+v, %v", cfg.Storage.Objects.Endpoint, err)
	}
	keys := map[string]string{"GOSTREAM_S3_ACCESS_KEY": "api", "GOSTREAM_S3_SECRET_KEY": "test-secret"}
	yaml := "  objects:\n    endpoint: \"http://127.0.0.1:8333\"\n    region: \"r\"\n    bucket: \"b\"\n"
	cfg, err = loadObjects(t, yaml, keys)
	if want := (ObjectStorageConfig{Endpoint: "http://127.0.0.1:8333", Region: "r", Bucket: "b", AccessKey: "api", SecretKey: "test-secret"}); err != nil || cfg.Storage.Objects != want {
		t.Fatalf("from the YAML: %+v, %v", cfg.Storage.Objects, err)
	}
	cfg, err = loadObjects(t, yaml, map[string]string{"GOSTREAM_S3_ENDPOINT": " http://storage:8333 ", "GOSTREAM_S3_REGION": "elsewhere", "GOSTREAM_S3_BUCKET": "media",
		"GOSTREAM_S3_ACCESS_KEY": "api", "GOSTREAM_S3_SECRET_KEY": "test-secret"})
	if want := (ObjectStorageConfig{Endpoint: "http://storage:8333", Region: "elsewhere", Bucket: "media", AccessKey: "api", SecretKey: "test-secret"}); err != nil || cfg.Storage.Objects != want {
		t.Fatalf("the variables replace the YAML's values: %+v, %v", cfg.Storage.Objects, err)
	}
	// An address without the keys is found at the start, not at the first upload.
	if _, err := loadObjects(t, yaml, nil); err == nil || !strings.Contains(err.Error(), "GOSTREAM_S3_ACCESS_KEY") {
		t.Fatalf("without keys: %v", err)
	}
	// The keys do not belong into a file that is committed.
	for _, key := range []string{"access_key", "secret_key"} {
		if cfg, err := loadObjects(t, yaml+"    "+key+": \"private-marker\"\n", keys); err == nil || !isEmpty(cfg) || strings.Contains(err.Error(), "private-marker") {
			t.Errorf("%s in the YAML must be refused without echoing it: %v", key, err)
		}
	}
}

// TestShippedConfigKeepsFilesOnTheDisk: the YAML in the repository is for running one API directly;
// Compose names the storage.
func TestShippedConfigKeepsFilesOnTheDisk(t *testing.T) {
	loadObjects(t, "", nil)
	shipped, err := Load("config.yaml")
	if err != nil || shipped.Storage.Objects.Endpoint != "" || shipped.Storage.Objects.Bucket != "gostream-media" || shipped.Storage.Objects.Region != "us-east-1" {
		t.Fatalf("%+v, %v", shipped.Storage.Objects, err)
	}
	// Naming the storage and its keys is enough.
	t.Setenv("GOSTREAM_S3_ENDPOINT", "http://storage:8333")
	t.Setenv("GOSTREAM_S3_ACCESS_KEY", "api")
	t.Setenv("GOSTREAM_S3_SECRET_KEY", "test-secret")
	if _, err := Load("config.yaml"); err != nil {
		t.Fatal(err)
	}
}
