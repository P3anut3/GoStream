package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/objectstore"
	"gostream/internal/objectstore/objecttest"
	"gostream/internal/testutil/mysqltest"
	"gostream/internal/video"
)

// TestDirectUploadOnTwoInstances uploads a video to a real storage and publishes it, with every request on the
// other one of two routers. They share MySQL, Redis and the storage, and each has directories of its own, in which
// nothing may appear: whichever instance the gateway picks, and whichever is replaced in between, the upload goes on.
// GOSTREAM_TEST_MYSQL_DSN and GOSTREAM_TEST_S3_ENDPOINT must point to disposable servers.
func TestDirectUploadOnTwoInstances(t *testing.T) {
	quietLogs(t)
	store := objecttest.Open(t)
	test := mysqltest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	redisServer := miniredis.RunT(t)
	client := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { client.Close() })
	secret := []byte("test-only-jwt-secret-at-least-32-bytes")
	var routers [2]http.Handler
	var disks [2]config.StorageConfig
	for i := range routers {
		disks[i] = newTestStorage(t)
		self := newInstance(ctx, client)
		self.objects = store
		routers[i] = newRouter(database.WrapSQL(test.DB), secret, newTestFeedCursor(t), disks[i], client, false, self, nil, nil)
	}
	waitFor(t, "both instances hear of changed videos", func() bool {
		return redisServer.PubSubNumSub(video.NoticeChannel)[video.NoticeChannel] == 2
	})
	turn := 0
	send := func(method, path, token string, payload any) (int, []byte) {
		t.Helper()
		var body bytes.Buffer
		if payload != nil {
			if err := json.NewEncoder(&body).Encode(payload); err != nil {
				t.Fatal(err)
			}
		}
		request := httptest.NewRequest(method, path, &body).WithContext(ctx)
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		turn++
		routers[turn%2].ServeHTTP(response, request)
		return response.Code, response.Body.Bytes()
	}
	login := func(name string) string {
		t.Helper()
		credentials := map[string]string{"username": name, "password": "direct-upload-password"}
		if status, body := send(http.MethodPost, "/users", "", credentials); status != http.StatusCreated {
			t.Fatalf("register: %d %s", status, body)
		}
		status, body := send(http.MethodPost, "/login", "", credentials)
		var account struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &account); err != nil || status != http.StatusOK || account.Token == "" {
			t.Fatalf("login: %d %s", status, body)
		}
		return account.Token
	}
	author, other := login("direct_author"), login("direct_other")

	// Two full chunks and 10 bytes that sniff as MP4.
	file := make([]byte, 2*video.ChunkSize+10)
	for i := range file {
		file[i] = byte(i % 251)
	}
	copy(file, "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	chunk := func(index int) []byte { return file[index*video.ChunkSize : min((index+1)*video.ChunkSize, len(file))] }
	start := func() string {
		t.Helper()
		status, body := send(http.MethodPost, "/uploads/sessions", author, map[string]any{"filename": "直传.mp4", "size": len(file), "md5": chunkMD5(file)})
		var session struct {
			ID       string `json:"session_id"`
			Chunks   int    `json:"chunks"`
			Direct   bool   `json:"direct"`
			Received []int  `json:"received"`
		}
		if err := json.Unmarshal(body, &session); err != nil || status != http.StatusCreated || session.Chunks != 3 || !session.Direct || session.Received == nil {
			t.Fatalf("starting: %d %s", status, body)
		}
		return session.ID
	}
	// put asks for the address of a chunk and sends data there, straight to the storage.
	put := func(id string, index int, data []byte) int {
		t.Helper()
		status, body := send(http.MethodPost, fmt.Sprintf("/uploads/sessions/%s/parts/%d", id, index), author, map[string]string{"md5": chunkMD5(chunk(index))})
		var part struct {
			URL string `json:"url"`
			MD5 string `json:"content_md5"`
		}
		if err := json.Unmarshal(body, &part); err != nil || status != http.StatusOK || !strings.HasPrefix(part.URL, "/") {
			t.Fatalf("the address of chunk %d: %d %s", index, status, body)
		}
		return objecttest.Put(t, objecttest.Endpoint(t), objectstore.SignedPart{URL: part.URL, ContentMD5: part.MD5}, data)
	}
	received := func(id string) []int {
		t.Helper()
		status, body := send(http.MethodGet, "/uploads/sessions/"+id, author, nil)
		var session struct {
			Received []int `json:"received"`
		}
		if err := json.Unmarshal(body, &session); err != nil || status != http.StatusOK {
			t.Fatalf("progress: %d %s", status, body)
		}
		return session.Received
	}

	id := start()
	for _, index := range []int{2, 0, 2} { // out of order, and one of them twice
		if status := put(id, index, chunk(index)); status != http.StatusOK {
			t.Fatalf("chunk %d: the storage answered %d", index, status)
		}
	}
	damaged := slices.Clone(chunk(1))
	damaged[len(damaged)/2] ^= 1
	if status := put(id, 1, damaged); status != http.StatusBadRequest {
		t.Fatalf("a chunk that was damaged on the way: the storage answered %d, want 400", status)
	}
	if got := received(id); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("the progress after two chunks: %v", got)
	}
	if status, body := send(http.MethodPost, "/uploads/sessions/"+id+"/complete", author, nil); status != http.StatusConflict {
		t.Fatalf("completing with a chunk missing: %d %s", status, body)
	}
	if status := put(id, 1, chunk(1)); status != http.StatusOK {
		t.Fatalf("chunk 1: the storage answered %d", status)
	}
	for _, path := range []string{"", "/complete", "/parts/0"} {
		method := http.MethodPost
		if path == "" {
			method = http.MethodGet
		}
		if status, body := send(method, "/uploads/sessions/"+id+path, other, map[string]string{"md5": chunkMD5(chunk(0))}); status != http.StatusNotFound {
			t.Fatalf("someone else's upload%s: %d %s", path, status, body)
		}
	}
	status, first := send(http.MethodPost, "/uploads/sessions/"+id+"/complete", author, nil)
	var merged struct {
		PlayURL string `json:"play_url"`
		Size    int    `json:"size"`
	}
	if err := json.Unmarshal(first, &merged); err != nil || status != http.StatusOK || merged.PlayURL != "/media/videos/"+id+".mp4" || merged.Size != len(file) {
		t.Fatalf("completing: %d %s", status, first)
	}
	if status, again := send(http.MethodPost, "/uploads/sessions/"+id+"/complete", author, nil); status != http.StatusOK || !bytes.Equal(again, first) {
		t.Fatalf("completing again on the other instance: %d %s", status, again)
	}
	if stored, err := store.ReadStart(ctx, "videos/"+id+".mp4", int64(len(file))); err != nil || !bytes.Equal(stored, file) {
		t.Fatalf("the stored video must be the file: %d bytes, %v", len(stored), err)
	}
	publish := map[string]string{"title": "直接传给存储的作品", "play_url": merged.PlayURL, "cover_url": "/cover.svg"}
	if status, body := send(http.MethodPost, "/videos", other, publish); status != http.StatusForbidden {
		t.Fatalf("someone else publishing it: %d %s", status, body)
	}
	status, body := send(http.MethodPost, "/videos", author, publish)
	var published struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(body, &published); err != nil || status != http.StatusCreated || published.ID == 0 {
		t.Fatalf("publishing: %d %s", status, body)
	}
	// Each instance keeps the video in its own memory for five seconds. Deleted on one of them, it is gone from
	// the other one much sooner.
	detail := fmt.Sprintf("/videos/%d", published.ID)
	for range 2 * len(routers) {
		if status, body := send(http.MethodGet, detail, "", nil); status != http.StatusOK {
			t.Fatalf("the published video: %d %s", status, body)
		}
	}
	if status, body := send(http.MethodDelete, detail, author, nil); status != http.StatusNoContent {
		t.Fatalf("deleting it: %d %s", status, body)
	}
	deleted := time.Now()
	waitFor(t, "no instance shows the deleted video", func() bool {
		first, _ := send(http.MethodGet, detail, "", nil)
		second, _ := send(http.MethodGet, detail, "", nil)
		return first == http.StatusNotFound && second == http.StatusNotFound
	})
	if took := time.Since(deleted); took > 3*time.Second {
		t.Fatalf("the other instance showed it for %v: that is the expiry of its cache, not the notice", took)
	}

	// Small files may still go through the API, which passes them on.
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{"/uploads/videos": file[:1000], "/uploads/covers": picture.Bytes()} {
		var form bytes.Buffer
		writer := multipart.NewWriter(&form)
		part, _ := writer.CreateFormFile("file", map[string]string{"/uploads/videos": "a.mp4", "/uploads/covers": "a.png"}[path])
		part.Write(content)
		writer.Close()
		request := httptest.NewRequest(http.MethodPost, path, &form).WithContext(ctx)
		request.Header.Set("Content-Type", writer.FormDataContentType())
		request.Header.Set("Authorization", "Bearer "+author)
		response := httptest.NewRecorder()
		routers[0].ServeHTTP(response, request)
		var saved map[string]string
		_ = json.Unmarshal(response.Body.Bytes(), &saved)
		key := strings.TrimPrefix(saved["play_url"]+saved["cover_url"], "/media/")
		if stored, err := store.ReadStart(ctx, key, int64(len(content))+1); response.Code != http.StatusOK || err != nil || !bytes.Equal(stored, content) {
			t.Fatalf("%s: %d %s; %d bytes in the storage, %v", path, response.Code, response.Body, len(stored), err)
		}
	}

	// An upload that turns out to be something else leaves nothing: no file, no record, no session.
	copy(file, "just a text file, whatever its name says")
	id = start()
	for index := range 3 {
		if status := put(id, index, chunk(index)); status != http.StatusOK {
			t.Fatalf("chunk %d: the storage answered %d", index, status)
		}
	}
	if status, body := send(http.MethodPost, "/uploads/sessions/"+id+"/complete", author, nil); status != http.StatusUnsupportedMediaType {
		t.Fatalf("a text file: %d %s", status, body)
	}
	var records int
	if err := test.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM uploads WHERE saved_name = ?", id+".mp4").Scan(&records); err != nil || records != 0 {
		t.Fatalf("%d records of the refused file, %v", records, err)
	}
	if _, err := store.Size(ctx, "videos/"+id+".mp4"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the refused file must be gone: %v", err)
	}

	// Cancelling throws the parts away.
	id = start()
	put(id, 0, chunk(0))
	if uploads, err := store.Uploads(ctx, "videos/", 10); err != nil || len(uploads) != 1 {
		t.Fatalf("one upload is under way: %+v, %v", uploads, err)
	}
	if status, body := send(http.MethodDelete, "/uploads/sessions/"+id, author, nil); status != http.StatusNoContent {
		t.Fatalf("cancelling: %d %s", status, body)
	}
	if uploads, err := store.Uploads(ctx, "videos/", 10); err != nil || len(uploads) != 0 {
		t.Fatalf("after cancelling: %+v, %v", uploads, err)
	}

	for i, disk := range disks {
		for _, dir := range []string{disk.VideoDir, disk.CoverDir, disk.ChunkDir} {
			if entries, err := os.ReadDir(dir); len(entries) != 0 || (err != nil && !errors.Is(err, os.ErrNotExist)) {
				t.Errorf("instance %d wrote %d files into %s, %v", i, len(entries), dir, err)
			}
		}
	}
}
