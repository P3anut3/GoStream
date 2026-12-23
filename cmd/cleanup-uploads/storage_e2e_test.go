package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gostream/internal/objectstore"
	"gostream/internal/objectstore/objecttest"
	"gostream/internal/testutil/mysqltest"

	"github.com/alicebob/miniredis/v2"
)

// TestCleanupCommandWithObjectStorageE2E runs the actual command against a real storage: it deletes the files
// there, and the files of the same names on the disk are not its business. An upload that began just now stays.
func TestCleanupCommandWithObjectStorageE2E(t *testing.T) {
	settings := objecttest.Config(t)
	test := mysqltest.New(t)
	store, err := objectstore.New(settings)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	binary := filepath.Join(root, "cleanup-uploads")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build cleanup binary: %v\n%s", err, output)
	}
	configDir := filepath.Join(root, "internal", "config")
	videos := filepath.Join(root, "media", "videos")
	for _, dir := range []string{configDir, videos} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	yaml := "http:\n  addr: \"127.0.0.1:8080\"\nstorage:\n  video_dir: \"media/videos\"\n  cover_dir: \"media/covers\"\n  chunk_dir: \"media/chunks\"\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := test.DB.ExecContext(ctx, "INSERT INTO users(username,password_hash) VALUES (?,?)", "cleanup_storage", "test fixture, not a login account")
	if err != nil {
		t.Fatal(err)
	}
	user, _ := result.LastInsertId()
	uploads := []struct {
		kind, status string
		age          time.Duration
		goes         bool
	}{
		{"video", "pending", 48 * time.Hour, true},
		{"cover", "deleting", 48 * time.Hour, true},
		{"video", "pending", time.Hour, false},
		{"video", "published", 48 * time.Hour, false},
	}
	key := func(i int) (string, string) {
		name := fmt.Sprintf("%032x", i+1) + map[string]string{"video": ".mp4", "cover": ".png"}[uploads[i].kind]
		return uploads[i].kind + "s/" + name, name
	}
	for i, upload := range uploads {
		objectKey, name := key(i)
		if err := store.Put(ctx, objectKey, "video/mp4", strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(videos, name), []byte("on the disk"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := test.DB.ExecContext(ctx, "INSERT INTO uploads(user_id,saved_name,file_type,status,created_at) VALUES (?,?,?,?,?)", user, name, upload.kind, upload.status, time.Now().Add(-upload.age)); err != nil {
			t.Fatal(err)
		}
	}
	// A directory of chunks on the disk is not the command's business either, although nobody has touched it for a day.
	chunks := filepath.Join(root, "media", "chunks", strings.Repeat("c", 32))
	if err := os.MkdirAll(chunks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(chunks, time.Time{}, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	young := "videos/" + fmt.Sprintf("%032x", 0x60) + ".mp4"
	if _, err := store.StartParts(ctx, young, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		command := exec.CommandContext(ctx, binary, args...)
		command.Dir = root
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(entry), "GOSTREAM_") && !strings.HasPrefix(strings.ToUpper(entry), "JWT_SECRET=") {
				command.Env = append(command.Env, entry)
			}
		}
		command.Env = append(command.Env, "GOSTREAM_DSN="+test.DSN, "JWT_SECRET="+strings.Repeat("j", 32), "GOSTREAM_FEED_CURSOR_SECRET="+strings.Repeat("f", 32),
			"GOSTREAM_REDIS_ADDR="+miniredis.RunT(t).Addr(), "GOSTREAM_S3_ENDPOINT="+settings.Endpoint, "GOSTREAM_S3_REGION="+settings.Region,
			"GOSTREAM_S3_BUCKET="+settings.Bucket, "GOSTREAM_S3_ACCESS_KEY="+settings.AccessKey, "GOSTREAM_S3_SECRET_KEY="+settings.SecretKey)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	check := func(cleaned bool) {
		t.Helper()
		for i, upload := range uploads {
			objectKey, name := key(i)
			if _, err := store.Size(ctx, objectKey); errors.Is(err, objectstore.ErrNotFound) != (cleaned && upload.goes) {
				t.Errorf("%s (%s): %v", objectKey, upload.status, err)
			}
			if _, err := os.Stat(filepath.Join(videos, name)); err != nil {
				t.Errorf("the file on the disk must stay: %v", err)
			}
		}
		if _, err := os.Stat(chunks); err != nil {
			t.Errorf("the chunks on the disk must stay: %v", err)
		}
		if left, err := store.Uploads(ctx, "videos/", 10); err != nil || len(left) != 1 || left[0].Key != young {
			t.Errorf("the upload that began just now must stay: %+v, %v", left, err)
		}
	}
	if output := run(); !strings.Contains(output, "过期上传候选：1 条") || !strings.Contains(output, "残留分片上传（对象存储）（10 分钟内有改动的不算）：0 个") {
		t.Fatalf("preview: %s", output)
	}
	check(false)
	if output := run("--execute"); !strings.Contains(output, "成功=2 跳过=0 失败=0") || !strings.Contains(output, "分片上传（对象存储）：删除=0 失败=0") {
		t.Fatalf("execute: %s", output)
	}
	check(true)

	// An upload that nobody has gone on with for a day. No real storage lets a test choose that date, so this one
	// only answers what is asked of it.
	var aborted atomic.Bool
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			aborted.Store(r.URL.Path == fmt.Sprintf("/%s/videos/%032x.mp4", settings.Bucket, 0x61) && r.URL.Query().Get("uploadId") == "old")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated><Upload><Key>videos/%032x.mp4</Key><UploadId>old</UploadId><Initiated>%s</Initiated></Upload></ListMultipartUploadsResult>",
			0x61, time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339))
	}))
	defer old.Close()
	settings.Endpoint = old.URL
	if output := run(); !strings.Contains(output, "残留分片上传（对象存储）（10 分钟内有改动的不算）：1 个") || !strings.Contains(output, fmt.Sprintf("会话=%032x", 0x61)) || aborted.Load() {
		t.Fatalf("preview with an old upload, cancelled %v: %s", aborted.Load(), output)
	}
	if output := run("--execute"); !strings.Contains(output, "分片上传（对象存储）：删除=1 失败=0") || !aborted.Load() {
		t.Fatalf("execute with an old upload, cancelled %v: %s", aborted.Load(), output)
	}
}
