package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"
)

// drainPoint is one look at the outbox and the notifications while the worker catches up: how many
// events still wait to be sent, and how many notifications the hot video's author has.
type drainPoint struct {
	at               time.Duration // since watching began
	pending, written int
}

// runDrain watches the worker work off the outbox that the replay left: scripts/hot-benchmark.sh starts
// it, then RabbitMQ and the worker, and it looks once a second until every event is sent and has its
// notification (or until the time-out), then prints how long that took.
func runDrain(args []string) error {
	flags := flag.NewFlagSet("drain", flag.ContinueOnError)
	schema := flags.String("database", "gostream", "the API's database")
	timeout := flags.Duration("timeout", 20*time.Minute, "give up after this long")
	interval := flags.Duration("interval", time.Second, "how often to look")
	width := flags.Duration("bucket", 10*time.Second, "the report has a row per this much time")
	statsFile := flags.String("stats-file", "", "docker stats readings from scripts/hot-benchmark.sh (empty: no CPU numbers)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !schemaName.MatchString(*schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	if *timeout <= 0 || *interval <= 0 || *width <= 0 {
		return errors.New("-timeout, -interval and -bucket must be positive")
	}
	db, err := openMySQL("")
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	in := func(query string) string { return strings.ReplaceAll(query, "{db}", "`"+*schema+"`") }
	var author uint64
	if err := db.QueryRowContext(ctx, in("SELECT id FROM {db}.users WHERE username = 'hot_author'")).Scan(&author); err != nil {
		return fmt.Errorf("find the hot video's author: %w", err)
	}
	total, err := countRows(ctx, db, in("SELECT COUNT(*) FROM {db}.outbox_events"))
	if err != nil {
		return err
	}
	syncsBefore, err := readFileSyncs(ctx, db)
	if err != nil {
		return err
	}
	start := time.Now()
	points, err := watchDrain(ctx, func(ctx context.Context) (int, int, error) {
		var pending, written int
		err := db.QueryRowContext(ctx, in(`SELECT (SELECT COUNT(*) FROM {db}.outbox_events WHERE published_at IS NULL),
			(SELECT COUNT(*) FROM {db}.notifications WHERE recipient_id = ?)`), author).Scan(&pending, &written)
		return pending, written, err
	}, total, *interval, *timeout)
	if err != nil {
		return err
	}
	syncsAfter, err := readFileSyncs(ctx, db)
	if err != nil {
		return err
	}
	cpu, err := loadCPU(*statsFile)
	if err != nil {
		return err
	}
	writeDrainReport(os.Stdout, total, start, points, syncsSince(syncsAfter, syncsBefore), cpu, *interval, *width, *timeout)
	return nil
}

// watchDrain looks every interval until nothing is pending and every event has its notification, or
// until timeout has passed.
func watchDrain(ctx context.Context, look func(context.Context) (int, int, error), total int, interval, timeout time.Duration) ([]drainPoint, error) {
	start := time.Now()
	var points []drainPoint
	for {
		pending, written, err := look(ctx)
		if err != nil {
			return points, err
		}
		points = append(points, drainPoint{at: time.Since(start), pending: pending, written: written})
		if (pending == 0 && written >= total) || time.Since(start) >= timeout {
			return points, nil
		}
		time.Sleep(interval)
	}
}

// drainTimes finds when the worker began, the last look before anything moved; when nothing was
// pending any more; and when every event had its notification. -1 stands for what did not happen.
func drainTimes(points []drainPoint, total int) (began, published, written time.Duration) {
	began, published, written = -1, -1, -1
	for _, point := range points {
		if point.pending == total && point.written == 0 {
			began = point.at
			continue
		}
		if began < 0 {
			began = 0 // it moved before the first look
		}
		if published < 0 && point.pending == 0 {
			published = point.at
		}
		if written < 0 && point.written >= total {
			written = point.at
		}
	}
	return began, published, written
}

// pointAt is the last look at or before at (the first one if there is none).
func pointAt(points []drainPoint, at time.Duration) drainPoint {
	found := points[0]
	for _, point := range points {
		if point.at > at {
			break
		}
		found = point
	}
	return found
}

// formatSpan prints a length of time in seconds, or in minutes from two minutes on.
func formatSpan(d time.Duration) string {
	if d < 2*time.Minute {
		return formatNumber(d.Seconds(), 0) + " 秒"
	}
	return formatNumber(d.Minutes(), 1) + " 分钟"
}

func writeDrainReport(w io.Writer, total int, start time.Time, points []drainPoint, syncs map[string]fileSync, cpu []cpuSample, interval, width, timeout time.Duration) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	p("## 四、通知积压：一个 worker 追上 %d 条通知要多久", total)
	p("")
	if total == 0 || len(points) == 0 {
		p("发件箱里没有事件（没跑回放，或者回放一个赞也没成功），这一段没有可测的。")
		p("")
		return
	}
	p("回放结束后，发件箱里有 %d 个待发送的点赞事件（回放里成功的赞，每个一条），都是给热点视频作者的。这时才启动 RabbitMQ 和 worker。worker 只有 1 个：投递员每批最多领 500 条，消费者每批最多写 200 条。每 %s 看一次发件箱和通知表。", total, interval)
	p("")
	began, published, written := drainTimes(points, total)
	if began < 0 {
		p("- %s 之内 worker 一条也没处理（发件箱没动，通知一条也没有）", timeout)
		p("")
		return
	}
	since := func(d time.Duration) string { return formatNumber((d - began).Seconds(), 1) }
	rate := func(d time.Duration) string { return formatNumber(float64(total)/(d-began).Seconds(), 0) }
	p("- 从开始看算起第 %s 秒，worker 开始有进展（之前在等 RabbitMQ 和 worker 启动）。下面的用时都从这里算，误差在 %s 以内", formatNumber(began.Seconds(), 1), interval)
	if published >= 0 {
		p("- 全部发到 RabbitMQ（发件箱里没有待发送的了）：%s 秒，平均每秒 %s 条", since(published), rate(published))
	} else {
		last := points[len(points)-1]
		p("- %s 到了，发件箱里还有 %d 条没发出去", timeout, last.pending)
	}
	if written >= 0 {
		p("- 全部写成通知：%s 秒，平均每秒 %s 条", since(written), rate(written))
	} else {
		last := points[len(points)-1]
		p("- %s 到了，只写了 %d 条通知", timeout, last.written)
		if spent := last.at - began; last.written > 0 && spent > 0 {
			perSecond := float64(last.written) / spent.Seconds()
			rest := time.Duration(float64(total-last.written) / perSecond * float64(time.Second))
			p("- 按这段的平均速度（每秒 %s 条），全部写完大约要 %s（推算，没有等到）", formatNumber(perSecond, 0), formatSpan(spent+rest))
		}
	}
	if syncs != nil {
		p("- 这段时间 MySQL 的落盘：redo 日志 %d 次、每次平均 %s 毫秒；binlog %d 次、每次平均 %s 毫秒",
			syncs[redoLogFile].count, formatMS(syncs[redoLogFile].mean()), syncs[binaryLogFile].count, formatMS(syncs[binaryLogFile].mean()))
	}
	p("")
	end := points[len(points)-1].at
	p("| 时间（秒） | 还没发的 | 已写的通知 | 这段发出 | 这段写入 | worker 用了几个 CPU | MySQL 用了几个 CPU | RabbitMQ 用了几个 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- |")
	for from := began; from < end; from += width {
		to := min(from+width, end)
		a, b := pointAt(points, from), pointAt(points, to)
		stats := cpuBetween(cpu, start.Add(from), start.Add(to))
		p("| %s～%s | %d | %d | %d | %d | %s | %s | %s |", since(from), since(to), b.pending, b.written,
			a.pending-b.pending, b.written-a.written,
			formatNumber(cores(stats, "worker"), 2), formatNumber(cores(stats, "mysql"), 2), formatNumber(cores(stats, "rabbitmq"), 2))
	}
	p("")
	if math.IsNaN(cores(cpuBetween(cpu, start, start.Add(end)), "worker")) {
		p("（没有 worker 的 CPU 读数。）")
		p("")
	}
}
