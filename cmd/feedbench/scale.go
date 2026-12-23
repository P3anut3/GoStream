package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"
)

// likesPerScale keeps the likes of the runs apart: the run with n instances starts at pair n·likesPerScale, so that
// every like inserts, also when several runs share a database.
const likesPerScale = 5_000_000

// runScale raises the mixed load on a number of API instances behind the gateway. scripts/instances-benchmark.sh runs
// it with one, two and three instances; each run prints its section of the report.
func runScale(args []string) error {
	cfg := &capacityConfig{}
	flags, redisAddr, slos := capacityFlags("scale", cfg)
	var instances int
	var steps, title string
	flags.IntVar(&instances, "instances", 1, "how many API instances are behind the gateway")
	flags.StringVar(&title, "title", "", "title of the section (default: the number of instances)")
	flags.StringVar(&steps, "steps", "1000,2000,2500,3000,4000,4500,5000,6000,6500,7000,8000,9000", "requests per second in all, step by step")
	flags.DurationVar(&cfg.step, "step", 10*time.Second, "length of a measured step")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(*redisAddr, *slos); err != nil {
		return err
	}
	if instances < 1 {
		return errors.New("-instances must be at least 1")
	}
	var err error
	if cfg.mixSteps, err = parseSteps("-steps", steps); err != nil {
		return err
	}
	closeAll, err := cfg.open(*redisAddr)
	if err != nil {
		return err
	}
	defer closeAll()
	ctx := context.Background()
	_, data, err := cfg.prepare(ctx, os.Stderr)
	if err != nil {
		return err
	}
	results, err := runMixLadder(ctx, cfg, benchClient(), data, instances*likesPerScale, os.Stderr)
	if err != nil {
		return err
	}
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	for i := range results {
		results[i].cpu = cpuBetween(cpu, results[i].start, results[i].end)
	}
	if title == "" {
		title = fmt.Sprintf("%d 个实例", instances)
	}
	writeScaleSection(os.Stdout, cfg, title, instances, results)
	return nil
}

// slowestKind is the slowest p99 among the kinds of read, or of write.
func (m mixStep) slowestKind(write bool) time.Duration {
	var slowest time.Duration
	for k, kind := range m.kinds {
		if mixKinds[k].write == write {
			slowest = max(slowest, kind.p99)
		}
	}
	return slowest
}

// mixCapacity is the highest step up to which every step met slo (see meetsMix); 0 if the lowest already missed it.
func (cfg *capacityConfig) mixCapacity(results []mixStep, slo time.Duration, writes bool) int {
	best := 0
	for _, m := range results {
		if !cfg.meetsMix(m, slo, writes) {
			break
		}
		best = m.target
	}
	return best
}

func writeScaleSection(w io.Writer, cfg *capacityConfig, title string, instances int, results []mixStep) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	p("### %s", title)
	p("")
	steps := make([]ladderStep, len(results))
	for i, m := range results {
		steps[i] = m.ladderStep
	}
	for _, slo := range cfg.slos {
		p("- %s：只看读请求 %s，算上写请求 %s", sloLabel(slo),
			capacityCell(cfg.mixCapacity(results, slo, false), steps), capacityCell(cfg.mixCapacity(results, slo, true), steps))
	}
	if last := steps[len(steps)-1]; last.overload != "" {
		p("- 第一个撑不住的一级：每秒 %d 个（%s）", last.target, last.overload)
	}
	p("")
	p("| 每秒发出 | 每秒成功 | p50 | p99 | 读请求里最慢的 p99 | 写请求里最慢的 p99 | 失败 | API 一共几个 CPU | 网关 | MySQL | Redis | RabbitMQ | worker | 结果 |")
	p("|%s", strings.Repeat(" --- |", 14))
	for _, m := range results {
		// The readings of docker stats are per container.
		api := cores(m.cpu, "api") * float64(instances)
		p("| %d | %s | %s | %s | %s | %s | %d | %s | %s | %s | %s | %s | %s | %s |", m.target, formatNumber(achieved(m.summary, m.elapsed), 0),
			ms(m.summary.p50), ms(m.summary.p99), ms(m.slowestKind(false)), ms(m.slowestKind(true)), m.summary.errors,
			formatNumber(api, 2), formatNumber(cores(m.cpu, "gateway"), 2), formatNumber(cores(m.cpu, "mysql"), 2), formatNumber(cores(m.cpu, "redis"), 2),
			formatNumber(cores(m.cpu, "rabbitmq"), 2), formatNumber(cores(m.cpu, "worker"), 2), cfg.stepVerdict(m.ladderStep, cfg.mixHeld(m)))
	}
	p("")
	writeStepFailures(p, steps)
}

// wayStats are the requests that went one way at one rate, all rounds together.
type wayStats struct {
	rate    int
	way     string
	samples []sample
	cpu     map[string]cpuStat
	windows [][2]time.Time
}

// runGateway compares the same requests sent to the API directly and through the gateway, at fixed rates and in turns.
func runGateway(args []string) error {
	cfg := &capacityConfig{}
	flags, redisAddr, slos := capacityFlags("gateway", cfg)
	var direct, rates string
	var rounds int
	flags.StringVar(&direct, "direct", "", "base URL of the API itself; -api is the gateway's")
	flags.StringVar(&rates, "rates", "1000,5000", "requests per second")
	flags.IntVar(&rounds, "rounds", 3, "rounds of both ways at every rate")
	flags.DurationVar(&cfg.step, "step", 8*time.Second, "length of a round")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(*redisAddr, *slos); err != nil {
		return err
	}
	if direct == "" || rounds < 1 {
		return errors.New("-direct is required, and -rounds must be at least 1")
	}
	targets, err := parseSteps("-rates", rates)
	if err != nil {
		return err
	}
	closeAll, err := cfg.open(*redisAddr)
	if err != nil {
		return err
	}
	defer closeAll()
	ctx := context.Background()
	videos, err := ids(ctx, cfg.data, "SELECT id FROM videos ORDER BY id")
	if err != nil {
		return err
	}
	results := compareWays(ctx, cfg, benchClient(), [][2]string{{"直接连 API", direct}, {"经过网关", cfg.api}}, targets, rounds,
		newPopularity(videos, cfg.zipfS, cfg.seed), os.Stderr)
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	for i := range results {
		results[i].cpu = cpuInWindows(cpu, results[i].windows)
	}
	writeGatewaySection(os.Stdout, cfg, rounds, results)
	return nil
}

// compareWays sends GET /videos/:id, the cheapest page there is, to every base URL in turn: what the gateway adds shows
// best on a request that costs the API next to nothing.
func compareWays(ctx context.Context, cfg *capacityConfig, client *http.Client, ways [][2]string, targets []int, rounds int, pop popularity, progress io.Writer) []wayStats {
	var results []wayStats
	for _, target := range targets {
		first := len(results)
		for _, way := range ways {
			results = append(results, wayStats{rate: target, way: way[0]})
		}
		for round := range rounds {
			for i := range ways {
				w := (i + round) % len(ways) // the other way goes first in every other round
				base := ways[w][1]
				seed := cfg.seed + uint64(round)
				send := func(n int, seed uint64) indexedSend {
					picked := pop.picks(n, seed)
					return func(ctx context.Context, i int) error {
						return call(ctx, client, http.MethodGet, fmt.Sprintf("%s/videos/%d", base, picked[i]), "", nil, http.StatusOK)
					}
				}
				warm, n := perSecond(target, cfg.warmup), perSecond(target, cfg.step)
				openLoopN(ctx, send(warm, seed+100), warm, cfg.warmup, cfg.maxInFlight, time.Now())
				start := time.Now()
				samples := samplesOf(openLoopN(ctx, send(n, seed), n, cfg.step, cfg.maxInFlight, start))
				r := &results[first+w]
				r.samples = append(r.samples, samples...)
				r.windows = append(r.windows, [2]time.Time{start, time.Now()})
				s := summarize(samples)
				fmt.Fprintf(progress, "%d/s, %s: p50 %s ms, p99 %s ms, %d errors\n", target, ways[w][0], ms(s.p50), ms(s.p99), s.errors)
			}
		}
	}
	return results
}

// cpuInWindows summarizes the readings that fall into any of the windows.
func cpuInWindows(samples []cpuSample, windows [][2]time.Time) map[string]cpuStat {
	var inside []cpuSample
	for _, s := range samples {
		middle := s.at.Add(readingMidpoint)
		for _, w := range windows {
			if !middle.Before(w[0]) && !middle.After(w[1]) {
				inside = append(inside, s)
				break
			}
		}
	}
	return cpuBetween(inside, time.Time{}, time.Now().Add(time.Hour))
}

func writeGatewaySection(w io.Writer, cfg *capacityConfig, rounds int, results []wayStats) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	p("视频详情 `GET /videos/:id`，一个 API 实例，两种走法轮流各 %d 遍，每遍 %s。延迟的单位是毫秒，CPU 是“几个 CPU”。", rounds, cfg.step)
	p("")
	p("| 每秒 | 走法 | 请求 | p50 | p90 | p99 | 最长 | 失败 | API | 网关 |")
	p("|%s", strings.Repeat(" --- |", 10))
	for _, r := range results {
		s := summarize(r.samples)
		p("| %d | %s | %d | %s | %s | %s | %s | %d | %s | %s |", r.rate, r.way, s.count, ms(s.p50), ms(s.p90), ms(s.p99), ms(s.max), s.errors,
			formatNumber(cores(r.cpu, "api"), 2), formatNumber(cores(r.cpu, "gateway"), 2))
	}
	p("")
}

// randomName is a user name nobody has yet.
func randomName(prefix string) string {
	return fmt.Sprintf("%s_%08x", prefix, rand.Uint32())
}
