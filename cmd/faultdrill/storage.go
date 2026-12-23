package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// The drill on the object storage, which holds the videos, the covers and the chunks of unfinished uploads. It goes
// away in the middle of an upload.
const (
	watchedSize     = 1 << 20  // the video that viewers open during the drill
	watchedRange    = 64 << 10 // how much of it each of them asks for, as a player does first
	interruptedSize = 11 << 20 // the author's upload: three chunks of at most 5 MiB
	storageRetry    = 2 * time.Second
	// storageAnswer is how soon the gateway says that the storage is gone, once it has noticed (noticeTime), and
	// uploadAnswer how soon the API does, which tries to connect twice.
	storageAnswer = time.Second
	uploadAnswer  = 3 * time.Second
	// storageTimeout is how long the storage may take to accept chunks again after it was started. It serves files
	// after about 2 seconds, but writes only when all of its volumes have reported, some 15 seconds later.
	storageTimeout = time.Minute
)

const storageStopIntro = "作者正在分片上传一个 11 MiB 的视频，传完第一片时 `docker compose stop storage`：对象存储退出，它的服务名也从 Docker 的 DNS 里消失。" +
	"视频、封面和没传完的分片都在它那里。故障中观众每秒打开 5 次同一个视频文件，粉丝每 2 秒试一次开始上传，作者每 2 秒重试一次第二片。" +
	"预期：首页、详情、点赞照常，也不变慢；/readyz 仍然是 200，网关不会因为存储的问题把 API 拿掉；看视频、传分片由网关马上回答 503，开始上传、查进度由 API 回答 503，没有人干等；" +
	"存储回来以后先能看视频，能写还要再等十几秒（它要等自己的数据卷都报到），然后作者接着传剩下的两片，第一片不用重传，合成的文件和原来的一个字节都不差。"

// upload is a chunked upload that a drill takes step by step, the way the upload page does.
type upload struct {
	api   *apiClient
	owner *account
	data  []byte
	uploadSession
}

// uploadSession is what the API says about a chunked upload.
type uploadSession struct {
	ID        string `json:"session_id"`
	ChunkSize int    `json:"chunk_size"`
	Chunks    int    `json:"chunks"`
	Received  []int  `json:"received"`
}

// startOf starts owner's upload of data.
func (a *apiClient) startOf(ctx context.Context, owner *account, data []byte) (*upload, error) {
	u := &upload{api: a, owner: owner, data: data}
	status, err := a.do(ctx, call{method: http.MethodPost, path: "/uploads/sessions", token: owner.bearer(), out: &u.uploadSession,
		body: map[string]any{"filename": "drill.mp4", "size": len(data), "md5": hexMD5(data)}})
	if err != nil || status != http.StatusCreated || u.ID == "" || u.ChunkSize < 1 {
		return nil, fmt.Errorf("start an upload: status %d, %v", status, err)
	}
	return u, nil
}

// send asks the API for the address of a chunk and sends the chunk there: through the gateway to the storage. The
// status is the storage's (or the gateway's) answer, or the API's when it gave no address.
func (u *upload) send(ctx context.Context, index int, timeout time.Duration) (int, error) {
	chunk := u.data[index*u.ChunkSize : min((index+1)*u.ChunkSize, len(u.data))]
	var part struct {
		URL        string `json:"url"`
		ContentMD5 string `json:"content_md5"`
	}
	status, err := u.api.do(ctx, call{method: http.MethodPost, path: fmt.Sprintf("/uploads/sessions/%s/parts/%d", u.ID, index),
		token: u.owner.bearer(), body: map[string]string{"md5": hexMD5(chunk)}, out: &part})
	if err != nil || status != http.StatusOK {
		return status, err
	}
	return u.api.do(ctx, call{method: http.MethodPut, path: part.URL, body: chunk, header: http.Header{"Content-Md5": {part.ContentMD5}}, timeout: timeout})
}

// progress asks which chunks have arrived.
func (u *upload) progress(ctx context.Context) ([]int, int, error) {
	var s uploadSession
	status, err := u.api.do(ctx, call{method: http.MethodGet, path: "/uploads/sessions/" + u.ID, token: u.owner.bearer(), out: &s})
	return s.Received, status, err
}

// complete has the API put the chunks together and returns the address of the video.
func (u *upload) complete(ctx context.Context) (path string, err error) {
	var merged struct {
		PlayURL string `json:"play_url"`
	}
	status, err := u.api.do(ctx, call{method: http.MethodPost, path: "/uploads/sessions/" + u.ID + "/complete", token: u.owner.bearer(), out: &merged})
	if err != nil || status != http.StatusOK || merged.PlayURL == "" {
		return "", fmt.Errorf("complete the upload: status %d, %v", status, err)
	}
	return merged.PlayURL, nil
}

// rest sends the chunks from index first on and completes the upload.
func (u *upload) rest(ctx context.Context, first int) (path string, err error) {
	for index := first; index < u.Chunks; index++ {
		if status, err := u.send(ctx, index, storageTimeout); err != nil || status != http.StatusOK {
			return "", fmt.Errorf("chunk %d: status %d, %v", index, status, err)
		}
	}
	return u.complete(ctx)
}

// readBack says whether the file at path is exactly the uploaded data.
func (u *upload) readBack(ctx context.Context, path string) (bool, error) {
	var file []byte
	status, err := u.api.do(ctx, call{method: http.MethodGet, path: path, out: &file, timeout: storageTimeout})
	if err != nil || status != http.StatusOK {
		return false, fmt.Errorf("read the video: status %d, %v", status, err)
	}
	return bytes.Equal(file, u.data), nil
}

func hexMD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// randomVideo returns size bytes that start like an MP4 file, which is all the server looks at.
func randomVideo(size int) []byte {
	data := make([]byte, size)
	_, _ = rand.Read(data) // crypto/rand.Read never fails
	copy(data, "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	return data
}

// firstWith returns when the first request of kind with this outcome began, at or after since; zero without one.
func firstWith(samples []sample, kind, outcome string, since time.Time) time.Time {
	var first time.Time
	for _, s := range samples {
		if s.kind == kind && s.outcome == outcome && !s.start.Before(since) && (first.IsZero() || s.start.Before(first)) {
			first = s.start
		}
	}
	return first
}

// expectRefused checks that every request of kind that began in [from, to) was answered 503 within limit.
func (r *drillResult) expectRefused(kind string, from, to time.Time, limit time.Duration, what string) {
	samples := between(r.samples, kind, from, to)
	got := outcomes(samples)
	slowest := percentile(latencies(samples), 1)
	r.expect(len(samples) > 0 && got["503"] == len(samples) && slowest <= limit, what,
		fmt.Sprintf("%s，最慢 %s", formatOutcomes(got), formatLatency(slowest)))
}

// storageStop stops the object storage in the middle of an upload, while videos are watched.
func (e *drillEnv) storageStop(ctx context.Context) drillResult {
	r := drillResult{name: "storage-stop", title: "对象存储停止 " + formatSeconds(e.d.storageDown), intro: storageStopIntro}
	watched, unfinished, err := e.beginUploads(ctx)
	if err != nil {
		r.err = err
		return r
	}
	u, err := e.begin(ctx, &r, false)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	stopLikes := u.startLikes(e, time.Second/2)
	defer stopLikes()
	u.p.every(u.load, kindMedia, 200*time.Millisecond, func() (int, error) {
		return e.api.do(context.Background(), call{method: http.MethodGet, path: watched, header: http.Header{"Range": {fmt.Sprintf("bytes=0-%d", watchedRange-1)}}})
	})
	u.p.every(u.load, kindReady, time.Second, func() (int, error) { return e.api.get(context.Background(), "/readyz", "", 0) })
	r.event(r.start, "开始背景请求；作者的上传一共 %d 片，已经传了第一片", unfinished.Chunks)
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}

	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, "stop", "storage")
	r.event(r.origin, "docker compose stop storage（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	stopped := time.Now()
	running := false
	defer func() {
		if !running {
			_, _ = e.compose.run(context.Background(), "start", "storage")
		}
	}()
	trying, stopTrying := context.WithCancel(u.load)
	defer stopTrying()
	u.p.every(trying, kindUpload, storageRetry, func() (int, error) { return e.startUpload(e.fans[4]) })
	u.p.every(trying, kindChunk, storageRetry, func() (int, error) { return unfinished.send(context.Background(), 1, 0) })
	u.p.every(trying, kindProgress, storageRetry, func() (int, error) {
		_, status, err := unfinished.progress(context.Background())
		return status, err
	})
	if err := sleepUntil(ctx, r.origin.Add(e.d.storageDown)); err != nil {
		return u.abort(err)
	}
	stopTrying()
	refusedUntil := time.Now()

	back := time.Now()
	r.phases = append(r.phases, phase{name: "恢复后", start: back})
	took, err = e.compose.timed(ctx, "start", "storage")
	r.event(back, "docker compose start storage（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	running = true
	kept, writable, resumeErr := e.resume(ctx, unfinished)
	identical := false
	if resumeErr == nil {
		r.event(writable, "第二片传上去了")
		var path string
		if path, resumeErr = unfinished.rest(ctx, 2); resumeErr == nil {
			r.event(time.Now(), "三片合成了一个视频")
			identical, resumeErr = unfinished.readBack(ctx, path)
		}
	}
	if err := sleepUntil(ctx, back.Add(e.d.after)); err != nil {
		return u.abort(err)
	}
	u.finish()
	watchable := firstWith(r.samples, kindMedia, "206", back)
	if !watchable.IsZero() {
		r.event(watchable, "视频又能看了")
	}
	_, storedErr := e.waitStored(ctx)
	counts, countsErr := e.store.counts(ctx, e.author.id)

	for _, kind := range background {
		r.expectAll(kind, r.start, r.end, "200", kind+"从头到尾都是 200")
	}
	r.expectAll(kindLike, r.start, r.end, "204", "点赞从头到尾都是 204")
	during := summarizeReads(r.samples, r.origin, back)
	r.expect(during.total > 0 && during.slow == 0, "存储停着的时候，首页、详情、/me 没有变慢", fmt.Sprintf("%d 个，最慢 %s", during.total, formatLatency(during.slowest)))
	r.expectAll(kindReady, r.start, r.end, "200", "/readyz 从头到尾都是 200")
	r.expectRefused(kindMedia, stopped.Add(noticeTime), refusedUntil, storageAnswer, "看视频：网关发现以后，"+formatSeconds(storageAnswer)+"内回答 503")
	r.expectRefused(kindChunk, stopped.Add(noticeTime), refusedUntil, storageAnswer, "传分片：网关发现以后，"+formatSeconds(storageAnswer)+"内回答 503")
	r.expectRefused(kindUpload, stopped, refusedUntil, uploadAnswer, "开始上传："+formatSeconds(uploadAnswer)+"内回答 503")
	r.expectRefused(kindProgress, stopped, refusedUntil, uploadAnswer, "查进度："+formatSeconds(uploadAnswer)+"内回答 503，不是 404，页面不会以为上传没了")
	r.expect(!watchable.IsZero(), "存储回来以后，视频又能看了", delay(watchable, back))
	if !watchable.IsZero() {
		r.expectAll(kindMedia, watchable, r.end, "206", "从那以后，看视频没有再失败")
	}
	r.expect(slices.Equal(kept, []int{0}), "停之前传的第一片还在，不用重传", fmt.Sprintf("回来以后收到的分片：%v", kept))
	r.expect(resumeErr == nil && identical, "接着传完剩下的两片，合成的视频和原来的一个字节都不差", resumeState(writable, back, identical, resumeErr))
	e.expectStored(&r, counts, errors.Join(storedErr, countsErr))

	r.note("从停止命令到网关发现（停完再加 %s）的看视频请求：%s。", formatSeconds(noticeTime), formatOutcomes(outcomes(between(r.samples, kindMedia, r.origin, stopped.Add(noticeTime)))))
	e.addLogs(ctx, &r, false)
	e.addGatewayLog(ctx, &r)
	return r
}

// beginUploads puts a video into the storage for the viewers and returns its address, and starts the author's upload
// that the fault interrupts, with its first chunk sent.
func (e *drillEnv) beginUploads(ctx context.Context) (watched string, unfinished *upload, err error) {
	if err := e.freshTokens(ctx); err != nil {
		return "", nil, err
	}
	first, err := e.api.startOf(ctx, e.author, randomVideo(watchedSize))
	if err != nil {
		return "", nil, err
	}
	if watched, err = first.rest(ctx, 0); err != nil {
		return "", nil, err
	}
	if unfinished, err = e.api.startOf(ctx, e.author, randomVideo(interruptedSize)); err != nil {
		return "", nil, err
	}
	if status, err := unfinished.send(ctx, 0, storageTimeout); err != nil || status != http.StatusOK {
		return "", nil, fmt.Errorf("first chunk: status %d, %v", status, err)
	}
	return watched, unfinished, nil
}

// resume waits until the API can say which chunks of u the storage has kept, and until the second one arrives.
func (e *drillEnv) resume(ctx context.Context, u *upload) (kept []int, writable time.Time, err error) {
	if _, err := waitFor(ctx, storageTimeout, 200*time.Millisecond, func(ctx context.Context) bool {
		received, status, err := u.progress(ctx)
		kept = received
		return err == nil && status == http.StatusOK
	}); err != nil {
		return nil, time.Time{}, fmt.Errorf("the upload's progress: %w", err)
	}
	writable, err = waitFor(ctx, storageTimeout, 200*time.Millisecond, func(ctx context.Context) bool {
		status, err := u.send(ctx, 1, storageTimeout)
		return err == nil && status == http.StatusOK
	})
	if err != nil {
		return kept, time.Time{}, fmt.Errorf("the second chunk: %w", err)
	}
	return kept, writable, nil
}

func resumeState(writable, back time.Time, identical bool, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case !identical:
		return "传完了，但是内容不一样"
	default:
		return fmt.Sprintf("一样；存储启动 %s第二片传了上去", delay(writable, back))
	}
}
