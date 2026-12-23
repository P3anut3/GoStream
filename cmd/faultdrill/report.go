package main

import (
	"fmt"
	"io"
	"slices"
	"time"
)

// writeReport writes the Markdown report: what setup made, a table of the drills, and a section per
// drill. scripts/fault-drill.sh writes the title and the environment above it.
func writeReport(w io.Writer, info setupInfo, results []drillResult) {
	fmt.Fprintln(w, "## 准备")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "- 通过 API 注册 %d 个用户（1 个作者、%d 个粉丝、1 个关注流的读者）并各登录一次；用 root 直接给作者写入 %d 个视频，再请求一次首页，让 API 建好 Redis 里的时间线。\n",
		info.users, info.users-2, info.videos)
	fmt.Fprintf(w, "- 读者关注了作者和另外 %d 个人（也用 root 写入，每人 2 个更早的视频），所以在 Redis 里有自己的关注流收件箱。Redis、RabbitMQ 和 worker 的演练里，作者每 2 秒通过 API 发布一个视频，读者每秒打开 5 次关注流的第一页。\n",
		followedAuthors-1)
	fmt.Fprintf(w, "- 停止、卡住和杀掉服务的演练都有背景请求：游客首页每秒 10 个，登录用户首页每秒 2 个，视频详情每秒 5 个（轮流读这 %d 个视频），/me 每秒 1 个。每个请求单独发出、单独计时，前一个慢不会推迟后一个；客户端等 5 秒。\n",
		info.videos)
	fmt.Fprintf(w, "- API 实例的演练（被杀、卡住、发布）放在最后，这时网关后面有两个实例。背景请求再加上每秒 40 个游客首页、40 个视频详情，粉丝每秒点赞 2 次、每秒发表 2 条评论，%d 个用户各开着 %d 条推送连接，断了就像页面那样重连。每个请求用一条新连接：Go 的客户端在旧连接断掉时会自己重发 GET，那样就看不出网关漏掉的请求；客户端等 %s。\n",
		info.users, streamsPerAccount, formatSeconds(instanceTimeout))
	fmt.Fprintf(w, "- 时长：故障前 %s，Redis 停止或卡住 %s，恢复后再看 %s；RabbitMQ 停止 %s、卡住 %s；worker 停 %s；MySQL 卡住 %s；锁表 %s；对象存储停止 %s；API 实例停止或卡住 %s，发布时每个新实例看 %s。\n",
		formatSeconds(info.d.before), formatSeconds(info.d.redisDown), formatSeconds(info.d.after),
		formatSeconds(info.d.rabbitDown), formatSeconds(info.d.rabbitHang), formatSeconds(info.d.workerDown),
		formatSeconds(info.d.mysqlDown), formatSeconds(info.d.lockHold), formatSeconds(info.d.storageDown), formatSeconds(info.d.instanceDown), formatSeconds(info.d.observe))
	if info.skewErr != nil {
		fmt.Fprintf(w, "- 没估出 Docker 和本机的时钟差（%v），日志的时间按 Docker 的时钟算。\n", info.skewErr)
	} else {
		fmt.Fprintf(w, "- Docker 的时钟比本机快 %s（用一个请求的访问日志估的），日志的时间已按本机换算。\n", formatLatency(info.skew))
	}
	fmt.Fprintln(w, "- 请求按开始的时间分到各阶段。“结果”里的数字是 HTTP 状态码；“超时”是客户端等满了还没收到完整的响应。")
	fmt.Fprintln(w)

	fmt.Fprintln(w, "## 结果一览")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| 演练 | 检查 | 结论 |")
	fmt.Fprintln(w, "|---|---|---|")
	for i, r := range results {
		passed := 0
		for _, c := range r.checks {
			if c.ok {
				passed++
			}
		}
		verdict := "通过"
		switch {
		case r.err != nil:
			verdict = "没做完"
		case r.failed():
			verdict = "有检查没通过"
		}
		fmt.Fprintf(w, "| %d. %s | %d/%d 通过 | %s |\n", i+1, r.title, passed, len(r.checks), verdict)
	}
	for i, r := range results {
		fmt.Fprintln(w)
		writeDrill(w, i+1, r)
	}
}

func writeDrill(w io.Writer, n int, r drillResult) {
	fmt.Fprintf(w, "## 演练 %d：%s\n\n", n, r.title)
	fmt.Fprintln(w, r.intro)
	if len(r.events) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "**过程**（时间相对故障开始）")
		fmt.Fprintln(w)
		events := slices.Clone(r.events)
		slices.SortStableFunc(events, func(a, b event) int { return a.at.Compare(b.at) })
		for _, e := range events {
			fmt.Fprintf(w, "- %s %s\n", offset(e.at, r.origin), e.text)
		}
	}
	if len(r.samples) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "**请求**")
		fmt.Fprintln(w)
		for _, line := range requestTable(r.samples, r.phases, r.origin) {
			fmt.Fprintln(w, line)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "**检查**")
	fmt.Fprintln(w)
	if r.err != nil {
		fmt.Fprintf(w, "- ❌ 演练没有做完：%v\n", r.err)
	}
	for _, c := range r.checks {
		mark := "✅"
		if !c.ok {
			mark = "❌"
		}
		fmt.Fprintf(w, "- %s %s：%s\n", mark, c.what, c.seen)
	}
	if len(r.checks) == 0 && r.err == nil {
		fmt.Fprintln(w, "- 没有检查")
	}
	if len(r.notes) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "**观察**")
		fmt.Fprintln(w)
		for _, note := range r.notes {
			fmt.Fprintf(w, "- %s\n", note)
		}
	}
	if len(r.logs) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "**日志**")
		fmt.Fprintln(w)
		for _, line := range r.logs {
			if len(line) > 0 && line[0] == ' ' {
				fmt.Fprintln(w, line)
			} else {
				fmt.Fprintf(w, "- %s\n", line)
			}
		}
	}
}

// requestTable writes a Markdown table of the requests by kind and phase: how many, how they ended
// and how long they took.
func requestTable(samples []sample, phases []phase, origin time.Time) []string {
	cells := summarize(samples, phases)
	lines := []string{
		"| 请求 | 阶段 | 次数 | 结果 | 中位数 | p99 | 最长 |",
		"|---|---|--:|---|--:|--:|--:|",
	}
	kinds := slices.Clone(kindOrder)
	var others []string
	for kind := range cells {
		if !slices.Contains(kinds, kind) {
			others = append(others, kind)
		}
	}
	slices.Sort(others)
	for _, kind := range append(kinds, others...) {
		for i, c := range cells[kind] {
			if c == nil {
				continue
			}
			name := phases[i].name
			if !origin.IsZero() {
				name += fmt.Sprintf("（%s 起）", offset(phases[i].start, origin))
			}
			lines = append(lines, fmt.Sprintf("| %s | %s | %d | %s | %s | %s | %s |", kind, name, c.count(),
				formatOutcomes(c.outcomes), formatLatency(percentile(c.latencies, 0.5)),
				formatLatency(percentile(c.latencies, 0.99)), formatLatency(percentile(c.latencies, 1))))
		}
	}
	return lines
}
