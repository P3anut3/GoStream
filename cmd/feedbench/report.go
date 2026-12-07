package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// reportEnv is what the report says about where it ran and on what data.
type reportEnv struct {
	goVersion            string
	cpus                 int
	hasData              bool
	users, videos, likes int
}

// scenarioOrder is the order of the scenarios in the tables that list all of them.
var scenarioOrder = []string{scenarioNoCache, scenarioHit, scenarioMiss, scenarioBurst, scenarioThroughputNoCache, scenarioThroughputHit}

var scenarioNames = map[string]string{
	scenarioNoCache:           "不开缓存（api-nocache）",
	scenarioHit:               "缓存命中（api）",
	scenarioMiss:              "缓存未命中",
	scenarioBurst:             "并发冷启动",
	scenarioThroughputNoCache: "不开缓存（api-nocache）",
	scenarioThroughputHit:     "缓存命中（api）",
}

func msOf(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func ms(d time.Duration) string { return formatMS(msOf(d)) }

// formatMS prints milliseconds with two decimals under 10, one under 100, none above; NaN is "—".
func formatMS(v float64) string {
	switch {
	case math.IsNaN(v):
		return "—"
	case v < 10:
		return strconv.FormatFloat(v, 'f', 2, 64)
	case v < 100:
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'f', 0, 64)
}

func formatNumber(v float64, decimals int) string {
	if math.IsNaN(v) {
		return "—"
	}
	return strconv.FormatFloat(v, 'f', decimals, 64)
}

// median of the values f takes over rs (the mean of the middle two for an even count).
func median(rs []result, f func(result) float64) float64 {
	values := make([]float64, 0, len(rs))
	for _, r := range rs {
		if v := f(r); !math.IsNaN(v) {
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

// spread prints the median of f over rs in milliseconds, with the lowest and highest round.
func spread(rs []result, f func(result) float64) string {
	low, high := math.Inf(1), math.Inf(-1)
	for _, r := range rs {
		v := f(r)
		low, high = math.Min(low, v), math.Max(high, v)
	}
	if len(rs) < 2 {
		return formatMS(median(rs, f))
	}
	return fmt.Sprintf("%s（%s～%s）", formatMS(median(rs, f)), formatMS(low), formatMS(high))
}

func p50(r result) float64      { return msOf(r.summary.p50) }
func p90(r result) float64      { return msOf(r.summary.p90) }
func p99(r result) float64      { return msOf(r.summary.p99) }
func maxOf(r result) float64    { return msOf(r.summary.max) }
func count(r result) float64    { return float64(r.summary.count) }
func errorsOf(r result) float64 { return float64(r.summary.errors) }
func lag(r result) float64      { return msOf(r.summary.maxLag) }

// successRate is how many requests per second succeeded. Failed requests do not count: they often
// come back faster than real answers, and a server that fails more would look faster.
func successRate(r result) float64 {
	return float64(r.summary.count-r.summary.errors) / r.elapsed.Seconds()
}

// formatKinds lists the kinds of failure in a table cell, the most frequent first.
func formatKinds(kinds map[string]int) string {
	names := slices.SortedFunc(maps.Keys(kinds), func(a, b string) int {
		return cmp.Or(cmp.Compare(kinds[b], kinds[a]), strings.Compare(a, b))
	})
	inCell := strings.NewReplacer("`", "", "|", `\|`)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("`%s` %d", inCell.Replace(name), kinds[name])
	}
	return strings.Join(parts, "；")
}

func serverQuantile(q float64) func(result) float64 {
	return func(r result) float64 {
		if !r.hasServer {
			return math.NaN()
		}
		return r.server.quantile(q) * 1000
	}
}

func serverCount(r result) float64 {
	if !r.hasServer {
		return math.NaN()
	}
	return r.server.total()
}

// perRequest adds up the statements of r that keep says to keep, per request: their count, or with
// time set the milliseconds MySQL spent on them. NaN when MySQL was not asked.
func perRequest(keep func(event string) bool, time bool) func(result) float64 {
	return func(r result) float64 {
		if !r.hasStatements || r.summary.count == 0 {
			return math.NaN()
		}
		sum := 0.0
		for _, s := range r.statements {
			switch {
			case !keep(s.event):
			case time:
				sum += msOf(s.total)
			default:
				sum += float64(s.count)
			}
		}
		return sum / float64(r.summary.count)
	}
}

func every(string) bool { return true }

func eventIs(name string) func(string) bool {
	return func(event string) bool { return event == name }
}

func isText(event string) bool { return strings.HasPrefix(event, "statement/sql/") }

// queriesPerRequest is how many queries ran in MySQL per request.
var queriesPerRequest = perRequest(isQuery, false)

// connectionsPerRequest is how many connections the APIs opened to MySQL per request.
func connectionsPerRequest(r result) float64 {
	if !r.hasStatements || r.summary.count == 0 {
		return math.NaN()
	}
	return float64(r.connections) / float64(r.summary.count)
}

func total(values map[string]float64) float64 {
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	return sum
}

// shortDigest fits a statement's digest on one line of the report: without backticks (they would end
// the code span), and cut after 100 characters.
func shortDigest(digest string) string {
	text := []rune(strings.ReplaceAll(digest, "`", ""))
	if len(text) > 100 {
		return string(text[:100]) + "…"
	}
	return string(text)
}

// poolCount is how much counter name of the API's connection pool grew during the round.
func poolCount(name string) func(result) float64 {
	return func(r result) float64 {
		if !r.hasPool {
			return math.NaN()
		}
		return r.pool[name]
	}
}

// poolWaitMS is how long a wait for a connection took on average during the round; NaN without waits.
func poolWaitMS(r result) float64 {
	if !r.hasPool || r.pool[poolWaits] == 0 {
		return math.NaN()
	}
	return r.pool[poolWaitSeconds] / r.pool[poolWaits] * 1000
}

func rebuildsPerRequest(r result) float64 {
	if r.rebuilds == nil || r.summary.count == 0 {
		return math.NaN()
	}
	return total(r.rebuilds) / float64(r.summary.count)
}

// writeReport prints the results as Markdown: one table per kind of scenario (medians over the
// rounds), the timeline counters and the SQL of each scenario, then every round on its own.
func writeReport(w io.Writer, cfg config, env reportEnv, results []result) {
	groups := map[string][]result{}
	for _, r := range results {
		groups[r.scenario] = append(groups[r.scenario], r)
	}
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }

	p("## 参数")
	p("")
	p("- 页面：`GET /feed?limit=%d`（游客）", cfg.limit)
	p("- 固定速率：每秒 %d 个，每轮 %s（之前预热 %s，不计入）", cfg.rate, cfg.duration, cfg.warmup)
	p("- 缓存未命中：每轮顺序 %d 个，每个请求前删掉时间线", cfg.sequential)
	p("- 并发冷启动：每轮 %d 次，每次删掉时间线后同时放出 %d 个请求", cfg.bursts, cfg.burstSize)
	p("- 最大吞吐：闭环，%d 个并发，每轮 %s", cfg.concurrency, cfg.throughputDuration)
	p("- 每个场景 %d 轮，同一轮里各场景轮流执行；表里是各轮的中位数，括号里是最低和最高的一轮", cfg.rounds)
	p("- 压测程序：%s，看到 %d 个 CPU", env.goVersion, env.cpus)
	if env.hasData {
		p("- 数据：users %d 行，videos %d 行，video_likes %d 行", env.users, env.videos, env.likes)
	}
	p("- 延迟单位都是毫秒。客户端的分位数是样本排序后的精确值；服务端的是 API 的耗时直方图（这一轮前后两次抓取 /metrics 相减）按桶估算的")
	p("")

	p("## 固定速率：不开缓存和缓存命中")
	p("")
	p("| 场景 | 请求/轮 | 错误 | p50 | p90 | p99 | 最大 | 服务端 p50 | 服务端 p99 | 每请求查询 | 发送最多落后 |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, key := range []string{scenarioNoCache, scenarioHit} {
		rs := groups[key]
		if len(rs) == 0 {
			continue
		}
		p("| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |", scenarioNames[key],
			formatNumber(median(rs, count), 0), formatNumber(median(rs, errorsOf), 0),
			spread(rs, p50), formatMS(median(rs, p90)), spread(rs, p99), formatMS(median(rs, maxOf)),
			formatMS(median(rs, serverQuantile(0.5))), formatMS(median(rs, serverQuantile(0.99))),
			formatNumber(median(rs, queriesPerRequest), 2), formatMS(median(rs, lag)))
	}
	p("")

	if rs := groups[scenarioMiss]; len(rs) > 0 {
		p("## 缓存未命中：每个请求前删掉时间线，顺序发")
		p("")
		p("| 请求/轮 | 错误 | p50 | p90 | p99 | 最大 | 服务端 p50 | 服务端 p99 | 每请求查询 | 每请求重建 |")
		p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
		p("| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |",
			formatNumber(median(rs, count), 0), formatNumber(median(rs, errorsOf), 0),
			spread(rs, p50), formatMS(median(rs, p90)), spread(rs, p99), formatMS(median(rs, maxOf)),
			formatMS(median(rs, serverQuantile(0.5))), formatMS(median(rs, serverQuantile(0.99))),
			formatNumber(median(rs, queriesPerRequest), 2), formatNumber(median(rs, rebuildsPerRequest), 2))
		p("")
	}

	if rs := groups[scenarioBurst]; len(rs) > 0 {
		p("## 并发冷启动：删掉时间线后同时放出 %d 个请求", cfg.burstSize)
		p("")
		p("| 次数/轮 | 请求/轮 | 错误 | p50 | p99 | 最大 | 实际重建/轮 | 读到的结果/轮 |")
		p("| --- | --- | --- | --- | --- | --- | --- | --- |")
		reads := func(outcome string) func(result) float64 {
			return func(r result) float64 { return r.reads[outcome] }
		}
		p("| %d | %s | %s | %s | %s | %s | %s | rebuilt %s，hit %s |", cfg.bursts,
			formatNumber(median(rs, count), 0), formatNumber(median(rs, errorsOf), 0),
			spread(rs, p50), spread(rs, p99), formatMS(median(rs, maxOf)),
			formatNumber(median(rs, func(r result) float64 { return total(r.rebuilds) }), 0),
			formatNumber(median(rs, reads("rebuilt")), 0), formatNumber(median(rs, reads("hit")), 0))
		p("")
	}

	p("## 最大吞吐：闭环，%d 个并发", cfg.concurrency)
	p("")
	p("| 场景 | 吞吐（成功的请求/秒） | 错误 | p50 | p99 | 最大 | 每请求查询 |")
	p("| --- | --- | --- | --- | --- | --- | --- |")
	for _, key := range []string{scenarioThroughputNoCache, scenarioThroughputHit} {
		rs := groups[key]
		if len(rs) == 0 {
			continue
		}
		p("| %s | %s | %s | %s | %s | %s | %s |", scenarioNames[key],
			formatNumber(median(rs, successRate), 0), formatNumber(median(rs, errorsOf), 0),
			spread(rs, p50), spread(rs, p99), formatMS(median(rs, maxOf)), formatNumber(median(rs, queriesPerRequest), 2))
	}
	p("")

	p("## 失败的请求")
	p("")
	var failed []string
	for _, key := range scenarioOrder {
		requests, failures, kinds := 0, 0, map[string]int{}
		for _, r := range groups[key] {
			requests, failures = requests+r.summary.count, failures+r.summary.errors
			for kind, n := range r.summary.errorKinds {
				kinds[kind] += n
			}
		}
		if failures > 0 {
			failed = append(failed, fmt.Sprintf("| %s | %d | %d | %s%% | %s |", scenarioLabel(key), requests, failures,
				formatNumber(100*float64(failures)/float64(requests), 2), formatKinds(kinds)))
		}
	}
	if len(failed) == 0 {
		p("所有请求都成功了。")
	} else {
		p("压测程序看到的失败，按错误内容归类（HTTP 错误只留状态码，连接错误去掉 URL 和客户端端口），各轮相加。上面的延迟只算成功的请求。")
		p("")
		p("| 场景 | 请求 | 失败 | 占比 | 错误内容和次数 |")
		p("| --- | --- | --- | --- | --- |")
		for _, row := range failed {
			p("%s", row)
		}
	}
	p("")

	p("## 时间线读取结果")
	p("")
	p("每一轮里带 Redis 的 API 记下的 `gostream_feed_timeline_reads_total` 和 `gostream_feed_timeline_rebuilds_total` 的增量（场景前后两次抓取相减）。")
	p("")
	p("| 场景 | 轮 | hit | rebuilt | fallback | error | 重建成功 | 重建失败 |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, r := range results {
		if r.reads == nil || r.scenario == scenarioNoCache || r.scenario == scenarioThroughputNoCache {
			continue
		}
		p("| %s | %d | %s | %s | %s | %s | %s | %s |", scenarioLabel(r.scenario), r.round,
			formatNumber(r.reads["hit"], 0), formatNumber(r.reads["rebuilt"], 0), formatNumber(r.reads["fallback"], 0), formatNumber(r.reads["error"], 0),
			formatNumber(r.rebuilds["ok"], 0), formatNumber(r.rebuilds["error"], 0))
	}
	p("")

	if slices.ContainsFunc(results, func(r result) bool { return r.hasStatements }) {
		p("## 数据库：每个请求发给 MySQL 的语句")
		p("")
		p("API 的 MySQL 用户在每一轮里发出的语句（performance_schema 按用户和语句类型统计，健康检查的 ping 不算）和新建的连接，除以这一轮的请求数，取各轮中位数。" +
			"带参数的查询有两种发法：DSN 没开 interpolateParams 时，Go 驱动先准备再执行再关闭，一次查询是一个 Prepare、一个 Execute 和一个 Close（Close 不等回复）；" +
			"开了以后，驱动把参数转义后拼进 SQL，一次查询就是一条文本语句。" +
			"驱动每打开一个新连接会先发一条 SET NAMES（算在文本语句里，不算查询）。查询数 = Execute + 除 SET NAMES 以外的文本语句。")
		p("")
		p("| 场景 | 查询 | Prepare | Execute | Close | 文本语句 | 新建连接 | MySQL 里的时间（毫秒） |")
		p("| --- | --- | --- | --- | --- | --- | --- | --- |")
		for _, key := range scenarioOrder {
			rs := groups[key]
			if len(rs) == 0 || !rs[0].hasStatements {
				continue
			}
			p("| %s | %s | %s | %s | %s | %s | %s | %s |", scenarioLabel(key),
				formatNumber(median(rs, queriesPerRequest), 2),
				formatNumber(median(rs, perRequest(eventIs("statement/com/Prepare"), false)), 2),
				formatNumber(median(rs, perRequest(eventIs("statement/com/Execute"), false)), 2),
				formatNumber(median(rs, perRequest(eventIs("statement/com/Close stmt"), false)), 2),
				formatNumber(median(rs, perRequest(isText, false)), 2),
				formatNumber(median(rs, connectionsPerRequest), 2),
				formatMS(median(rs, perRequest(every, true))))
		}
		p("")
		p("文本语句是哪些（第 1 轮，按 MySQL 归一化后的语句，每请求的次数）：")
		p("")
		for _, r := range results {
			if r.round != 1 || !r.hasStatements {
				continue
			}
			var texts []string
			for _, s := range r.texts {
				texts = append(texts, fmt.Sprintf("`%s` %s", shortDigest(s.digest), formatNumber(float64(s.count)/float64(max(r.summary.count, 1)), 2)))
			}
			if len(texts) == 0 {
				texts = []string{"没有"}
			}
			p("- %s：%s", scenarioLabel(r.scenario), strings.Join(texts, "；"))
		}
		p("")
	}

	if slices.ContainsFunc(results, func(r result) bool { return r.hasPool }) {
		p("## API 的连接池")
		p("")
		p("API 自己的 database/sql 连接池在每一轮里的变化（/metrics 里 go_sql_* 前后相减），取各轮中位数。" +
			"“空闲已满关掉”是用完还回来时空闲连接已经留满、只好关掉的连接，关掉一个，下次就要再新建一个；" +
			"“等连接”是打开的连接已经到上限、请求排队等别人还回来的次数。")
		p("")
		p("| 场景 | 连接上限 | 空闲已满关掉/轮 | 空闲太久关掉/轮 | 用够时长关掉/轮 | 等连接/轮 | 平均每次等（毫秒） |")
		p("| --- | --- | --- | --- | --- | --- | --- |")
		for _, key := range scenarioOrder {
			rs := groups[key]
			if len(rs) == 0 || !rs[0].hasPool {
				continue
			}
			limit := "不限"
			if l := median(rs, func(r result) float64 { return r.poolMaxOpen }); l > 0 {
				limit = formatNumber(l, 0)
			}
			p("| %s | %s | %s | %s | %s | %s | %s |", scenarioLabel(key), limit,
				formatNumber(median(rs, poolCount(poolIdleClosed)), 0), formatNumber(median(rs, poolCount(poolIdleTimeClose)), 0),
				formatNumber(median(rs, poolCount(poolLifetimeClose)), 0), formatNumber(median(rs, poolCount(poolWaits)), 0),
				formatMS(median(rs, poolWaitMS)))
		}
		p("")
	}

	p("## 每一轮")
	p("")
	p("| 场景 | 轮 | 请求数 | 错误 | 成功的请求/秒 | p50 | p90 | p99 | 最大 | 服务端计数 |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, r := range results {
		p("| %s | %d | %d | %d | %s | %s | %s | %s | %s | %s |", scenarioLabel(r.scenario), r.round,
			r.summary.count, r.summary.errors, formatNumber(successRate(r), 0),
			ms(r.summary.p50), ms(r.summary.p90), ms(r.summary.p99), ms(r.summary.max), formatNumber(serverCount(r), 0))
	}
}

// scenarioLabel names a scenario in a table that mixes all of them.
func scenarioLabel(key string) string {
	switch key {
	case scenarioThroughputNoCache, scenarioThroughputHit:
		return "最大吞吐：" + scenarioNames[key]
	}
	return scenarioNames[key]
}
