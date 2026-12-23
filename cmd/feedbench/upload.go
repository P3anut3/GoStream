package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// uploadConfig is one run of "upload": one user uploads a large file in chunks, the way the page does, while guests
// read the latest feed at a fixed rate.
type uploadConfig struct {
	api      string
	size     int64
	parallel int // chunks on their way at the same time; the page sends 3
	rate     int // GET /feed a second meanwhile
	seed     uint64
}

// uploadTimes is how long the parts of an upload took, and how the readers fared meanwhile.
type uploadTimes struct {
	direct    bool // the chunks went to the object storage, not to the API
	transfer  time.Duration
	complete  time.Duration
	readers   summary
	readCount int
}

func runUpload(args []string) error {
	flags := flag.NewFlagSet("upload", flag.ContinueOnError)
	var cfg uploadConfig
	flags.StringVar(&cfg.api, "api", "", "base URL of the gateway")
	flags.Int64Var(&cfg.size, "size", 1<<30, "bytes of the file; at most 1 GiB")
	flags.IntVar(&cfg.parallel, "parallel", 3, "chunks on their way at the same time")
	flags.IntVar(&cfg.rate, "rate", 100, "GET /feed a second meanwhile")
	flags.Uint64Var(&cfg.seed, "seed", 1, "random seed of the file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if cfg.api == "" || cfg.size < 1 || cfg.parallel < 1 || cfg.rate < 1 {
		return errors.New("-api is required; -size, -parallel and -rate must be at least 1")
	}
	client := benchClient()
	client.Timeout = 5 * time.Minute // the API puts the chunks on its disk together itself, which takes a while
	times, err := uploadOnce(context.Background(), cfg, client)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, times.cells())
	return nil
}

// cells are the columns of the script's table that this program knows.
func (t uploadTimes) cells() string {
	s := t.readers
	return fmt.Sprintf("%.1f | %.2f | %s | %s | %s | %d", t.transfer.Seconds(), t.complete.Seconds(), ms(s.p50), ms(s.p99), ms(s.max), s.errors)
}

// uploadOnce registers a user, uploads a file of cfg.size and completes the upload, with readers alongside.
func uploadOnce(ctx context.Context, cfg uploadConfig, client *http.Client) (uploadTimes, error) {
	var times uploadTimes
	token, err := newUser(ctx, client, cfg.api)
	if err != nil {
		return times, err
	}
	var session struct {
		ID        string `json:"session_id"`
		ChunkSize int64  `json:"chunk_size"`
		Chunks    int    `json:"chunks"`
		Direct    bool   `json:"direct"`
	}
	const chunkSize = 5 << 20
	err = postJSON(ctx, client, cfg.api+"/uploads/sessions", token, http.StatusCreated, map[string]any{
		"filename": "bench.mp4", "size": cfg.size, "md5": fileMD5(cfg.seed, cfg.size, chunkSize)}, &session)
	if err != nil {
		return times, fmt.Errorf("start the upload: %w", err)
	}
	if session.ChunkSize != chunkSize {
		return times, fmt.Errorf("the API wants chunks of %d bytes, not %d", session.ChunkSize, chunkSize)
	}
	times.direct = session.Direct
	reading, stopReading := context.WithCancel(ctx)
	defer stopReading()
	read := make(chan []sample, 1)
	go func() {
		read <- openLoopUntil(reading, getter(client, cfg.api+"/feed?limit=10"), cfg.rate)
	}()

	start := time.Now()
	var next atomic.Int64
	var wg sync.WaitGroup
	failed := make(chan error, cfg.parallel)
	for range cfg.parallel {
		wg.Go(func() {
			for index := int(next.Add(1)) - 1; index < session.Chunks; index = int(next.Add(1)) - 1 {
				if err := sendChunk(ctx, client, cfg.api, token, session.ID, index, fileChunk(cfg.seed, index, cfg.size, chunkSize), session.Direct); err != nil {
					failed <- fmt.Errorf("chunk %d: %w", index, err)
					return
				}
			}
		})
	}
	wg.Wait()
	times.transfer = time.Since(start)
	select {
	case err := <-failed:
		return times, err
	default:
	}
	start = time.Now()
	if err := postJSON(ctx, client, cfg.api+"/uploads/sessions/"+session.ID+"/complete", token, http.StatusOK, nil, nil); err != nil {
		return times, fmt.Errorf("complete the upload: %w", err)
	}
	times.complete = time.Since(start)
	stopReading()
	samples := <-read
	times.readers, times.readCount = summarize(samples), len(samples)
	return times, nil
}

// sendChunk sends one chunk: to the address the API signs for it, or to the API itself.
func sendChunk(ctx context.Context, client *http.Client, api, token, session string, index int, chunk []byte, direct bool) error {
	sum := md5.Sum(chunk)
	digest := hex.EncodeToString(sum[:])
	url, header, want := fmt.Sprintf("%s/uploads/sessions/%s/chunks/%d", api, session, index), http.Header{"Authorization": {"Bearer " + token}, "X-Chunk-Md5": {digest}}, http.StatusNoContent
	if direct {
		var part struct {
			URL        string `json:"url"`
			ContentMD5 string `json:"content_md5"`
		}
		if err := postJSON(ctx, client, fmt.Sprintf("%s/uploads/sessions/%s/parts/%d", api, session, index), token, http.StatusOK, map[string]string{"md5": digest}, &part); err != nil {
			return err
		}
		url, header, want = api+part.URL, http.Header{"Content-Md5": {part.ContentMD5}}, http.StatusOK
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(chunk))
	if err != nil {
		return err
	}
	request.Header = header
	return roundTrip(client, request, want, nil)
}

// newUser registers a user and signs them in.
func newUser(ctx context.Context, client *http.Client, api string) (token string, err error) {
	account := map[string]string{"username": randomName("uploader"), "password": randomName("password")}
	if err := postJSON(ctx, client, api+"/users", "", http.StatusCreated, account, nil); err != nil {
		return "", fmt.Errorf("register: %w", err)
	}
	var got struct {
		Token string `json:"token"`
	}
	if err := postJSON(ctx, client, api+"/login", "", http.StatusOK, account, &got); err != nil {
		return "", fmt.Errorf("sign in: %w", err)
	}
	return got.Token, nil
}

// postJSON sends body (none when nil) and decodes the answer into out (unless nil); any status but want is an error.
func postJSON(ctx context.Context, client *http.Client, url, token string, want int, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return roundTrip(client, request, want, out)
}

func roundTrip(client *http.Client, request *http.Request, want int, out any) error {
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != want {
		return fmt.Errorf("status %d: %s", response.StatusCode, strings.TrimSpace(string(data[:min(len(data), 200)])))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// fileChunk makes chunk index of the file that belongs to seed: the same bytes every time, so that the file never has
// to be in memory as a whole. The first chunk starts like an MP4 file, which is all the server looks at.
func fileChunk(seed uint64, index int, size, chunkSize int64) []byte {
	chunk := make([]byte, min(chunkSize, size-int64(index)*chunkSize))
	rng := rand.New(rand.NewPCG(seed, uint64(index)))
	for i := 0; i+8 <= len(chunk); i += 8 {
		binary.LittleEndian.PutUint64(chunk[i:], rng.Uint64())
	}
	if index == 0 {
		copy(chunk, "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	}
	return chunk
}

func fileMD5(seed uint64, size, chunkSize int64) string {
	sum := md5.New()
	for index := 0; int64(index)*chunkSize < size; index++ {
		sum.Write(fileChunk(seed, index, size, chunkSize))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// openLoopUntil is openLoop until ctx ends: requests that are under way then are waited for.
func openLoopUntil(ctx context.Context, send sendFunc, rate int) []sample {
	interval := time.Second / time.Duration(rate)
	var mu sync.Mutex
	var samples []sample
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; ; i++ {
		due := start.Add(time.Duration(i) * interval)
		select {
		case <-ctx.Done():
			wg.Wait()
			return samples
		case <-time.After(time.Until(due)):
		}
		wg.Go(func() {
			sent := time.Now()
			err := send(context.WithoutCancel(ctx))
			s := sample{latency: time.Since(due), lag: sent.Sub(due), err: err}
			mu.Lock()
			samples = append(samples, s)
			mu.Unlock()
		})
	}
}
