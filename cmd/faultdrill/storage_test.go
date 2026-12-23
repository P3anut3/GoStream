package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// uploadAPI answers like the API and the storage behind the gateway, for one upload with chunks of 4 bytes.
type uploadAPI struct {
	parts map[int][]byte
	size  int
	down  bool // the storage is gone
}

func (f *uploadAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	isPart := strings.HasPrefix(r.URL.Path, "/bucket/")
	if signedIn := r.Header.Get("Authorization") == "Bearer t"; signedIn == (isPart || strings.HasPrefix(r.URL.Path, "/media/")) {
		answer(http.StatusUnauthorized, nil) // the API wants the token, the storage must not see it
		return
	}
	switch path := r.Method + " " + r.URL.Path; {
	case path == "POST /uploads/sessions":
		var file struct {
			Size int    `json:"size"`
			MD5  string `json:"md5"`
		}
		_ = json.NewDecoder(r.Body).Decode(&file)
		f.size = file.Size
		answer(http.StatusCreated, uploadSession{ID: "s1", ChunkSize: 4, Chunks: (file.Size + 3) / 4})
	case strings.HasPrefix(path, "POST /uploads/sessions/s1/parts/"):
		var chunk struct {
			MD5 string `json:"md5"`
		}
		_ = json.NewDecoder(r.Body).Decode(&chunk)
		answer(http.StatusOK, map[string]string{"url": "/bucket/" + r.URL.Path[len("/uploads/sessions/s1/parts/"):] + "?md5=" + chunk.MD5, "content_md5": "sum of " + chunk.MD5})
	case f.down:
		answer(http.StatusServiceUnavailable, nil)
	case isPart && r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		sum := fmt.Sprintf("%x", md5.Sum(body))
		if r.URL.Query().Get("md5") != sum || r.Header.Get("Content-Md5") != "sum of "+sum || r.Header.Get("Content-Type") != "" {
			answer(http.StatusBadRequest, nil)
			return
		}
		var index int
		_, _ = fmt.Sscanf(r.URL.Path, "/bucket/%d", &index)
		f.parts[index] = body
	case path == "GET /uploads/sessions/s1":
		session := uploadSession{ID: "s1", ChunkSize: 4, Received: []int{}}
		for index := range 10 {
			if f.parts[index] != nil {
				session.Received = append(session.Received, index)
			}
		}
		answer(http.StatusOK, session)
	case path == "POST /uploads/sessions/s1/complete":
		if len(f.file()) != f.size {
			answer(http.StatusConflict, nil)
			return
		}
		answer(http.StatusOK, map[string]string{"play_url": "/media/videos/s1.mp4"})
	case path == "GET /media/videos/s1.mp4":
		_, _ = w.Write(f.file())
	default:
		answer(http.StatusNotFound, nil)
	}
}

func (f *uploadAPI) file() []byte {
	var file []byte
	for index := range 10 {
		file = append(file, f.parts[index]...)
	}
	return file
}

// An upload that is interrupted goes on with the chunks that are missing, and the file is the one that was sent.
func TestUploadGoesOnAfterAnInterruption(t *testing.T) {
	storage := &uploadAPI{parts: map[int][]byte{}}
	server := httptest.NewServer(storage)
	t.Cleanup(server.Close)
	ctx := context.Background()
	e := &drillEnv{api: newAPIClient(server.URL)}
	owner := &account{token: "t"}

	u, err := e.api.startOf(ctx, owner, []byte("aaaabbbbcc"))
	if err != nil || u.Chunks != 3 {
		t.Fatalf("start: %+v, %v", u, err)
	}
	if status, err := u.send(ctx, 0, 0); err != nil || status != http.StatusOK {
		t.Fatalf("first chunk: %d, %v", status, err)
	}
	if _, err := u.complete(ctx); err == nil {
		t.Error("an upload with missing chunks was completed")
	}
	storage.down = true
	if status, err := u.send(ctx, 1, 0); err != nil || status != http.StatusServiceUnavailable {
		t.Errorf("a chunk without the storage: %d, %v", status, err)
	}
	if _, status, err := u.progress(ctx); err != nil || status != http.StatusServiceUnavailable {
		t.Errorf("the progress without the storage: %d, %v", status, err)
	}
	storage.down = false
	kept, writable, err := e.resume(ctx, u)
	if err != nil || writable.IsZero() || !reflect.DeepEqual(kept, []int{0}) {
		t.Fatalf("resume: kept %v, %v, %v", kept, writable, err)
	}
	path, err := u.rest(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := u.readBack(ctx, path); err != nil || !same {
		t.Errorf("the file is the same: %v, %v", same, err)
	}
	storage.parts[1][0] = 'x'
	if same, err := u.readBack(ctx, path); err != nil || same {
		t.Errorf("a changed file is the same: %v, %v", same, err)
	}
	if _, err := u.readBack(ctx, "/media/videos/other.mp4"); err == nil {
		t.Error("a missing file was read")
	}
}

func TestStartOfReportsARefusal(t *testing.T) {
	server := httptest.NewServer(&uploadAPI{})
	t.Cleanup(server.Close)
	if _, err := newAPIClient(server.URL).startOf(context.Background(), &account{token: "other"}, []byte("a")); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refused upload: %v", err)
	}
}

func TestResumeGivesUpWithItsContext(t *testing.T) {
	server := httptest.NewServer(&uploadAPI{down: true})
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	e := &drillEnv{api: newAPIClient(server.URL)}
	u := &upload{api: e.api, owner: &account{token: "t"}, data: []byte("a"), uploadSession: uploadSession{ID: "s1", ChunkSize: 4, Chunks: 1}}
	if _, writable, err := e.resume(ctx, u); err == nil || !writable.IsZero() {
		t.Errorf("resume without a storage: %v, %v", writable, err)
	}
}

func TestRandomVideoLooksLikeMP4(t *testing.T) {
	video := randomVideo(100)
	if len(video) != 100 || http.DetectContentType(video) != "video/mp4" || bytes.Equal(video, randomVideo(100)) {
		t.Errorf("%d bytes, %s", len(video), http.DetectContentType(video))
	}
	if got := hexMD5([]byte("a")); got != "0cc175b9c0f1b6a831c399e269772661" {
		t.Errorf("hexMD5 = %s", got)
	}
	if raw := md5.Sum([]byte("a")); base64.StdEncoding.EncodeToString(raw[:]) != "DMF1ucDxtqgxw5niaXcmYQ==" {
		t.Error("the encodings differ")
	}
}

func TestFirstWith(t *testing.T) {
	samples := []sample{
		{kind: kindMedia, start: at(1), outcome: "206"}, // before the restart
		{kind: kindMedia, start: at(5), outcome: "503"},
		{kind: kindMedia, start: at(8), outcome: "206"},
		{kind: kindMedia, start: at(7), outcome: "206"}, // samples are in the order of their ends
		{kind: kindMedia, start: at(8.5), outcome: "206"},
		{kind: kindDetail, start: at(6), outcome: "206"},
	}
	if got := firstWith(samples, kindMedia, "206", at(3)); !got.Equal(at(7)) {
		t.Errorf("first = %v, want %v", got, at(7))
	}
	if got := firstWith(samples, kindMedia, "206", at(9)); !got.IsZero() {
		t.Errorf("after the last one: %v", got)
	}
}

func TestExpectRefused(t *testing.T) {
	refused := func(second float64, took time.Duration, outcome string) sample {
		return sample{kind: kindMedia, start: at(second), latency: took, outcome: outcome}
	}
	for name, c := range map[string]struct {
		samples []sample
		ok      bool
	}{
		"quick refusals":              {[]sample{refused(1, time.Millisecond, "503"), refused(2, 900*time.Millisecond, "503")}, true},
		"others are not looked at":    {[]sample{refused(1, time.Millisecond, "503"), refused(9, time.Minute, "206"), {kind: kindDetail, start: at(1), outcome: "200"}}, true},
		"one that made people wait":   {[]sample{refused(1, time.Millisecond, "503"), refused(2, 1100*time.Millisecond, "503")}, false},
		"one with another answer":     {[]sample{refused(1, time.Millisecond, "503"), refused(2, time.Millisecond, "404")}, false},
		"nothing was asked, so no OK": {nil, false},
	} {
		r := drillResult{samples: c.samples}
		r.expectRefused(kindMedia, at(0), at(5), time.Second, "看视频")
		if len(r.checks) != 1 || r.checks[0].ok != c.ok {
			t.Errorf("%s: %+v", name, r.checks)
		}
	}
}

func TestResumeState(t *testing.T) {
	for _, c := range []struct {
		identical bool
		err       error
		want      string
	}{
		{true, nil, "一样；存储启动 17 秒后第二片传了上去"},
		{false, nil, "传完了，但是内容不一样"},
		{false, fmt.Errorf("the second chunk: gone"), "the second chunk: gone"},
	} {
		if got := resumeState(at(17), at(0), c.identical, c.err); got != c.want {
			t.Errorf("resumeState = %q, want %q", got, c.want)
		}
	}
}
