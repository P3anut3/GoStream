package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// drillResult is what one drill did and found.
type drillResult struct {
	name    string
	title   string
	intro   string
	start   time.Time
	origin  time.Time // when the fault began; the report's times are relative to it
	end     time.Time
	events  []event
	phases  []phase
	samples []sample
	checks  []check
	notes   []string
	logs    []string
	err     error // the drill could not run to the end
}

// event is a step of a drill, with its time.
type event struct {
	at   time.Time
	text string
}

// check is one expectation of a drill: whether it held, and what the drill saw.
type check struct {
	ok   bool
	what string
	seen string
}

func (r *drillResult) event(at time.Time, format string, args ...any) {
	r.events = append(r.events, event{at: at, text: fmt.Sprintf(format, args...)})
}

func (r *drillResult) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

func (r *drillResult) expect(ok bool, what, seen string) {
	r.checks = append(r.checks, check{ok: ok, what: what, seen: seen})
}

// expectAll checks that every request of kind that started in [from, to) ended with want.
func (r *drillResult) expectAll(kind string, from, to time.Time, want, what string) {
	got := outcomes(between(r.samples, kind, from, to))
	total := 0
	for _, n := range got {
		total += n
	}
	r.expect(total > 0 && got[want] == total, what, formatOutcomes(got))
}

// failed says whether the drill stopped early or a check did not hold.
func (r drillResult) failed() bool {
	if r.err != nil {
		return true
	}
	for _, c := range r.checks {
		if !c.ok {
			return true
		}
	}
	return false
}

// drillRun is a drill in progress with background requests and, optionally, the author's notification
// stream.
type drillRun struct {
	r         *drillResult
	p         *prober
	load      context.Context // ends with the background requests
	stop      context.CancelFunc
	stream    *stream
	following *followingWatch // nil unless the drill watches the following feed
	s0        snapshot        // the metrics before the background requests
	done      bool
}

// begin starts the background requests of a drill and, when withStream, opens the author's
// notification stream first. The first phase, "故障前", starts now.
func (e *drillEnv) begin(ctx context.Context, r *drillResult, withStream bool) (*drillRun, error) {
	if err := e.freshTokens(ctx); err != nil {
		return nil, err
	}
	u := &drillRun{r: r, p: newProber(maxInFlight)}
	if withStream {
		s, status, err := e.api.openStream(e.author.bearer())
		if err != nil || s == nil {
			return nil, fmt.Errorf("open the author's notification stream: status %d, %v", status, err)
		}
		u.stream = s
	}
	u.load, u.stop = context.WithCancel(ctx)
	u.s0 = e.metrics.scrape(ctx)
	r.start = time.Now()
	r.phases = []phase{{name: "故障前", start: r.start}}
	e.startLoad(u.load, u.p)
	return u, nil
}

// startLikes has the fans like videos every interval until the returned function is called or the
// background requests end.
func (u *drillRun) startLikes(e *drillEnv, interval time.Duration) context.CancelFunc {
	ctx, stop := context.WithCancel(u.load)
	u.p.every(ctx, kindLike, interval, e.like)
	return stop
}

// finish stops the background requests and keeps their samples. The stream stays open for the
// checks; close closes it.
func (u *drillRun) finish() {
	if u.done {
		return
	}
	u.done = true
	u.stop()
	u.r.samples = u.p.wait()
	u.r.end = time.Now()
}

// abort ends a drill that cannot go on and keeps the reason.
func (u *drillRun) abort(err error) drillResult {
	u.finish()
	u.r.err = err
	return *u.r
}

func (u *drillRun) close() {
	if u.following != nil {
		u.following.close()
	}
	if u.stream != nil {
		u.stream.close()
	}
}

// background are the kinds of the background requests, which the API answers without Redis,
// RabbitMQ or the worker.
var background = []string{kindGuestFeed, kindUserFeed, kindDetail, kindMe}

const (
	redisStopIntro = "`docker compose stop redis`：Redis 进程退出，它的服务名也从 Docker 的 DNS 里消失，相当于 Redis 宕机。" +
		"故障中粉丝每 2 秒点赞一次，并各试一次登录和开始分片上传。" +
		"预期：首页、详情、/me 改查 MySQL，仍然 200；登录和开始分片上传明确返回 503；点赞照常（限流改用本机计数）；" +
		"Redis 回来后，API 重新订阅通知频道并提醒所有推送连接，页面会去取未读数（worker 也会补发停止期间没发出去的提示）。" +
		"API 和 worker 的每次 Redis 调用建连最多等 1 秒、读写最多等 300 毫秒；连续 5 次调用失败以后熔断打开，5 秒内不再访问 Redis、直接降级，之后放一个调用去试探。" +
		"这一项也看实际慢了多少、熔断在 Redis 回来后多久关上。"
	redisPauseIntro = "`docker compose pause redis`：进程被冻结，TCP 连接还在、新连接也能建立，但不会有任何应答，相当于 Redis 卡住（比如机器过载）。" +
		"每次 Redis 调用最多等 300 毫秒的读超时（建连最多 1 秒），连续 5 次失败以后熔断打开，所以预期结果和停止时一样：" +
		"熔断打开以前的几个请求和每次试探要等满超时，其余的请求不再等 Redis。" +
		"这一项还要看：卡住期间产生的通知，作者的页面能不能及时知道。API 订阅提示的连接一直没断，解冻后不会重新订阅、也就不会提醒所有推送连接；" +
		"worker 把卡住期间发不出去的提示记下来，每秒补发一轮，熔断的冷却时间一到，补发就是试探，所以预期解冻后几秒内（最多约一个冷却期加一秒）作者的推送连接收到提示。"
	rabbitIntro = "粉丝每秒点赞一次，`docker compose stop rabbitmq`，停一段时间再启动。" +
		"平时点赞先存进 RabbitMQ 就回复；连不上时，API 改为自己直接写 MySQL，点赞和发件箱事件在同一个事务里。" +
		"预期：点赞照常 204，走的是直接写库，事件留在发件箱；RabbitMQ 回来后点赞又走队列，worker 把积压发完，" +
		"收下的赞一个不少，作者的每个点赞事件正好一条通知，点赞数也追上来。" +
		"API 最长每 5 秒重连一次；worker 的发送和消费各自从 1 秒开始翻倍重试，最长隔 30 秒（写点赞的隔 5 秒），所以 RabbitMQ 回来后可能还要等最多约 30 秒。"
	rabbitPauseIntro = "粉丝每秒点赞 3 次，`docker compose pause rabbitmq`：进程被冻结，连接还在，但不会有任何应答，相当于 RabbitMQ 卡住。" +
		"API 发出去的赞等不到确认，不知道存没存下。预期：最先的几个赞等满 1 秒，然后改为直接写 MySQL；这条连接不再用，之后的赞不用再等，都很快。" +
		"等满的那几个，队列里可能也存了一份，解冻后 worker 会再写一遍：两份的操作时间一样，第二遍会跳过，所以赞和通知都不会多。" +
		"RabbitMQ 解冻后，API 几秒内自己重新连上，点赞又先存进队列。"
	workerIntro = "粉丝每秒点赞 3 次，`docker compose kill --signal SIGKILL worker`（不给它收尾的机会，相当于进程崩溃或被 OOM 杀掉），过一会儿再启动。" +
		"预期：点赞照常 204，存在 RabbitMQ 里等着，没有人写进 MySQL；没确认的消息回到队列，没标记已发送的事件留在发件箱，worker 重启后重新处理。" +
		"同一个赞写两遍，第二遍会跳过；同一事件投递两次，会撞上通知表的唯一键。所以收下的赞一个不少，作者的每个点赞事件正好一条通知。"
	mysqlPauseIntro = "粉丝每秒点赞 3 次，`docker compose pause mysql`：进程被冻结，连接还在，但不会有任何应答，相当于磁盘卡住或者机器过载。" +
		"预期：点赞不等 MySQL，照常很快返回 204，先存在 RabbitMQ 里；查视频在不在先读缓存，缓存里没有时最多等 300 毫秒就不等了。" +
		"解冻以后，worker 把存着的赞写进 MySQL，收下的一个不少，作者的每个点赞事件正好一条通知。" +
		"同时跑着的首页、详情要查 MySQL 的会跟着卡住，这里只看解冻以后它们恢复。"
	lockIntro = "用 root 的一个连接执行 `LOCK TABLES videos WRITE, users WRITE, video_likes WRITE` 并保持一段时间，相当于长事务或 DDL 把表锁住：MySQL 活着、能连上，但读这些表的查询要等锁。" +
		"开头一段时间里每 250 毫秒发一个游客首页请求，客户端 300 毫秒就放弃（像用户等不及关掉页面）；另发一个愿意等 30 秒的请求，再看就绪检查。这一项不跑背景请求。" +
		"预期：放弃的请求记成 499、WARN，不算服务器出错；API 的 MySQL 会话设了 lock_wait_timeout=5，每个查询最多等 5 秒就放弃（错误 1205），" +
		"所以 MySQL 里等锁的连接封顶在 20 个左右、解锁之前就清零，愿意等的请求在约 5 秒时收到 500，不再跟着锁一起等。"
	// What the drills on Redis, RabbitMQ and the worker add to their introduction.
	followingIntro      = "作者同时每 2 秒发布一个视频，一个关注了 120 个作者的读者每秒打开 5 次关注流；读者的关注流平时从 Redis 里的收件箱读。"
	followingRedisIntro = followingIntro + "预期：Redis 一出错就改查 MySQL，新视频马上能看到；Redis 回来、worker 补完推送以后，又从收件箱读，一个视频也不少。"
	followingPushIntro  = followingIntro + "预期：视频推不进收件箱，worker 的心跳也跟着断了，收件箱最多再信 10 秒，之后改查 MySQL，所以新视频最多晚 10 秒左右出现；" +
		"恢复以后 worker 先补完推送，读者再从收件箱读，一个视频也不少。"
	sseIntro = "4 个用户各开 5 条推送连接（每人最多 5 条），再给作者开第 6 条，然后全部断开。" +
		"预期：第 6 条返回 429；断开以后，“正在处理的请求数”和 goroutine 数回到打开之前，作者还能再开 5 条（hub 里的登记都删掉了）。不跑背景请求。"
)

func (e *drillEnv) redisStop(ctx context.Context) drillResult  { return e.redisDrill(ctx, false) }
func (e *drillEnv) redisPause(ctx context.Context) drillResult { return e.redisDrill(ctx, true) }

// redisDrill stops or pauses Redis under the background requests.
func (e *drillEnv) redisDrill(ctx context.Context, pause bool) drillResult {
	down := e.d.redisDown
	inject, undo := "stop", "start"
	r := drillResult{name: "redis-stop", title: "Redis 停止 " + formatSeconds(down), intro: redisStopIntro + followingRedisIntro}
	if pause {
		inject, undo = "pause", "unpause"
		r.name, r.title, r.intro = "redis-pause", "Redis 卡住 "+formatSeconds(down)+"（暂停进程）", redisPauseIntro+followingRedisIntro
	}
	u, err := e.begin(ctx, &r, true)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	w := u.watchFollowing(e, publishInterval)
	r.event(r.start, "开始背景请求，作者开着一条推送连接，每 2 秒发布一个视频")
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}

	s1 := e.metrics.scrape(ctx)
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, inject, "redis")
	r.event(r.origin, "docker compose %s redis（用时 %s）", inject, formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	restored := false
	defer func() {
		if !restored {
			_, _ = e.compose.run(context.Background(), undo, "redis")
		}
	}()
	stopLikes := u.startLikes(e, 2*time.Second)
	r.event(r.origin, "粉丝开始每 2 秒点赞一次")
	if err := sleepUntil(ctx, r.origin.Add(down/3)); err != nil {
		return u.abort(err)
	}
	at := time.Now()
	loginDown := u.p.once(kindLogin, func() (int, error) { return e.login(ctx, e.fans[2]) })
	uploadDown := u.p.once(kindUpload, func() (int, error) { return e.startUpload(e.fans[3]) })
	r.event(at, "登录一次：%s；开始分片上传一次：%s", loginDown, uploadDown)
	if err := sleepUntil(ctx, r.origin.Add(down)); err != nil {
		return u.abort(err)
	}
	stopLikes()

	// "恢复中" lasts from the command that brings Redis back until Redis answers again.
	restart := time.Now()
	r.phases = append(r.phases, phase{name: "恢复中", start: restart})
	took, err = e.compose.timed(ctx, undo, "redis")
	r.event(restart, "停止点赞；docker compose %s redis（用时 %s）", undo, formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	restored = true
	back := time.Now()
	if !pause {
		if back, err = waitFor(ctx, 30*time.Second, 200*time.Millisecond, e.compose.redisPing); err != nil {
			return u.abort(fmt.Errorf("redis did not answer PING after the start: %w", err))
		}
		r.event(back, "Redis 应答 PING")
	}
	r.phases = append(r.phases, phase{name: "恢复后", start: back})
	s2 := e.metrics.scrape(ctx)
	// The breaker stays open for up to a cooldown after Redis is back: logging in before it closes
	// would still get a 503, so the drill waits for it (logins are limited, so it does not retry them).
	closedAt, withBreaker, closeErr := e.waitBreakerClosed(ctx, breakerCloseTimeout)
	if err := ctx.Err(); err != nil {
		return u.abort(err)
	}
	if withBreaker {
		at := time.Now()
		if closeErr == nil {
			at = closedAt
		}
		r.event(at, "API 的 Redis 熔断：%s", closeState(true, closedAt, back, closeErr))
	}
	if err := sleepUntil(ctx, back.Add(2*time.Second)); err != nil {
		return u.abort(err)
	}
	at = time.Now()
	loginUp := u.p.once(kindLogin, func() (int, error) { return e.login(ctx, e.fans[2]) })
	uploadUp := u.p.once(kindUpload, func() (int, error) { return e.startUpload(e.fans[3]) })
	r.event(at, "登录一次：%s；开始分片上传一次：%s", loginUp, uploadUp)
	if err := sleepUntil(ctx, back.Add(e.d.after)); err != nil {
		return u.abort(err)
	}
	w.settle(ctx, e)
	u.finish()
	s3 := e.metrics.scrape(ctx)
	r.event(r.end, "停止背景请求")

	for _, kind := range background {
		r.expectAll(kind, r.origin, back, "200", kind+"在故障中和恢复中都是 200")
	}
	r.expectAll(kindLike, r.origin, back, "204", "点赞在故障中都成功（204）")
	e.expectFollowing(ctx, &r, w, restart, back)
	r.expect(loginDown == "503", "故障中登录明确返回 503（登录会话存不进 Redis）", loginDown)
	r.expect(uploadDown == "503", "故障中开始分片上传明确返回 503（上传会话存在 Redis 里）", uploadDown)
	r.expect(loginUp == "200", "恢复后登录成功", loginUp)
	r.expect(uploadUp == "201", "恢复后开始分片上传成功", uploadUp)
	readErrors := s2.value(metricTimelineReads, "result", "error") - s1.value(metricTimelineReads, "result", "error")
	r.expect(readErrors > 0, "故障中读时间线出错、改查 MySQL（说明故障确实生效）", fmt.Sprintf("error 增加 %.0f", readErrors))
	fromRedis := func(s snapshot) float64 {
		return s.value(metricTimelineReads, "result", "hit") + s.value(metricTimelineReads, "result", "rebuilt")
	}
	r.expect(fromRedis(s3) > fromRedis(s2), "恢复后首页又从 Redis 时间线读取", fmt.Sprintf("hit + rebuilt 增加 %.0f", fromRedis(s3)-fromRedis(s2)))
	endedAt, endedBy := u.stream.ended()
	r.expect(endedAt.IsZero(), "作者的推送连接一直开着", streamState(endedAt, endedBy, r.origin))
	first := u.stream.firstEventAfter(restart)
	heard := !first.IsZero() && first.Sub(back) < hintTimeout
	if pause {
		r.expect(heard, "Redis 解冻后 "+formatSeconds(hintTimeout)+"内，作者的推送连接收到提示（worker 补发卡住期间没发出去的提示）",
			eventDelay(first, restart)+"（从开始解冻算）")
	} else {
		r.expect(heard, "Redis 恢复后 "+formatSeconds(hintTimeout)+"内，作者的推送连接收到提示（API 重新订阅以后提醒所有连接）",
			eventDelay(first, restart)+"（从开始启动算）")
	}
	opened := s2.value(metricBreakerTransitions, "to", "open") - s1.value(metricBreakerTransitions, "to", "open")
	r.expect(opened >= 1, "故障中 API 的 Redis 熔断打开过（之后不再每次都等 Redis）", breakerChanges(s1, s2))
	guest := latencies(between(r.samples, kindGuestFeed, r.origin, restart))
	detail := latencies(between(r.samples, kindDetail, r.origin, restart))
	r.expect(percentile(guest, 0.5) < fastMedian && percentile(detail, 0.5) < fastMedian,
		fmt.Sprintf("故障中游客首页和视频详情的中位数都在 %d 毫秒以内（熔断以后不用等 Redis 的超时）", fastMedian.Milliseconds()),
		fmt.Sprintf("游客首页 %s，视频详情 %s", formatLatency(percentile(guest, 0.5)), formatLatency(percentile(detail, 0.5))))
	r.expect(withBreaker && closeErr == nil, "Redis 回来后 "+formatSeconds(breakerCloseTimeout)+"内熔断关闭，重新访问 Redis",
		closeState(withBreaker, closedAt, back, closeErr))

	r.note("故障中（不含恢复中）用时 %d 毫秒以上的请求（等过 Redis 的超时）：%s。", slowRequest.Milliseconds(),
		slowRequests(r.samples, background, r.origin, restart, slowRequest))
	r.note("API 的 Redis 熔断（gostream_redis_breaker_* 的增量）：故障中和恢复中 %s；恢复后 %s。", breakerChanges(s1, s2), breakerChanges(s2, s3))
	r.note("故障中（不含恢复中）的耗时：游客首页中位数 %s、p99 %s、最长 %s；视频详情中位数 %s、最长 %s。故障前都只要几毫秒。",
		formatLatency(percentile(guest, 0.5)), formatLatency(percentile(guest, 0.99)), formatLatency(percentile(guest, 1)),
		formatLatency(percentile(detail, 0.5)), formatLatency(percentile(detail, 1)))
	r.note("时间线读取（gostream_feed_timeline_reads_total 的增量，请求结束时才计数）：故障前 %s；故障中和恢复中 %s；恢复后 %s。",
		timelineReads(u.s0, s1), timelineReads(s1, s2), timelineReads(s2, s3))
	r.note("5xx 响应（gostream_http_requests_total 的增量）：故障前 %s；故障中和恢复中 %s；恢复后 %s。",
		serverErrors(u.s0, s1), serverErrors(s1, s2), serverErrors(s2, s3))
	r.note("作者的推送连接收到提示：故障前 %d 次，故障中 %d 次，恢复中 %d 次，恢复后 %d 次；开始恢复以后，第一次%s。",
		u.stream.eventsBetween(r.start, r.origin), u.stream.eventsBetween(r.origin, restart),
		u.stream.eventsBetween(restart, back), u.stream.eventsBetween(back, r.end.Add(time.Second)), eventDelay(first, restart))
	workerLog, logErr := e.readLog(ctx, "worker")
	r.note("worker 补发的提示（日志里的“补发了 N 个新通知的提示”）：%s。", resentState(workerLog, logErr, r.origin, r.end))
	e.addLogs(ctx, &r, true)
	return r
}

// resentState says, from the worker's log, how many signals it resent between origin and to: "2 轮共
// 3 个，第一轮在 +33.2 s".
func resentState(entries []logEntry, err error, origin, to time.Time) string {
	if err != nil {
		return "日志没读到：" + err.Error()
	}
	rounds, signals, first := resentSignals(entries, origin, to)
	if rounds == 0 {
		return "没有"
	}
	return fmt.Sprintf("%d 轮共 %d 个，第一轮在 %s", rounds, signals, offset(first, origin))
}

const (
	// hintTimeout is how long after Redis is back the author's stream must hear a signal: once the API
	// subscribed again, or once the worker's breaker let a resend through (a cooldown of 5 seconds, and a
	// round every second).
	hintTimeout = 10 * time.Second
	// breakerCloseTimeout is how long a Redis drill waits, once Redis is back, for the API's breaker to
	// close: a cooldown of 5 seconds, a probe, and time for the next request to make it.
	breakerCloseTimeout = 10 * time.Second
	// fastMedian is the median that the requests of a Redis drill stay under while Redis is down: with
	// the breaker open they no longer wait for Redis's timeouts (300 ms to read, 1 second to dial).
	fastMedian = 50 * time.Millisecond
	// slowRequest is the latency from which a request counts as one that waited for a Redis timeout.
	slowRequest = 250 * time.Millisecond
)

// waitBreakerClosed waits until the API's Redis breaker is closed, reading /metrics every 200 ms for
// at most timeout. It returns when it saw it closed, and whether the API has a breaker at all: when
// it has none (an image from before the breaker), it returns at once.
func (e *drillEnv) waitBreakerClosed(ctx context.Context, timeout time.Duration) (time.Time, bool, error) {
	if s := e.metrics.scrape(ctx); s.err == nil && !hasBreaker(s) {
		return time.Time{}, false, nil
	}
	at, err := waitFor(ctx, timeout, 200*time.Millisecond, func(ctx context.Context) bool {
		return breakerState(e.metrics.scrape(ctx)) == "closed"
	})
	return at, true, err
}

// closeState says when the API's Redis breaker closed after Redis came back.
func closeState(withBreaker bool, closedAt, back time.Time, err error) string {
	switch {
	case !withBreaker:
		return "API 没有熔断的指标"
	case err != nil:
		return "没有关闭（" + err.Error() + "）"
	default:
		return fmt.Sprintf("Redis 回来后 %s关闭", formatSeconds(max(closedAt.Sub(back), 0)))
	}
}

// slowRequests counts, for each kind, the requests that started in [from, to) and took at least
// limit, out of all of them: "游客首页 7/300、视频详情 9/150".
func slowRequests(samples []sample, kinds []string, from, to time.Time, limit time.Duration) string {
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		list := between(samples, kind, from, to)
		slow := 0
		for _, s := range list {
			if s.latency >= limit {
				slow++
			}
		}
		parts = append(parts, fmt.Sprintf("%s %d/%d", kind, slow, len(list)))
	}
	return strings.Join(parts, "、")
}

// streamState says whether a stream is still open, or when and how the server ended it.
func streamState(endedAt time.Time, endedBy string, origin time.Time) string {
	if endedAt.IsZero() {
		return "没有断开"
	}
	return fmt.Sprintf("在 %s 断开（%s）", offset(endedAt, origin), endedBy)
}

// eventDelay says how long after since the event came, or that none came.
func eventDelay(at, since time.Time) string {
	if at.IsZero() {
		return "没有收到"
	}
	return fmt.Sprintf("在 %s后收到", formatSeconds(at.Sub(since)))
}

// drainTimeout is how long the drills wait for the worker to send the outbox's backlog and write
// every notification once RabbitMQ or the worker is back: the longest retry interval is 30 seconds,
// for sending and for consuming.
const drainTimeout = 2 * time.Minute

// rabbitStop stops RabbitMQ while the fans keep liking.
func (e *drillEnv) rabbitStop(ctx context.Context) drillResult {
	down := e.d.rabbitDown
	r := drillResult{name: "rabbitmq-stop", title: "RabbitMQ 停止 " + formatSeconds(down), intro: rabbitIntro + followingPushIntro}
	before, err := e.store.counts(ctx, e.author.id)
	if err != nil {
		r.err = err
		return r
	}
	u, err := e.begin(ctx, &r, true)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	stopLikes := u.startLikes(e, time.Second)
	w := u.watchFollowing(e, publishInterval)
	r.event(r.start, "开始背景请求，粉丝每秒点赞一次，作者开着一条推送连接，每 2 秒发布一个视频")
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}

	s1 := e.metrics.scrape(ctx)
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, "stop", "rabbitmq")
	r.event(r.origin, "docker compose stop rabbitmq（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	restored := false
	defer func() {
		if !restored {
			_, _ = e.compose.run(context.Background(), "start", "rabbitmq")
		}
	}()
	backlog := startSampler(time.Second, func(ctx context.Context) (int, error) {
		c, err := e.store.counts(ctx, e.author.id)
		return c.pending, err
	})
	if err := sleepUntil(ctx, r.origin.Add(down)); err != nil {
		backlog.finish()
		return u.abort(err)
	}
	stopLikes()
	s2 := e.metrics.scrape(ctx)

	restart := time.Now()
	r.phases = append(r.phases, phase{name: "恢复中", start: restart})
	took, err = e.compose.timed(ctx, "start", "rabbitmq")
	r.event(restart, "停止点赞；docker compose start rabbitmq（用时 %s）", formatSeconds(took))
	if err != nil {
		backlog.finish()
		return u.abort(err)
	}
	restored = true
	// The worker may catch up before rabbitmq-diagnostics says that RabbitMQ is ready (it starts an
	// Erlang VM of its own), so the backlog is watched from the start command on.
	type drain struct {
		relayed, drained time.Time
		err              error
	}
	drainDone := make(chan drain, 1)
	go func() {
		var d drain
		d.relayed, d.drained, d.err = e.waitDrained(ctx)
		drainDone <- d
	}()
	back, err := waitFor(ctx, 2*time.Minute, time.Second, e.compose.rabbitReady)
	if err != nil {
		backlog.finish()
		return u.abort(fmt.Errorf("RabbitMQ did not accept connections after the start: %w", err))
	}
	r.event(back, "RabbitMQ 的端口可以连接（rabbitmq-diagnostics check_port_connectivity）")
	r.phases = append(r.phases, phase{name: "恢复后", start: back})
	// The API connects again by itself. From then on likes go into RabbitMQ, which one more like shows.
	connected, connectErr := waitFor(ctx, likeQueueTimeout, 200*time.Millisecond, func(ctx context.Context) bool {
		return e.metrics.scrape(ctx).value(metricLikeQueue) == 1
	})
	s3 := e.metrics.scrape(ctx)
	at := time.Now()
	last := u.p.once(kindLike, e.like)
	s4 := e.metrics.scrape(ctx)
	if connectErr == nil {
		r.event(connected, "API 重新连上 RabbitMQ")
	}
	r.event(at, "再点一次赞：%s（%s）", last, likePathsState(s3, s4))
	d := <-drainDone
	relayed, drained, drainErr := d.relayed, d.drained, d.err
	points := backlog.finish()
	if drainErr == nil {
		r.event(relayed, "发件箱清空")
		r.event(drained, "每个点赞事件都有了通知")
		_, _, drainErr = e.waitDrained(ctx) // the last like as well
	}
	if err := sleep(ctx, 3*time.Second); err != nil {
		return u.abort(err)
	}
	w.settle(ctx, e)
	u.finish()
	r.event(r.end, "停止背景请求")
	after, countErr := e.store.counts(ctx, e.author.id)
	queues, queueErr := e.settledQueues(ctx)

	for _, kind := range background {
		r.expectAll(kind, r.start, r.end, "200", kind+"一直是 200（不经过 RabbitMQ）")
	}
	r.expectAll(kindLike, r.start, r.end, "204", "点赞一直成功（204）")
	e.expectFollowing(ctx, &r, w, restart, back)
	_, direct := likePaths(s1, s2)
	r.expect(direct > 0, "故障中点赞改为直接写 MySQL", likePathsState(s1, s2))
	queuedAgain, _ := likePaths(s3, s4)
	r.expect(connectErr == nil && queuedAgain == 1, "RabbitMQ 回来后 "+formatSeconds(likeQueueTimeout)+"内，点赞又先存进 RabbitMQ",
		reconnectState(connected, back, connectErr)+"；"+likePathsState(s3, s4))
	top, ok := peak(points)
	r.expect(ok && top.value > 0, "故障中事件留在发件箱里（积压）", fmt.Sprintf("最多 %d 条", top.value))
	r.expect(drainErr == nil, "开始启动 RabbitMQ 以后 "+formatSeconds(drainTimeout)+"内发完积压、写完通知", drainState(relayed, drained, restart, drainErr))
	e.expectStored(&r, after, countErr)
	r.expect(countErr == nil && after.missing == 0 && after.notifications == after.likes,
		"作者的每个点赞事件正好一条通知（不丢、不重）", countsState(after, countErr))
	r.expect(countErr == nil && after.miscounted == 0, "每个视频的点赞数都和点赞记录一致", miscountedState(after, countErr))
	r.expect(queueErr == nil && queuesEmpty(queues), "点赞、通知、计数、收件箱和死信队列都是空的", formatQueues(queues, queueErr))
	first := u.stream.firstEventAfter(restart)
	r.expect(!first.IsZero(), "恢复以后作者的推送连接收到提示", eventDelay(first, restart)+"（从开始启动算）")

	likes := between(r.samples, kindLike, r.start, r.end)
	r.note("点赞 %d 次，其中故障中 %d 次；点赞事件从 %d 条增加到 %d 条。", len(likes),
		len(between(r.samples, kindLike, r.origin, restart)), before.likes, after.likes)
	r.note("发件箱里待发送的事件（每秒读一次，这里每 10 秒取一个）：%s。", formatPoints(points, r.origin, 10*time.Second))
	if drainErr == nil {
		r.note("从开始启动算：%s后 RabbitMQ 的端口可以连接，%s后发件箱清空，%s后通知全部写完。worker 的发送和消费各自按 1、2、4、8、16、30、30…… 秒的间隔重试，停得越久，RabbitMQ 回来以后可能还要多等，最多约 30 秒。",
			formatSeconds(back.Sub(restart)), formatSeconds(relayed.Sub(restart)), formatSeconds(drained.Sub(restart)))
	}
	r.note("作者的推送连接收到提示：故障前 %d 次，故障中 %d 次，恢复中 %d 次，恢复后 %d 次。",
		u.stream.eventsBetween(r.start, r.origin), u.stream.eventsBetween(r.origin, restart),
		u.stream.eventsBetween(restart, back), u.stream.eventsBetween(back, r.end.Add(time.Second)))
	e.addLogs(ctx, &r, true)
	return r
}

// rabbitPause freezes RabbitMQ while the fans keep liking: likes that were sent are never confirmed, and the
// API cannot know whether RabbitMQ has them.
func (e *drillEnv) rabbitPause(ctx context.Context) drillResult {
	down := e.d.rabbitHang
	r := drillResult{name: "rabbitmq-pause", title: "RabbitMQ 卡住 " + formatSeconds(down) + "（暂停进程）", intro: rabbitPauseIntro + followingPushIntro}
	u, err := e.begin(ctx, &r, false)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	const perSecond = 3
	stopLikes := u.startLikes(e, time.Second/perSecond)
	w := u.watchFollowing(e, publishInterval)
	r.event(r.start, "开始背景请求，粉丝每秒点赞 %d 次，作者每 2 秒发布一个视频", perSecond)
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}

	s1 := e.metrics.scrape(ctx)
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, "pause", "rabbitmq")
	r.event(r.origin, "docker compose pause rabbitmq（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	thawed := false
	defer func() {
		if !thawed {
			_, _ = e.compose.run(context.Background(), "unpause", "rabbitmq")
		}
	}()
	if err := sleepUntil(ctx, r.origin.Add(down)); err != nil {
		return u.abort(err)
	}
	stopLikes()
	s2 := e.metrics.scrape(ctx)
	thaw := time.Now()
	r.phases = append(r.phases, phase{name: "恢复后", start: thaw})
	took, err = e.compose.timed(ctx, "unpause", "rabbitmq")
	r.event(thaw, "停止点赞；docker compose unpause rabbitmq（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	thawed = true
	connected, connectErr := waitFor(ctx, likeQueueTimeout, 200*time.Millisecond, func(ctx context.Context) bool {
		return e.metrics.scrape(ctx).value(metricLikeQueue) == 1
	})
	s3 := e.metrics.scrape(ctx)
	if connectErr == nil {
		r.event(connected, "API 重新连上 RabbitMQ")
	}
	at := time.Now()
	last := u.p.once(kindLike, e.like)
	s4 := e.metrics.scrape(ctx)
	r.event(at, "再点一次赞：%s（%s）", last, likePathsState(s3, s4))
	relayed, drained, drainErr := e.waitDrained(ctx)
	if drainErr == nil {
		r.event(relayed, "发件箱清空")
		r.event(drained, "每个点赞事件都有了通知")
	}
	if err := sleep(ctx, 3*time.Second); err != nil {
		return u.abort(err)
	}
	w.settle(ctx, e)
	u.finish()
	r.event(r.end, "停止背景请求")
	queues, queueErr := e.settledQueues(ctx) // first the queues: a second copy of a like may still be in one
	after, countErr := e.store.counts(ctx, e.author.id)

	for _, kind := range background {
		r.expectAll(kind, r.start, r.end, "200", kind+"一直是 200（不经过 RabbitMQ）")
	}
	r.expectAll(kindLike, r.start, r.end, "204", "点赞一直成功（204）")
	e.expectFollowing(ctx, &r, w, thaw, thaw)
	likes := between(r.samples, kindLike, r.origin, thaw)
	slow := 0
	for _, s := range likes {
		if s.latency >= slowLike {
			slow++
		}
	}
	sorted := latencies(likes)
	// The likes of one second wait for their confirmations; the first of them that has waited a second ends it.
	r.expect(slow <= perSecond+2 && percentile(sorted, 1) < 2*fastLike, "只有最先的几个赞等满 1 秒，之后的都不用等",
		fmt.Sprintf("故障中 %d 个赞，%d 个超过 %s；中位数 %s，最长 %s", len(likes), slow, formatLatency(slowLike),
			formatLatency(percentile(sorted, 0.5)), formatLatency(percentile(sorted, 1))))
	_, direct := likePaths(s1, s2)
	r.expect(direct > 0, "故障中点赞改为直接写 MySQL", likePathsState(s1, s2))
	queuedAgain, _ := likePaths(s3, s4)
	r.expect(connectErr == nil && queuedAgain == 1, "RabbitMQ 解冻后 "+formatSeconds(likeQueueTimeout)+"内，点赞又先存进 RabbitMQ",
		reconnectState(connected, thaw, connectErr)+"；"+likePathsState(s3, s4))
	r.expect(drainErr == nil, "解冻后 "+formatSeconds(drainTimeout)+"内发完积压、写完通知", drainState(relayed, drained, thaw, drainErr))
	e.expectStored(&r, after, countErr)
	r.expect(countErr == nil && after.missing == 0 && after.notifications == after.likes && int64(after.likes) == e.liked.Load(),
		"每个收下的赞正好一个事件、一条通知（写了两遍的也不多）", countsState(after, countErr))
	r.expect(countErr == nil && after.miscounted == 0, "每个视频的点赞数都和点赞记录一致", miscountedState(after, countErr))
	r.expect(queueErr == nil && queuesEmpty(queues), "点赞、通知、计数、收件箱和死信队列都是空的", formatQueues(queues, queueErr))
	e.addLogs(ctx, &r, true)
	return r
}

// slowLike is the latency from which a like counts as one that waited for a confirmation in vain: the API
// waits for a second.
const slowLike = 900 * time.Millisecond

// likeQueueTimeout is how long a drill waits for the API to connect to RabbitMQ again: it tries every 5
// seconds at the longest.
const likeQueueTimeout = 15 * time.Second

func reconnectState(connected, back time.Time, err error) string {
	if err != nil {
		return "没有等到 API 连上：" + err.Error()
	}
	return fmt.Sprintf("RabbitMQ 回来后 %s API 连上", formatSeconds(max(connected.Sub(back), 0)))
}

// waitStored waits until every like that the API accepted is in MySQL.
func (e *drillEnv) waitStored(ctx context.Context) (time.Time, error) {
	return waitFor(ctx, drainTimeout, 50*time.Millisecond, func(ctx context.Context) bool {
		c, err := e.store.counts(ctx, e.author.id)
		return err == nil && int64(c.stored) >= e.liked.Load()
	})
}

// waitDrained waits until every accepted like is in MySQL, the outbox is empty (relayed) and every like
// event has its notification and is counted (drained).
func (e *drillEnv) waitDrained(ctx context.Context) (relayed, drained time.Time, err error) {
	drained, err = waitFor(ctx, drainTimeout, 500*time.Millisecond, func(ctx context.Context) bool {
		c, err := e.store.counts(ctx, e.author.id)
		if err != nil || int64(c.stored) < e.liked.Load() {
			return false
		}
		if c.pending == 0 && relayed.IsZero() {
			relayed = time.Now()
		}
		return c.pending == 0 && c.missing == 0 && c.miscounted == 0
	})
	return relayed, drained, err
}

// expectStored checks that the likes in MySQL are exactly the ones that the API accepted.
func (e *drillEnv) expectStored(r *drillResult, c eventCounts, err error) {
	accepted := e.liked.Load()
	r.expect(err == nil && int64(c.stored) == accepted, "收下的赞都在 MySQL 里，一个不少", storedState(c, accepted, err))
}

func storedState(c eventCounts, accepted int64, err error) string {
	if err != nil {
		return "没读到：" + err.Error()
	}
	return fmt.Sprintf("到这时一共收下 %d 个，MySQL 里有 %d 个", accepted, c.stored)
}

func drainState(relayed, drained, back time.Time, err error) string {
	if err != nil {
		return "没有等到：" + err.Error()
	}
	return fmt.Sprintf("%s发完，%s写完", formatSeconds(relayed.Sub(back)), formatSeconds(drained.Sub(back)))
}

func countsState(c eventCounts, err error) string {
	if err != nil {
		return "没读到：" + err.Error()
	}
	return fmt.Sprintf("点赞事件 %d 条，通知 %d 条，没有通知的事件 %d 条，待发送 %d 条", c.likes, c.notifications, c.missing, c.pending)
}

func miscountedState(c eventCounts, err error) string {
	if err != nil {
		return "没读到：" + err.Error()
	}
	return fmt.Sprintf("对不上的视频 %d 个", c.miscounted)
}

// workerQueues are the queues of the worker's four consumers and their dead letter queue (internal/mq/topology.go).
var workerQueues = []string{"gostream.likes", "gostream.notifications", "gostream.like-counts", "gostream.feed-inbox", "gostream.notifications.dead"}

// queueRefresh is a little longer than RabbitMQ takes to refresh what rabbitmqctl says about a quorum queue
// (5 seconds): until then it can still show messages that have long been acknowledged, or not yet show new ones.
const queueRefresh = 6 * time.Second

// settledQueues reads the queues once their numbers are fresh, and then every second until they are empty,
// for at most another queueRefresh.
func (e *drillEnv) settledQueues(ctx context.Context) (map[string]queueDepth, error) {
	if err := sleep(ctx, queueRefresh); err != nil {
		return nil, err
	}
	var depths map[string]queueDepth
	var err error
	waitFor(ctx, queueRefresh, time.Second, func(ctx context.Context) bool {
		depths, err = e.compose.queues(ctx)
		return err == nil && queuesEmpty(depths)
	})
	return depths, err
}

func queuesEmpty(depths map[string]queueDepth) bool {
	for _, name := range workerQueues {
		depth, ok := depths[name]
		if !ok || depth.ready != 0 || depth.unacked != 0 {
			return false
		}
	}
	return true
}

func formatQueues(depths map[string]queueDepth, err error) string {
	if err != nil {
		return "没读到：" + err.Error()
	}
	parts := make([]string, 0, len(workerQueues))
	for _, name := range workerQueues {
		depth, ok := depths[name]
		if !ok {
			parts = append(parts, name+" 不存在")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s 待消费 %d、未确认 %d", name, depth.ready, depth.unacked))
	}
	return strings.Join(parts, "；")
}

// formatPoints writes one reading per step, with its time relative to origin.
func formatPoints(points []point, origin time.Time, step time.Duration) string {
	if len(points) == 0 {
		return "没有读数"
	}
	var parts []string
	next := points[0].at
	for i, p := range points {
		if p.at.Before(next) && i != len(points)-1 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d", offset(p.at, origin), p.value))
		next = p.at.Add(step)
	}
	return strings.Join(parts, "，")
}

// workerKill kills the worker while the fans keep liking, and starts it again.
func (e *drillEnv) workerKill(ctx context.Context) drillResult {
	down := e.d.workerDown
	r := drillResult{name: "worker-kill", title: "worker 被 SIGKILL 杀掉，" + formatSeconds(down) + "后启动", intro: workerIntro + followingPushIntro}
	u, err := e.begin(ctx, &r, false)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	stopLikes := u.startLikes(e, time.Second/3)
	w := u.watchFollowing(e, publishInterval)
	r.event(r.start, "开始背景请求，粉丝每秒点赞 3 次，作者每 2 秒发布一个视频")
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}
	queuesBefore, queueErr := e.compose.queues(ctx)
	countsBefore, countErr := e.store.counts(ctx, e.author.id)

	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, "kill", "--signal", "SIGKILL", "worker")
	r.event(r.origin, "docker compose kill --signal SIGKILL worker（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	restarted := false
	defer func() {
		if !restarted {
			_, _ = e.compose.run(context.Background(), "start", "worker")
		}
	}()
	backlog := startSampler(500*time.Millisecond, func(ctx context.Context) (int, error) {
		c, err := e.store.counts(ctx, e.author.id)
		return c.pending, err
	})
	if err := sleep(ctx, 3*time.Second); err != nil {
		backlog.finish()
		return u.abort(err)
	}
	at := time.Now()
	state, stateErr := e.compose.state(ctx, "worker")
	if stateErr == nil {
		r.event(at, "worker 容器的状态：%s，退出码 %d", state.State, state.ExitCode)
	}
	killed, killedErr := e.store.counts(ctx, e.author.id)
	if err := sleepUntil(ctx, r.origin.Add(down)); err != nil {
		backlog.finish()
		return u.abort(err)
	}
	stopLikes()
	waiting, waitingErr := e.store.counts(ctx, e.author.id)
	accepted := e.liked.Load()
	started := time.Now()
	took, err = e.compose.timed(ctx, "start", "worker")
	r.event(started, "停止点赞；docker compose start worker（用时 %s）", formatSeconds(took))
	if err != nil {
		backlog.finish()
		return u.abort(err)
	}
	restarted = true
	r.phases = append(r.phases, phase{name: "恢复后", start: started})
	storedAt, storedErr := e.waitStored(ctx)
	if storedErr == nil {
		r.event(storedAt, "收下的赞全部写进 MySQL")
	}
	relayed, drained, drainErr := e.waitDrained(ctx)
	points := backlog.finish()
	if drainErr == nil {
		r.event(relayed, "发件箱清空")
		r.event(drained, "每个点赞事件都有了通知")
	}
	if err := sleep(ctx, 2*time.Second); err != nil {
		return u.abort(err)
	}
	w.settle(ctx, e)
	u.finish()
	r.event(r.end, "停止背景请求")
	after, afterErr := e.store.counts(ctx, e.author.id)
	queues, queuesErr := e.settledQueues(ctx)

	for _, kind := range background {
		r.expectAll(kind, r.start, r.end, "200", kind+"一直是 200")
	}
	r.expectAll(kindLike, r.start, r.end, "204", "点赞一直成功（204）：存进 RabbitMQ 就行，不用等 worker")
	e.expectFollowing(ctx, &r, w, started, started)
	r.expect(stateErr == nil && state.State == "exited", "SIGKILL 以后 worker 容器停了（说明故障确实生效）", workerState(state, stateErr))
	r.expect(killedErr == nil && waitingErr == nil && killed.stored == waiting.stored && accepted > int64(waiting.stored),
		"worker 停着的时候，收下的赞在 RabbitMQ 里等着，没有写进 MySQL",
		fmt.Sprintf("启动之前一共收下 %d 个，MySQL 里有 %d 个（杀掉 3 秒后是 %d 个）", accepted, waiting.stored, killed.stored))
	r.expect(drainErr == nil, "worker 启动后 "+formatSeconds(drainTimeout)+"内发完积压、写完通知", drainState(relayed, drained, started, drainErr))
	e.expectStored(&r, after, afterErr)
	r.expect(afterErr == nil && after.missing == 0 && after.notifications == after.likes,
		"作者的每个点赞事件正好一条通知（不丢、不重）", countsState(after, afterErr))
	r.expect(afterErr == nil && after.miscounted == 0, "每个视频的点赞数都和点赞记录一致", miscountedState(after, afterErr))
	r.expect(queuesErr == nil && queuesEmpty(queues), "点赞、通知、计数、收件箱和死信队列都是空的", formatQueues(queues, queuesErr))

	if storedErr == nil {
		r.note("从开始启动算，%s后收下的赞全部写进 MySQL（包括容器启动、连上 MySQL 和 RabbitMQ 的时间）。", formatSeconds(storedAt.Sub(started)))
	}
	if queueErr == nil && countErr == nil {
		depth := queuesBefore["gostream.notifications"]
		r.note("杀掉之前：发件箱待发送 %d 条；通知队列待消费 %d 条、worker 已取走未确认 %d 条（未确认的会在连接断开后回到队列，重新投递）。",
			countsBefore.pending, depth.ready, depth.unacked)
	}
	top, _ := peak(points)
	r.note("发件箱里待发送的事件（每 0.5 秒读一次，这里每 2 秒取一个）：%s；最多 %d 条。", formatPoints(points, r.origin, 2*time.Second), top.value)
	if stateErr == nil && state.State == "exited" {
		r.note("杀掉 3 秒后容器仍是 exited：重启策略 unless-stopped 不会拉起被手动 kill 的容器，真实的崩溃（进程自己退出）才会被 Docker 重启。演练里由本程序在 %s后 start。", formatSeconds(down))
	}
	e.addLogs(ctx, &r, true)
	return r
}

// fastLike is how long a like may take while MySQL hangs: at most 300 ms to look for the video when the
// cache does not have it, and the confirmation of RabbitMQ.
const fastLike = time.Second

// mysqlPause freezes MySQL while the fans keep liking.
func (e *drillEnv) mysqlPause(ctx context.Context) drillResult {
	down := e.d.mysqlDown
	r := drillResult{name: "mysql-pause", title: "MySQL 卡住 " + formatSeconds(down) + "（暂停进程）", intro: mysqlPauseIntro}
	u, err := e.begin(ctx, &r, false)
	if err != nil {
		r.err = err
		return r
	}
	defer u.close()
	stopLikes := u.startLikes(e, time.Second/3)
	r.event(r.start, "开始背景请求，粉丝每秒点赞 3 次")
	if err := sleep(ctx, e.d.before); err != nil {
		return u.abort(err)
	}

	s1 := e.metrics.scrape(ctx)
	r.origin = time.Now()
	r.phases = append(r.phases, phase{name: "故障中", start: r.origin})
	took, err := e.compose.timed(ctx, "pause", "mysql")
	r.event(r.origin, "docker compose pause mysql（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	frozen := time.Now()
	thawed := false
	defer func() {
		if !thawed {
			_, _ = e.compose.run(context.Background(), "unpause", "mysql")
		}
	}()
	if err := sleepUntil(ctx, r.origin.Add(down)); err != nil {
		return u.abort(err)
	}
	stopLikes()
	s2 := e.metrics.scrape(ctx)
	thaw := time.Now()
	r.phases = append(r.phases, phase{name: "恢复后", start: thaw})
	took, err = e.compose.timed(ctx, "unpause", "mysql")
	r.event(thaw, "停止点赞；docker compose unpause mysql（用时 %s）", formatSeconds(took))
	if err != nil {
		return u.abort(err)
	}
	thawed = true
	storedAt, storedErr := e.waitStored(ctx)
	if storedErr == nil {
		r.event(storedAt, "收下的赞全部写进 MySQL")
	}
	relayed, drained, drainErr := e.waitDrained(ctx)
	if drainErr == nil {
		r.event(relayed, "发件箱清空")
		r.event(drained, "每个点赞事件都有了通知")
	}
	if err := sleepUntil(ctx, thaw.Add(e.d.after)); err != nil {
		return u.abort(err)
	}
	u.finish()
	r.event(r.end, "停止背景请求")
	after, afterErr := e.store.counts(ctx, e.author.id)
	queues, queuesErr := e.settledQueues(ctx)

	r.expectAll(kindLike, r.origin, thaw, "204", "MySQL 卡住时点赞照常成功（204）")
	likes := latencies(between(r.samples, kindLike, frozen, thaw))
	r.expect(len(likes) > 0 && percentile(likes, 1) < fastLike, "MySQL 卡住时，每个点赞都在 "+formatSeconds(fastLike)+"内返回",
		fmt.Sprintf("%d 个，中位数 %s，最长 %s", len(likes), formatLatency(percentile(likes, 0.5)), formatLatency(percentile(likes, 1))))
	queued, direct := likePaths(s1, s2)
	r.expect(queued > 0 && direct == 0, "MySQL 卡住时，点赞都先存在 RabbitMQ 里", likePathsState(s1, s2))
	r.expect(drainErr == nil, "解冻后 "+formatSeconds(drainTimeout)+"内写完点赞、发完积压、写完通知", drainState(relayed, drained, thaw, drainErr))
	e.expectStored(&r, after, afterErr)
	r.expect(afterErr == nil && after.missing == 0 && after.notifications == after.likes,
		"作者的每个点赞事件正好一条通知（不丢、不重）", countsState(after, afterErr))
	r.expect(afterErr == nil && after.miscounted == 0, "每个视频的点赞数都和点赞记录一致", miscountedState(after, afterErr))
	r.expect(queuesErr == nil && queuesEmpty(queues), "点赞、通知、计数、收件箱和死信队列都是空的", formatQueues(queues, queuesErr))
	const settle = 5 * time.Second
	for _, kind := range background {
		r.expectAll(kind, thaw.Add(settle), r.end, "200", kind+"在解冻 "+formatSeconds(settle)+"以后都是 200")
	}

	if storedErr == nil {
		r.note("从开始解冻算，%s后收下的赞全部写进 MySQL。", formatSeconds(storedAt.Sub(thaw)))
	}
	for _, kind := range background {
		r.note("故障中的%s：%s。", kind, formatOutcomes(outcomes(between(r.samples, kind, frozen, thaw))))
	}
	e.addLogs(ctx, &r, true)
	return r
}

func workerState(s serviceState, err error) string {
	if err != nil {
		return "没读到：" + err.Error()
	}
	return fmt.Sprintf("杀掉 3 秒后：%s，退出码 %d", s.State, s.ExitCode)
}

// mysqlLock locks the tables that the feed reads and sends requests that give up quickly, and one
// that waits.
func (e *drillEnv) mysqlLock(ctx context.Context) drillResult {
	hold := e.d.lockHold
	r := drillResult{name: "mysql-lock", title: "MySQL 的表被锁住 " + formatSeconds(hold), intro: lockIntro}
	p := newProber(maxInFlight)
	s0 := e.metrics.scrape(ctx)
	r.start = time.Now()
	unlock, err := e.store.lockTables(ctx)
	if err != nil {
		r.err = err
		return r
	}
	r.origin = time.Now()
	r.phases = []phase{{name: "锁住期间", start: r.origin}}
	r.event(r.origin, "LOCK TABLES videos WRITE, users WRITE, video_likes WRITE")
	locked := true
	defer func() {
		if locked {
			_ = unlock()
		}
	}()
	waiters := startSampler(250*time.Millisecond, func(ctx context.Context) (int, error) {
		waiting, _, err := e.store.lockWaiters(ctx)
		return waiting, err
	})
	patient := make(chan string, 1)
	go func() {
		patient <- p.once(kindPatient, func() (int, error) {
			return e.api.get(context.Background(), "/feed?limit=10", "", 30*time.Second)
		})
	}()
	impatient := max(int(e.d.lockRequests/(250*time.Millisecond)), 1)
	for range impatient {
		p.fire(kindImpatient, func() (int, error) {
			return e.api.get(context.Background(), "/feed?limit=10", "", 300*time.Millisecond)
		})
		if err := sleep(ctx, 250*time.Millisecond); err != nil {
			waiters.finish()
			r.err = err
			return r
		}
	}
	lastImpatient := time.Now()
	r.event(r.origin, "前 %s每 250 毫秒发一个 300 毫秒就放弃的游客首页请求，共 %d 个；另发一个等 30 秒的", formatSeconds(e.d.lockRequests), impatient)
	at := time.Now()
	ready := p.once(kindReady, func() (int, error) { return e.api.get(context.Background(), "/readyz", "", 3*time.Second) })
	live := p.once(kindLive, func() (int, error) { return e.api.get(context.Background(), "/healthz", "", 3*time.Second) })
	r.event(at, "就绪检查：%s；存活检查：%s", ready, live)
	during := e.metrics.scrape(ctx)
	if err := sleepUntil(ctx, r.origin.Add(hold)); err != nil {
		waiters.finish()
		r.err = err
		return r
	}

	unlocked := time.Now()
	locked = false
	unlockErr := unlock()
	r.event(unlocked, "UNLOCK TABLES")
	r.phases = append(r.phases, phase{name: "解锁后", start: unlocked})
	if unlockErr != nil {
		r.err = unlockErr
	}
	patientOutcome := "没有结束"
	select {
	case patientOutcome = <-patient:
	case <-time.After(35 * time.Second):
	}
	cleared, clearErr := waitFor(ctx, 10*time.Second, 100*time.Millisecond, func(ctx context.Context) bool {
		waiting, _, err := e.store.lockWaiters(ctx)
		return err == nil && waiting == 0
	})
	points := waiters.finish()
	after := p.once(kindGuestFeed, func() (int, error) {
		return e.api.get(context.Background(), "/feed?limit=10", "", requestTimeout)
	})
	r.samples = p.wait()
	_ = sleep(ctx, time.Second) // the last access log lines reach Docker
	s1 := e.metrics.scrape(ctx)
	r.end = time.Now()

	r.expectAll(kindImpatient, r.origin, unlocked, "超时", "锁住期间，放弃得快的请求都没等到响应（说明锁确实挡住了首页的查询）")
	waited := between(r.samples, kindPatient, r.origin, unlocked)
	seen := patientOutcome
	var waitedFor time.Duration
	if len(waited) == 1 {
		waitedFor = waited[0].latency
		seen = fmt.Sprintf("%s，用了 %s", patientOutcome, formatLatency(waitedFor))
	}
	r.expect(patientOutcome == "500" && waitedFor >= lockWaitTimeout-time.Second && waitedFor <= lockWaitTimeout+3*time.Second,
		"愿意等的请求在约 "+formatSeconds(lockWaitTimeout)+"时收到 500（MySQL 不再等锁），不跟着锁一直等", seen)
	r.expect(after == "200", "解锁后游客首页恢复（200）", after)
	feed499 := s1.value(metricRequests, "route", "/feed", "status", "499") - s0.value(metricRequests, "route", "/feed", "status", "499")
	feed500 := s1.value(metricRequests, "route", "/feed", "status", "500") - s0.value(metricRequests, "route", "/feed", "status", "500")
	r.expect(feed499 == float64(impatient) && feed500 <= 1, "放弃的请求在指标里记成 499，不算 500（500 只有等满的那一个）",
		fmt.Sprintf("放弃了 %d 个；499 多了 %.0f 个，500 多了 %.0f 个", impatient, feed499, feed500))
	top, _ := peak(points)
	limit := int(lockWaitTimeout/(250*time.Millisecond)) + 3
	r.expect(top.value <= limit, fmt.Sprintf("MySQL 里等锁的连接封顶在 %d 个以内（每个查询最多等 %s）", limit, formatSeconds(lockWaitTimeout)),
		fmt.Sprintf("最多 %d 个", top.value))
	zeroAt := time.Time{}
	for _, p := range points {
		if p.at.After(lastImpatient) && p.value == 0 {
			zeroAt = p.at
			break
		}
	}
	r.expect(!zeroAt.IsZero() && zeroAt.Before(unlocked), "解锁之前，等锁的连接就清零了（MySQL 自己放弃等锁）", zeroState(zeroAt, unlocked, r.origin))
	r.expect(clearErr == nil, "解锁后 10 秒内，MySQL 里不再有等锁的连接", clearState(cleared, unlocked, clearErr))

	if ready == "200" {
		r.note("就绪检查 /readyz 在锁住期间返回 200：它只回答这个实例还接不接新请求，不看 MySQL，网关不会因为 MySQL 出问题就把实例全摘掉。")
	} else {
		r.note("就绪检查 /readyz 在锁住期间返回 %s。", ready)
	}
	if feed500 > 1 {
		r.note("客户端放弃了 %d 个请求，API 的指标里 /feed 多了 %.0f 个 500：用户主动断开被算成了服务器出错，会拉高 5xx 错误率、触发告警。", impatient, feed500)
	} else {
		r.note("客户端放弃了 %d 个请求，API 的指标里 /feed 的 499 多了 %.0f 个、500 多了 %.0f 个；访问日志里放弃的请求是 WARN（见下面的日志）。", impatient, feed499, feed500)
	}
	waiting := fmt.Sprintf("MySQL 里等锁的 API 连接（performance_schema.processlist，每 0.25 秒读一次）：最多 %d 个；%s。", top.value, formatPoints(points, r.origin, time.Second))
	if top.value > limit {
		waiting += "客户端放弃以后，API 那边的请求结束了，MySQL 里的查询却还在等锁，越积越多，直到解锁。"
	} else {
		waiting += "每个查询最多等 " + formatSeconds(lockWaitTimeout) + "就放弃，客户端每秒放弃 4 个，所以停在这个数附近；不再有新请求以后，几秒内清零。"
	}
	r.note("%s", waiting)
	r.note("锁住期间 API 的连接池（go_sql_*）：打开 %.0f 个，使用中 %.0f 个，空闲 %.0f 个；整个演练里等空闲连接 %.0f 次。",
		during.value("go_sql_open_connections"), during.value("go_sql_in_use_connections"), during.value("go_sql_idle_connections"),
		s1.value("go_sql_wait_count_total")-s0.value("go_sql_wait_count_total"))
	switch {
	case len(waited) == 1 && patientOutcome == "200":
		r.note("愿意等的请求用了 %s，锁住多久它就等多久：查询没有超时。", formatLatency(waitedFor))
	case len(waited) == 1 && patientOutcome == "500":
		r.note("愿意等的请求在 %s 时收到 500：MySQL 等锁到 lock_wait_timeout 就放弃（错误 1205），请求不再跟着锁一起等。", formatLatency(waitedFor))
	}
	e.addLogs(ctx, &r, false)
	return r
}

// lockWaitTimeout is the lock_wait_timeout that compose.yaml gives the MySQL sessions of the API: a
// query waits at most this long for a table lock, then fails with error 1205.
const lockWaitTimeout = 5 * time.Second

// zeroState says when the waiting connections went down to none, relative to origin, and whether that
// was before the unlock.
func zeroState(zeroAt, unlocked, origin time.Time) string {
	if zeroAt.IsZero() {
		return "没有清零"
	}
	if !zeroAt.Before(unlocked) {
		return fmt.Sprintf("解锁（%s）以后才清零", offset(unlocked, origin))
	}
	return fmt.Sprintf("在 %s 清零，%s 才解锁", offset(zeroAt, origin), offset(unlocked, origin))
}

func clearState(cleared, since time.Time, err error) string {
	if err != nil {
		return "没有等到：" + err.Error()
	}
	return fmt.Sprintf("%s后清空", formatSeconds(cleared.Sub(since)))
}

// streamsPerUser is notification.MaxStreamsPerUser: how many streams a user may keep open.
const streamsPerUser = 5

// goroutineSlack is how many goroutines more than before the streams still count as "back": the
// runtime and the pools start and stop some on their own.
const goroutineSlack = 5

// sseCleanup opens and closes notification streams and checks that the API lets go of them.
func (e *drillEnv) sseCleanup(ctx context.Context) drillResult {
	r := drillResult{name: "sse-cleanup", title: "推送连接断开以后的清理", intro: sseIntro}
	if err := e.freshTokens(ctx); err != nil {
		r.err = err
		return r
	}
	p := newProber(maxInFlight)
	// Idle keep-alive connections each hold a goroutine in the API; close them so that the count
	// before the streams is not inflated by earlier drills.
	e.api.client.CloseIdleConnections()
	if err := sleep(ctx, time.Second); err != nil {
		r.err = err
		return r
	}
	s0 := e.metrics.scrape(ctx)
	r.start = time.Now()
	r.origin = r.start
	r.phases = []phase{{name: "打开期间", start: r.start}}
	open := func(a *account, into *[]*stream) string {
		return p.once(kindStream, func() (int, error) {
			s, status, err := e.api.openStream(a.bearer())
			if s != nil {
				*into = append(*into, s)
			}
			return status, err
		})
	}
	var streams []*stream
	users := []*account{e.author, e.fans[0], e.fans[1], e.fans[2]}
	for _, a := range users {
		for range streamsPerUser {
			open(a, &streams)
		}
	}
	opened := len(streams)
	extra := open(e.author, &streams)
	r.event(time.Now(), "%d 个用户各开 %d 条，成功 %d 条；作者的第 %d 条：%s", len(users), streamsPerUser, opened, streamsPerUser+1, extra)
	if err := sleep(ctx, 500*time.Millisecond); err != nil {
		r.err = err
		return r
	}
	s1 := e.metrics.scrape(ctx)

	closed := time.Now()
	for _, s := range streams {
		s.close()
	}
	r.phases = append(r.phases, phase{name: "断开以后", start: closed})
	r.event(closed, "断开全部 %d 条", len(streams))
	inFlight0, goroutines0 := s0.value(metricInFlight), s0.value(metricGoroutines)
	var s2 snapshot
	back, backErr := waitFor(ctx, 10*time.Second, 200*time.Millisecond, func(ctx context.Context) bool {
		s2 = e.metrics.scrape(ctx)
		return s2.err == nil && s2.value(metricInFlight) <= inFlight0 && s2.value(metricGoroutines) <= goroutines0+goroutineSlack
	})
	var again []*stream
	for range streamsPerUser {
		open(e.author, &again)
	}
	reopened := len(again)
	for _, s := range again {
		s.close()
	}
	r.event(time.Now(), "作者再开 %d 条：成功 %d 条，随后断开", streamsPerUser, reopened)
	r.samples = p.wait()
	r.end = time.Now()

	want := len(users) * streamsPerUser
	r.expect(opened == want, fmt.Sprintf("%d 条推送连接都打开了（收到 \": connected\"）", want), fmt.Sprintf("%d 条", opened))
	r.expect(extra == "429", fmt.Sprintf("同一用户的第 %d 条被拒绝（429）", streamsPerUser+1), extra)
	rise := s1.value(metricInFlight) - inFlight0
	r.expect(s0.err == nil && s1.err == nil && rise == float64(opened), "打开期间“正在处理的请求数”正好多了打开的条数",
		fmt.Sprintf("%.0f → %.0f", inFlight0, s1.value(metricInFlight)))
	r.expect(backErr == nil, fmt.Sprintf("断开以后 10 秒内，请求数回到 %.0f，goroutine 回到 %.0f 加 %d 以内", inFlight0, goroutines0, goroutineSlack),
		cleanupState(back, closed, backErr, goroutines0, s1.value(metricGoroutines), s2.value(metricGoroutines)))
	r.expect(reopened == streamsPerUser, fmt.Sprintf("断开以后作者还能再开 %d 条（hub 里的登记删掉了）", streamsPerUser), fmt.Sprintf("%d 条", reopened))
	if opened > 0 {
		r.note("打开期间 goroutine 从 %.0f 增加到 %.0f，每条推送连接约 %.1f 个（处理请求的、读连接的）。",
			goroutines0, s1.value(metricGoroutines), (s1.value(metricGoroutines)-goroutines0)/float64(opened))
	}
	e.addLogs(ctx, &r, false)
	return r
}

func cleanupState(back, closed time.Time, err error, before, open, after float64) string {
	goroutines := fmt.Sprintf("goroutine %.0f → %.0f → %.0f", before, open, after)
	if err != nil {
		return "没有等到：" + err.Error() + "；" + goroutines
	}
	return fmt.Sprintf("%s后回到；%s", formatSeconds(back.Sub(closed)), goroutines)
}

// addLogs adds the API's WARN and ERROR lines of the drill and, with worker, the worker's lines from a
// second before the fault on.
func (e *drillEnv) addLogs(ctx context.Context, r *drillResult, worker bool) {
	entries, err := e.readLog(ctx, "api")
	switch groups := problemGroups(entries, r.start, r.end, 10); {
	case err != nil:
		r.logs = append(r.logs, "API 的日志没读到："+err.Error())
	case len(groups) == 0:
		r.logs = append(r.logs, "API：没有 WARN 和 ERROR，也没有不是 JSON 的行。")
	default:
		r.logs = append(r.logs, "API 的 WARN、ERROR 和不是 JSON 的行（按内容归类，最多 10 类）：")
		for _, g := range groups {
			r.logs = append(r.logs, fmt.Sprintf("  - `%s` ×%d", g.text, g.count))
		}
	}
	if !worker {
		return
	}
	entries, err = e.readLog(ctx, "worker")
	if err != nil {
		r.logs = append(r.logs, "worker 的日志没读到："+err.Error())
		return
	}
	lines := timelineLines(entries, r.origin, r.origin.Add(-time.Second), r.end, 25)
	if len(lines) == 0 {
		r.logs = append(r.logs, "worker：这段时间没有日志。")
		return
	}
	r.logs = append(r.logs, "worker 的日志（时间相对故障开始，连续相同的合并成一行）：")
	for _, line := range lines {
		r.logs = append(r.logs, "  - "+line)
	}
}
