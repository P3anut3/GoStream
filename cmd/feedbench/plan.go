package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"gostream/internal/feed"

	"github.com/redis/go-redis/v9"
)

// The metrics the benchmark reads from the APIs' /metrics.
const (
	durationMetric = "gostream_http_request_duration_seconds"
	readsMetric    = "gostream_feed_timeline_reads_total"
	rebuildsMetric = "gostream_feed_timeline_rebuilds_total"
	// The API's database/sql pool (client_golang's DBStats collector): its limit, then counters.
	poolMaxOpen       = "go_sql_max_open_connections"
	poolIdleClosed    = "go_sql_max_idle_closed_total"      // closed on return: the idle connections were full
	poolIdleTimeClose = "go_sql_max_idle_time_closed_total" // closed after idling too long
	poolLifetimeClose = "go_sql_max_lifetime_closed_total"  // closed after living too long
	poolWaits         = "go_sql_wait_count_total"           // waited for a connection at the limit
	poolWaitSeconds   = "go_sql_wait_duration_seconds_total"
)

// poolCounters are the pool counters whose increase over a round the report shows.
var poolCounters = []string{poolIdleClosed, poolIdleTimeClose, poolLifetimeClose, poolWaits, poolWaitSeconds}

// config is one benchmark run: the two APIs and their /metrics, the Redis that holds the timeline,
// the root MySQL connection for the statement counts (nil skips them), and the load.
type config struct {
	api, nocache               string // base URLs, such as http://api:8080
	apiMetrics, nocacheMetrics string // /metrics URLs; empty skips the server's side
	redis                      *redis.Client
	stats                      *sql.DB // root, no default schema
	schema                     string  // the APIs' database, for the row counts in the report
	mysqlUser                  string  // the APIs' MySQL user, whose statements are counted
	limit                      int
	rate                       int
	duration, warmup           time.Duration
	rounds                     int
	sequential                 int
	burstSize, bursts          int
	concurrency                int
	throughputDuration         time.Duration
	maxInFlight                int
}

// The scenarios, in the order each round runs them.
const (
	scenarioNoCache           = "nocache"
	scenarioHit               = "hit"
	scenarioMiss              = "miss"
	scenarioBurst             = "burst"
	scenarioThroughputNoCache = "throughput-nocache"
	scenarioThroughputHit     = "throughput-hit"
)

// result is one scenario in one round.
type result struct {
	scenario  string
	round     int
	summary   summary
	elapsed   time.Duration
	hasServer bool
	server    histogram          // the /feed observations the API made during the round
	reads     map[string]float64 // timeline reads during the round, by result
	rebuilds  map[string]float64 // timeline rebuilds during the round, by result
	// hasStatements is false when MySQL was not asked; the counts may be empty when it was.
	hasStatements bool
	statements    []statementCount // what the APIs' MySQL user sent, by kind
	texts         []textStatement  // which text statements those were
	connections   int64            // connections the APIs' MySQL user opened
	// hasPool is false when the API exports no go_sql_ metrics (an image from before they existed).
	hasPool     bool
	poolMaxOpen float64            // the limit of open connections after the round, 0 for none
	pool        map[string]float64 // the increase of each of poolCounters during the round
}

type scenario struct {
	key     string
	feedURL string
	metrics string
	run     func(ctx context.Context) ([]sample, time.Duration, error)
}

// runPlan runs every scenario rounds times. The scenarios take turns within each round, so a drift
// of the machine over the run touches all of them alike. Progress goes to progress.
func runPlan(ctx context.Context, cfg config, client *http.Client, progress io.Writer) ([]result, error) {
	apiFeed := cfg.api + "/feed?limit=" + strconv.Itoa(cfg.limit)
	noCacheFeed := cfg.nocache + "/feed?limit=" + strconv.Itoa(cfg.limit)
	timeline := &feed.RedisTimeline{Client: cfg.redis}
	invalidate := func(ctx context.Context) error { return timeline.Invalidate(ctx) }
	open := func(url string) func(context.Context) ([]sample, time.Duration, error) {
		return func(ctx context.Context) ([]sample, time.Duration, error) {
			start := time.Now()
			samples := openLoop(ctx, getter(client, url), cfg.rate, cfg.duration, cfg.maxInFlight)
			return samples, time.Since(start), nil
		}
	}
	closed := func(url string) func(context.Context) ([]sample, time.Duration, error) {
		return func(ctx context.Context) ([]sample, time.Duration, error) {
			samples, elapsed := closedLoop(ctx, getter(client, url), cfg.concurrency, cfg.throughputDuration)
			return samples, elapsed, nil
		}
	}
	scenarios := []scenario{
		{scenarioNoCache, noCacheFeed, cfg.nocacheMetrics, open(noCacheFeed)},
		{scenarioHit, apiFeed, cfg.apiMetrics, open(apiFeed)},
		{scenarioMiss, apiFeed, cfg.apiMetrics, func(ctx context.Context) ([]sample, time.Duration, error) {
			start := time.Now()
			samples, err := sequential(ctx, getter(client, apiFeed), cfg.sequential, invalidate)
			return samples, time.Since(start), err
		}},
		{scenarioBurst, apiFeed, cfg.apiMetrics, func(ctx context.Context) ([]sample, time.Duration, error) {
			start := time.Now()
			var all []sample
			for range cfg.bursts {
				samples, err := burst(ctx, getter(client, apiFeed), cfg.burstSize, invalidate)
				if err != nil {
					return nil, 0, err
				}
				all = append(all, samples...)
			}
			return all, time.Since(start), nil
		}},
		{scenarioThroughputNoCache, noCacheFeed, cfg.nocacheMetrics, closed(noCacheFeed)},
		{scenarioThroughputHit, apiFeed, cfg.apiMetrics, closed(apiFeed)},
	}
	var results []result
	for round := 1; round <= cfg.rounds; round++ {
		for _, sc := range scenarios {
			// Warm up outside the measurement: connections, pools, and for the cached API the timeline.
			openLoop(ctx, getter(client, sc.feedURL), cfg.rate, cfg.warmup, cfg.maxInFlight)
			begin := time.Now()
			r, err := measure(ctx, cfg, client, sc, round)
			if err != nil {
				return nil, fmt.Errorf("round %d, %s: %w", round, sc.key, err)
			}
			// The wall-clock times line the round up with what was sampled in the containers meanwhile.
			fmt.Fprintf(progress, "%s-%s round %d %-18s %6d requests, %d errors, p50 %s ms, p99 %s ms\n",
				begin.Format(time.TimeOnly), time.Now().Format(time.TimeOnly),
				round, sc.key, r.summary.count, r.summary.errors, ms(r.summary.p50), ms(r.summary.p99))
			results = append(results, r)
		}
	}
	return results, nil
}

// measure runs one scenario once, between two reads of the API's /metrics and of MySQL's statement
// summary, so that only this run's requests and statements count.
func measure(ctx context.Context, cfg config, client *http.Client, sc scenario, round int) (result, error) {
	r := result{scenario: sc.key, round: round}
	var before []promSample
	var err error
	if sc.metrics != "" {
		if before, err = scrape(ctx, client, sc.metrics); err != nil {
			return r, err
		}
	}
	var connectionsBefore int64
	if cfg.stats != nil {
		if err := resetStatements(ctx, cfg.stats); err != nil {
			return r, err
		}
		if err := resetTextStatements(ctx, cfg.stats); err != nil {
			return r, err
		}
		if connectionsBefore, err = connectionsOpened(ctx, cfg.stats, cfg.mysqlUser); err != nil {
			return r, err
		}
	}
	samples, elapsed, err := sc.run(ctx)
	if err != nil {
		return r, err
	}
	r.summary, r.elapsed = summarize(samples), elapsed
	if cfg.stats != nil {
		if r.statements, err = readStatements(ctx, cfg.stats, cfg.mysqlUser); err != nil {
			return r, err
		}
		if r.texts, err = readTextStatements(ctx, cfg.stats, cfg.schema); err != nil {
			return r, err
		}
		connectionsAfter, err := connectionsOpened(ctx, cfg.stats, cfg.mysqlUser)
		if err != nil {
			return r, err
		}
		r.connections, r.hasStatements = connectionsAfter-connectionsBefore, true
	}
	if sc.metrics != "" {
		after, err := scrape(ctx, client, sc.metrics)
		if err != nil {
			return r, err
		}
		route := map[string]string{"method": "GET", "route": "/feed"}
		r.hasServer = true
		r.server = findHistogram(after, durationMetric, route).since(findHistogram(before, durationMetric, route))
		r.reads = subtract(counterValues(after, readsMetric, "result"), counterValues(before, readsMetric, "result"))
		r.rebuilds = subtract(counterValues(after, rebuildsMetric, "result"), counterValues(before, rebuildsMetric, "result"))
		if limit, ok := metricSum(after, poolMaxOpen); ok {
			r.hasPool, r.poolMaxOpen, r.pool = true, limit, map[string]float64{}
			for _, name := range poolCounters {
				now, _ := metricSum(after, name)
				then, _ := metricSum(before, name)
				r.pool[name] = now - then
			}
		}
	}
	return r, nil
}
