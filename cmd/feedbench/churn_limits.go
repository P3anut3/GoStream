package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
)

// "feedbench churn-limits" finds how far the latest feed goes while videos are being published, so
// that two ways of keeping the Redis timeline can be compared by their limits (scripts/churn-benchmark.sh
// runs it once per API image). It runs two kinds of ladder, each step by step until a step is more than
// the API can take:
//   - read ladders: at a fixed publish rate, the guest reads of the first page go up;
//   - publish ladders: at a fixed read rate, the publishes go up.
// The report gives, for every ladder, the highest step that still met each latency objective of the
// reads, and the first step that was too much, with why.

// Which side of the load a ladder raises.
const (
	raisingReads     = "reads"
	raisingPublishes = "publishes"
)

// limitsConfig is one run of "churn-limits".
type limitsConfig struct {
	churnConfig
	statsFile                    string // docker stats readings ("" for none)
	readLadders, readSteps       []int  // a read ladder for every publish rate; its reads per second, step by step
	publishLadders, publishSteps []int  // a publish ladder for every read rate; its publishes per second, step by step
	stopP99                      time.Duration
	stopErrors, minShare         float64
	slos                         []time.Duration
}

// limitLadder is one ladder: what stays fixed, and its steps up to the first that was too much.
type limitLadder struct {
	raising string // raisingReads or raisingPublishes
	fixed   int    // the publish rate of a read ladder, the read rate of a publish ladder
	steps   []churnStep
}

// raised is what the ladder raised in a step: its reads or its publishes per second.
func (l limitLadder) raised(s churnStep) int {
	if l.raising == raisingReads {
		return s.readRate
	}
	return s.publishRate
}

func runChurnLimits(args []string) error {
	cfg := &limitsConfig{}
	flags := flag.NewFlagSet("churn-limits", flag.ContinueOnError)
	var redisAddr, readLadders, readSteps, publishLadders, publishSteps, slos string
	cfg.flags(flags, &redisAddr)
	flags.StringVar(&cfg.statsFile, "stats-file", "", "docker stats readings from the script (empty: no CPU numbers)")
	flags.IntVar(&cfg.publishers, "publishers", 0, "signed-in users who publish, in turn (0: as many as the busiest step needs; the API lets each write 60 times a minute)")
	flags.StringVar(&readLadders, "read-ladders", "0,50,200,800", "publishes per second of the read ladders, one ladder each (empty: none)")
	flags.StringVar(&readSteps, "read-steps", "2000,4000,6000,8000,10000,12000,14000,16000", "guest reads of the first page per second, step by step, in every read ladder")
	flags.StringVar(&publishLadders, "publish-ladders", "2000", "reads per second of the publish ladders, one ladder each (empty: none)")
	flags.StringVar(&publishSteps, "publish-steps", "50,100,200,400,800,1200,1600,2000,2400", "publishes per second, step by step, in every publish ladder")
	flags.DurationVar(&cfg.pause, "pause", 3*time.Second, "rest after every step, so that what is left over drains")
	flags.DurationVar(&cfg.stopP99, "stop-p99", time.Second, "a step whose reads or publishes have a slower p99 is more than the API can take")
	flags.Float64Var(&cfg.stopErrors, "stop-errors", 0.01, "so is a step where more than this share of the reads or of the publishes failed")
	flags.Float64Var(&cfg.minShare, "min-share", 0.95, "or one where fewer than this share of the reads or of the publishes due succeeded per second")
	flags.StringVar(&slos, "slos", "20ms,100ms", "latency objectives of the reads: the highest step whose p99 stays within each")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(redisAddr, readLadders, readSteps, publishLadders, publishSteps, slos); err != nil {
		return err
	}
	closeAll, err := cfg.open(redisAddr)
	if err != nil {
		return err
	}
	defer closeAll()
	ctx := context.Background()
	client := benchClient()
	pub, err := cfg.preparePublishers(ctx, time.Now())
	if err != nil {
		return err
	}
	run := cfg.stepRunner(ctx, client, pub)
	ladders, err := cfg.runLadders(func(readRate, publishRate int) (churnStep, error) {
		step, err := run(readRate, publishRate)
		if err != nil {
			return step, err
		}
		fmt.Fprintf(os.Stderr, "%s-%s %6d reads/s: %7.0f/s ok, %d errors, p99 %s ms; %5d publishes/s: %6.0f/s ok, %d errors, p99 %s ms; newest %s %s\n",
			step.start.Format(time.TimeOnly), step.end.Format(time.TimeOnly), readRate, achieved(step.reads, step.elapsed), step.reads.errors, ms(step.reads.p99),
			publishRate, achieved(step.publishes, step.elapsed), step.publishes.errors, ms(step.publishes.p99), newestCell(step), step.overload)
		time.Sleep(cfg.pause)
		return step, nil
	}, func() {
		// A step that was too much leaves thousands of connections open, each with a goroutine in the
		// API: close them, so that the next ladder starts like the first.
		client.CloseIdleConnections()
		time.Sleep(cfg.pause)
	})
	if err != nil {
		return err
	}
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	for _, ladder := range ladders {
		for i := range ladder.steps {
			ladder.steps[i].cpu = cpuBetween(cpu, ladder.steps[i].start, ladder.steps[i].end)
		}
	}
	videos, err := countRows(ctx, cfg.data, "SELECT COUNT(*) FROM videos")
	if err != nil {
		return err
	}
	writeLimitsReport(os.Stdout, cfg, ladders, limitsEnv{goVersion: runtime.Version(), cpus: runtime.NumCPU(), videosAfter: videos}, len(cpu) > 0)
	return nil
}

// parseLadder reads a list of ladders: "" is none; else counts that go up, from at least least.
func parseLadder(name, list string, least int) ([]int, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	values, err := parseCounts(list)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if values[0] < least || !slices.IsSorted(values) || len(slices.Compact(slices.Clone(values))) != len(values) {
		return nil, fmt.Errorf("%s must go up from at least %d", name, least)
	}
	return values, nil
}

// check validates the flags and, with -publishers 0, works out how many publishers the busiest step
// needs.
func (cfg *limitsConfig) check(redisAddr, readLadders, readSteps, publishLadders, publishSteps, slos string) error {
	if err := cfg.checkShared(redisAddr); err != nil {
		return err
	}
	if cfg.publishers < 0 {
		return errors.New("-publishers must be at least 0")
	}
	if cfg.stopP99 <= 0 || cfg.stopErrors < 0 || cfg.stopErrors >= 1 || cfg.minShare <= 0 || cfg.minShare > 1 {
		return errors.New("-stop-p99 must be positive, -stop-errors in [0, 1), -min-share in (0, 1]")
	}
	var err error
	if cfg.readLadders, err = parseLadder("-read-ladders", readLadders, 0); err != nil {
		return err
	}
	if cfg.publishLadders, err = parseLadder("-publish-ladders", publishLadders, 1); err != nil {
		return err
	}
	if len(cfg.readLadders) == 0 && len(cfg.publishLadders) == 0 {
		return errors.New("no ladders: give -read-ladders, -publish-ladders or both")
	}
	busiest := 0
	if len(cfg.readLadders) > 0 {
		if cfg.readSteps, err = parseSteps("-read-steps", readSteps); err != nil {
			return err
		}
		busiest = cfg.readLadders[len(cfg.readLadders)-1]
	}
	if len(cfg.publishLadders) > 0 {
		if cfg.publishSteps, err = parseSteps("-publish-steps", publishSteps); err != nil {
			return err
		}
		busiest = max(busiest, cfg.publishSteps[len(cfg.publishSteps)-1])
	}
	if cfg.publishers == 0 {
		cfg.publishers = max(1, (busiest*60+29)/30)
	}
	if err := publishersFor(busiest, cfg.publishers); err != nil {
		return err
	}
	cfg.slos = nil
	for _, field := range strings.Split(slos, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(field))
		if err != nil || d <= 0 {
			return fmt.Errorf("-slos: %q is not a positive duration", field)
		}
		cfg.slos = append(cfg.slos, d)
	}
	slices.Sort(cfg.slos)
	return nil
}

// runLadders runs the read ladders, then the publish ladders, each step by step through run until a
// step is more than the API can take; rest runs after every ladder. The read ladders go first: the
// publish ladders add the most videos.
func (cfg *limitsConfig) runLadders(run func(readRate, publishRate int) (churnStep, error), rest func()) ([]limitLadder, error) {
	var ladders []limitLadder
	climb := func(raising string, fixed int, steps []int) error {
		ladder := limitLadder{raising: raising, fixed: fixed}
		for _, value := range steps {
			readRate, publishRate := value, fixed
			if raising == raisingPublishes {
				readRate, publishRate = fixed, value
			}
			s, err := run(readRate, publishRate)
			if err != nil {
				return fmt.Errorf("%d reads and %d publishes a second: %w", readRate, publishRate, err)
			}
			ladder.steps = append(ladder.steps, s)
			if s.overload != "" {
				break
			}
		}
		ladders = append(ladders, ladder)
		rest()
		return nil
	}
	for _, publishRate := range cfg.readLadders {
		if err := climb(raisingReads, publishRate, cfg.readSteps); err != nil {
			return nil, err
		}
	}
	for _, readRate := range cfg.publishLadders {
		if err := climb(raisingPublishes, readRate, cfg.publishSteps); err != nil {
			return nil, err
		}
	}
	return ladders, nil
}

// overloaded says why a step was more than the API could take, or "" if it was not: reads or publishes
// with a p99 slower than stopP99, more than stopErrors of them failing, or fewer than minShare of those
// due per second succeeding per second. A step without publishes is judged by its reads alone.
func (cfg *limitsConfig) overloaded(s churnStep) string {
	var why []string
	judge := func(what string, sum summary, target int) {
		if target == 0 {
			return
		}
		if sum.p99 > cfg.stopP99 {
			why = append(why, fmt.Sprintf("%s p99 %s 毫秒，超过 %s", what, ms(sum.p99), cfg.stopP99))
		}
		if sum.count > 0 && float64(sum.errors)/float64(sum.count) > cfg.stopErrors {
			why = append(why, fmt.Sprintf("%s失败 %d 个，超过 %s%%", what, sum.errors, formatNumber(cfg.stopErrors*100, 1)))
		}
		if rate := achieved(sum, s.elapsed); rate < cfg.minShare*float64(target) {
			why = append(why, fmt.Sprintf("%s每秒只成功 %s 个，不到目标的 %s%%", what, formatNumber(rate, 0), formatNumber(cfg.minShare*100, 0)))
		}
	}
	judge("首页", s.reads, s.readRate)
	judge("发布", s.publishes, s.publishRate)
	return strings.Join(why, "；")
}

// meets says whether a step met a latency objective of the reads: no read and no publish failed, at
// least minShare of both came back per second, and the reads' p99 is within slo.
func (cfg *limitsConfig) meets(s churnStep, slo time.Duration) bool {
	held := func(sum summary, target int) bool {
		return target == 0 || (sum.errors == 0 && achieved(sum, s.elapsed) >= cfg.minShare*float64(target))
	}
	return held(s.reads, s.readRate) && s.reads.p99 <= slo && held(s.publishes, s.publishRate)
}

// limitAt is the highest raised value of the steps that met slo, counting from the lowest and stopping
// at the first that did not; 0 if the lowest step already missed it.
func (cfg *limitsConfig) limitAt(ladder limitLadder, slo time.Duration) int {
	best := 0
	for _, s := range ladder.steps {
		if !cfg.meets(s, slo) {
			break
		}
		best = ladder.raised(s)
	}
	return best
}

// limitCell prints limitAt for the report: "不到 N" when even the lowest step missed, "至少 N" when every
// step met it and none was too much (the ladder ran out first).
func (cfg *limitsConfig) limitCell(ladder limitLadder, slo time.Duration) string {
	if len(ladder.steps) == 0 {
		return "—"
	}
	best, first, last := cfg.limitAt(ladder, slo), ladder.steps[0], ladder.steps[len(ladder.steps)-1]
	switch {
	case best == 0:
		return fmt.Sprintf("不到 %d", ladder.raised(first))
	case best == ladder.raised(last) && last.overload == "":
		return fmt.Sprintf("至少 %d（最高一级也满足）", best)
	}
	return fmt.Sprint(best)
}

// limitsEnv is what the report says about where the benchmark ran.
type limitsEnv struct {
	goVersion   string
	cpus        int
	videosAfter int
}

// ladderTitle names a ladder, as a heading.
func (cfg *limitsConfig) ladderTitle(l limitLadder) string {
	if l.raising == raisingReads {
		return fmt.Sprintf("每秒发布 %d 个，首页读逐级加压", l.fixed)
	}
	return fmt.Sprintf("首页每秒读 %d 次，发布逐级加压", l.fixed)
}

// raisedUnit names one step of a ladder in the notes, such as "首页每秒 4000 次".
func raisedUnit(l limitLadder, value int) string {
	if l.raising == raisingReads {
		return fmt.Sprintf("首页每秒 %d 次", value)
	}
	return fmt.Sprintf("每秒发布 %d 个", value)
}

// verdict says how a step went: too much (and why), or which latency objectives it met.
func (cfg *limitsConfig) verdict(s churnStep) string {
	if s.overload != "" {
		return "撑不住：" + s.overload
	}
	var met []string
	for _, slo := range cfg.slos {
		if cfg.meets(s, slo) {
			met = append(met, sloLabel(slo))
		}
	}
	if len(met) == 0 {
		return "撑住了，但不满足延迟目标"
	}
	return "满足 " + strings.Join(met, "、")
}

// summaryTable prints, for every ladder that raises raising, its limits and its first step that was too
// much.
func (cfg *limitsConfig) summaryTable(p func(string, ...any), ladders []limitLadder, raising, fixedLabel string) {
	header := "| " + fixedLabel + " |"
	for _, slo := range cfg.slos {
		header += " " + sloLabel(slo) + " |"
	}
	p("%s 第一个撑不住的一级 |", header)
	p("|%s", strings.Repeat(" --- |", len(cfg.slos)+2))
	for _, ladder := range ladders {
		if ladder.raising != raising || len(ladder.steps) == 0 {
			continue
		}
		row := fmt.Sprintf("| %d |", ladder.fixed)
		for _, slo := range cfg.slos {
			row += " " + cfg.limitCell(ladder, slo) + " |"
		}
		last := ladder.steps[len(ladder.steps)-1]
		if last.overload != "" {
			row += fmt.Sprintf(" %s：%s |", raisedUnit(ladder, ladder.raised(last)), last.overload)
		} else {
			row += fmt.Sprintf(" 没有（%s也撑住了） |", raisedUnit(ladder, ladder.raised(last)))
		}
		p("%s", row)
	}
	p("")
}

func writeLimitsReport(w io.Writer, cfg *limitsConfig, ladders []limitLadder, env limitsEnv, hasCPU bool) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	slos := make([]string, len(cfg.slos))
	for i, slo := range cfg.slos {
		slos[i] = sloLabel(slo)
	}
	p("## 参数")
	p("")
	p("- 发布：%d 个登录用户轮流发，走真实的发布接口（`POST /videos`）；每一级开始前，先在 MySQL 里加好这一级要用的上传记录（发布接口查的是这条记录，不是文件）。测完 videos 表一共 %d 行", cfg.publishers, env.videosAfter)
	p("- 首页：游客读第一页（`GET /feed?limit=%d`）", cfg.limit)
	p("- 两种梯子：首页读逐级加压（发布速度固定），发布逐级加压（首页读的速度固定）；先跑完所有首页读的梯子，再跑发布的梯子")
	p("- 逐级加压：开环，每级 %s，之前用同样的速率预热 %s（不计入）；首页读和发布是两个各自到点就发的开环，各自最多同时 %d 个请求在路上；每级之后歇 %s", cfg.step, cfg.warmup, cfg.maxInFlight, cfg.pause)
	p("- 撑不住：首页或发布的 p99 超过 %s，或者失败超过 %s%%，或者每秒成功的不到目标的 %s%%；遇到这一级，这条梯子就停止加压",
		cfg.stopP99, formatNumber(cfg.stopErrors*100, 1), formatNumber(cfg.minShare*100, 0))
	p("- 延迟目标（只看首页）：%s。“满足”要同时做到：首页和发布都没有失败、每秒成功的都不少于目标的 %s%%、首页的 p99 不超过目标。极限是从最低一级往上数、第一次不满足之前的最高一级",
		strings.Join(slos, "、"), formatNumber(cfg.minShare*100, 0))
	if cfg.checkVideos > 0 {
		p("- 每一级测完：游客从第一页往下翻，取最新的 %d 个视频，和 MySQL 里按发布时间、ID 倒序的前 %d 个逐个比对。这一列不算进“满足”，单独看", cfg.checkVideos, cfg.checkVideos)
	}
	p("- 压测程序：%s，看到 %d 个 CPU，和被测的服务在同一台机器上，会抢 CPU。“压测程序落后”是首页请求比计划晚发出的 p99；没碰到在路上的上限、却落后超过 %s 时，说明压测程序自己跟不上，那一级的数字要打折扣",
		env.goVersion, env.cpus, generatorLagLimit)
	p("- 延迟的单位都是毫秒，从请求该发出的时刻算起；失败的请求只计数，不算进延迟。每一级只跑一次")
	if hasCPU {
		p("- CPU 是 docker stats 大约每 2 秒一次的读数在这一级里的平均值，单位是“个 CPU”")
	} else {
		p("- 没有 CPU 读数（没给 -stats-file，或者文件里没有这段时间的）")
	}
	p("- 等 MySQL 连接：API 的连接池（最多 50 个连接）都在用、请求只能排队的次数和平均等多久，来自 `go_sql_wait_count_total`、`go_sql_wait_duration_seconds_total` 在测量前后相减")
	p("")
	if len(cfg.readLadders) > 0 {
		p("## 一、首页读的极限：每秒发布不同数量的视频时，首页每秒最多读多少次")
		p("")
		cfg.summaryTable(p, ladders, raisingReads, "每秒发布")
	}
	if len(cfg.publishLadders) > 0 {
		p("## 二、发布的极限：首页每秒读固定次数时，每秒最多发布多少个")
		p("")
		cfg.summaryTable(p, ladders, raisingPublishes, "首页每秒读")
	}
	p("## 三、逐级结果")
	p("")
	for _, ladder := range ladders {
		first := "首页每秒"
		if ladder.raising == raisingPublishes {
			first = "每秒发布"
		}
		p("### %s", cfg.ladderTitle(ladder))
		p("")
		p("| %s | 首页每秒成功 | p50 | p90 | p99 | 失败 | 压测程序落后（p99） | 时间线直接答出 | 等重建 | 回 MySQL | 出错 | 重建次数 | 测完前 %d 个和 MySQL | 结果 |", first, cfg.checkVideos)
		p("|%s", strings.Repeat(" --- |", 14))
		for _, s := range ladder.steps {
			p("| %d | %s | %s | %s | %s | %d | %s | %s | %s | %s |", ladder.raised(s), formatNumber(achieved(s.reads, s.elapsed), 0),
				ms(s.reads.p50), ms(s.reads.p90), ms(s.reads.p99), s.reads.errors, ms(s.readLagP99), timelineCells(s), newestCell(s), cfg.verdict(s))
		}
		p("")
		p("| %s | 发布每秒成功 | 发布 p50 | 发布 p99 | 发布失败 | 等 MySQL 连接（次） | 平均等多久（毫秒） | API 用了几个 CPU | MySQL 用了几个 CPU | Redis 用了几个 CPU |", first)
		p("|%s", strings.Repeat(" --- |", 10))
		for _, s := range ladder.steps {
			publishRate, publishP50, publishP99 := "-", "-", "-"
			if s.publishRate > 0 {
				publishRate = formatNumber(achieved(s.publishes, s.elapsed), 0)
			}
			if s.publishes.count > s.publishes.errors {
				publishP50, publishP99 = ms(s.publishes.p50), ms(s.publishes.p99)
			}
			p("| %d | %s | %s | %s | %d / %d | %s | %s | %s | %s | %s |", ladder.raised(s), publishRate, publishP50, publishP99,
				s.publishes.errors, s.publishes.count, formatNumber(s.poolWaits, 0), formatMS(per(s.poolWaitSeconds*1000, s.poolWaits)),
				formatNumber(cores(s.cpu, "api"), 2), formatNumber(cores(s.cpu, "mysql"), 2), formatNumber(cores(s.cpu, "redis"), 2))
		}
		p("")
		noted := false
		for _, s := range ladder.steps {
			noted = failureNotes(w, raisedUnit(ladder, ladder.raised(s))+"那一级", s, cfg.maxInFlight) || noted
		}
		if noted {
			p("")
		}
	}
	timelineNotes(w, &cfg.churnConfig)
	p("")
}

// stepRunner runs one step of a ladder on the API and judges it.
func (cfg *limitsConfig) stepRunner(ctx context.Context, client *http.Client, pub *publishing) func(readRate, publishRate int) (churnStep, error) {
	return func(readRate, publishRate int) (churnStep, error) {
		step, err := cfg.publishingStep(ctx, client, pub, readRate, publishRate)
		if err != nil {
			return step, err
		}
		step.overload = cfg.overloaded(step)
		return step, nil
	}
}
