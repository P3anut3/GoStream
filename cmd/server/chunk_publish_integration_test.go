package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"gostream/internal/database"
	"gostream/internal/video"
)

// TestChunkedUploadPublishesThroughTheRouter takes a chunked upload from its start to a published
// video, against the real router, MySQL and miniredis: the merged file is served under /media/videos,
// it is published like a plain upload, only by its owner, and the finished session takes no more
// changes. GOSTREAM_TEST_MYSQL_DSN must point to a disposable server.
func TestChunkedUploadPublishesThroughTheRouter(t *testing.T) {
	dsn := os.Getenv("GOSTREAM_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set GOSTREAM_TEST_MYSQL_DSN to a disposable MySQL server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := database.OpenDB(dsn, database.Pool{})
	if err != nil {
		t.Fatal("cannot connect to the disposable MySQL server")
	}
	defer admin.Close()
	name := fmt.Sprintf("gostream_chunk_publish_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE `"+name+"`"); err != nil {
			t.Error(err)
		}
	}()
	config, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.DBName, config.ParseTime = name, true
	pool, err := database.OpenDB(config.FormatDSN(), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema, err := os.ReadFile("../../scripts/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range strings.Split(string(schema), ";") {
		if statement = strings.TrimSpace(statement); strings.HasPrefix(statement, "CREATE TABLE ") {
			if _, err := pool.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	redisServer := miniredis.RunT(t)
	redisClient := newRedisClient(redisServer.Addr(), "")
	defer redisClient.Close()
	storage := newTestStorage(t)
	server := httptest.NewServer(newRouter(database.WrapSQL(pool), []byte("test-only-jwt-secret-at-least-32-bytes"), newTestFeedCursor(t), storage, redisClient, false, nil, nil, nil))
	defer server.Close()
	client := &http.Client{Timeout: 10 * time.Second}
	send := func(method, path, token string, header map[string]string, body []byte) (int, []byte) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		for key, value := range header {
			request.Header.Set(key, value)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, data
	}
	sendJSON := func(method, path, token string, payload any) (int, []byte) {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return send(method, path, token, map[string]string{"Content-Type": "application/json"}, data)
	}
	login := func(username string) string {
		t.Helper()
		credentials := map[string]string{"username": username, "password": "chunk-publish-test-password"}
		if status, body := sendJSON(http.MethodPost, "/users", "", credentials); status != http.StatusCreated {
			t.Fatalf("register %s: got %d %s", username, status, body)
		}
		status, body := sendJSON(http.MethodPost, "/login", "", credentials)
		var account struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &account); status != http.StatusOK || err != nil || account.Token == "" {
			t.Fatalf("login %s: got %d %s", username, status, body)
		}
		return account.Token
	}
	author, other := login("chunk_author"), login("chunk_other")

	// A file of two full chunks and 10 bytes that sniffs as MP4.
	file := make([]byte, 2*video.ChunkSize+10)
	for i := range file {
		file[i] = byte(i % 251)
	}
	copy(file, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'})
	status, body := sendJSON(http.MethodPost, "/uploads/sessions", author, map[string]any{"filename": "分片.mp4", "size": len(file), "md5": chunkMD5(file)})
	var created struct {
		SessionID string `json:"session_id"`
		Chunks    int    `json:"chunks"`
	}
	if err := json.Unmarshal(body, &created); status != http.StatusCreated || err != nil || created.Chunks != 3 {
		t.Fatalf("starting the upload: got %d %s", status, body)
	}
	id := created.SessionID
	session := "/uploads/sessions/" + id
	chunk := func(index int) []byte { return file[index*video.ChunkSize : min((index+1)*video.ChunkSize, len(file))] }
	put := func(index int) int {
		t.Helper()
		status, _ := send(http.MethodPut, fmt.Sprintf("%s/chunks/%d", session, index), author,
			map[string]string{"X-Chunk-MD5": chunkMD5(chunk(index)), "Content-Type": "application/octet-stream"}, chunk(index))
		return status
	}
	for _, index := range []int{2, 0} {
		if status := put(index); status != http.StatusNoContent {
			t.Fatalf("chunk %d: got %d, want 204", index, status)
		}
	}
	if status, body := send(http.MethodPost, session+"/complete", author, nil, nil); status != http.StatusConflict {
		t.Fatalf("completing with a chunk missing: got %d %s, want 409", status, body)
	}
	if status := put(1); status != http.StatusNoContent {
		t.Fatalf("chunk 1: got %d, want 204", status)
	}
	if status, _ := send(http.MethodPost, session+"/complete", other, nil, nil); status != http.StatusNotFound {
		t.Fatalf("someone else completing the upload: got %d, want 404", status)
	}
	status, completed := send(http.MethodPost, session+"/complete", author, nil, nil)
	var merged struct {
		Filename  string `json:"filename"`
		SavedName string `json:"saved_name"`
		Size      int    `json:"size"`
		PlayURL   string `json:"play_url"`
	}
	if err := json.Unmarshal(completed, &merged); status != http.StatusOK || err != nil {
		t.Fatalf("completing: got %d %s, want 200", status, completed)
	}
	if merged.Filename != "分片.mp4" || merged.SavedName != id+".mp4" || merged.Size != len(file) || merged.PlayURL != "/media/videos/"+id+".mp4" {
		t.Fatalf("unexpected merged video %+v", merged)
	}
	if status, again := send(http.MethodPost, session+"/complete", author, nil, nil); status != http.StatusOK || !bytes.Equal(again, completed) {
		t.Fatalf("completing again: got %d %s, want the same answer", status, again)
	}
	// The merged file is the upload, in the video directory and served like any uploaded video.
	if data, err := os.ReadFile(filepath.Join(storage.VideoDir, id+".mp4")); err != nil || !bytes.Equal(data, file) {
		t.Fatalf("the merged file must be the uploaded file (%v)", err)
	}
	if status, served := send(http.MethodGet, merged.PlayURL, "", nil, nil); status != http.StatusOK || !bytes.Equal(served, file) {
		t.Fatalf("the video must be served: got %d with %d bytes", status, len(served))
	}
	if status, part := send(http.MethodGet, merged.PlayURL, "", map[string]string{"Range": "bytes=0-15"}, nil); status != http.StatusPartialContent || !bytes.Equal(part, file[:16]) {
		t.Fatalf("the video must be served in ranges: got %d", status)
	}
	if _, err := os.Stat(filepath.Join(storage.ChunkDir, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the chunks must be removed after the merge")
	}
	uploadStatus := func() string {
		t.Helper()
		var status, fileType string
		if err := pool.QueryRowContext(ctx, "SELECT status, file_type FROM uploads WHERE saved_name = ?", id+".mp4").Scan(&status, &fileType); err != nil || fileType != "video" {
			t.Fatalf("the merged video must be recorded as a video upload (%v)", err)
		}
		return status
	}
	if got := uploadStatus(); got != "pending" {
		t.Fatalf("the merged video waits to be published, got %q", got)
	}
	// It is published like a plain upload, and only by its owner.
	publish := map[string]string{"title": "分片上传的作品", "play_url": merged.PlayURL, "cover_url": "/cover.svg"}
	if status, _ := sendJSON(http.MethodPost, "/videos", other, publish); status != http.StatusForbidden {
		t.Fatalf("someone else publishing the upload: got %d, want 403", status)
	}
	if status, body := sendJSON(http.MethodPost, "/videos", author, publish); status != http.StatusCreated {
		t.Fatalf("publishing: got %d %s, want 201", status, body)
	}
	if got := uploadStatus(); got != "published" {
		t.Fatalf("got %q, want published", got)
	}
	// The finished session reads as completed until it expires, takes no chunks and cannot be cancelled.
	status, body = send(http.MethodGet, session, author, nil, nil)
	var progress struct {
		State    string `json:"state"`
		Received []int  `json:"received"`
	}
	if err := json.Unmarshal(body, &progress); status != http.StatusOK || err != nil || progress.State != "completed" || !slices.Equal(progress.Received, []int{0, 1, 2}) {
		t.Fatalf("got %d %s, want a completed session", status, body)
	}
	if status := put(0); status != http.StatusConflict {
		t.Fatalf("a chunk after the merge: got %d, want 409", status)
	}
	if status, _ := send(http.MethodDelete, session, author, nil, nil); status != http.StatusConflict {
		t.Fatalf("cancelling after the merge: got %d, want 409", status)
	}
	// The completed upload gave up its slot: three more can start, and a fourth cannot.
	for i := range 4 {
		want := http.StatusCreated
		if i == 3 {
			want = http.StatusTooManyRequests
		}
		if status, body := sendJSON(http.MethodPost, "/uploads/sessions", author, map[string]any{"filename": "more.mp4", "size": 100, "md5": chunkMD5(file)}); status != want {
			t.Fatalf("upload %d after the merge: got %d %s, want %d", i+1, status, body, want)
		}
	}
}
