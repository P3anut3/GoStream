package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"gostream/internal/feed"

	"github.com/redis/go-redis/v9"
)

// The phases of the hot-video benchmark, in the order they run.
const (
	phaseRead   = "read"   // the hot video's likes grow; how fast do the pages that count them stay
	phaseWrite  = "write"  // fans like the hot video at once; how many likes per second go in
	phaseReplay = "replay" // a minute of 100,000 likes while others read the feed
)

// The scenarios of the read and write phases.
const (
	scenarioFeedRate       = "feed-rate"       // the latest feed's first page at a fixed rate, as a guest
	scenarioFeedThroughput = "feed-throughput" // the same page in a closed loop
	scenarioStatusRate     = "status-rate"     // the hot video's like status at a fixed rate, signed in
	scenarioLike           = "like"            // fans liking the hot video in a closed loop
)

// meter is what observe reads around a round: MySQL as root without a default schema (statements,
// status counters, log syncs), the API's database and MySQL user, and the API's /metrics ("" for none).
type meter struct {
	stats             *sql.DB
	schema, mysqlUser string
	metrics           string
}

// hotConfig is one run of the hot-video benchmark.
type hotConfig struct {
	meter
	api                string
	redis              *redis.Client // the API's Redis: the fans' sessions and the timeline
	data               *sql.DB       // root on the API's database: the setup between rounds
	secret             []byte        // the API's JWT_SECRET, to sign the fans' access tokens
	statsFile          string        // docker stats readings ("" for none)
	phases             map[string]bool
	fans               int
	levels             []int // the hot video's likes in the read phase, ascending
	limit, rate        int
	duration, warmup   time.Duration
	concurrency        int
	throughputDuration time.Duration
	rounds             int
	writeConcurrency   []int
	writeDuration      time.Duration
	writeRounds        int
	replayLikes        int
	replayDuration     time.Duration
	replayFeedRate     int
	bucket             time.Duration
	maxInFlight        int
	worker             bool // the worker runs during the replay: watch its like count
}

// observation is what MySQL and the API recorded while one round ran: the statements the API's MySQL
// user sent, by kind and by digest, the growth of MySQL's status counters and of the API's pool
// counters, and when the round started and ended (to line it up with the CPU readings).
type observation struct {
	start, end  time.Time
	statements  []statementCount
	digests     []digestStat
	status      map[string]float64  // the increase of each of statusNames
	syncs       map[string]fileSync // the syncs of the redo log and the binary log meanwhile
	hasPool     bool                // false when no /metrics was given
	poolMaxOpen float64
	pool        map[string]float64 // the increase of each of poolCounters
	// The API's garbage collection meanwhile, from go_gc_duration_seconds: how many collections and
	// how long their stop-the-world pauses took in all. Only with /metrics.
	gcCount   float64
	gcSeconds float64
	// The likes the API accepted meanwhile, by the way they took (gostream_likes_accepted_total: queue or
	// direct); nil for an API without that metric.
	likePaths map[string]float64
}

// hotResult is one scenario in one round of the read or the write phase.
type hotResult struct {
	observation
	phase, scenario string
	level, round    int // level: the hot video's likes (read) or the fans liking at once (write)
	summary         summary
	elapsed         time.Duration
	ranOut          bool          // write: every fan had liked before the round was over
	stored          int           // write: the hot video's likes in MySQL after the round
	settled         time.Duration // write: how long after the last answer every accepted like was there
	cpu             map[string]cpuStat
}

// hotEnv is what the report says about where the benchmark ran and on what data.
type hotEnv struct {
	goVersion            string
	cpus                 int
	settings             mysqlSettings
	users, videos, likes int           // rows once the fans and the hot video were in
	setup                time.Duration // adding the fans and logging them in
}

// hotRun is everything one run measured.
type hotRun struct {
	env    hotEnv
	hot    hotVideo
	fans   int
	reads  []hotResult
	writes []hotResult
	replay *replayResult
	hasCPU bool
}

func runHot(args []string) error {
	flags := flag.NewFlagSet("hot", flag.ContinueOnError)
	cfg := &hotConfig{}
	var redisAddr, phases, levels, writeConcurrency string
	flags.StringVar(&cfg.api, "api", "", "base URL of the API")
	flags.StringVar(&cfg.metrics, "api-metrics", "", "/metrics URL of the API (empty: no pool numbers)")
	flags.StringVar(&redisAddr, "redis", "", "address of the API's Redis (password in FEEDBENCH_REDIS_PASSWORD)")
	flags.StringVar(&cfg.schema, "database", "gostream", "the API's database")
	flags.StringVar(&cfg.mysqlUser, "mysql-user", "gostream", "the API's MySQL user, whose statements are counted")
	flags.StringVar(&cfg.statsFile, "stats-file", "", "docker stats readings from scripts/hot-benchmark.sh (empty: no CPU numbers)")
	flags.StringVar(&phases, "phases", "read,write,replay", "the phases to run")
	flags.IntVar(&cfg.fans, "fans", 100000, "users who like the hot video, each at most once a round")
	flags.StringVar(&levels, "levels", "0,1000,10000,100000", "likes of the hot video in the read phase, ascending")
	flags.IntVar(&cfg.limit, "limit", 10, "videos per page")
	flags.IntVar(&cfg.rate, "rate", 200, "requests per second in the fixed-rate read scenarios")
	flags.DurationVar(&cfg.duration, "duration", 15*time.Second, "length of a fixed-rate read round")
	flags.DurationVar(&cfg.warmup, "warmup", 2*time.Second, "unmeasured load before every measured round")
	flags.IntVar(&cfg.concurrency, "concurrency", 32, "workers in the feed throughput scenario")
	flags.DurationVar(&cfg.throughputDuration, "throughput-duration", 10*time.Second, "length of a feed throughput round")
	flags.IntVar(&cfg.rounds, "rounds", 3, "rounds of every read scenario at every level")
	flags.StringVar(&writeConcurrency, "write-concurrency", "16,64,256", "fans liking at once in the write phase")
	flags.DurationVar(&cfg.writeDuration, "write-duration", 15*time.Second, "length of a write round")
	flags.IntVar(&cfg.writeRounds, "write-rounds", 3, "rounds of the write phase")
	flags.IntVar(&cfg.replayLikes, "replay-likes", 100000, "likes in the replay")
	flags.DurationVar(&cfg.replayDuration, "replay-duration", time.Minute, "the replay spreads its likes over this time")
	flags.IntVar(&cfg.replayFeedRate, "replay-feed-rate", 200, "feed requests per second during the replay")
	flags.DurationVar(&cfg.bucket, "bucket", 5*time.Second, "the replay's table has a row per this much time")
	flags.BoolVar(&cfg.worker, "worker", false, "RabbitMQ and the worker are running: wait until the API is connected to RabbitMQ, and watch during the replay how far the like count stays behind")
	flags.IntVar(&cfg.maxInFlight, "max-in-flight", 2000, "most requests an open loop keeps open at once")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(redisAddr, phases, levels, writeConcurrency); err != nil {
		return err
	}
	if cfg.secret = []byte(os.Getenv("FEEDBENCH_JWT_SECRET")); len(cfg.secret) == 0 {
		return errors.New("set FEEDBENCH_JWT_SECRET to the API's JWT_SECRET")
	}
	var err error
	if cfg.stats, err = openMySQL(""); err != nil {
		return err
	}
	defer cfg.stats.Close()
	if cfg.data, err = openMySQL(cfg.schema); err != nil {
		return err
	}
	defer cfg.data.Close()
	cfg.redis = redis.NewClient(&redis.Options{Addr: redisAddr, Password: os.Getenv("FEEDBENCH_REDIS_PASSWORD")})
	defer cfg.redis.Close()
	transport := &http.Transport{MaxIdleConns: 8192, MaxIdleConnsPerHost: 8192, IdleConnTimeout: 90 * time.Second}
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	run, err := runHotPlan(context.Background(), cfg, client, os.Stderr)
	if err != nil {
		return err
	}
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	run.attachCPU(cpu)
	writeHotReport(os.Stdout, cfg, run)
	return nil
}

// check validates the flags and parses the lists.
func (cfg *hotConfig) check(redisAddr, phases, levels, writeConcurrency string) error {
	if cfg.api == "" || redisAddr == "" {
		return errors.New("-api and -redis are required")
	}
	if !schemaName.MatchString(cfg.schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	cfg.phases = map[string]bool{}
	for _, phase := range strings.Split(phases, ",") {
		phase = strings.TrimSpace(phase)
		if phase != phaseRead && phase != phaseWrite && phase != phaseReplay {
			return fmt.Errorf("-phases: unknown phase %q (read, write, replay)", phase)
		}
		cfg.phases[phase] = true
	}
	var err error
	if cfg.levels, err = parseCounts(levels); err != nil {
		return fmt.Errorf("-levels: %w", err)
	}
	if !slices.IsSorted(cfg.levels) || len(slices.Compact(slices.Clone(cfg.levels))) != len(cfg.levels) {
		return errors.New("-levels must go up")
	}
	if cfg.writeConcurrency, err = parseCounts(writeConcurrency); err != nil {
		return fmt.Errorf("-write-concurrency: %w", err)
	}
	if slices.Contains(cfg.writeConcurrency, 0) {
		return errors.New("-write-concurrency: every count must be at least 1")
	}
	if cfg.fans < 1 || cfg.levels[len(cfg.levels)-1] > cfg.fans || cfg.replayLikes > cfg.fans {
		return errors.New("need at least 1 fan, and at least as many fans as the most likes of -levels and -replay-likes")
	}
	if cfg.limit < 1 || cfg.rate < 1 || cfg.concurrency < 1 || cfg.rounds < 1 || cfg.writeRounds < 1 ||
		cfg.replayLikes < 1 || cfg.replayFeedRate < 1 || cfg.maxInFlight < 1 {
		return errors.New("counts and rates must be at least 1")
	}
	if cfg.duration <= 0 || cfg.warmup < 0 || cfg.throughputDuration <= 0 || cfg.writeDuration <= 0 ||
		cfg.replayDuration <= 0 || cfg.bucket <= 0 {
		return errors.New("durations must be positive (the warm-up may be 0)")
	}
	return nil
}

// parseCounts reads a comma-separated list of counts, such as "0,1000,10000".
func parseCounts(list string) ([]int, error) {
	var counts []int
	for _, field := range strings.Split(list, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%q is not a count", field)
		}
		counts = append(counts, n)
	}
	return counts, nil
}

// perSecond is how many requests rate per second makes in d.
func perSecond(rate int, d time.Duration) int { return int(float64(rate) * d.Seconds()) }

// runHotPlan adds the fans and the hot video, logs the fans in, and runs the phases.
func runHotPlan(ctx context.Context, cfg *hotConfig, client *http.Client, progress io.Writer) (*hotRun, error) {
	run := &hotRun{env: hotEnv{goVersion: runtime.Version(), cpus: runtime.NumCPU()}}
	if cfg.worker && cfg.metrics != "" {
		if err := waitForQueue(ctx, client, cfg.metrics, 30*time.Second); err != nil {
			return nil, err
		}
	}
	if err := enableStatementCPU(ctx, cfg.stats); err != nil {
		return nil, fmt.Errorf("turn on the CPU time of statements: %w", err)
	}
	var err error
	if run.env.settings, err = readSettings(ctx, cfg.stats); err != nil {
		return nil, err
	}
	start := time.Now()
	hot, fans, err := prepareHot(ctx, cfg.data, cfg.fans, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	run.hot, run.fans = hot, len(fans)
	// The hot video went straight into MySQL; the next feed request rebuilds the timeline with it.
	if err := (&feed.RedisTimeline{Client: cfg.redis}).Invalidate(ctx); err != nil {
		return nil, err
	}
	sessions, err := createSessions(ctx, cfg.redis, fans)
	if err != nil {
		return nil, err
	}
	run.env.setup = time.Since(start)
	err = cfg.data.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM video_likes)").
		Scan(&run.env.users, &run.env.videos, &run.env.likes)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "added %d fans and the hot video %d, and logged the fans in, in %s\n", len(fans), hot.id, run.env.setup.Round(time.Millisecond))
	if cfg.phases[phaseRead] {
		if run.reads, err = runReadPhase(ctx, cfg, client, hot, fans, sessions, progress); err != nil {
			return nil, err
		}
	}
	if cfg.phases[phaseWrite] {
		tokens, err := signTokens(fans, sessions, cfg.secret)
		if err != nil {
			return nil, err
		}
		if run.writes, err = runWritePhase(ctx, cfg, client, hot, tokens, progress); err != nil {
			return nil, err
		}
	}
	if cfg.phases[phaseReplay] {
		tokens, err := signTokens(fans, sessions, cfg.secret)
		if err != nil {
			return nil, err
		}
		if run.replay, err = runReplay(ctx, cfg, client, hot, tokens, progress); err != nil {
			return nil, err
		}
	}
	return run, nil
}

// runReadPhase raises the hot video's likes level by level and, at each level, measures the latest
// feed's first page (which shows the hot video and counts its likes) at a fixed rate and in a closed
// loop, and the hot video's like status (which counts them too) at a fixed rate.
func runReadPhase(ctx context.Context, cfg *hotConfig, client *http.Client, hot hotVideo, fans []uint64, sessions []string, progress io.Writer) ([]hotResult, error) {
	feedURL := fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit)
	statusURL := fmt.Sprintf("%s/videos/%d/like", cfg.api, hot.id)
	feedSend := request(client, http.MethodGet, feedURL, nil, http.StatusOK)
	var results []hotResult
	have := 0
	for _, level := range cfg.levels {
		if err := addLikes(ctx, cfg.data, hot.id, fans[have:level]); err != nil {
			return nil, err
		}
		have = level
		if err := checkFirstPage(ctx, client, feedURL, hot.id, level); err != nil {
			return nil, err
		}
		// The last fan reads the like status. A token lasts 15 minutes: a fresh one for every level.
		last := len(fans) - 1
		token, err := signTokens(fans[last:], sessions[last:], cfg.secret)
		if err != nil {
			return nil, err
		}
		statusSend := request(client, http.MethodGet, statusURL, token, http.StatusOK)
		scenarios := []struct {
			key  string
			send indexedSend
		}{{scenarioFeedRate, feedSend}, {scenarioFeedThroughput, feedSend}, {scenarioStatusRate, statusSend}}
		for round := 1; round <= cfg.rounds; round++ {
			for _, sc := range scenarios {
				// Warm up outside the measurement: the connections and the pools.
				openLoopN(ctx, sc.send, perSecond(cfg.rate, cfg.warmup), cfg.warmup, cfg.maxInFlight, time.Now())
				r := hotResult{phase: phaseRead, scenario: sc.key, level: level, round: round}
				var samples []sample
				o, err := observe(ctx, &cfg.meter, client, func(ctx context.Context) error {
					start := time.Now()
					if sc.key == scenarioFeedThroughput {
						samples, _, _ = claimLoop(ctx, sc.send, math.MaxInt, cfg.concurrency, cfg.throughputDuration)
					} else {
						samples = samplesOf(openLoopN(ctx, sc.send, perSecond(cfg.rate, cfg.duration), cfg.duration, cfg.maxInFlight, start))
					}
					r.elapsed = time.Since(start)
					return nil
				})
				if err != nil {
					return nil, fmt.Errorf("read phase, %d likes, round %d, %s: %w", level, round, sc.key, err)
				}
				r.observation, r.summary = o, summarize(samples)
				reportProgress(progress, r)
				results = append(results, r)
			}
		}
	}
	return results, nil
}

// runWritePhase lets fans like the hot video in a closed loop, at each concurrency in turn, every fan at
// most once a round. Before each round it removes the hot video's likes and the outbox events, warms
// the connections up with a few likes, and removes those as well. With RabbitMQ the API answers before a
// like is in MySQL, so after every loop it waits until the worker has written them all.
func runWritePhase(ctx context.Context, cfg *hotConfig, client *http.Client, hot hotVideo, tokens []string, progress io.Writer) ([]hotResult, error) {
	like := request(client, http.MethodPut, fmt.Sprintf("%s/videos/%d/like", cfg.api, hot.id), tokens, http.StatusNoContent)
	var results []hotResult
	for round := 1; round <= cfg.writeRounds; round++ {
		for _, workers := range cfg.writeConcurrency {
			if err := resetHot(ctx, cfg.data, hot.id); err != nil {
				return nil, err
			}
			warmup, _, _ := claimLoop(ctx, like, len(tokens), workers, cfg.warmup)
			if _, _, err := waitForLikes(ctx, cfg.data, hot.id, accepted(warmup), settleTimeout); err != nil {
				return nil, err
			}
			if err := resetHot(ctx, cfg.data, hot.id); err != nil {
				return nil, err
			}
			r := hotResult{phase: phaseWrite, scenario: scenarioLike, level: workers, round: round}
			var samples []sample
			o, err := observe(ctx, &cfg.meter, client, func(ctx context.Context) error {
				samples, r.elapsed, r.ranOut = claimLoop(ctx, like, len(tokens), workers, cfg.writeDuration)
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("write phase, %d at once, round %d: %w", workers, round, err)
			}
			r.observation, r.summary = o, summarize(samples)
			if r.stored, r.settled, err = waitForLikes(ctx, cfg.data, hot.id, accepted(samples), settleTimeout); err != nil {
				return nil, err
			}
			reportProgress(progress, r)
			results = append(results, r)
		}
	}
	return results, resetHot(ctx, cfg.data, hot.id)
}

// accepted counts the requests that succeeded.
func accepted(samples []sample) int {
	n := 0
	for _, s := range samples {
		if s.err == nil {
			n++
		}
	}
	return n
}

// checkFirstPage asks the API for the first page of the latest feed and checks that it starts with the
// hot video and shows its likes: the read phase measures that page.
func checkFirstPage(ctx context.Context, client *http.Client, url string, video uint64, likes int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", url, response.StatusCode)
	}
	var page struct {
		Videos []struct {
			ID        uint64 `json:"id"`
			LikeCount int64  `json:"like_count"`
		} `json:"videos"`
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		return err
	}
	if len(page.Videos) == 0 || page.Videos[0].ID != video {
		return fmt.Errorf("the first page of the latest feed does not start with the hot video %d", video)
	}
	if page.Videos[0].LikeCount != int64(likes) {
		return fmt.Errorf("the first page shows %d likes for the hot video, want %d", page.Videos[0].LikeCount, likes)
	}
	return nil
}

// observe runs run between two looks at MySQL and the API: it empties MySQL's statement summaries and
// reads the status counters and the API's /metrics before, and reads them all again after, so that
// only this round's statements and counts are in the observation.
func observe(ctx context.Context, cfg *meter, client *http.Client, run func(context.Context) error) (observation, error) {
	var o observation
	var before []promSample
	var err error
	if cfg.metrics != "" {
		if before, err = scrape(ctx, client, cfg.metrics); err != nil {
			return o, err
		}
	}
	if err := resetStatements(ctx, cfg.stats); err != nil {
		return o, err
	}
	if err := resetTextStatements(ctx, cfg.stats); err != nil {
		return o, err
	}
	statusBefore, err := readStatus(ctx, cfg.stats)
	if err != nil {
		return o, err
	}
	syncsBefore, err := readFileSyncs(ctx, cfg.stats)
	if err != nil {
		return o, err
	}
	o.start = time.Now()
	if err := run(ctx); err != nil {
		return o, err
	}
	o.end = time.Now()
	if o.statements, err = readStatements(ctx, cfg.stats, cfg.mysqlUser); err != nil {
		return o, err
	}
	if o.digests, err = readDigests(ctx, cfg.stats, cfg.schema); err != nil {
		return o, err
	}
	statusAfter, err := readStatus(ctx, cfg.stats)
	if err != nil {
		return o, err
	}
	o.status = subtract(statusAfter, statusBefore)
	syncsAfter, err := readFileSyncs(ctx, cfg.stats)
	if err != nil {
		return o, err
	}
	o.syncs = syncsSince(syncsAfter, syncsBefore)
	if cfg.metrics != "" {
		after, err := scrape(ctx, client, cfg.metrics)
		if err != nil {
			return o, err
		}
		if limit, ok := metricSum(after, poolMaxOpen); ok {
			o.hasPool, o.poolMaxOpen, o.pool = true, limit, map[string]float64{}
			for _, name := range poolCounters {
				now, _ := metricSum(after, name)
				then, _ := metricSum(before, name)
				o.pool[name] = now - then
			}
		}
		increase := func(name string) float64 {
			now, _ := metricSum(after, name)
			then, _ := metricSum(before, name)
			return now - then
		}
		o.gcCount, o.gcSeconds = increase(gcPauses+"_count"), increase(gcPauses+"_sum")
		if now := counterValues(after, likesAccepted, "path"); len(now) > 0 {
			o.likePaths = subtract(now, counterValues(before, likesAccepted, "path"))
		}
	}
	return o, nil
}

// likesAccepted is the API's counter of likes and unlikes, by the way they took, and likeQueueConnected is
// 1 while the API is connected to RabbitMQ.
const (
	likesAccepted      = "gostream_likes_accepted_total"
	likeQueueConnected = "gostream_like_queue_connected"
)

// waitForQueue waits until the API is connected to RabbitMQ, which it tries every few seconds: a like before
// that is written directly. An API from before the likes queue has no such metric, and nothing to wait for.
func waitForQueue(ctx context.Context, client *http.Client, metrics string, timeout time.Duration) error {
	for start := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		samples, err := scrape(ctx, client, metrics)
		if err != nil {
			return err
		}
		if connected, ok := metricSum(samples, likeQueueConnected); !ok || connected == 1 {
			return nil
		}
		if time.Since(start) > timeout {
			return fmt.Errorf("the API was not connected to RabbitMQ after %s", timeout)
		}
	}
}

// The Go runtime's metrics on the API's /metrics (client_golang's Go and process collectors).
const (
	gcPauses      = "go_gc_duration_seconds" // a summary of the stop-the-world pauses of each collection
	goroutines    = "go_goroutines"
	heapInUse     = "go_memstats_heap_inuse_bytes"
	residentBytes = "process_resident_memory_bytes"
)

// reportProgress prints one line per round, with the wall-clock times that line it up with the CPU
// readings and the API's log.
func reportProgress(w io.Writer, r hotResult) {
	fmt.Fprintf(w, "%s-%s %-5s %7d %-15s round %d: %6d requests, %d errors, p50 %s ms, p99 %s ms\n",
		r.start.Format(time.TimeOnly), r.end.Format(time.TimeOnly), r.phase, r.level, r.scenario, r.round,
		r.summary.count, r.summary.errors, ms(r.summary.p50), ms(r.summary.p99))
}

// attachCPU gives every round, and every row of the replay, the CPU readings taken while it ran.
func (run *hotRun) attachCPU(samples []cpuSample) {
	run.hasCPU = len(samples) > 0
	if !run.hasCPU {
		return
	}
	for _, results := range [][]hotResult{run.reads, run.writes} {
		for i := range results {
			results[i].cpu = cpuBetween(samples, results[i].start, results[i].end)
		}
	}
	if run.replay != nil {
		run.replay.cpu = cpuBetween(samples, run.replay.begin, run.replay.begin.Add(run.replay.elapsed))
		for i := range run.replay.buckets {
			b := &run.replay.buckets[i]
			b.cpu = cpuBetween(samples, run.replay.begin.Add(b.from), run.replay.begin.Add(b.to))
		}
	}
}
