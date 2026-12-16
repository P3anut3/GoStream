package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// generatorLagLimit: when the load generator sends the requests later than this (p99) although it
// never hit its limit of requests in flight, it fell behind on its own, and the step says so.
const generatorLagLimit = 10 * time.Millisecond

const mib = 1 << 20

// endpointTitle names an endpoint in the report.
func (cfg *capacityConfig) endpointTitle(endpoint string) string {
	switch endpoint {
	case endpointFeed:
		return fmt.Sprintf("首页最新流（游客）`GET /feed?limit=%d`", cfg.limit)
	case endpointFollowing:
		return fmt.Sprintf("关注流（登录）`GET /feed/following?limit=%d`", cfg.limit)
	case endpointDetail:
		return "视频详情 `GET /videos/:id`（按热门程度挑视频）"
	case endpointLike:
		return "点赞 `PUT /videos/:id/like`（每次一对新的访客和视频）"
	}
	return endpoint
}

// sloLabel prints a latency objective, such as "p99 ≤ 20 毫秒".
func sloLabel(slo time.Duration) string {
	return "p99 ≤ " + formatNumber(msOf(slo), 0) + " 毫秒"
}

// capacityAt is the highest target of the steps that met slo, counting from the lowest and stopping
// at the first that did not: a later step that happens to meet it again does not count. 0 if the
// lowest step already missed it.
func capacityAt(steps []ladderStep, meets func(ladderStep) bool) int {
	best := 0
	for _, s := range steps {
		if !meets(s) {
			break
		}
		best = s.target
	}
	return best
}

// capacityCell prints capacityAt for a report: "不到 N" when even the lowest step missed, "至少 N" when
// every step met it and none was too much (the ladder ran out first).
func capacityCell(best int, steps []ladderStep) string {
	switch {
	case len(steps) == 0:
		return "—"
	case best == 0:
		return fmt.Sprintf("不到 %d", steps[0].target)
	case best == steps[len(steps)-1].target && steps[len(steps)-1].overload == "":
		return fmt.Sprintf("至少 %d（最高一级也满足）", best)
	}
	return fmt.Sprint(best)
}

// metSLOs lists the latency objectives meets says were met, such as "p99 ≤ 20 毫秒、p99 ≤ 100 毫秒";
// "" when none was.
func (cfg *capacityConfig) metSLOs(meets func(time.Duration) bool) string {
	var met []string
	for _, slo := range cfg.slos {
		if meets(slo) {
			met = append(met, sloLabel(slo))
		}
	}
	return strings.Join(met, "、")
}

// stepVerdict says how a step went: too much (and why), or else held, which says what the step met;
// and whether the load generator fell behind on its own.
func (cfg *capacityConfig) stepVerdict(s ladderStep, held string) string {
	verdict := held
	if s.overload != "" {
		verdict = "撑不住：" + s.overload
	}
	if s.lagP99 > generatorLagLimit && s.peakInFlight < int64(cfg.maxInFlight) {
		verdict += "；压测程序自己落后了"
	}
	return verdict
}

// rampHeld says which latency objectives a step of one endpoint met.
func (cfg *capacityConfig) rampHeld(s ladderStep) string {
	met := cfg.metSLOs(func(slo time.Duration) bool { return cfg.meets(s.summary, s.target, s.elapsed, slo) })
	if met == "" {
		return "撑住了，但不满足延迟目标"
	}
	return "满足 " + met
}

// mixHeld says which latency objectives a mixed step met: the reads on their own, and with the writes.
func (cfg *capacityConfig) mixHeld(m mixStep) string {
	reads := cfg.metSLOs(func(slo time.Duration) bool { return cfg.meetsMix(m, slo, false) })
	all := cfg.metSLOs(func(slo time.Duration) bool { return cfg.meetsMix(m, slo, true) })
	switch {
	case reads == "":
		return "撑住了，但不满足延迟目标"
	case all == "":
		return "读请求满足 " + reads + "；算上写请求，哪个目标都不满足"
	}
	return "读请求满足 " + reads + "；算上写请求，满足 " + all
}

// writeCapacityParams prints the parameters both reports share.
func writeCapacityParams(p func(string, ...any), cfg *capacityConfig, env capacityEnv, hasCPU bool) {
	s := env.settings
	binlog := "关闭"
	if s.logBin {
		binlog = "打开"
	}
	slos := make([]string, len(cfg.slos))
	for i, slo := range cfg.slos {
		slos[i] = sloLabel(slo)
	}
	p("## 参数")
	p("")
	p("- 数据：users %d 行（其中访客 %d 个），videos %d 行，video_likes %d 行，follows %d 行（每个访客关注 %d 个作者），video_comments %d 行（每个视频约 %d 条）；准备和登录用了 %s",
		env.users, cfg.visitors, env.videos, env.likes, env.follows, cfg.follows, env.comments, cfg.comments, env.setup.Round(time.Millisecond))
	p("- 访客怎么登录：压测程序像登录接口一样在 Redis 里建会话，再用 API 的密钥签 access token，不走注册和登录接口，所以不受它们的限流影响")
	p("- 视频按热门程度挑：热门顺序是固定种子打乱的，按 Zipf 分布（指数 %s）挑，少数视频占大部分访问", formatNumber(cfg.zipfS, 2))
	p("- MySQL %s：innodb_flush_log_at_trx_commit=%d，sync_binlog=%d，binlog %s，缓冲池 %d MiB，隔离级别 %s，time_zone=%s（系统时区 %s）；performance_schema 打开了语句的 CPU 统计",
		s.version, s.flushAtCommit, s.syncBinlog, binlog, s.bufferPool>>20, s.isolation, s.timeZone, s.systemTimeZone)
	p("- 逐级加压：开环，每级 %s，之前用同样的速率预热 %s（不计入）；到点就发，不等前面的回来，最多同时 %d 个请求在路上", cfg.step, cfg.warmup, cfg.maxInFlight)
	p("- 撑不住：p99 超过 %s，或者失败超过 %s%%，或者每秒成功的不到目标的 %s%%；遇到这一级就停止加压",
		cfg.stopP99, formatNumber(cfg.stopErrors*100, 1), formatNumber(cfg.minShare*100, 0))
	p("- 延迟目标：%s。“满足”要同时做到：没有失败、每秒成功的不少于目标的 %s%%、p99 不超过目标。容量是从最低一级往上数、第一次不满足之前的最高一级",
		strings.Join(slos, "、"), formatNumber(cfg.minShare*100, 0))
	p("- 压测程序：%s，看到 %d 个 CPU，和被测的服务在同一台机器上，会抢 CPU。“压测程序落后”是请求比计划晚发出的 p99；没碰到在路上的上限、却落后超过 %s 时，说明压测程序自己跟不上，那一级的数字要打折扣",
		env.goVersion, env.cpus, generatorLagLimit)
	p("- 延迟的单位都是毫秒，从请求该发出的时刻算起；失败的请求只计数，不算进延迟。每一级只跑一次")
	if hasCPU {
		p("- CPU 是 docker stats 大约每 2 秒一次的读数在这一级里的平均值，单位是“个 CPU”；goroutine 和内存是这一级里每秒读一次 API 的 /metrics 的最高值")
	} else {
		p("- 没有 CPU 读数（没给 -stats-file，或者文件里没有这段时间的）")
	}
	p("")
}

// resourceCells prints a step's resources: CPU by service, MySQL time and pool waits per request,
// the runtime's peaks and its garbage collection per second.
func resourceCells(s ladderStep, services ...string) string {
	var cells []string
	for _, service := range services {
		cells = append(cells, formatNumber(cores(s.cpu, service), 2))
	}
	requests := float64(s.summary.count)
	seconds := s.elapsed.Seconds()
	peak := func(v float64, scale float64) string {
		if s.peaks.readings == 0 {
			return "—"
		}
		return formatNumber(v/scale, 0)
	}
	gc := func(v float64) string {
		if !s.hasPool { // no /metrics
			return "—"
		}
		return formatNumber(v/seconds, 1)
	}
	cells = append(cells, formatMS(per(mysqlMS(s.observation), requests)), formatNumber(per(digestSum(s.observation, digestRows), requests), 0),
		formatNumber(waitsPer(s.observation, requests), 2), peak(s.peaks.goroutines, 1), peak(s.peaks.resident, mib), gc(s.gcCount), gc(s.gcSeconds*1000))
	return strings.Join(cells, " | ")
}

func writeRampReport(w io.Writer, cfg *capacityConfig, env capacityEnv, ladders []rampLadder, hasCPU bool) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	writeCapacityParams(p, cfg, env, hasCPU)
	p("## 一、单接口：满足延迟目标的最大 QPS")
	p("")
	header := "| 接口 |"
	for _, slo := range cfg.slos {
		header += " " + sloLabel(slo) + " |"
	}
	p("%s 第一个撑不住的一级 |", header)
	p("|%s", strings.Repeat(" --- |", len(cfg.slos)+2))
	for _, ladder := range ladders {
		row := "| " + cfg.endpointTitle(ladder.endpoint) + " |"
		for _, slo := range cfg.slos {
			best := capacityAt(ladder.steps, func(s ladderStep) bool { return cfg.meets(s.summary, s.target, s.elapsed, slo) })
			row += " " + capacityCell(best, ladder.steps) + " |"
		}
		last := ladder.steps[len(ladder.steps)-1]
		if last.overload != "" {
			row += fmt.Sprintf(" 每秒 %d 个：%s |", last.target, last.overload)
		} else {
			row += fmt.Sprintf(" 没有（最高每秒 %d 个也撑住了） |", last.target)
		}
		p("%s", row)
	}
	p("")
	p("## 二、单接口：逐级结果")
	p("")
	for _, ladder := range ladders {
		p("### %s", cfg.endpointTitle(ladder.endpoint))
		p("")
		p("| 每秒发出 | 每秒成功 | p50 | p90 | p99 | 最大 | 失败 | 压测程序落后（p99） | 同时在路上最多 | 结果 |")
		p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
		for _, s := range ladder.steps {
			p("| %d | %s | %s | %s | %s | %s | %d | %s | %d | %s |", s.target, formatNumber(achieved(s.summary, s.elapsed), 0),
				ms(s.summary.p50), ms(s.summary.p90), ms(s.summary.p99), ms(s.summary.max), s.summary.errors, ms(s.lagP99), s.peakInFlight,
				cfg.stepVerdict(s, cfg.rampHeld(s)))
		}
		p("")
		p("| 每秒发出 | API 用了几个 CPU | MySQL 用了几个 CPU | Redis 用了几个 CPU | 每请求 MySQL 时间 | 每请求扫描的行 | 每请求等空闲连接 | goroutine 最多 | API 内存最多（MiB） | 每秒 GC 次数 | 每秒 GC 停顿（毫秒） |")
		p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
		for _, s := range ladder.steps {
			p("| %d | %s |", s.target, resourceCells(s, "api", "mysql", "redis"))
		}
		p("")
		writeStepFailures(p, ladder.steps)
	}
}

// writeStepFailures lists the kinds of failure of the steps that had any.
func writeStepFailures(p func(string, ...any), steps []ladderStep) {
	var lines []string
	for _, s := range steps {
		if len(s.summary.errorKinds) > 0 {
			lines = append(lines, fmt.Sprintf("- 每秒 %d 个那一级：%s", s.target, formatKinds(s.summary.errorKinds)))
		}
	}
	if len(lines) == 0 {
		return
	}
	p("失败的请求：")
	p("")
	for _, line := range lines {
		p("%s", line)
	}
	p("")
}

func writeMixReport(w io.Writer, cfg *capacityConfig, env capacityEnv, results []mixStep, hasCPU bool) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	writeCapacityParams(p, cfg, env, hasCPU)
	p("## 三、混合负载")
	p("")
	p("各类请求的比例是对社区类产品的假设（读约 95%%、写约 5%%），不是实测的线上流量。登录的请求随机挑一个访客，视频按热门程度挑，关注的作者随机挑；点赞每次一对新的访客和视频，评论和关注可能重复（关注重复时接口照样返回 204）。worker 和 RabbitMQ 开着：点赞、评论会变成作者的通知。")
	p("")
	p("| 请求 | 占比 | 成功时的状态码 |")
	p("| --- | --- | --- |")
	wants := map[string]string{"like": "204", "follow": "204", "comment": "201"}
	for _, kind := range mixKinds {
		want := wants[kind.key]
		if want == "" {
			want = "200"
		}
		p("| %s | %s%% | %s |", kind.title, formatNumber(float64(kind.perMille)/10, 1), want)
	}
	p("")
	if len(results) == 0 {
		p("一级也没跑。")
		return
	}
	p("满足延迟目标的最大 QPS（所有请求加在一起，每秒多少个）。两列都要求没有失败、每秒成功的不少于目标的 %s%%；“只看读请求”要求每一类读请求的 p99 都不超过目标，“算上写请求”要求每一类都不超过。写请求要等日志落盘，比读慢得多，所以分开算：",
		formatNumber(cfg.minShare*100, 0))
	p("")
	p("| 延迟目标 | 只看读请求 | 算上写请求 |")
	p("| --- | --- | --- |")
	steps := make([]ladderStep, len(results))
	for i, m := range results {
		steps[i] = m.ladderStep
	}
	for _, slo := range cfg.slos {
		row := "| " + sloLabel(slo) + " |"
		for _, writes := range []bool{false, true} {
			best := capacityAt(steps, func(s ladderStep) bool {
				for _, m := range results {
					if m.target == s.target {
						return cfg.meetsMix(m, slo, writes)
					}
				}
				return false
			})
			row += " " + capacityCell(best, steps) + " |"
		}
		p("%s", row)
	}
	p("")
	p("逐级结果：")
	p("")
	p("| 每秒发出 | 每秒成功 | 全部的 p50 | 全部的 p99 | 最慢的一类 | 失败 | 压测程序落后（p99） | 发件箱待发送 | 通知积压 | 结果 |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, m := range results {
		slowest, slowestP99 := 0, time.Duration(-1)
		for k, kind := range m.kinds {
			if kind.count > 0 && kind.p99 > slowestP99 {
				slowest, slowestP99 = k, kind.p99
			}
		}
		p("| %d | %s | %s | %s | %s（p99 %s） | %d | %s | %d | %d | %s |", m.target, formatNumber(achieved(m.summary, m.elapsed), 0),
			ms(m.summary.p50), ms(m.summary.p99), mixKinds[slowest].title, ms(slowestP99), m.summary.errors, ms(m.lagP99),
			m.pending, m.events-m.notifications, cfg.stepVerdict(m.ladderStep, cfg.mixHeld(m)))
	}
	p("")
	p("资源：")
	p("")
	p("| 每秒发出 | API 用了几个 CPU | MySQL 用了几个 CPU | Redis 用了几个 CPU | worker 用了几个 CPU | 每请求 MySQL 时间 | 每请求扫描的行 | 每请求等空闲连接 | goroutine 最多 | API 内存最多（MiB） | 每秒 GC 次数 | 每秒 GC 停顿（毫秒） |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, m := range results {
		p("| %d | %s |", m.target, resourceCells(m.ladderStep, "api", "mysql", "redis", "worker"))
	}
	p("")
	p("“每请求 MySQL 时间”包括 worker 的语句：它和 API 用同一个 MySQL 账号。“通知积压”是发件箱里一共有多少个事件减去已经写成的通知，worker 跟得上时接近 0。")
	p("")
	for _, quantile := range []struct {
		name string
		of   func(summary) time.Duration
	}{{"p99", func(s summary) time.Duration { return s.p99 }}, {"p50", func(s summary) time.Duration { return s.p50 }}} {
		p("各类请求的 %s（毫秒）：", quantile.name)
		p("")
		header := "| 请求 |"
		for _, m := range results {
			header += fmt.Sprintf(" 每秒 %d |", m.target)
		}
		p("%s", header)
		p("|%s", strings.Repeat(" --- |", len(results)+1))
		for k, kind := range mixKinds {
			row := "| " + kind.title + " |"
			for _, m := range results {
				if m.kinds[k].count == 0 {
					row += " — |"
					continue
				}
				row += " " + ms(quantile.of(m.kinds[k])) + " |"
			}
			p("%s", row)
		}
		p("")
	}
	var failed []string
	for _, m := range results {
		for k, kind := range m.kinds {
			if len(kind.errorKinds) > 0 {
				failed = append(failed, fmt.Sprintf("- 每秒 %d 个那一级，%s：%s", m.target, mixKinds[k].title, formatKinds(kind.errorKinds)))
			}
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
