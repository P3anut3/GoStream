package main

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

// medianBy is the median of f over items, leaving out NaN (no value); NaN when nothing is left.
func medianBy[T any](items []T, f func(T) float64) float64 {
	values := make([]float64, 0, len(items))
	for _, item := range items {
		if v := f(item); !math.IsNaN(v) {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return math.NaN()
	}
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 0 {
		return (values[middle-1] + values[middle]) / 2
	}
	return values[middle]
}

// spreadBy prints the median of f over items in format, and with more than one item the lowest and
// the highest, as in "2.41（2.30～2.58）".
func spreadBy[T any](items []T, f func(T) float64, format func(float64) string) string {
	low, high := math.Inf(1), math.Inf(-1)
	for _, item := range items {
		if v := f(item); !math.IsNaN(v) {
			low, high = math.Min(low, v), math.Max(high, v)
		}
	}
	if math.IsInf(low, 1) || len(items) < 2 || low == high {
		return format(medianBy(items, f))
	}
	return fmt.Sprintf("%s（%s～%s）", format(medianBy(items, f)), format(low), format(high))
}

func decimals(n int) func(float64) string {
	return func(v float64) string { return formatNumber(v, n) }
}

// The numbers of a round.
func (r hotResult) requests() float64  { return float64(r.summary.count) }
func (r hotResult) succeeded() float64 { return float64(r.summary.count - r.summary.errors) }

func hotP50(r hotResult) float64    { return msOf(r.summary.p50) }
func hotP99(r hotResult) float64    { return msOf(r.summary.p99) }
func hotErrors(r hotResult) float64 { return float64(r.summary.errors) }

// successPerSecond is how many requests per second succeeded: failed ones come back fast and would
// flatter a server that fails.
func successPerSecond(r hotResult) float64 { return r.succeeded() / r.elapsed.Seconds() }

// per divides v by n; NaN for no n.
func per(v, n float64) float64 {
	if n == 0 {
		return math.NaN()
	}
	return v / n
}

// mysqlMS is the time MySQL spent on the API's statements, in milliseconds.
func mysqlMS(o observation) float64 {
	sum := 0.0
	for _, s := range o.statements {
		sum += msOf(s.total)
	}
	return sum
}

// queries is how many queries the API ran in MySQL (isQuery: no SET NAMES, no prepare or close).
func queries(o observation) float64 {
	sum := 0.0
	for _, s := range o.statements {
		if isQuery(s.event) {
			sum += float64(s.count)
		}
	}
	return sum
}

// digestSum adds up f over the statements that have a digest (with interpolateParams, all of them).
func digestSum(o observation, f func(digestStat) float64) float64 {
	sum := 0.0
	for _, d := range o.digests {
		sum += f(d)
	}
	return sum
}

func digestCPU(d digestStat) float64  { return msOf(d.cpu) }
func digestRows(d digestStat) float64 { return float64(d.rowsExamined) }

// cores is the mean CPU of a service during a round in CPUs (1.5 is one and a half); NaN without readings.
func cores(cpu map[string]cpuStat, service string) float64 {
	stat, ok := cpu[service]
	if !ok || stat.readings == 0 {
		return math.NaN()
	}
	return stat.mean / 100
}

// peakCores is the highest reading of a service during a round in CPUs; NaN without readings.
func peakCores(cpu map[string]cpuStat, service string) float64 {
	stat, ok := cpu[service]
	if !ok || stat.readings == 0 {
		return math.NaN()
	}
	return stat.peak / 100
}

// statusPer is the increase of a MySQL status counter during the round per n.
func statusPer(o observation, name string, n float64) float64 { return per(o.status[name], n) }

// waitsPer is how often the API waited for a free connection in its pool, per n; NaN without /metrics.
func waitsPer(o observation, n float64) float64 {
	if !o.hasPool {
		return math.NaN()
	}
	return per(o.pool[poolWaits], n)
}

// waitMS is how long a wait for a connection took on average, in milliseconds; NaN without waits.
func waitMS(o observation) float64 {
	if !o.hasPool || o.pool[poolWaits] == 0 {
		return math.NaN()
	}
	return o.pool[poolWaitSeconds] / o.pool[poolWaits] * 1000
}

// byLevel groups results by level, keeping the order of the levels.
func byLevel(results []hotResult, scenario string) (levels []int, groups map[int][]hotResult) {
	groups = map[int][]hotResult{}
	for _, r := range results {
		if r.scenario != scenario {
			continue
		}
		if _, seen := groups[r.level]; !seen {
			levels = append(levels, r.level)
		}
		groups[r.level] = append(groups[r.level], r)
	}
	return levels, groups
}

// writeHotReport prints the hot-video benchmark as Markdown: the parameters, a section per phase with
// the medians over the rounds, and every round on its own.
func writeHotReport(w io.Writer, cfg *hotConfig, run *hotRun) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	s := run.env.settings
	binlog := "关闭"
	if s.logBin {
		binlog = "打开"
	}
	p("## 参数")
	p("")
	p("- 数据：users %d 行（其中粉丝 %d 个，热点视频的作者 1 个），videos %d 行，video_likes %d 行（读的阶段开始之前）；加粉丝、建会话用了 %s",
		run.env.users, run.fans, run.env.videos, run.env.likes, run.env.setup.Round(time.Millisecond))
	p("- 热点视频：id %d，发布时间比最新的视频晚 1 秒，排在最新流第一页的第一条。读的阶段每一档开始前，都先请求一次首页，确认第一条是它、点赞数对得上", run.hot.id)
	p("- 粉丝怎么登录：压测程序像登录接口一样在 Redis 里建会话（`auth.RedisSessionStore`），再用 API 的密钥签 access token，不走注册和登录接口，所以不受它们的限流影响")
	p("- MySQL %s：innodb_flush_log_at_trx_commit=%d，sync_binlog=%d，binlog %s，缓冲池 %d MiB，隔离级别 %s；performance_schema 打开了语句的 CPU 统计（events_statements_cpu）",
		s.version, s.flushAtCommit, s.syncBinlog, binlog, s.bufferPool>>20, s.isolation)
	if cfg.phases[phaseRead] {
		p("- 读：热点视频的赞依次是 %s 个，直接插进 MySQL。每一档测三样：首页 `GET /feed?limit=%d`（游客）每秒 %d 个、每轮 %s；首页闭环 %d 个并发、每轮 %s；详情页的点赞数 `GET /videos/%d/like`（一个登录的粉丝）每秒 %d 个、每轮 %s。每样之前预热 %s，不计入；每一档 %d 轮",
			joinInts(cfg.levels), cfg.limit, cfg.rate, cfg.duration, cfg.concurrency, cfg.throughputDuration, run.hot.id, cfg.rate, cfg.duration, cfg.warmup, cfg.rounds)
	}
	if cfg.phases[phaseWrite] {
		p("- 写：%s 个粉丝同时点赞（闭环，每个请求换一个粉丝 `PUT /videos/%d/like`），每轮 %s，%d 轮。每轮之前删掉热点视频的赞和发件箱事件，预热 %s，再删一次",
			joinInts(cfg.writeConcurrency), run.hot.id, cfg.writeDuration, cfg.writeRounds, cfg.warmup)
	}
	if cfg.phases[phaseReplay] {
		p("- 回放：%d 个赞（每个粉丝一个）均匀分布在 %s 里，约每秒 %.0f 个；同时首页每秒 %d 个。两边都是开环：到点就发，不等前面的回来；最多同时 %d 个请求在路上",
			cfg.replayLikes, cfg.replayDuration, float64(cfg.replayLikes)/cfg.replayDuration.Seconds(), cfg.replayFeedRate, cfg.maxInFlight)
	}
	p("- 压测程序：%s，看到 %d 个 CPU，和被测的服务在同一台机器上，会抢 CPU", run.env.goVersion, run.env.cpus)
	p("- 延迟的单位都是毫秒。开环场景的延迟从请求该发出的时刻算起，压测程序自己落后也算在里面（不会漏掉排队的时间）；失败的请求只计数，不算进延迟")
	p("- 表里是各轮的中位数，括号里是最低和最高的一轮。“每请求”和“每个赞”除以的是请求数和成功的赞数")
	if run.hasCPU {
		p("- CPU 是 docker stats 大约每 2 秒一次的读数在这一轮里的平均值，单位是“个 CPU”（1.5 就是一个半核）")
	} else {
		p("- 没有 CPU 读数（没给 -stats-file，或者文件里没有这段时间的）")
	}
	p("")
	if len(run.reads) > 0 {
		writeReadSection(p, cfg, run.reads)
	}
	if len(run.writes) > 0 {
		writeWriteSection(p, run.writes)
	}
	if run.replay != nil {
		writeReplaySection(p, cfg, run.replay)
	}
	writeRounds(p, run)
}

func joinInts(values []int) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, "、")
}

func writeReadSection(p func(string, ...any), cfg *hotConfig, reads []hotResult) {
	p("## 一、读：热点视频的赞从少到多，读得多快")
	p("")
	p("首页和详情页的点赞数读 `video_stats` 里数好的一行，不现数（`internal/feed/repository.go` 的 `LoadMetadata`、`internal/video/like_repository.go` 的 `GetLikeStatus`）。压测把赞直接插进 MySQL，再用 worker 对账的代码数好。镜像是 2026-12-22 以前的话，读的时候是 `COUNT(*)` 现数。")
	p("")
	p("### 首页，每秒 %d 个（游客）", cfg.rate)
	p("")
	p("| 热点视频的赞 | p50 | p99 | 失败 | 每请求 MySQL 时间 | 其中 CPU | 每请求扫描的行 | MySQL 用了几个 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- |")
	levels, groups := byLevel(reads, scenarioFeedRate)
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s | %s | %s |", level,
			spreadBy(rs, hotP50, formatMS), spreadBy(rs, hotP99, formatMS), spreadBy(rs, hotErrors, decimals(0)),
			spreadBy(rs, func(r hotResult) float64 { return per(mysqlMS(r.observation), r.requests()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return per(digestSum(r.observation, digestCPU), r.requests()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return per(digestSum(r.observation, digestRows), r.requests()) }, decimals(0)),
			spreadBy(rs, func(r hotResult) float64 { return cores(r.cpu, "mysql") }, decimals(2)))
	}
	p("")
	p("### 首页，%d 个并发（闭环，测每秒最多能成功多少个）", cfg.concurrency)
	p("")
	p("| 热点视频的赞 | 每秒成功 | p50 | p99 | 失败 | 每请求 MySQL 时间 | MySQL 用了几个 CPU | API 用了几个 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- |")
	levels, groups = byLevel(reads, scenarioFeedThroughput)
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s | %s | %s |", level,
			spreadBy(rs, successPerSecond, decimals(0)), spreadBy(rs, hotP50, formatMS), spreadBy(rs, hotP99, formatMS),
			spreadBy(rs, hotErrors, decimals(0)),
			spreadBy(rs, func(r hotResult) float64 { return per(mysqlMS(r.observation), r.requests()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return cores(r.cpu, "mysql") }, decimals(2)),
			spreadBy(rs, func(r hotResult) float64 { return cores(r.cpu, "api") }, decimals(2)))
	}
	p("")
	p("### 详情页的点赞数，每秒 %d 个（登录用户）", cfg.rate)
	p("")
	p("| 热点视频的赞 | p50 | p99 | 失败 | 每请求 MySQL 时间 | 其中 CPU | 每请求扫描的行 |")
	p("| --- | --- | --- | --- | --- | --- | --- |")
	levels, groups = byLevel(reads, scenarioStatusRate)
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s | %s |", level,
			spreadBy(rs, hotP50, formatMS), spreadBy(rs, hotP99, formatMS), spreadBy(rs, hotErrors, decimals(0)),
			spreadBy(rs, func(r hotResult) float64 { return per(mysqlMS(r.observation), r.requests()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return per(digestSum(r.observation, digestCPU), r.requests()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return per(digestSum(r.observation, digestRows), r.requests()) }, decimals(0)))
	}
	p("")
	// The statements behind the numbers, at the most likes, in the first round.
	top := cfg.levels[len(cfg.levels)-1]
	p("### 最费时的语句（%d 个赞那一档，第 1 轮）", top)
	p("")
	p("| 场景 | 语句（MySQL 归一化以后） | 每请求执行几次 | 每次耗时 | 每次 CPU | 每次扫描的行 |")
	p("| --- | --- | --- | --- | --- | --- |")
	for _, r := range reads {
		if r.level != top || r.round != 1 || r.scenario == scenarioFeedThroughput {
			continue
		}
		for _, d := range r.digests[:min(3, len(r.digests))] {
			n := float64(d.count)
			p("| %s | `%s` | %s | %s | %s | %s |", scenarioTitle(r.scenario), shortDigest(d.digest),
				formatNumber(per(n, r.requests()), 2), formatMS(per(msOf(d.total), n)), formatMS(per(msOf(d.cpu), n)),
				formatNumber(per(float64(d.rowsExamined), n), 0))
		}
	}
	p("")
}

func writeWriteSection(p func(string, ...any), writes []hotResult) {
	p("## 二、写：同一个视频，每秒能写进多少个赞")
	p("")
	p("RabbitMQ 在的时候，API 把赞存进队列就回复，worker 攒一批，一个事务写进 `video_likes` 和 `outbox_events`；不在的时候，API 自己写，每个赞一个事务。")
	p("")
	p("- 走的哪条路：%s", likePathsOf(writes))
	p("")
	p("| 同时点赞的粉丝 | 每秒成功 | p50 | p99 | 失败 | 成功数和表里的赞 | 最后一个回复以后多久写完 | MySQL 用了几个 CPU | API 用了几个 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	levels, groups := byLevel(writes, scenarioLike)
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s | %s 秒 | %s | %s |", level,
			spreadBy(rs, successPerSecond, decimals(0)), spreadBy(rs, hotP50, formatMS), spreadBy(rs, hotP99, formatMS),
			spreadBy(rs, hotErrors, decimals(0)), storedCheck(rs),
			spreadBy(rs, func(r hotResult) float64 { return r.settled.Seconds() }, decimals(2)),
			spreadBy(rs, func(r hotResult) float64 { return cores(r.cpu, "mysql") }, decimals(2)),
			spreadBy(rs, func(r hotResult) float64 { return cores(r.cpu, "api") }, decimals(2)))
	}
	p("")
	p("MySQL 里面（除以成功的赞数）：")
	p("")
	p("| 同时点赞的粉丝 | 每个赞的 MySQL 时间 | 每个赞的语句数 | 每个赞等空闲连接（次） | 平均等多久 | 行锁等待（次） |")
	p("| --- | --- | --- | --- | --- | --- |")
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s |", level,
			spreadBy(rs, func(r hotResult) float64 { return per(mysqlMS(r.observation), r.succeeded()) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return per(queries(r.observation), r.succeeded()) }, decimals(1)),
			spreadBy(rs, func(r hotResult) float64 { return waitsPer(r.observation, r.succeeded()) }, decimals(2)),
			spreadBy(rs, func(r hotResult) float64 { return waitMS(r.observation) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return r.status[rowLockWaits] }, decimals(0)))
	}
	p("")
	p("提交要等落盘：innodb_flush_log_at_trx_commit=1 等 redo 日志，sync_binlog=1 等 binlog。同时提交的事务合用一次落盘，叫组提交，所以“落盘 / 赞”可以小于 1。“每次落盘”是 performance_schema 记下的这两种文件每次同步平均花的毫秒数：")
	p("")
	p("| 同时点赞的粉丝 | redo 落盘 / 赞 | redo 每次落盘 | binlog 落盘 / 赞 | binlog 每次落盘 | redo 字节 / 赞 |")
	p("| --- | --- | --- | --- | --- | --- |")
	for _, level := range levels {
		rs := groups[level]
		p("| %d | %s | %s | %s | %s | %s |", level,
			spreadBy(rs, func(r hotResult) float64 { return statusPer(r.observation, redoFsyncs, r.succeeded()) }, decimals(3)),
			spreadBy(rs, func(r hotResult) float64 { return syncMean(r.observation, redoLogFile) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return syncsPer(r.observation, binaryLogFile, r.succeeded()) }, decimals(3)),
			spreadBy(rs, func(r hotResult) float64 { return syncMean(r.observation, binaryLogFile) }, formatMS),
			spreadBy(rs, func(r hotResult) float64 { return statusPer(r.observation, redoBytes, r.succeeded()) }, decimals(0)))
	}
	p("")
	ranOut := false
	for _, r := range writes {
		if r.ranOut {
			p("- %d 个并发的第 %d 轮：粉丝用完了，在 %s 时提前结束", r.level, r.round, r.elapsed.Round(time.Millisecond))
			ranOut = true
		}
	}
	if ranOut {
		p("")
	}
}

// syncsPer is how often a log file was synced during the round per n; NaN when that was not read.
func syncsPer(o observation, file string, n float64) float64 {
	if o.syncs == nil {
		return math.NaN()
	}
	return per(float64(o.syncs[file].count), n)
}

// syncMean is how long one sync of a log file took on average during the round, in milliseconds.
func syncMean(o observation, file string) float64 { return o.syncs[file].mean() }

// likePathsOf says how many of the likes went through RabbitMQ and how many the API wrote itself.
func likePathsOf(results []hotResult) string {
	total := map[string]float64{}
	for _, r := range results {
		for path, n := range r.likePaths {
			total[path] += n
		}
	}
	return formatLikePaths(total)
}

func formatLikePaths(paths map[string]float64) string {
	if len(paths) == 0 {
		return "没读到（API 没有这个指标）"
	}
	return fmt.Sprintf("存进 RabbitMQ %.0f 个，API 直接写 MySQL %.0f 个", paths["queue"], paths["direct"])
}

// storedCheck says whether, in every round, the likes in MySQL were as many as the likes that
// succeeded: a like that answered 204 must be there, and no other.
func storedCheck(rs []hotResult) string {
	var off []string
	for _, r := range rs {
		if r.stored != int(r.succeeded()) {
			off = append(off, fmt.Sprintf("第 %d 轮成功 %d、表里 %d", r.round, int(r.succeeded()), r.stored))
		}
	}
	if len(off) == 0 {
		return "一致"
	}
	return strings.Join(off, "；")
}

func writeReplaySection(p func(string, ...any), cfg *hotConfig, r *replayResult) {
	likes, feeds := summarize(samplesOf(r.likes)), summarize(samplesOf(r.feeds))
	succeeded := float64(likes.count - likes.errors)
	p("## 三、一分钟回放：%d 个赞打在 %s 里，同时有人刷首页", cfg.replayLikes, cfg.replayDuration)
	p("")
	p("- 点赞：计划 %d 个（约每秒 %.0f 个），成功 %d 个，失败 %d 个%s", likes.count, float64(likes.count)/cfg.replayDuration.Seconds(),
		likes.count-likes.errors, likes.errors, kindsSuffix(likes.errorKinds))
	p("- 从开始到最后一个请求回来用了 %s，平均每秒成功 %.0f 个；压测程序最多落后计划 %s 毫秒", r.elapsed.Round(time.Millisecond),
		succeeded/r.elapsed.Seconds(), ms(likes.maxLag))
	p("- 点赞的延迟（从该发出的时刻算）：p50 %s，p90 %s，p99 %s，最大 %s", ms(likes.p50), ms(likes.p90), ms(likes.p99), ms(likes.max))
	p("- 首页：%d 个请求，失败 %d 个%s；p50 %s，p99 %s，最大 %s", feeds.count, feeds.errors, kindsSuffix(feeds.errorKinds),
		ms(feeds.p50), ms(feeds.p99), ms(feeds.max))
	p("- 走的哪条路：%s", formatLikePaths(r.likePaths))
	p("- 最后一个回复以后 %.2f 秒，热点视频在表里有 %d 个赞（成功 %d 个），发件箱里有 %d 个事件", r.settled.Seconds(), r.stored, likes.count-likes.errors, r.events)
	p("- MySQL：行锁等待 %s 次；redo 落盘 %s 次（每个成功的赞 %s 次），redo 写了 %s MiB（每个赞 %s 字节）；每个成功的赞在 MySQL 里 %s 毫秒",
		formatNumber(r.status[rowLockWaits], 0), formatNumber(r.status[redoFsyncs], 0), formatNumber(per(r.status[redoFsyncs], succeeded), 3),
		formatNumber(r.status[redoBytes]/(1<<20), 1), formatNumber(per(r.status[redoBytes], succeeded), 0), formatMS(per(mysqlMS(r.observation), succeeded)))
	p("- 落盘：redo 每次平均 %s 毫秒；binlog %s 次（每个成功的赞 %s 次），每次平均 %s 毫秒",
		formatMS(syncMean(r.observation, redoLogFile)), formatNumber(float64(r.syncs[binaryLogFile].count), 0),
		formatNumber(syncsPer(r.observation, binaryLogFile, succeeded), 3), formatMS(syncMean(r.observation, binaryLogFile)))
	if r.hasPool {
		p("- API 的连接池（最多 %.0f 个连接）：等空闲连接 %s 次，平均等 %s 毫秒", r.poolMaxOpen, formatNumber(r.pool[poolWaits], 0), formatMS(waitMS(r.observation)))
	}
	if r.cpu != nil {
		p("- 整段的 CPU：MySQL 平均 %s 个、最高 %s 个；API 平均 %s 个、最高 %s 个", formatNumber(cores(r.cpu, "mysql"), 2),
			formatNumber(peakCores(r.cpu, "mysql"), 2), formatNumber(cores(r.cpu, "api"), 2), formatNumber(peakCores(r.cpu, "api"), 2))
	}
	if len(r.counts) > 0 {
		p("- %s", countSummary(r.counts, r.begin, r.begin.Add(r.elapsed), float64(cfg.replayLikes)/cfg.replayDuration.Seconds()))
	}
	p("")
	p("按请求该发出的时刻分段：")
	p("")
	p("| 时间（秒） | 该发的赞 | 失败 | 点赞 p50 | 点赞 p99 | 首页 p50 | 首页 p99 | 首页失败 | MySQL 用了几个 CPU | API 用了几个 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, b := range r.buckets {
		p("| %s～%s | %d | %d | %s | %s | %s | %s | %d | %s | %s |", formatNumber(b.from.Seconds(), 0), formatNumber(b.to.Seconds(), 0),
			b.likes, b.likeErrors, ms(b.likeP50), ms(b.likeP99), ms(b.feedP50), ms(b.feedP99), b.feedErrors,
			formatNumber(cores(b.cpu, "mysql"), 2), formatNumber(cores(b.cpu, "api"), 2))
	}
	p("")
}

// countSummary says how far the worker's like count stayed behind the likes between begin and end, in likes
// and in seconds at rate likes per second, and how soon after end it had counted them all.
func countSummary(points []countPoint, begin, end time.Time, rate float64) string {
	looks, worst, sum := 0, 0, 0
	for _, point := range points {
		if point.at.Before(begin) || point.at.After(end) {
			continue
		}
		looks++
		worst = max(worst, point.likes-point.counted)
		sum += point.likes - point.counted
	}
	last := points[len(points)-1]
	finish := fmt.Sprintf("最后一个赞以后 %.1f 秒数齐", max(0, last.at.Sub(end).Seconds()))
	if last.counted != last.likes {
		finish = fmt.Sprintf("最后一个赞以后 %.0f 秒还没数齐，差 %d 个", last.at.Sub(end).Seconds(), last.likes-last.counted)
	}
	return fmt.Sprintf("点赞数（worker 同时在跑）：看了 %d 次，计数表比实际最多少 %d 个赞（约 %.1f 秒的量），平均少 %.0f 个；%s",
		looks, worst, float64(worst)/rate, float64(sum)/float64(max(looks, 1)), finish)
}

// kindsSuffix lists the kinds of failure after a count, or nothing without failures.
func kindsSuffix(kinds map[string]int) string {
	if len(kinds) == 0 {
		return ""
	}
	return "（" + formatKinds(kinds) + "）"
}

func scenarioTitle(key string) string {
	switch key {
	case scenarioFeedRate:
		return "首页，固定速率"
	case scenarioFeedThroughput:
		return "首页，闭环"
	case scenarioStatusRate:
		return "详情页的点赞数"
	case scenarioLike:
		return "点赞"
	}
	return key
}

// writeRounds lists every round on its own, failures included.
func writeRounds(p func(string, ...any), run *hotRun) {
	if len(run.reads)+len(run.writes) == 0 {
		return
	}
	p("## 每一轮")
	p("")
	p("| 阶段 | 赞 / 并发 | 场景 | 轮 | 请求 | 失败 | 每秒成功 | p50 | p99 | 最大 | 每请求 MySQL 时间 | 开始～结束 |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, r := range append(slices.Clone(run.reads), run.writes...) {
		p("| %s | %d | %s | %d | %d | %d | %s | %s | %s | %s | %s | %s～%s |", r.phase, r.level, scenarioTitle(r.scenario), r.round,
			r.summary.count, r.summary.errors, formatNumber(successPerSecond(r), 0), ms(r.summary.p50), ms(r.summary.p99),
			ms(r.summary.max), formatMS(per(mysqlMS(r.observation), r.requests())),
			r.start.Format(time.TimeOnly), r.end.Format(time.TimeOnly))
	}
	p("")
	var failed []string
	for _, r := range append(slices.Clone(run.reads), run.writes...) {
		if len(r.summary.errorKinds) > 0 {
			failed = append(failed, fmt.Sprintf("- %s，%d，%s，第 %d 轮：%s", r.phase, r.level, scenarioTitle(r.scenario), r.round, formatKinds(r.summary.errorKinds)))
		}
	}
	if len(failed) > 0 {
		p("失败的请求：")
		p("")
		for _, line := range failed {
			p("%s", line)
		}
		p("")
	}
}
