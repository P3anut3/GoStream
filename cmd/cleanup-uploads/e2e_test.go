package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gostream/internal/video"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

// This test runs the actual command binary against a new disposable database
// and a temporary project directory. It never executes cleanup against .env's DB.
// GOSTREAM_TEST_MYSQL_DSN points it at a disposable MySQL server; without it,
// GOSTREAM_INTEGRATION_TEST=1 uses the server in .env (only to create a database).
func TestCleanupCommandE2E(t *testing.T) {
	dsn := os.Getenv("GOSTREAM_TEST_MYSQL_DSN")
	if dsn == "" {
		if os.Getenv("GOSTREAM_INTEGRATION_TEST") != "1" {
			t.Skip("set GOSTREAM_TEST_MYSQL_DSN, or GOSTREAM_INTEGRATION_TEST=1 to use .env's server; requires permission to create a temporary MySQL database")
		}
		config, err := godotenv.Read("../../.env")
		if err != nil {
			t.Fatal("cannot read local database configuration")
		}
		dsn = config["GOSTREAM_DSN"]
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid local database configuration")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "cleanup-uploads")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cleanup binary: %v\n%s", err, output)
	}
	for _, scenario := range []cleanupConfigScenario{
		{name: "yaml_relative_without_dotenv"},
		{name: "environment_absolute_overrides_yaml_and_dotenv", environmentOverride: true, dotenv: true, redis: true},
		{name: "default_directories_with_dotenv", defaultDirectories: true, dotenv: true, redis: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runCleanupConfigScenario(t, ctx, binary, cfg, scenario)
		})
	}
}

// cleanupConfigScenario chooses where the directories come from. With redis, the command gets a
// Redis that has upload sessions in it and cleans chunk directories; without, it must leave them.
type cleanupConfigScenario struct {
	name                                                   string
	environmentOverride, defaultDirectories, dotenv, redis bool
}

func runCleanupConfigScenario(t *testing.T, ctx context.Context, binary string, cfg *mysql.Config, scenario cleanupConfigScenario) {
	t.Helper()
	root := t.TempDir()

	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	// Only this generated name is ever passed to CREATE/DROP DATABASE.
	databaseName := "gostream_cleanup_test_" + hex.EncodeToString(random[:])
	adminConfig := cfg.Clone()
	adminConfig.DBName = ""
	admin, err := sql.Open("mysql", adminConfig.FormatDSN())
	if err != nil {
		t.Fatal("cannot initialize database admin connection")
	}
	t.Cleanup(func() { admin.Close() })
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+databaseName+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal("cannot create isolated E2E database; CREATE DATABASE permission is required")
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanupCtx, "DROP DATABASE `"+databaseName+"`"); err != nil {
			t.Errorf("failed to drop isolated E2E database %s", databaseName)
		}
	})
	testConfig := cfg.Clone()
	testConfig.DBName = databaseName
	db, err := sql.Open("mysql", testConfig.FormatDSN())
	if err != nil {
		t.Fatal("cannot initialize isolated database")
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../../scripts/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	tables := 0
	for _, statement := range strings.Split(string(schema), ";") {
		statement = strings.TrimSpace(statement)
		if !strings.HasPrefix(statement, "CREATE TABLE ") {
			continue
		}
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("create isolated tables: %v", err)
		}
		tables++
	}
	if want := strings.Count(string(schema), "CREATE TABLE "); tables != want || tables < 5 {
		t.Fatalf("expected every table of the current schema (%d), created %d", want, tables)
	}
	if scenario.dotenv {
		// These fallback values must not override the explicit child environment.
		fallback := "GOSTREAM_DSN=invalid-fallback\nJWT_SECRET=short-fallback\nGOSTREAM_FEED_CURSOR_SECRET=short-fallback\nGOSTREAM_HTTP_ADDR=invalid-fallback\n"
		if scenario.environmentOverride {
			fallback += "GOSTREAM_VIDEO_DIR=dotenv/videos\nGOSTREAM_COVER_DIR=dotenv/covers\nGOSTREAM_CHUNK_DIR=dotenv/chunks\n"
		}
		if scenario.redis {
			fallback += "GOSTREAM_REDIS_ADDR=127.0.0.1:1\nGOSTREAM_REDIS_PASSWORD=wrong-fallback\n"
		}
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(fallback), 0600); err != nil {
			t.Fatal(err)
		}
	}
	yamlVideo, yamlCover, yamlChunk := "configured media/videos", "configured media/covers", "configured media/chunks"
	if scenario.defaultDirectories {
		yamlVideo, yamlCover, yamlChunk = "uploads/videos", "uploads/covers", "uploads/chunks"
	}
	if scenario.environmentOverride {
		yamlVideo, yamlCover, yamlChunk = "yaml-media/videos", "yaml-media/covers", "yaml-media/chunks"
	}
	configDir := filepath.Join(root, "internal", "config")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	yamlBody := fmt.Sprintf("http:\n  addr: \"127.0.0.1:8080\"\nstorage:\n  video_dir: %q\n  cover_dir: %q\n  chunk_dir: %q\n", yamlVideo, yamlCover, yamlChunk)
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	videoDir, coverDir := filepath.Join(root, filepath.FromSlash(yamlVideo)), filepath.Join(root, filepath.FromSlash(yamlCover))
	chunkDir := filepath.Join(root, filepath.FromSlash(yamlChunk))
	if scenario.environmentOverride {
		videoDir, coverDir = filepath.Join(root, "actual media", "videos"), filepath.Join(root, "actual media", "covers")
		chunkDir = filepath.Join(root, "actual media", "chunks")
	}
	for _, dir := range []string{videoDir, coverDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	result, err := db.ExecContext(ctx, "INSERT INTO users(username,password_hash) VALUES (?,?)", "cleanup_e2e", "test fixture, not a login account")
	if err != nil {
		t.Fatal(err)
	}
	uid, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		id                 uint64
		path, name, status string
		remove, missing    bool
	}
	fixtures := make([]fixture, 0, 7)
	var decoys []string
	for i, tc := range []struct {
		kind, status    string
		age             time.Duration
		remove, missing bool
	}{
		{"video", "pending", 48 * time.Hour, true, false},
		{"cover", "pending", 48 * time.Hour, true, false},
		{"video", "pending", time.Hour, false, false},
		{"video", "published", 48 * time.Hour, false, false},
		{"cover", "pending", 48 * time.Hour, false, false}, // protect a reference even if status is stale
		{"video", "deleting", 48 * time.Hour, true, false},
		{"cover", "deleting", 48 * time.Hour, true, true},
	} {
		dir, ext := videoDir, ".mp4"
		if tc.kind == "cover" {
			dir, ext = coverDir, ".png"
		}
		name := fmt.Sprintf("%032x%s", i+1, ext)
		path := filepath.Join(dir, name)
		if !tc.missing {
			if err := os.WriteFile(path, []byte("isolated E2E media"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		r, err := db.ExecContext(ctx, "INSERT INTO uploads(user_id,saved_name,file_type,status,created_at) VALUES (?,?,?,?,?)", uid, name, tc.kind, tc.status, time.Now().Add(-tc.age))
		if err != nil {
			t.Fatal(err)
		}
		id, err := r.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, fixture{uint64(id), path, name, tc.status, tc.remove, tc.missing})
		// Same-name files at discarded configuration paths must remain untouched.
		for _, pair := range [][2]string{{"uploads/videos", "uploads/covers"}, {"yaml-media/videos", "yaml-media/covers"}, {"dotenv/videos", "dotenv/covers"}} {
			relative := pair[0]
			if tc.kind == "cover" {
				relative = pair[1]
			}
			decoyDir := filepath.Join(root, filepath.FromSlash(relative))
			if decoyDir == videoDir || decoyDir == coverDir {
				continue
			}
			if err := os.MkdirAll(decoyDir, 0700); err != nil {
				t.Fatal(err)
			}
			decoyPath := filepath.Join(decoyDir, name)
			if err := os.WriteFile(decoyPath, []byte("protected configuration decoy"), 0600); err != nil {
				t.Fatal(err)
			}
			decoys = append(decoys, decoyPath)
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO videos(author_id,title,play_url,cover_url) VALUES (?,?,?,?)", uid, "protected E2E video", "/media/videos/"+fixtures[3].name, "/media/covers/"+fixtures[4].name); err != nil {
		t.Fatal(err)
	}

	// Chunk directories: a live upload, a merged one and one whose session is gone, all older than
	// the grace period; one without a session changed just now; and a directory that is not a
	// session's. Directories with the same names at the discarded configuration paths must stay.
	live, merged, gone, recent := fmt.Sprintf("%032x", 0x51), fmt.Sprintf("%032x", 0x52), fmt.Sprintf("%032x", 0x53), fmt.Sprintf("%032x", 0x54)
	old := time.Now().Add(-time.Hour)
	putChunkDir := func(dir, name string, modified time.Time) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "0.part"), []byte("isolated E2E chunk"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{live, merged, gone, "notes"} {
		putChunkDir(chunkDir, name, old)
	}
	putChunkDir(chunkDir, recent, time.Now())
	var chunkDecoys []string
	for _, relative := range []string{"uploads/chunks", "yaml-media/chunks", "dotenv/chunks"} {
		decoyDir := filepath.Join(root, filepath.FromSlash(relative))
		if decoyDir == chunkDir {
			continue
		}
		for _, name := range []string{merged, gone} {
			putChunkDir(decoyDir, name, old)
			chunkDecoys = append(chunkDecoys, filepath.Join(decoyDir, name))
		}
	}
	var redisAddr, redisPassword string
	if scenario.redis {
		server := miniredis.RunT(t)
		redisPassword = hex.EncodeToString(random[:4]) + "-e2e"
		server.RequireAuth(redisPassword)
		redisAddr = server.Addr()
		client := redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPassword})
		t.Cleanup(func() { client.Close() })
		store := &video.RedisChunkStore{Client: client}
		now := time.Now()
		for _, id := range []string{live, merged} {
			session := video.ChunkSession{ID: id, UserID: uint64(uid), Filename: "e2e.mp4", Size: 1, ChunkSize: video.ChunkSize, Chunks: 1,
				MD5: strings.Repeat("0", 32), ExpiresAt: now.Add(video.ChunkSessionTTL), State: video.ChunkStateUploading}
			if err := store.Create(ctx, session, now); err != nil {
				t.Fatal(err)
			}
			if id == merged {
				if err := store.BeginMerge(ctx, id, "e2e-token", now, now.Add(video.ChunkMergeLock)); err != nil {
					t.Fatal(err)
				}
				if err := store.FinishMerge(ctx, session, "e2e-token"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	runBinary := func(t *testing.T, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = root
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "GOSTREAM_DSN", "JWT_SECRET", "GOSTREAM_FEED_CURSOR_SECRET", "GOSTREAM_HTTP_ADDR", "GOSTREAM_VIDEO_DIR", "GOSTREAM_COVER_DIR", "GOSTREAM_CHUNK_DIR", "GOSTREAM_REDIS_ADDR", "GOSTREAM_REDIS_PASSWORD":
				continue
			}
			cmd.Env = append(cmd.Env, entry)
		}
		cmd.Env = append(cmd.Env, "GOSTREAM_DSN="+testConfig.FormatDSN(), "JWT_SECRET="+strings.Repeat("j", 32), "GOSTREAM_FEED_CURSOR_SECRET="+strings.Repeat("f", 32), "GOSTREAM_HTTP_ADDR=127.0.0.1:19080")
		if scenario.environmentOverride {
			cmd.Env = append(cmd.Env, "GOSTREAM_VIDEO_DIR="+videoDir, "GOSTREAM_COVER_DIR="+coverDir, "GOSTREAM_CHUNK_DIR="+chunkDir)
		}
		if scenario.redis {
			cmd.Env = append(cmd.Env, "GOSTREAM_REDIS_ADDR="+redisAddr, "GOSTREAM_REDIS_PASSWORD="+redisPassword)
		}
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated cleanup command failed: %v\n%s", err, output)
		}
		return string(output)
	}
	checkDecoys := func(t *testing.T) {
		t.Helper()
		for _, path := range decoys {
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "protected configuration decoy" {
				t.Fatal("cleanup changed a file outside the configured media directories")
			}
		}
		for _, path := range chunkDecoys {
			if _, err := os.Stat(filepath.Join(path, "0.part")); err != nil {
				t.Fatal("cleanup changed a chunk directory outside the configured chunk directory")
			}
		}
	}
	checkFixture := func(t *testing.T, f fixture, deleted bool) {
		t.Helper()
		var status string
		err := db.QueryRowContext(ctx, "SELECT status FROM uploads WHERE id=?", f.id).Scan(&status)
		if deleted {
			if err != sql.ErrNoRows {
				t.Errorf("upload %d should be removed", f.id)
			}
		} else if err != nil || status != f.status {
			t.Errorf("upload %d was changed unexpectedly", f.id)
		}
		data, fileErr := os.ReadFile(f.path)
		if deleted || f.missing {
			if !os.IsNotExist(fileErr) {
				t.Errorf("expected absent file %s", f.name)
			}
		} else if fileErr != nil || !bytes.Equal(data, []byte("isolated E2E media")) {
			t.Errorf("protected file %s changed", f.name)
		}
	}
	// checkChunks checks which chunk directories are left: the merged and the gone ones only go
	// when the command could read the sessions and was told to execute.
	checkChunks := func(t *testing.T, cleaned bool) {
		t.Helper()
		for _, name := range []string{live, merged, gone, recent, "notes"} {
			_, err := os.Stat(filepath.Join(chunkDir, name, "0.part"))
			if want := !(cleaned && (name == merged || name == gone)); want != (err == nil) {
				t.Errorf("chunk directory %s: want kept=%v, stat error %v", name, want, err)
			}
		}
	}
	t.Run("preview_preserves_all_files_and_records", func(t *testing.T) {
		output := runBinary(t)
		if !strings.Contains(output, "预览模式") || !strings.Contains(output, "待重试记录：2 条") || !strings.Contains(output, "过期上传候选：2 条") {
			t.Fatalf("unexpected preview: %s", output)
		}
		if scenario.redis {
			for _, want := range []string{"残留分片目录（10 分钟内有改动的不算）：2 个", "会话=" + merged + " 原因=已经合并好", "会话=" + gone + " 原因=过期或已取消"} {
				if !strings.Contains(output, want) {
					t.Fatalf("preview must show %q: %s", want, output)
				}
			}
			if strings.Contains(output, live) || strings.Contains(output, recent) {
				t.Fatalf("a live upload or a directory changed just now is not a leftover: %s", output)
			}
		} else if !strings.Contains(output, "未配置 Redis") {
			t.Fatalf("without Redis the preview must say it skips the chunk directories: %s", output)
		}
		for _, f := range fixtures {
			checkFixture(t, f, false)
		}
		checkChunks(t, false)
		checkDecoys(t)
	})
	if t.Failed() {
		return
	}
	t.Run("execute_cleans_only_eligible_and_retries", func(t *testing.T) {
		output := runBinary(t, "--execute", "--limit=100")
		if !strings.Contains(output, "成功=4 跳过=0 失败=0") {
			t.Fatalf("unexpected execute result: %s", output)
		}
		if scenario.redis != strings.Contains(output, "分片目录：删除=2 失败=0") {
			t.Fatalf("unexpected chunk directory result: %s", output)
		}
		for _, f := range fixtures {
			checkFixture(t, f, f.remove)
		}
		checkChunks(t, scenario.redis)
		checkDecoys(t)
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM videos").Scan(&count); err != nil || count != 1 {
			t.Fatal("published video must remain")
		}
	})
	if t.Failed() {
		return
	}
	t.Run("repeat_execute_is_safe", func(t *testing.T) {
		output := runBinary(t, "--execute")
		if !strings.Contains(output, "成功=0 跳过=0 失败=0") {
			t.Fatalf("unexpected repeated result: %s", output)
		}
		if scenario.redis != strings.Contains(output, "分片目录：删除=0 失败=0") {
			t.Fatalf("unexpected repeated chunk directory result: %s", output)
		}
		for _, f := range fixtures {
			checkFixture(t, f, f.remove)
		}
		checkChunks(t, scenario.redis)
		checkDecoys(t)
	})
}
