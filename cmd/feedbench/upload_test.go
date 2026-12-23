package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// uploadServer answers like the API, and like the storage when direct. It keeps the chunks.
type uploadServer struct {
	t      *testing.T
	direct bool
	refuse int // the chunk that it refuses; -1 for none

	mu     sync.Mutex
	chunks map[int][]byte
	md5    string
	size   int64
	reads  atomic.Int64
	done   bool
}

func (f *uploadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	body, _ := io.ReadAll(r.Body)
	keep := func(path, digest string, status int) {
		var index int
		_, _ = fmt.Sscanf(path, "%d", &index)
		if digest != fmt.Sprintf("%x", md5.Sum(body)) || index == f.refuse {
			answer(http.StatusBadRequest, "refused")
			return
		}
		f.chunks[index] = body
		w.WriteHeader(status)
	}
	path := r.Method + " " + r.URL.Path
	storage := strings.HasPrefix(path, "PUT /bucket/")
	if signedIn := r.Header.Get("Authorization") == "Bearer t"; signedIn != strings.Contains(path, "/uploads/") {
		f.t.Errorf("%s with the token: %v", path, signedIn)
	}
	switch {
	case path == "POST /users":
		answer(http.StatusCreated, nil)
	case path == "POST /login":
		answer(http.StatusOK, map[string]string{"token": "t"})
	case path == "GET /feed":
		f.reads.Add(1)
	case path == "POST /uploads/sessions":
		var file struct {
			Size int64  `json:"size"`
			MD5  string `json:"md5"`
		}
		_ = json.Unmarshal(body, &file)
		f.size, f.md5 = file.Size, file.MD5
		answer(http.StatusCreated, map[string]any{"session_id": "s", "chunk_size": 5 << 20, "chunks": (file.Size + 5<<20 - 1) / (5 << 20), "direct": f.direct})
	case strings.HasPrefix(path, "POST /uploads/sessions/s/parts/") && f.direct:
		var chunk struct {
			MD5 string `json:"md5"`
		}
		_ = json.Unmarshal(body, &chunk)
		answer(http.StatusOK, map[string]string{"url": "/bucket/" + strings.TrimPrefix(path, "POST /uploads/sessions/s/parts/") + "?signature=1", "content_md5": chunk.MD5})
	case storage && f.direct:
		keep(strings.TrimPrefix(path, "PUT /bucket/"), r.Header.Get("Content-Md5"), http.StatusOK)
	case strings.HasPrefix(path, "PUT /uploads/sessions/s/chunks/") && !f.direct:
		keep(strings.TrimPrefix(path, "PUT /uploads/sessions/s/chunks/"), r.Header.Get("X-Chunk-Md5"), http.StatusNoContent)
	case path == "POST /uploads/sessions/s/complete":
		time.Sleep(20 * time.Millisecond) // longer than a tick of the clock on Windows
		f.done = true
	default:
		answer(http.StatusNotFound, path)
	}
}

func TestUploadOnce(t *testing.T) {
	const size = 11<<20 + 3
	for _, direct := range []bool{true, false} {
		f := &uploadServer{t: t, direct: direct, refuse: -1, chunks: map[int][]byte{}}
		server := httptest.NewServer(f)
		times, err := uploadOnce(context.Background(), uploadConfig{api: server.URL, size: size, parallel: 3, rate: 200, seed: 7}, server.Client())
		server.Close()
		if err != nil {
			t.Fatalf("direct %v: %v", direct, err)
		}
		whole := bytes.Join([][]byte{f.chunks[0], f.chunks[1], f.chunks[2]}, nil)
		if !f.done || f.size != size || len(whole) != size || f.md5 != fmt.Sprintf("%x", md5.Sum(whole)) || http.DetectContentType(whole) != "video/mp4" {
			t.Errorf("direct %v: done %v, announced %d bytes, received %d, the MD5 fits: %v", direct, f.done, f.size, len(whole), f.md5 == fmt.Sprintf("%x", md5.Sum(whole)))
		}
		if times.direct != direct || times.transfer <= 0 || times.complete <= 0 || times.readCount == 0 || int64(times.readCount) != f.reads.Load() || times.readers.errors != 0 {
			t.Errorf("direct %v: %+v, %d reads", direct, times, f.reads.Load())
		}
	}
}

func TestUploadOnceReportsARefusedChunk(t *testing.T) {
	f := &uploadServer{t: t, direct: true, refuse: 1, chunks: map[int][]byte{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	_, err := uploadOnce(context.Background(), uploadConfig{api: server.URL, size: 11 << 20, parallel: 2, rate: 100}, server.Client())
	if err == nil || !strings.Contains(err.Error(), "chunk 1") || f.done {
		t.Errorf("a refused chunk: %v, completed: %v", err, f.done)
	}
}

func TestUploadCells(t *testing.T) {
	times := uploadTimes{transfer: 2500 * time.Millisecond, complete: 40 * time.Millisecond,
		readers: summary{p50: time.Millisecond, p99: 20 * time.Millisecond, max: 30 * time.Millisecond, errors: 2}}
	if got, want := times.cells(), "2.5 | 0.04 | "+ms(time.Millisecond)+" | "+ms(20*time.Millisecond)+" | "+ms(30*time.Millisecond)+" | 2"; got != want {
		t.Errorf("cells = %q, want %q", got, want)
	}
}

func TestOpenLoopUntilWaitsForTheLastRequest(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	var began atomic.Int64
	samples := openLoopUntil(ctx, func(ctx context.Context) error {
		began.Add(1)
		time.Sleep(50 * time.Millisecond)
		return ctx.Err() // the request goes on although the loop has ended
	}, 100)
	s := summarize(samples)
	if s.count < 5 || s.count > 12 || int64(s.count) != began.Load() || s.errors != 0 {
		t.Errorf("%d requests of %d, %d failed", s.count, began.Load(), s.errors)
	}
}
