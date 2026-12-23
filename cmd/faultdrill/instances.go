package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gostream/internal/gateway"
)

// The drills on the API's own instances. Two of them run behind the gateway, and one is killed, frozen or
// replaced while requests keep coming. They run after all others: those watch the metrics of a single instance.
const (
	instanceCount     = 2
	instanceVideos    = 60 // new videos of the author for each drill, so that every like is a new one
	streamsPerAccount = 2
	// reconnectDelay is how soon the page opens a new notification stream after losing one
	// (frontend/src/stores/notifications.ts: 0.5 to 1 second).
	reconnectDelay = 500 * time.Millisecond
	// The times of gateway/haproxy.cfg, with some room. noticeTime is how long the gateway may take to see that an
	// instance does not answer any more: it asks every second, waits a second for the answer and wants two failures.
	// connectTime is how long a request may take that went to an instance which was gone and then to the other one,
	// stuckTime the same for an instance that takes requests but does not answer (timeout server).
	noticeTime  = 4 * time.Second
	connectTime = 2 * time.Second
	stuckTime   = 14 * time.Second
	// streamGap is how long a page may be without a notification stream when its instance stops or dies.
	streamGap = 3 * time.Second
	// instanceTimeout is how long the requests of these drills wait: longer than the gateway does.
	instanceTimeout = 20 * time.Second
	// slowRead is what counts as slow here; without a fault these reads take a few milliseconds.
	slowRead = 500 * time.Millisecond
	// commentBurst is how many comments are sent at the moment when an instance freezes. The gateway gives it about
	// half of them, and only on those it shows whether the gateway makes a comment again elsewhere.
	commentBurst = 10
)

const (
	killInstanceIntro = "网关后面有两个 API 实例，`docker kill --signal KILL` 其中一个：进程马上没了，相当于崩溃或者被 OOM 杀掉，过一会儿再启动它。" +
		"预期：网关连不上它就换另一个实例，读请求和点赞（重做一遍也没关系的）一个都不失败，最多慢 1 秒；" +
		"已经发给它、还没等到回答的发表评论，网关不敢重做（可能已经写进去了），这样的一两个会失败；" +
		"它身上的推送连接断开，页面自己重连到另一个实例；它回来以后，准备好了网关才给它请求。"
	pauseInstanceIntro = "网关后面有两个 API 实例，`docker pause` 其中一个：进程被冻结，端口还能连上，但不会有任何应答，相当于机器过载或者长时间卡顿。" +
		"预期：网关每秒问一次 /readyz，连续两次没有回答就不再给它请求，并且断开它身上的推送连接，页面重连到另一个实例；" +
		"没发现的这几秒里也只有几个请求分给它，因为网关总是选手上请求最少的实例，它手上的一直做不完；" +
		"这几个要等满 12 秒（网关等一个回答的时限），然后读请求和点赞换到另一个实例重做，发表评论不能重做，返回 504（冻结的那一刻同时发 10 条评论，总有几条分给它）；它解冻以后，网关又给它请求。"
	releaseIntro = "两个实例接着请求，用 `cmd/rollout` 发布一个新版本，再退回来。每次换一个：先加一个新的，准备好、通过检查、接上请求看一会儿没有问题，再停一个旧的；" +
		"旧的停之前先告诉网关不要再给新请求，做完手上的才退出。预期：一个请求都不失败，也没有明显变慢；推送连接断开以后很快重连上；收下的赞和评论一个不少、一个不多。"
	badReleaseIntro = "发布一个有问题的版本：镜像里漏了页面文件，进程能启动，就绪检查也是 200，但是打开首页是 404。" +
		"预期：发布工具直接问新实例几个地址，发现不对就把它撤掉，返回失败；原来的两个实例一个都没动，一个请求都不失败，镜像的标签也指回原来的版本。"
)

// instance is one container of the API.
type instance struct {
	id, name, image, address string
}

// docker runs a docker command that Compose has no form of for a single instance. The IDs it is given come from
// this project's docker compose ps.
func (c composeCLI) docker(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, lastLine(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// instances lists the API's containers, the oldest first.
func (c composeCLI) instances(ctx context.Context) ([]instance, error) {
	ids, err := c.run(ctx, "ps", "--all", "--quiet", "api")
	if err != nil {
		return nil, err
	}
	out, err := c.docker(ctx, "", append([]string{"inspect", "--format",
		"{{.Created}}|{{.ID}}|{{.Name}}|{{.Image}}|{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}"}, strings.Fields(ids)...)...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(out, "\n")
	slices.Sort(lines) // by the time they were created
	var instances []instance
	for _, line := range lines {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 5 {
			return nil, errors.New("docker inspect: unexpected output")
		}
		instances = append(instances, instance{id: f[1], name: strings.TrimPrefix(f[2], "/"), image: f[3], address: f[4]})
	}
	return instances, nil
}

// gatewayView is how the gateway saw the instances at one moment.
type gatewayView struct {
	at      time.Time
	servers []gateway.Server
}

// gatewayWatch asks the gateway for its view ten times a second.
type gatewayWatch struct {
	stop  context.CancelFunc
	done  chan struct{}
	mu    sync.Mutex
	views []gatewayView
}

func (e *drillEnv) watchGateway(address string) *gatewayWatch {
	ctx, stop := context.WithCancel(context.Background())
	w := &gatewayWatch{stop: stop, done: make(chan struct{})}
	client := &http.Client{Timeout: 2 * time.Second}
	go func() {
		defer close(w.done)
		for {
			if servers, err := gateway.Read(ctx, client, address); err == nil {
				w.mu.Lock()
				w.views = append(w.views, gatewayView{at: time.Now(), servers: servers})
				w.mu.Unlock()
			}
			if sleep(ctx, 100*time.Millisecond) != nil {
				return
			}
		}
	}()
	return w
}

// first returns when the gateway first saw, at or after t, what ok looks for; zero if it did not.
func (w *gatewayWatch) first(t time.Time, ok func([]gateway.Server) bool) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return firstView(w.views, t, ok)
}

func firstView(views []gatewayView, t time.Time, ok func([]gateway.Server) bool) time.Time {
	for _, v := range views {
		if !v.at.Before(t) && ok(v.servers) {
			return v.at
		}
	}
	return time.Time{}
}

// wait waits until the gateway sees what ok looks for.
func (w *gatewayWatch) wait(ctx context.Context, timeout time.Duration, ok func([]gateway.Server) bool) (time.Time, error) {
	from := time.Now()
	return waitFor(ctx, timeout, 100*time.Millisecond, func(context.Context) bool { return !w.first(from, ok).IsZero() })
}

// up says whether exactly n instances get requests.
func up(n int) func([]gateway.Server) bool {
	return func(servers []gateway.Server) bool {
		count := 0
		for _, s := range servers {
			if s.Up() {
				count++
			}
		}
		return count == n
	}
}

// serving says whether the instance at address gets requests.
func serving(address string, want bool) func([]gateway.Server) bool {
	return func(servers []gateway.Server) bool {
		own, _ := gateway.Split(servers, address)
		return own.Up() == want
	}
}

// keeper holds one notification stream open the way the page does: when it ends, it opens another one after
// reconnectDelay, and tries again until one is open.
type keeper struct {
	mu   sync.Mutex
	lost []time.Time     // when a stream ended
	gaps []time.Duration // how long it took until the next one was open
	open bool
}

func (e *drillEnv) keepStream(ctx context.Context, wg *sync.WaitGroup, a *account) *keeper {
	k := &keeper{}
	wg.Go(func() {
		var ended time.Time
		for ctx.Err() == nil {
			s, _, err := e.api.openStream(a.bearer())
			if err != nil || s == nil {
				_ = sleep(ctx, reconnectDelay)
				continue
			}
			k.mu.Lock()
			k.open = true
			if !ended.IsZero() {
				k.gaps = append(k.gaps, time.Since(ended))
			}
			k.mu.Unlock()
			select {
			case <-ctx.Done():
				s.close()
				return
			case <-s.done:
			}
			ended = time.Now()
			k.mu.Lock()
			k.open = false
			k.lost = append(k.lost, ended)
			k.mu.Unlock()
			_ = sleep(ctx, reconnectDelay)
		}
	})
	return k
}

// streamSummary adds up what became of the kept streams.
func streamSummary(keepers []*keeper) (open, lost int, longest time.Duration) {
	for _, k := range keepers {
		k.mu.Lock()
		if k.open {
			open++
		}
		lost += len(k.lost)
		for _, gap := range k.gaps {
			longest = max(longest, gap)
		}
		k.mu.Unlock()
	}
	return open, lost, longest
}

// streamsLost counts the kept streams that ended in [from, to).
func streamsLost(keepers []*keeper, from, to time.Time) int {
	count := 0
	for _, k := range keepers {
		k.mu.Lock()
		for _, at := range k.lost {
			if !at.Before(from) && at.Before(to) {
				count++
			}
		}
		k.mu.Unlock()
	}
	return count
}

// instanceRun is a drill on the instances in progress: the requests of the other drills and more, among them
// comments, which must not be made twice, and a notification stream for every open page.
type instanceRun struct {
	*drillRun
	gateway  *gatewayWatch
	keepers  []*keeper
	streams  sync.WaitGroup
	marker   string // begins the text of every comment of this drill
	comments atomic.Int64
	comment  func() (int, error) // writes one more comment
	closed   bool
}

// beginInstances makes sure that two instances take requests, writes new videos to like, opens the streams and starts
// the requests. From now on every request has a connection of its own; the other drills are over by then.
func (e *drillEnv) beginInstances(ctx context.Context, r *drillResult) (*instanceRun, []instance, error) {
	e.api = e.api.freshConnections(instanceTimeout)
	if _, err := e.compose.run(ctx, "up", "--detach", "--no-deps", "--no-build", "--no-recreate", "--scale", fmt.Sprintf("api=%d", instanceCount), "api"); err != nil {
		return nil, nil, err
	}
	address, err := e.compose.run(ctx, "port", "gateway", "8404")
	if err != nil {
		return nil, nil, err
	}
	u := &instanceRun{gateway: e.watchGateway(strings.TrimSpace(address)), marker: "drill-" + randomHex(6)}
	if _, err := u.gateway.wait(ctx, time.Minute, up(instanceCount)); err != nil {
		u.gateway.stop()
		return nil, nil, fmt.Errorf("two instances behind the gateway: %w", err)
	}
	instances, err := e.compose.instances(ctx)
	if err == nil && len(instances) != instanceCount {
		err = fmt.Errorf("%d instances instead of %d", len(instances), instanceCount)
	}
	if err == nil {
		err = e.moreVideos(ctx)
	}
	if err == nil {
		u.drillRun, err = e.begin(ctx, r, false)
	}
	if err != nil {
		u.gateway.stop()
		return nil, nil, err
	}
	for _, a := range e.accounts() {
		for range streamsPerAccount {
			u.keepers = append(u.keepers, e.keepStream(u.load, &u.streams, a))
		}
	}
	u.p.every(u.load, kindGuestFeed, 25*time.Millisecond, func() (int, error) {
		return e.api.get(context.Background(), "/feed?limit=10", "", 0)
	})
	u.p.every(u.load, kindDetail, 25*time.Millisecond, func() (int, error) {
		video := e.videos[e.next.Add(1)%uint64(len(e.videos))]
		return e.api.get(context.Background(), fmt.Sprintf("/videos/%d", video), "", 0)
	})
	u.startLikes(e, 500*time.Millisecond)
	u.comment = func() (int, error) {
		n := u.comments.Add(1)
		a := e.accounts()[n%int64(len(e.accounts()))]
		return e.api.do(context.Background(), call{method: http.MethodPost, token: a.bearer(),
			path: fmt.Sprintf("/videos/%d/comments", e.videos[n%int64(len(e.videos))]), body: map[string]string{"content": fmt.Sprintf("%s %d", u.marker, n)}})
	}
	u.p.every(u.load, kindComment, 500*time.Millisecond, u.comment)
	r.event(r.start, "两个实例在接请求；每秒约 110 个请求，另有 %d 条推送连接", len(u.keepers))
	return u, instances, nil
}

// moreVideos writes new videos of the author and lets the fans like those from now on.
func (e *drillEnv) moreVideos(ctx context.Context) error {
	videos, err := e.store.seedVideos(ctx, e.author.id, instanceVideos)
	if err != nil {
		return err
	}
	e.pairs = newPairPool(e.fans, videos)
	return nil
}

// finish stops the requests, then the streams, and the watch on the gateway.
func (u *instanceRun) finish() {
	if u.closed {
		return
	}
	u.closed = true
	open, lost, longest := streamSummary(u.keepers)
	u.drillRun.finish()
	u.streams.Wait()
	u.gateway.stop()
	<-u.gateway.done
	u.r.expect(open == len(u.keepers) && longest <= streamGap,
		fmt.Sprintf("%d 条推送连接最后都开着，断开过的 %s内重连上", len(u.keepers), formatSeconds(streamGap)),
		fmt.Sprintf("%d 条开着；断开过 %d 次，最长隔了 %s", open, lost, formatLatency(longest)))
}

func (u *instanceRun) abort(err error) drillResult {
	u.finish()
	u.r.err = err
	return *u.r
}

// readSummary is what became of the reads of a drill.
type readSummary struct {
	total   int
	failed  map[string]int // by kind and outcome
	slow    int            // how many took longer than slowRead
	slowest time.Duration
}

func summarizeReads(samples []sample, from, to time.Time) readSummary {
	sum := readSummary{failed: map[string]int{}}
	for _, kind := range background {
		for _, s := range between(samples, kind, from, to) {
			sum.total++
			sum.slowest = max(sum.slowest, s.latency)
			if s.latency > slowRead {
				sum.slow++
			}
			if s.outcome != "200" {
				sum.failed[kind+" "+s.outcome]++
			}
		}
	}
	return sum
}

// expectReads checks that no read failed during the whole drill, and that every one was answered within limit.
func (u *instanceRun) expectReads(limit time.Duration) {
	sum := summarizeReads(u.r.samples, u.r.start, u.r.end)
	seen := fmt.Sprintf("%d 个，没有失败的", sum.total)
	if len(sum.failed) > 0 {
		seen = fmt.Sprintf("%d 个里失败了：%s", sum.total, formatOutcomes(sum.failed))
	}
	u.r.expect(sum.total > 0 && len(sum.failed) == 0, "首页、详情、/me 从头到尾都是 200", seen)
	u.r.expect(sum.slowest <= limit, "最慢的一个也在 "+formatSeconds(limit)+"以内",
		fmt.Sprintf("最慢 %s；超过 %s的有 %d 个", formatLatency(sum.slowest), formatSeconds(slowRead), sum.slow))
}

// writeSummary is what became of the likes and the comments of a drill.
type writeSummary struct {
	failed    map[string]int // by kind and outcome
	likes     int            // failed likes
	comments  int            // failed comments
	elsewhere int            // failed ones that were not sent around the time of the fault
	accepted  int            // accepted comments
}

func summarizeWrites(samples []sample, from, to, fault time.Time) writeSummary {
	sum := writeSummary{failed: map[string]int{}}
	fail := func(s sample) {
		sum.failed[s.kind+" "+s.outcome]++
		if s.start.Before(fault.Add(-time.Second)) || s.start.After(fault.Add(noticeTime)) {
			sum.elsewhere++
		}
	}
	for _, s := range between(samples, kindLike, from, to) {
		if s.outcome != "204" {
			sum.likes++
			fail(s)
		}
	}
	for _, s := range between(samples, kindComment, from, to) {
		if s.outcome == "201" {
			sum.accepted++
			continue
		}
		sum.comments++
		fail(s)
	}
	return sum
}

// expectWrites checks that no like failed and at most cut comments, all of those sent around the time of the fault;
// what was accepted is stored, once.
func (u *instanceRun) expectWrites(ctx context.Context, e *drillEnv, cut int) {
	r := u.r
	sum := summarizeWrites(r.samples, r.start, r.end, r.origin)
	seen := "没有失败的"
	if len(sum.failed) > 0 {
		seen = formatOutcomes(sum.failed)
	}
	if cut == 0 {
		r.expect(len(sum.failed) == 0, "点赞和发表评论一个都没有失败", seen)
	} else {
		r.expect(sum.likes == 0 && sum.comments <= cut && sum.elsewhere == 0,
			fmt.Sprintf("点赞一个都没有失败；发表评论最多失败 %d 个，都是出事前后发给它的", cut), seen)
	}
	rows, distinct, err := e.store.comments(ctx, u.marker)
	// A comment whose answer was lost may be stored all the same, but never twice.
	r.expect(err == nil && rows == distinct && rows >= sum.accepted && rows <= sum.accepted+sum.comments,
		"收下的评论都在数据库里，没有一条写了两遍", fmt.Sprintf("收下 %d 条，数据库里 %d 条，其中内容不同的 %d 条%s", sum.accepted, rows, distinct, errorSuffix(err)))
	_, storedErr := e.waitStored(ctx)
	counts, countsErr := e.store.counts(ctx, e.author.id)
	r.expect(storedErr == nil && countsErr == nil && int64(counts.stored) >= e.liked.Load(), "收下的赞都在数据库里",
		fmt.Sprintf("所有演练一共收下 %d 个，数据库里 %d 个%s", e.liked.Load(), counts.stored, errorSuffix(errors.Join(storedErr, countsErr))))
}

// delay says how long after since something happened, or that it did not.
func delay(at, since time.Time) string {
	if at.IsZero() {
		return "没有等到"
	}
	return formatSeconds(at.Sub(since)) + "后"
}

func errorSuffix(err error) string {
	if err == nil {
		return ""
	}
	return "（" + err.Error() + "）"
}

// apiKill kills one of two instances and starts it again.
func (e *drillEnv) apiKill(ctx context.Context) drillResult {
	r := drillResult{name: "api-kill", title: "两个 API 实例杀掉一个", intro: killInstanceIntro}
	u, instances, err := e.beginInstances(ctx, &r)
	if err != nil {
		r.err = err
		return r
	}
	defer u.finish()
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}
	victim := instances[0]
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	if _, err := e.compose.docker(ctx, "", "kill", "--signal", "KILL", victim.id); err != nil {
		return u.abort(err)
	}
	r.event(r.origin, "docker kill --signal KILL %s", victim.name)
	if err := sleepUntil(ctx, r.origin.Add(e.d.instanceDown)); err != nil {
		return u.abort(err)
	}
	back := time.Now()
	if _, err := e.compose.docker(ctx, "", "start", victim.id); err != nil {
		return u.abort(err)
	}
	r.phases = append(r.phases, phase{name: "恢复后", start: back})
	r.event(back, "docker start %s", victim.name)
	returned, backErr := u.gateway.wait(ctx, 30*time.Second, up(instanceCount))
	if err := sleepUntil(ctx, back.Add(e.d.after/2)); err != nil {
		return u.abort(err)
	}
	u.finish()
	noticed := u.gateway.first(r.origin, serving(victim.address, false))
	if !noticed.IsZero() {
		r.event(noticed, "网关不再给它请求")
	}
	if backErr == nil {
		r.event(returned, "网关又给它请求")
	}
	r.expect(!noticed.IsZero() && noticed.Sub(r.origin) <= noticeTime, "网关 "+formatSeconds(noticeTime)+"内发现它没了", delay(noticed, r.origin))
	u.expectReads(connectTime)
	u.expectWrites(ctx, e, 2)
	r.expect(backErr == nil, "它启动以后，网关又给它请求", delay(returned, back))
	e.addGatewayLog(ctx, &r)
	return r
}

// apiPause freezes one of two instances for a while.
func (e *drillEnv) apiPause(ctx context.Context) drillResult {
	r := drillResult{name: "api-pause", title: "两个 API 实例卡住一个（暂停进程）", intro: pauseInstanceIntro}
	u, instances, err := e.beginInstances(ctx, &r)
	if err != nil {
		r.err = err
		return r
	}
	defer u.finish()
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}
	victim := instances[0]
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	if _, err := e.compose.docker(ctx, "", "pause", victim.id); err != nil {
		return u.abort(err)
	}
	r.event(r.origin, "docker pause %s", victim.name)
	for range commentBurst {
		u.p.fire(kindComment, u.comment)
	}
	thawed := false
	defer func() {
		if !thawed {
			_, _ = e.compose.docker(context.Background(), "", "unpause", victim.id)
		}
	}()
	if err := sleepUntil(ctx, r.origin.Add(e.d.instanceDown)); err != nil {
		return u.abort(err)
	}
	thaw := time.Now()
	r.phases = append(r.phases, phase{name: "恢复后", start: thaw})
	if _, err := e.compose.docker(ctx, "", "unpause", victim.id); err != nil {
		return u.abort(err)
	}
	thawed = true
	r.event(thaw, "docker unpause %s", victim.name)
	returned, backErr := u.gateway.wait(ctx, 30*time.Second, up(instanceCount))
	if err := sleepUntil(ctx, thaw.Add(e.d.after/2)); err != nil {
		return u.abort(err)
	}
	u.finish()
	noticed := u.gateway.first(r.origin, serving(victim.address, false))
	if !noticed.IsZero() {
		r.event(noticed, "网关不再给它请求，断开它身上的推送连接")
	}
	if backErr == nil {
		r.event(returned, "网关又给它请求")
	}
	r.expect(!noticed.IsZero() && noticed.Sub(r.origin) <= noticeTime, "网关 "+formatSeconds(noticeTime)+"内发现它没有反应", delay(noticed, r.origin))
	cut := streamsLost(u.keepers, r.origin, noticed.Add(time.Second))
	r.expect(!noticed.IsZero() && cut > 0, "发现以后，它身上的推送连接马上断开，不用等到它解冻", fmt.Sprintf("断开 %d 条", cut))
	u.expectReads(stuckTime)
	u.expectWrites(ctx, e, commentBurst+2)
	unanswered := summarizeWrites(r.samples, r.start, r.end, r.origin).failed[kindComment+" 504"]
	r.expect(unanswered > 0, "分给它的评论等满 12 秒，返回 504，网关没有换一个实例再写一遍", fmt.Sprintf("%d 条", unanswered))
	if !noticed.IsZero() {
		stuck := summarizeReads(r.samples, r.origin.Add(-time.Second), noticed)
		r.expect(stuck.slow <= 10, "没发现的这几秒里，分给它的读请求不到 10 个", fmt.Sprintf("%d 个里有 %d 个", stuck.total, stuck.slow))
		later := summarizeReads(r.samples, noticed.Add(200*time.Millisecond), thaw)
		r.expect(later.total > 0 && later.slow == 0, "发现以后，它还卡着，但是新的读请求都不慢了", fmt.Sprintf("%d 个，最慢 %s", later.total, formatLatency(later.slowest)))
	}
	r.expect(backErr == nil, "它解冻以后，网关又给它请求", delay(returned, thaw))
	e.addGatewayLog(ctx, &r)
	return r
}

// apiRelease releases a new version with cmd/rollout and goes back, both under load.
func (e *drillEnv) apiRelease(ctx context.Context) drillResult {
	r := drillResult{name: "api-release", title: "发布新版本，再退回来", intro: releaseIntro}
	u, before, err := e.beginInstances(ctx, &r)
	if err != nil {
		r.err = err
		return r
	}
	defer u.finish()
	if err := e.newVersion(ctx, before[0], "LABEL gostream.version="+u.marker); err != nil {
		return u.abort(err)
	}
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "发布", start: r.origin})
	out, releaseErr := e.rollout(ctx)
	r.addOutput("发布", out)
	released, err := e.compose.instances(ctx)
	if err != nil {
		return u.abort(err)
	}
	back := time.Now()
	r.event(back, "发布结束，用了 %s", formatSeconds(back.Sub(r.origin)))
	r.phases = append(r.phases, phase{name: "退回", start: back})
	out, rollbackErr := e.rollout(ctx, "-rollback")
	r.addOutput("退回", out)
	after, err := e.compose.instances(ctx)
	if err != nil {
		return u.abort(err)
	}
	r.event(time.Now(), "退回结束，用了 %s", formatSeconds(time.Since(back)))
	if err := sleep(ctx, 2*time.Second); err != nil {
		return u.abort(err)
	}
	u.finish()
	r.expect(releaseErr == nil && replaced(before, released) && released[0].image != before[0].image, "发布成功，两个实例都换成了新版本", outcomeState(releaseErr, before, released))
	r.expect(rollbackErr == nil && replaced(released, after) && after[0].image == before[0].image, "退回成功，两个实例都换回了原来的版本", outcomeState(rollbackErr, released, after))
	u.expectReads(time.Second)
	u.expectWrites(ctx, e, 0)
	e.addGatewayLog(ctx, &r)
	return r
}

// apiBadRelease releases a version that lacks its page.
func (e *drillEnv) apiBadRelease(ctx context.Context) drillResult {
	r := drillResult{name: "api-bad-release", title: "发布一个有问题的版本", intro: badReleaseIntro}
	u, before, err := e.beginInstances(ctx, &r)
	if err != nil {
		r.err = err
		return r
	}
	defer u.finish()
	if err := e.newVersion(ctx, before[0], "RUN rm /app/web/dist/index.html"); err != nil {
		return u.abort(err)
	}
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "发布", start: r.origin})
	out, releaseErr := e.rollout(ctx)
	r.addOutput("发布", out)
	r.event(time.Now(), "发布工具返回，用了 %s", formatSeconds(time.Since(r.origin)))
	after, err := e.compose.instances(ctx)
	if err != nil {
		return u.abort(err)
	}
	tag, tagErr := e.imageTag(ctx, before[0])
	now, imageErr := e.compose.docker(ctx, "", "image", "inspect", "--format", "{{.Id}}", tag)
	if err := sleep(ctx, 2*time.Second); err != nil {
		return u.abort(err)
	}
	u.finish()
	r.expect(releaseErr != nil, "发布工具返回失败", fmt.Sprint(releaseErr))
	r.expect(slices.Equal(before, after), "原来的两个实例一个都没动", outcomeState(nil, before, after))
	r.expect(tagErr == nil && imageErr == nil && now == before[0].image, "镜像的标签指回了原来的版本", shortImage(now)+errorSuffix(errors.Join(tagErr, imageErr)))
	u.expectReads(time.Second)
	u.expectWrites(ctx, e, 0)
	e.addGatewayLog(ctx, &r)
	return r
}

// imageTag is the tag under which Compose started instance i. Only a tag of the drill's own may be moved.
func (e *drillEnv) imageTag(ctx context.Context, i instance) (string, error) {
	tag, err := e.compose.docker(ctx, "", "inspect", "--format", "{{.Config.Image}}", i.id)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(tag, projectPrefix) {
		return "", fmt.Errorf("refusing to build a version of %s: the project must use a tag of its own (scripts/fault-drill.sh makes one)", tag)
	}
	return tag, nil
}

// newVersion makes the image tag of the instances point to a new version: the current one and one more line. The
// label is how scripts/fault-drill.sh finds these images afterwards.
//
// The new version takes the only tag that the running one had from the script, and an image whose last tag goes to a
// new build is deleted at once, even while containers run on it. So the release tool runs first, with nothing to replace, as if it had been
// used before: it gives the running version a tag of its own, and only that makes going back possible.
func (e *drillEnv) newVersion(ctx context.Context, i instance, line string) error {
	tag, err := e.imageTag(ctx, i)
	if err != nil {
		return err
	}
	if out, err := e.rollout(ctx); err != nil {
		return fmt.Errorf("a release without a new version failed: %w: %s", err, strings.TrimSpace(out))
	}
	_, err = e.compose.docker(ctx, "FROM "+tag+"\nLABEL gostream.drill="+e.compose.project+"\n"+line+"\n", "build", "--quiet", "--tag", tag, "-")
	return err
}

// rollout runs cmd/rollout for the drill's project and returns what it printed.
func (e *drillEnv) rollout(ctx context.Context, args ...string) (string, error) {
	command := []string{"go", "run", "./cmd/rollout"}
	if e.rolloutPath != "" {
		command = []string{e.rolloutPath}
	}
	command = append(command, "-env-file", e.compose.envFile, "-build=false", "-observe", e.d.observe.String())
	command = append(command, args...)
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	// The project started with one instance, for the other drills.
	cmd.Env = append(os.Environ(), "COMPOSE_PROJECT_NAME="+e.compose.project, fmt.Sprintf("COMPOSE_API_REPLICAS=%d", instanceCount))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// addOutput puts the lines a tool printed into the report.
func (r *drillResult) addOutput(what, out string) {
	r.logs = append(r.logs, what+"工具的输出：")
	for line := range strings.Lines(strings.TrimSpace(out)) {
		r.logs = append(r.logs, "  - `"+strings.ReplaceAll(strings.TrimSpace(line), "`", "'")+"`")
	}
}

// replaced says whether after holds as many instances as before and none of them.
func replaced(before, after []instance) bool {
	return len(after) == len(before) && !slices.ContainsFunc(after, func(a instance) bool {
		return slices.ContainsFunc(before, func(b instance) bool { return a.id == b.id })
	})
}

func outcomeState(err error, before, after []instance) string {
	list := func(instances []instance) string {
		names := make([]string, 0, len(instances))
		for _, i := range instances {
			names = append(names, i.name+"（"+shortImage(i.image)+"）")
		}
		return strings.Join(names, "、")
	}
	state := list(before) + " → " + list(after)
	if err != nil {
		state = err.Error() + "；" + state
	}
	return state
}

func shortImage(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return id[:min(12, len(id))]
}

// gatewayLine is what the gateway writes about a request that was not normal.
type gatewayLine struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Status      int    `json:"status"`
	Retries     int    `json:"retries"`
	Termination string `json:"termination"`
}

// pathID is an ID in a path: a number, or the 32 hexadecimal digits of a file or an upload.
var pathID = regexp.MustCompile(`/(?:[0-9a-f]{32}|\d+)\b`)

// gatewayGroups groups the gateway's lines written in [from, to), the most frequent first.
func gatewayGroups(lines []string, skew time.Duration, from, to time.Time) []logGroup {
	counts := map[string]int{}
	for _, line := range lines {
		stamp, rest, _ := strings.Cut(line, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		at = at.Add(-skew)
		if err != nil || at.Before(from) || !at.Before(to) || !strings.HasPrefix(rest, "{") {
			continue
		}
		var l gatewayLine
		if json.Unmarshal([]byte(rest), &l) != nil {
			continue
		}
		text := fmt.Sprintf("%s %s → %d", l.Method, pathID.ReplaceAllString(l.Path, "/:id"), l.Status)
		if l.Retries > 0 {
			text += "，重试过"
		}
		counts[text+"，"+l.Termination]++
	}
	groups := make([]logGroup, 0, len(counts))
	for text, count := range counts {
		groups = append(groups, logGroup{text: text, count: count})
	}
	slices.SortFunc(groups, func(a, b logGroup) int { return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.text, b.text)) })
	return groups
}

// addGatewayLog adds what the gateway wrote during the drill: it logs only what was not normal.
func (e *drillEnv) addGatewayLog(ctx context.Context, r *drillResult) {
	lines, err := e.compose.logs(ctx, "gateway")
	if err != nil {
		r.logs = append(r.logs, "网关的日志没读到："+err.Error())
		return
	}
	groups := gatewayGroups(lines, e.skew, r.start, r.end)
	if len(groups) == 0 {
		r.logs = append(r.logs, "网关没有记下不正常的请求。")
		return
	}
	r.logs = append(r.logs, "网关记下的不正常的请求（5xx、超时、重试过的；最后是 HAProxy 的结束状态）：")
	for _, g := range groups {
		r.logs = append(r.logs, fmt.Sprintf("  - `%s` ×%d", g.text, g.count))
	}
}
