package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fanCount   = 5  // fans like the author's videos; the author gets the notifications
	videoCount = 80 // the author's videos: 5 fans × 80 videos = 400 likes, more than all drills use
	// maxInFlight bounds the background requests in flight. At the drills' rates and a 5-second
	// timeout they stay far below it; requests over it are not sent and counted as dropped.
	maxInFlight = 500
)

// Kinds of requests, in the order of the report's tables.
const (
	kindGuestFeed = "游客首页"
	kindUserFeed  = "登录用户首页"
	kindFollowing = "关注流"
	kindDetail    = "视频详情"
	kindMe        = "我的信息 /me"
	kindLike      = "点赞"
	kindComment   = "发表评论"
	kindPublish   = "发布视频"
	kindLogin     = "登录"
	kindUpload    = "开始分片上传"
	kindChunk     = "传一个分片"
	kindProgress  = "查上传进度"
	kindMedia     = "看视频文件 /media"
	kindImpatient = "游客首页（300 毫秒放弃）"
	kindPatient   = "游客首页（等 30 秒）"
	kindReady     = "就绪检查 /readyz"
	kindLive      = "存活检查 /healthz"
	kindStream    = "推送连接"
)

var kindOrder = []string{kindGuestFeed, kindUserFeed, kindFollowing, kindDetail, kindMe, kindLike, kindComment, kindPublish, kindLogin, kindUpload,
	kindChunk, kindProgress, kindMedia, kindImpatient, kindPatient, kindReady, kindLive, kindStream}

// durations are the lengths of the drills' stretches. RabbitMQ and the worker are away for more than 10 seconds, so that
// the reader's inbox is no longer believed before they are back.
type durations struct {
	before     time.Duration // background requests before a fault
	after      time.Duration // background requests after a service is back
	redisDown  time.Duration // Redis stopped or paused
	rabbitDown time.Duration // RabbitMQ stopped
	rabbitHang time.Duration // RabbitMQ paused
	workerDown time.Duration // from killing the worker to starting it
	mysqlDown  time.Duration // MySQL paused
	lockHold   time.Duration // tables locked
	// storageDown is how long the object storage is stopped.
	storageDown time.Duration
	// instanceDown is how long one of two API instances is away: longer than the 12 seconds that the gateway waits for
	// an answer, or nobody sees what it does then. observe is how long a release watches a new instance.
	instanceDown time.Duration
	observe      time.Duration
	// lockRequests is the first part of the lock, in which clients give up on requests. It ends more
	// than lockWaitTimeout before the unlock, so that MySQL's giving up shows before the unlock.
	lockRequests time.Duration
}

var (
	normalDurations = durations{before: 10 * time.Second, after: 20 * time.Second, redisDown: 30 * time.Second,
		rabbitDown: 60 * time.Second, rabbitHang: 20 * time.Second, workerDown: 15 * time.Second, mysqlDown: 10 * time.Second,
		lockHold: 15 * time.Second, lockRequests: 8 * time.Second, storageDown: 15 * time.Second, instanceDown: 15 * time.Second, observe: 8 * time.Second}
	quickDurations = durations{before: 3 * time.Second, after: 8 * time.Second, redisDown: 10 * time.Second,
		rabbitDown: 15 * time.Second, rabbitHang: 12 * time.Second, workerDown: 12 * time.Second, mysqlDown: 5 * time.Second,
		lockHold: 10 * time.Second, lockRequests: 3 * time.Second, storageDown: 10 * time.Second, instanceDown: 14 * time.Second, observe: 3 * time.Second}
)

// account is a user the drills registered. Its token changes when it signs in again, possibly while
// background requests read it, hence the lock.
type account struct {
	id       uint64
	name     string
	password string

	mu       sync.Mutex
	token    string
	loggedIn time.Time
}

func (a *account) bearer() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token
}

// drillEnv is what every drill uses: the API and its metrics, the Compose project, MySQL as root, and
// the accounts and videos that setup made.
type drillEnv struct {
	api      *apiClient
	metrics  *metricsClient
	compose  composeCLI
	store    *store
	d        durations
	progress io.Writer
	// rolloutPath is the compiled cmd/rollout; empty means go run.
	rolloutPath string

	author *account
	reader *account // follows the author and many others, and so has an inbox for the following feed
	fans   []*account
	videos []uint64
	pairs  *pairPool
	skew   time.Duration // how far Docker's clock is ahead of this machine's
	logins []time.Time   // recent logins, to stay under the API's limit
	next   atomic.Uint64 // which video the next detail request reads
	liked  atomic.Int64  // likes that the API accepted in all drills so far
}

func (e *drillEnv) accounts() []*account {
	return append([]*account{e.author, e.reader}, e.fans...)
}

// say writes a progress line with the time.
func (e *drillEnv) say(format string, args ...any) {
	fmt.Fprintf(e.progress, "%s %s\n", time.Now().Format(time.TimeOnly), fmt.Sprintf(format, args...))
}

// setupInfo is what setup made, for the report.
type setupInfo struct {
	users   int
	videos  int
	skew    time.Duration
	skewErr error
	d       durations
}

// setup waits for the API, registers the author, the fans and the reader, signs them in, writes the author's
// videos and whom the reader follows, and builds the Redis timeline and the reader's inbox with a first page each.
func (e *drillEnv) setup(ctx context.Context) (setupInfo, error) {
	if _, err := waitFor(ctx, 2*time.Minute, 500*time.Millisecond, func(ctx context.Context) bool {
		status, err := e.api.get(ctx, "/readyz", "", 2*time.Second)
		return err == nil && status == http.StatusOK
	}); err != nil {
		return setupInfo{}, fmt.Errorf("the API did not become ready: %w", err)
	}
	var err error
	if e.author, err = e.register(ctx, "drill_author"); err != nil {
		return setupInfo{}, err
	}
	if e.reader, err = e.register(ctx, "drill_reader"); err != nil {
		return setupInfo{}, err
	}
	for i := 1; i <= fanCount; i++ {
		fan, err := e.register(ctx, fmt.Sprintf("drill_fan%d", i))
		if err != nil {
			return setupInfo{}, err
		}
		e.fans = append(e.fans, fan)
	}
	for _, a := range e.accounts() {
		if status, err := e.login(ctx, a); err != nil || status != http.StatusOK {
			return setupInfo{}, fmt.Errorf("sign in %s: status %d, %v", a.name, status, err)
		}
	}
	if e.videos, err = e.store.seedVideos(ctx, e.author.id, videoCount); err != nil {
		return setupInfo{}, err
	}
	if err := e.store.seedFollowing(ctx, e.reader.id, e.author.id, followedAuthors); err != nil {
		return setupInfo{}, err
	}
	e.pairs = newPairPool(e.fans, e.videos)
	// The first page builds the Redis timeline, which the drills' pages then read.
	if status, err := e.api.get(ctx, "/feed?limit=10", "", requestTimeout); err != nil || status != http.StatusOK {
		return setupInfo{}, fmt.Errorf("first page of the feed: status %d, %v", status, err)
	}
	if _, status, err := e.followingPage(ctx, ""); err != nil || status != http.StatusOK {
		return setupInfo{}, fmt.Errorf("first page of the following feed: status %d, %v", status, err)
	}
	info := setupInfo{users: len(e.accounts()), videos: len(e.videos), d: e.d}
	info.skew, info.skewErr = e.measureSkew(ctx)
	if info.skewErr == nil {
		e.skew = info.skew
	}
	return info, nil
}

// register makes an account with a random password.
func (e *drillEnv) register(ctx context.Context, name string) (*account, error) {
	a := &account{name: name, password: randomHex(12)}
	var created struct {
		ID uint64 `json:"id"`
	}
	status, err := e.api.do(ctx, call{method: http.MethodPost, path: "/users",
		body: map[string]string{"username": a.name, "password": a.password}, out: &created})
	if err != nil || status != http.StatusCreated || created.ID == 0 {
		return nil, fmt.Errorf("register %s: status %d, %v", name, status, err)
	}
	a.id = created.ID
	return a, nil
}

// login signs a in and keeps its new token when the answer is 200. The API allows 10 logins a minute
// per IP, and all requests of this program come from one IP, so it first waits until fewer than 9
// were sent in the last minute.
func (e *drillEnv) login(ctx context.Context, a *account) (int, error) {
	now := time.Now()
	e.logins = recentLogins(e.logins, now)
	if err := sleep(ctx, loginWait(e.logins, now)); err != nil {
		return 0, err
	}
	e.logins = append(recentLogins(e.logins, time.Now()), time.Now())
	var got struct {
		Token string `json:"token"`
	}
	status, err := e.api.do(ctx, call{method: http.MethodPost, path: "/login",
		body: map[string]string{"username": a.name, "password": a.password}, out: &got})
	if err == nil && status == http.StatusOK {
		if got.Token == "" {
			return status, errors.New("login answered 200 without a token")
		}
		a.mu.Lock()
		a.token, a.loggedIn = got.Token, time.Now()
		a.mu.Unlock()
	}
	return status, err
}

const (
	loginWindow  = time.Minute
	loginsAtMost = 9 // the API allows 10 a minute per IP; one less leaves room for clock differences
)

// recentLogins keeps the logins of the last minute.
func recentLogins(logins []time.Time, now time.Time) []time.Time {
	kept := logins[:0]
	for _, t := range logins {
		if now.Sub(t) < loginWindow {
			kept = append(kept, t)
		}
	}
	return kept
}

// loginWait is how long to wait before the next login so that at most loginsAtMost fall in any
// minute; recent holds the logins of the last minute, oldest first.
func loginWait(recent []time.Time, now time.Time) time.Duration {
	if len(recent) < loginsAtMost {
		return 0
	}
	return recent[len(recent)-loginsAtMost].Add(loginWindow).Sub(now) + 100*time.Millisecond
}

// freshTokens signs in again every account whose token is older than 10 minutes (tokens last 15), so
// that no drill runs with a token that expires halfway.
func (e *drillEnv) freshTokens(ctx context.Context) error {
	for _, a := range e.accounts() {
		a.mu.Lock()
		age := time.Since(a.loggedIn)
		a.mu.Unlock()
		if age < 10*time.Minute {
			continue
		}
		if status, err := e.login(ctx, a); err != nil || status != http.StatusOK {
			return fmt.Errorf("sign in %s again: status %d, %v", a.name, status, err)
		}
	}
	return nil
}

// measureSkew estimates how far Docker's clock, by which the logs are stamped, is ahead of this
// machine's: it sends one request with a request ID of its own and finds that request's access log
// line. The line is written just before the answer leaves, so the middle of the request is a good
// guess for this machine's time of it.
func (e *drillEnv) measureSkew(ctx context.Context) (time.Duration, error) {
	id := "faultdrill-clock-" + randomHex(8)
	before := time.Now()
	status, err := e.api.do(ctx, call{method: http.MethodGet, path: "/videos/" + strconv.FormatUint(e.videos[0], 10),
		header: http.Header{"X-Request-Id": {id}}})
	middle := before.Add(time.Since(before) / 2)
	if err != nil || status != http.StatusOK {
		return 0, fmt.Errorf("request for the clock: status %d, %v", status, err)
	}
	var logged time.Time
	_, err = waitFor(ctx, 10*time.Second, 500*time.Millisecond, func(ctx context.Context) bool {
		lines, err := e.compose.logs(ctx, "api")
		if err != nil {
			return false
		}
		for _, line := range lines {
			if strings.Contains(line, id) {
				entry, ok := parseLogLine(line, 0)
				logged = entry.at
				return ok
			}
		}
		return false
	})
	if err != nil {
		return 0, fmt.Errorf("find the clock request in the API's log: %w", err)
	}
	return logged.Sub(middle), nil
}

// readLog reads service's log with this machine's times.
func (e *drillEnv) readLog(ctx context.Context, service string) ([]logEntry, error) {
	lines, err := e.compose.logs(ctx, service)
	if err != nil {
		return nil, err
	}
	return parseLog(lines, e.skew), nil
}

// startLoad starts the background requests of drills 1 to 4 until ctx ends: guests read the first
// page of the feed 10 times a second, a signed-in fan twice a second, videos are read 5 times a second
// in turn, and another fan reads /me once a second.
func (e *drillEnv) startLoad(ctx context.Context, p *prober) {
	get := func(path string, a *account) func() (int, error) {
		return func() (int, error) {
			token := ""
			if a != nil {
				token = a.bearer()
			}
			return e.api.get(context.Background(), path, token, 0)
		}
	}
	p.every(ctx, kindGuestFeed, 100*time.Millisecond, get("/feed?limit=10", nil))
	p.every(ctx, kindUserFeed, 500*time.Millisecond, get("/feed?limit=10", e.fans[0]))
	p.every(ctx, kindDetail, 200*time.Millisecond, func() (int, error) {
		video := e.videos[e.next.Add(1)%uint64(len(e.videos))]
		return e.api.get(context.Background(), "/videos/"+strconv.FormatUint(video, 10), "", 0)
	})
	p.every(ctx, kindMe, time.Second, get("/me", e.fans[1]))
}

// like has the next fan like a video it has not liked yet.
func (e *drillEnv) like() (int, error) {
	fan, video, ok := e.pairs.take()
	if !ok {
		return 0, errNoPairs
	}
	status, err := e.api.do(context.Background(), call{method: http.MethodPut, path: fmt.Sprintf("/videos/%d/like", video), token: fan.bearer()})
	if err == nil && status == http.StatusNoContent {
		e.liked.Add(1)
	}
	return status, err
}

// startUpload starts a chunked upload of a 1 MiB file; the session lives in Redis.
func (e *drillEnv) startUpload(a *account) (int, error) {
	body := map[string]any{"filename": "drill.mp4", "size": 1 << 20, "md5": strings.Repeat("0", 32)}
	return e.api.do(context.Background(), call{method: http.MethodPost, path: "/uploads/sessions", token: a.bearer(), body: body})
}

// pairPool hands out (fan, video) pairs that have not been liked yet, taking the fans in turn so that
// each stays far under the API's limit of 60 writes a minute per user.
type pairPool struct {
	mu     sync.Mutex
	fans   []*account
	videos []uint64
	next   []int // per fan: the index of the next video it likes
	turn   int   // the fan whose turn it is
}

func newPairPool(fans []*account, videos []uint64) *pairPool {
	return &pairPool{fans: fans, videos: videos, next: make([]int, len(fans))}
}

func (p *pairPool) take() (*account, uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for range p.fans {
		f := p.turn
		p.turn = (p.turn + 1) % len(p.fans)
		if p.next[f] < len(p.videos) {
			video := p.videos[p.next[f]]
			p.next[f]++
			return p.fans[f], video, true
		}
	}
	return nil, 0, false
}

// randomHex returns n random bytes in hexadecimal.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}
