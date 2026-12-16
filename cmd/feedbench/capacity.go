package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// capacityConfig is one run of "ramp" (one endpoint at a time, load raised step by step until it is
// more than the endpoint can take) or "mix" (many kinds of request mixed, raised the same way).
type capacityConfig struct {
	meter
	api                 string
	data                *sql.DB       // root on the API's database: the setup
	redis               *redis.Client // the API's Redis: the visitors' sessions
	secret              []byte        // the API's JWT_SECRET, to sign the visitors' access tokens
	statsFile           string        // docker stats readings ("" for none)
	visitors            int           // signed-in users
	follows             int           // authors each visitor follows
	comments            int           // comments on each video
	limit               int           // videos per feed page
	zipfS               float64       // how strongly views lean towards popular videos (Zipf exponent, > 1)
	seed                uint64
	step, warmup, pause time.Duration // a measured step, the unmeasured load before it, the rest after a ladder
	maxInFlight         int
	stopP99             time.Duration // a step with a slower p99 is more than the API can take
	stopErrors          float64       // so is one where more than this share of the requests failed,
	minShare            float64       // or where fewer than this share of the requests due succeeded per second
	slos                []time.Duration
	endpoints           []string // ramp: the endpoints, in this order
	readSteps           []int    // ramp: requests per second of the latest feed's and the details' steps
	followingSteps      []int    // ramp: requests per second of the following feed's steps
	likeSteps           []int    // ramp: requests per second of the like endpoint's steps
	mixSteps            []int    // mix: requests per second in all
}

// capacityFlags are the flags "ramp" and "mix" share.
func capacityFlags(name string, cfg *capacityConfig) (*flag.FlagSet, *string, *string) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	redisAddr := new(string)
	slos := new(string)
	flags.StringVar(&cfg.api, "api", "", "base URL of the API")
	flags.StringVar(&cfg.metrics, "api-metrics", "", "/metrics URL of the API (empty: no pool and runtime numbers)")
	flags.StringVar(redisAddr, "redis", "", "address of the API's Redis (password in FEEDBENCH_REDIS_PASSWORD)")
	flags.StringVar(&cfg.schema, "database", "gostream", "the API's database")
	flags.StringVar(&cfg.mysqlUser, "mysql-user", "gostream", "the API's MySQL user, whose statements are counted")
	flags.StringVar(&cfg.statsFile, "stats-file", "", "docker stats readings from the script (empty: no CPU numbers)")
	flags.IntVar(&cfg.visitors, "visitors", 10000, "signed-in users")
	flags.IntVar(&cfg.follows, "follows", 20, "authors each visitor follows")
	flags.IntVar(&cfg.comments, "comments", 3, "comments on each video")
	flags.IntVar(&cfg.limit, "limit", 10, "videos per feed page")
	flags.Float64Var(&cfg.zipfS, "zipf", 1.1, "how strongly views lean towards popular videos (Zipf exponent, above 1)")
	flags.Uint64Var(&cfg.seed, "seed", 1, "random seed: the same seed gives the same data and requests")
	flags.DurationVar(&cfg.warmup, "warmup", 3*time.Second, "unmeasured load at the step's rate before every step")
	flags.DurationVar(&cfg.pause, "pause", 5*time.Second, "rest after a ladder, so that what is left over drains")
	flags.IntVar(&cfg.maxInFlight, "max-in-flight", 4000, "most requests the open loop keeps open at once")
	flags.DurationVar(&cfg.stopP99, "stop-p99", time.Second, "a step with a slower p99 is more than the API can take")
	flags.Float64Var(&cfg.stopErrors, "stop-errors", 0.01, "so is a step where more than this share of the requests failed")
	flags.Float64Var(&cfg.minShare, "min-share", 0.95, "or one where fewer than this share of the requests due succeeded per second")
	flags.StringVar(slos, "slos", "20ms,100ms", "latency objectives: the most requests per second whose p99 stays within each")
	return flags, redisAddr, slos
}

// check validates what both commands share and opens the connections.
func (cfg *capacityConfig) check(redisAddr, slos string) error {
	if cfg.api == "" || redisAddr == "" {
		return errors.New("-api and -redis are required")
	}
	if !schemaName.MatchString(cfg.schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	if cfg.visitors < 1 || cfg.follows < 0 || cfg.comments < 0 || cfg.limit < 1 || cfg.maxInFlight < 1 {
		return errors.New("-visitors, -limit and -max-in-flight must be at least 1, -follows and -comments at least 0")
	}
	if cfg.zipfS <= 1 {
		return errors.New("-zipf must be above 1")
	}
	if cfg.step <= 0 || cfg.warmup < 0 || cfg.pause < 0 || cfg.stopP99 <= 0 {
		return errors.New("-step and -stop-p99 must be positive, -warmup and -pause at least 0")
	}
	if cfg.stopErrors < 0 || cfg.stopErrors >= 1 || cfg.minShare <= 0 || cfg.minShare > 1 {
		return errors.New("-stop-errors must be in [0, 1), -min-share in (0, 1]")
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

// parseSteps reads a ladder of requests per second, which must go up.
func parseSteps(name, list string) ([]int, error) {
	steps, err := parseCounts(list)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if steps[0] < 1 || !slices.IsSorted(steps) || len(slices.Compact(slices.Clone(steps))) != len(steps) {
		return nil, fmt.Errorf("%s must go up from at least 1", name)
	}
	return steps, nil
}

// open connects to MySQL (as root, without and with the API's database) and to Redis, and reads the
// secret; close releases them.
func (cfg *capacityConfig) open(redisAddr string) (func(), error) {
	if cfg.secret = []byte(os.Getenv("FEEDBENCH_JWT_SECRET")); len(cfg.secret) == 0 {
		return nil, errors.New("set FEEDBENCH_JWT_SECRET to the API's JWT_SECRET")
	}
	var err error
	if cfg.stats, err = openMySQL(""); err != nil {
		return nil, err
	}
	if cfg.data, err = openMySQL(cfg.schema); err != nil {
		cfg.stats.Close()
		return nil, err
	}
	cfg.redis = redis.NewClient(&redis.Options{Addr: redisAddr, Password: os.Getenv("FEEDBENCH_REDIS_PASSWORD")})
	return func() { cfg.redis.Close(); cfg.data.Close(); cfg.stats.Close() }, nil
}

// capacityData is what the capacity benchmarks work with: the visitors (signed-in users) and their
// sessions, the authors they can follow, and every video.
type capacityData struct {
	visitors []uint64
	sessions []string
	authors  []uint64
	videos   []uint64
}

// prepareCapacity adds, unless an earlier run did: visitors users nobody can log in as with a
// password, each following follows of the authors, and comments comments on every video by random
// visitors. Then it logs every visitor in, with a fresh session, the way the login endpoint does.
func prepareCapacity(ctx context.Context, db *sql.DB, client *redis.Client, visitors, follows, comments int, seed uint64, now time.Time) (capacityData, error) {
	var data capacityData
	rng := rand.New(rand.NewPCG(seed, seed+1))
	existing, err := countRows(ctx, db, `SELECT COUNT(*) FROM users WHERE username LIKE 'visitor\_%'`)
	if err != nil {
		return data, err
	}
	switch {
	case existing == 0:
		rows := make([][]any, visitors)
		for i := range rows {
			rows[i] = []any{fmt.Sprintf("visitor_%06d", i+1), "!", now.Truncate(time.Second)}
		}
		if err := insertRows(ctx, db, "INSERT INTO users (username, password_hash, created_at) VALUES ", 3, rows); err != nil {
			return data, err
		}
	case existing != visitors:
		return data, fmt.Errorf("the database has %d visitors, not %d: start from a fresh one", existing, visitors)
	}
	if data.visitors, err = ids(ctx, db, `SELECT id FROM users WHERE username LIKE 'visitor\_%' ORDER BY id`); err != nil {
		return data, err
	}
	if data.authors, err = ids(ctx, db, "SELECT DISTINCT author_id FROM videos ORDER BY author_id"); err != nil {
		return data, err
	}
	if data.videos, err = ids(ctx, db, "SELECT id FROM videos ORDER BY id"); err != nil {
		return data, err
	}
	if follows > len(data.authors) || len(data.videos) == 0 {
		return data, fmt.Errorf("%d videos by %d authors: seed the database first, with at least -follows authors", len(data.videos), len(data.authors))
	}
	followed, err := countRows(ctx, db, `SELECT COUNT(*) FROM follows f JOIN users u ON u.id = f.follower_id WHERE u.username LIKE 'visitor\_%'`)
	if err != nil {
		return data, err
	}
	if followed == 0 && follows > 0 {
		rows := make([][]any, 0, len(data.visitors)*follows)
		authors := slices.Clone(data.authors)
		for _, visitor := range data.visitors {
			// The first follows authors of a fresh shuffle: distinct authors for every visitor.
			for i := range follows {
				j := i + rng.IntN(len(authors)-i)
				authors[i], authors[j] = authors[j], authors[i]
				rows = append(rows, []any{visitor, authors[i]})
			}
		}
		if err := insertRows(ctx, db, "INSERT INTO follows (follower_id, followee_id) VALUES ", 2, rows); err != nil {
			return data, err
		}
	}
	commented, err := countRows(ctx, db, `SELECT COUNT(*) FROM video_comments c JOIN users u ON u.id = c.user_id WHERE u.username LIKE 'visitor\_%'`)
	if err != nil {
		return data, err
	}
	if commented == 0 && comments > 0 {
		rows := make([][]any, 0, len(data.videos)*comments)
		for _, video := range data.videos {
			for i := range comments {
				rows = append(rows, []any{video, data.visitors[rng.IntN(len(data.visitors))], fmt.Sprintf("bench comment %d", i+1)})
			}
		}
		if err := insertRows(ctx, db, "INSERT INTO video_comments (video_id, user_id, content) VALUES ", 3, rows); err != nil {
			return data, err
		}
	}
	if _, err := db.ExecContext(ctx, "ANALYZE TABLE follows, video_comments, video_likes"); err != nil {
		return data, err
	}
	data.sessions, err = createSessions(ctx, client, data.visitors)
	return data, err
}

// popularity orders the videos from the most to the least viewed (a fixed shuffle of the seed) and
// picks them the way views fall in a social app: a few videos get most of them (Zipf).
type popularity struct {
	order []uint64
	s     float64
}

func newPopularity(videos []uint64, s float64, seed uint64) popularity {
	order := slices.Clone(videos)
	rand.New(rand.NewPCG(seed, seed+2)).Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	return popularity{order: order, s: s}
}

// picks returns n videos picked by popularity, the same n for the same seed.
func (p popularity) picks(n int, seed uint64) []uint64 {
	z := rand.NewZipf(rand.New(rand.NewPCG(seed, seed+3)), p.s, 1, uint64(len(p.order)-1))
	videos := make([]uint64, n)
	for i := range videos {
		videos[i] = p.order[z.Uint64()]
	}
	return videos
}

// likePair is the visitor and the video of like number i: the visitor changes fastest, and the video
// moves on by one for every round of visitors. No pair repeats before visitors×videos likes, so every
// like inserts a row, and every video gets its share.
func likePair(i, visitors, videos int) (visitor, video int) {
	return i % visitors, (i%visitors + i/visitors) % videos
}

// call sends one request with an access token (none when token is "") and a JSON body (none when body
// is nil), and fails on any status but want. It reads the whole body, so that the connection is reused.
func call(ctx context.Context, client *http.Client, method, url, token string, body []byte, want int) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return err
	}
	if response.StatusCode != want {
		return fmt.Errorf("status %d", response.StatusCode)
	}
	return nil
}

// counted wraps send and keeps the most requests it ever had open at once in peak.
func counted(send indexedSend, peak *atomic.Int64) indexedSend {
	var open atomic.Int64
	return func(ctx context.Context, i int) error {
		n := open.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		defer open.Add(-1)
		return send(ctx, i)
	}
}

// runtimePeaks are the highest readings of the API's own gauges while a step ran.
type runtimePeaks struct {
	goroutines, heap, resident float64
	readings                   int
}

// watchRuntime reads the API's /metrics every interval until stop is closed and keeps the highest
// goroutine count and memory. Readings that fail are skipped; without a URL it returns at once.
func watchRuntime(ctx context.Context, client *http.Client, url string, interval time.Duration, stop <-chan struct{}) runtimePeaks {
	var peaks runtimePeaks
	if url == "" {
		return peaks
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if samples, err := scrape(ctx, client, url); err == nil {
			g, _ := metricSum(samples, goroutines)
			h, _ := metricSum(samples, heapInUse)
			r, _ := metricSum(samples, residentBytes)
			peaks.goroutines, peaks.heap, peaks.resident = max(peaks.goroutines, g), max(peaks.heap, h), max(peaks.resident, r)
			peaks.readings++
		}
		select {
		case <-stop:
			return peaks
		case <-ticker.C:
		}
	}
}

// ladderStep is one measured step of a ladder: what was due and what came back.
type ladderStep struct {
	observation
	target       int // requests per second
	samples      []timedSample
	summary      summary
	elapsed      time.Duration // from the first request due until the last came back
	lagP99       time.Duration // how late the load generator sent the requests (p99)
	peakInFlight int64
	peaks        runtimePeaks
	cpu          map[string]cpuStat
	overload     string // why the step was more than the API could take; "" when it was not
}

// runStep sends target requests per second for cfg.step after cfg.warmup at the same rate, watching
// MySQL, /metrics and the runtime gauges meanwhile. warm and send get the request's index.
func (cfg *capacityConfig) runStep(ctx context.Context, client *http.Client, target int, warm, send indexedSend) (ladderStep, error) {
	s := ladderStep{target: target}
	openLoopN(ctx, warm, perSecond(target, cfg.warmup), cfg.warmup, cfg.maxInFlight, time.Now())
	var peak atomic.Int64
	stop := make(chan struct{})
	peaks := make(chan runtimePeaks, 1)
	go func() { peaks <- watchRuntime(ctx, client, cfg.metrics, time.Second, stop) }()
	o, err := observe(ctx, &cfg.meter, client, func(ctx context.Context) error {
		start := time.Now()
		s.samples = openLoopN(ctx, counted(send, &peak), perSecond(target, cfg.step), cfg.step, cfg.maxInFlight, start)
		s.elapsed = time.Since(start)
		return nil
	})
	close(stop)
	s.peaks = <-peaks
	if err != nil {
		return s, err
	}
	s.observation, s.summary, s.peakInFlight = o, summarize(samplesOf(s.samples)), peak.Load()
	s.lagP99 = lagPercentile(s.samples, 0.99)
	s.overload = cfg.overloaded(target, s.summary, s.elapsed)
	return s, nil
}

// lagPercentile is the q-quantile of how late the requests went out.
func lagPercentile(samples []timedSample, q float64) time.Duration {
	lags := make([]time.Duration, len(samples))
	for i, s := range samples {
		lags[i] = s.lag
	}
	slices.Sort(lags)
	return percentile(lags, q)
}

// achieved is how many requests per second succeeded over the step.
func achieved(s summary, elapsed time.Duration) float64 {
	return float64(s.count-s.errors) / elapsed.Seconds()
}

// overloaded says why a step was more than the API could take, or "" if it was not: a p99 slower than
// stopP99, more than stopErrors of the requests failing, or fewer than minShare of the requests due per
// second succeeding per second.
func (cfg *capacityConfig) overloaded(target int, s summary, elapsed time.Duration) string {
	var why []string
	if s.p99 > cfg.stopP99 {
		why = append(why, fmt.Sprintf("p99 %s 毫秒，超过 %s", ms(s.p99), cfg.stopP99))
	}
	if s.count > 0 && float64(s.errors)/float64(s.count) > cfg.stopErrors {
		why = append(why, fmt.Sprintf("失败 %d 个，超过 %s%%", s.errors, formatNumber(cfg.stopErrors*100, 1)))
	}
	if rate := achieved(s, elapsed); rate < cfg.minShare*float64(target) {
		why = append(why, fmt.Sprintf("每秒只成功 %s 个，不到目标的 %s%%", formatNumber(rate, 0), formatNumber(cfg.minShare*100, 0)))
	}
	return strings.Join(why, "；")
}

// meets says whether a step met a latency objective: no failures, at least minShare of the target
// achieved, and the p99 within slo.
func (cfg *capacityConfig) meets(s summary, target int, elapsed time.Duration, slo time.Duration) bool {
	return s.errors == 0 && s.p99 <= slo && achieved(s, elapsed) >= cfg.minShare*float64(target)
}
