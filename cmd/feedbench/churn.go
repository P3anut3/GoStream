package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// "feedbench churn" measures the latest feed while videos are being published: guests read the first
// page at a fixed rate, and at the same time videos are published at each rate of a list, one step per
// rate. It shows what publishing does to the Redis timeline: how many reads the timeline answered
// directly, how many waited for a rebuild, how many rebuilds ran, and how long the reads took. The
// publishes go through the real endpoint (POST /videos), by users signed in the way the login endpoint
// does, with upload rows the benchmark adds to MySQL (the endpoint checks the row, not the file).
// "feedbench churn-limits" (churn_limits.go) raises the reads or the publishes step by step instead,
// until a step is more than the API can take.

// churnConfig is what "churn" and "churn-limits" share.
type churnConfig struct {
	api, metrics        string
	data                *sql.DB       // root on the API's database: the setup and the checks
	redis               *redis.Client // the API's Redis: the publishers' sessions
	secret              []byte        // the API's JWT_SECRET, to sign the publishers' access tokens
	schema              string
	publishers          int // signed-in users who publish, in turn
	limit               int // videos per feed page
	checkVideos         int // after every step, how many of the newest videos are checked against MySQL (0: none)
	readRate            int // churn: guest reads of the first page per second, in every step
	publishRates        []int
	step, warmup, pause time.Duration
	maxInFlight         int
}

// churnStep is one step: what the reads and the publishes saw, and what the timeline did.
type churnStep struct {
	readRate, publishRate int
	reads, publishes      summary
	start, end            time.Time          // the measured part
	elapsed               time.Duration      // from the first request due until the last came back
	readLagP99            time.Duration      // how late the load generator sent the reads (p99)
	peakReads             int64              // the most reads in flight at once
	timeline              map[string]float64 // the API's timeline reads during the step, by result
	rebuilds              map[string]float64 // the timeline rebuilds the API ran during the step, by result
	poolWaits             float64            // times the API waited for a free MySQL connection
	poolWaitSeconds       float64            // how long those waits took in all
	newest                string             // after the step: the newest videos against MySQL ("" when not checked)
	cpu                   map[string]cpuStat // churn-limits: docker stats during the step
	overload              string             // churn-limits: why the step was more than the API could take
}

func runChurn(args []string) error {
	cfg := &churnConfig{}
	flags := flag.NewFlagSet("churn", flag.ContinueOnError)
	var redisAddr, rates string
	cfg.flags(flags, &redisAddr)
	flags.IntVar(&cfg.publishers, "publishers", 300, "signed-in users who publish, in turn (the API lets each write 60 times a minute)")
	flags.IntVar(&cfg.readRate, "read-rate", 2000, "guest reads of the first page per second, in every step")
	flags.StringVar(&rates, "publish-rates", "0,1,5,20,50", "publishes per second, one step each")
	flags.DurationVar(&cfg.pause, "pause", 2*time.Second, "rest after every step")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(redisAddr, rates); err != nil {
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
	steps := make([]churnStep, 0, len(cfg.publishRates))
	for _, rate := range cfg.publishRates {
		fmt.Fprintf(os.Stderr, "churn: %d reads and %d publishes a second\n", cfg.readRate, rate)
		step, err := cfg.publishingStep(ctx, client, pub, cfg.readRate, rate)
		if err != nil {
			return err
		}
		steps = append(steps, step)
		time.Sleep(cfg.pause)
	}
	writeChurnReport(os.Stdout, cfg, steps)
	return nil
}

// flags adds the flags both commands share.
func (cfg *churnConfig) flags(flags *flag.FlagSet, redisAddr *string) {
	flags.StringVar(&cfg.api, "api", "", "base URL of the API")
	flags.StringVar(&cfg.metrics, "api-metrics", "", "/metrics URL of the API, for the timeline's counters")
	flags.StringVar(redisAddr, "redis", "", "address of the API's Redis (password in FEEDBENCH_REDIS_PASSWORD)")
	flags.StringVar(&cfg.schema, "database", "gostream", "the API's database")
	flags.IntVar(&cfg.limit, "limit", 10, "videos per feed page")
	flags.IntVar(&cfg.checkVideos, "check-videos", 500, "after every step, walk the feed as a guest and check this many of the newest videos against MySQL (0: no check)")
	flags.DurationVar(&cfg.step, "step", 20*time.Second, "length of a measured step")
	flags.DurationVar(&cfg.warmup, "warmup", 3*time.Second, "unmeasured load at the step's rates before every step")
	flags.IntVar(&cfg.maxInFlight, "max-in-flight", 4000, "most requests each open loop keeps open at once")
}

// checkShared validates what both commands share.
func (cfg *churnConfig) checkShared(redisAddr string) error {
	if cfg.api == "" || cfg.metrics == "" || redisAddr == "" {
		return errors.New("-api, -api-metrics and -redis are required")
	}
	if !schemaName.MatchString(cfg.schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	if cfg.limit < 1 || cfg.maxInFlight < 1 || cfg.checkVideos < 0 {
		return errors.New("-limit and -max-in-flight must be at least 1, -check-videos at least 0")
	}
	if cfg.step <= 0 || cfg.warmup < 0 || cfg.pause < 0 {
		return errors.New("-step must be positive, -warmup and -pause at least 0")
	}
	return nil
}

// publishersFor checks that publishers users keep up busiest publishes a second: the API lets every
// user write 60 times a minute, and each may use at most half of that.
func publishersFor(busiest, publishers int) error {
	if busiest*60 > publishers*30 {
		return fmt.Errorf("%d publishes a second need -publishers %d or more: each may write 60 times a minute", busiest, (busiest*60+29)/30)
	}
	return nil
}

// check validates the flags of "churn".
func (cfg *churnConfig) check(redisAddr, rates string) error {
	if err := cfg.checkShared(redisAddr); err != nil {
		return err
	}
	if cfg.publishers < 1 || cfg.readRate < 1 {
		return errors.New("-publishers and -read-rate must be at least 1")
	}
	var err error
	if cfg.publishRates, err = parseCounts(rates); err != nil {
		return fmt.Errorf("-publish-rates: %w", err)
	}
	if !slices.IsSorted(cfg.publishRates) || len(slices.Compact(slices.Clone(cfg.publishRates))) != len(cfg.publishRates) {
		return errors.New("-publish-rates must go up")
	}
	return publishersFor(cfg.publishRates[len(cfg.publishRates)-1], cfg.publishers)
}

// open connects to MySQL (as root, on the API's database) and to Redis, and reads the secret; close
// releases them.
func (cfg *churnConfig) open(redisAddr string) (func(), error) {
	if cfg.secret = []byte(os.Getenv("FEEDBENCH_JWT_SECRET")); len(cfg.secret) == 0 {
		return nil, errors.New("set FEEDBENCH_JWT_SECRET to the API's JWT_SECRET")
	}
	var err error
	if cfg.data, err = openMySQL(cfg.schema); err != nil {
		return nil, err
	}
	cfg.redis = redis.NewClient(&redis.Options{Addr: redisAddr, Password: os.Getenv("FEEDBENCH_REDIS_PASSWORD")})
	return func() { cfg.redis.Close(); cfg.data.Close() }, nil
}

// publishing is what the publishes of a run need: the publishers, logged in, and how many uploads the
// run has added so far.
type publishing struct {
	publishers []uint64
	sessions   []string
	run        int64 // the run's start time: it keeps the uploads' names unique when a database is used twice
	added      int
}

// preparePublishers adds, unless an earlier run did, the publishers: users nobody can log in as with a
// password. Then it logs every publisher in with a fresh session.
func (cfg *churnConfig) preparePublishers(ctx context.Context, now time.Time) (*publishing, error) {
	videos, err := countRows(ctx, cfg.data, "SELECT COUNT(*) FROM videos")
	if err != nil {
		return nil, err
	}
	if videos == 0 {
		return nil, errors.New("no videos: seed the database first")
	}
	existing, err := countRows(ctx, cfg.data, `SELECT COUNT(*) FROM users WHERE username LIKE 'publisher\_%'`)
	if err != nil {
		return nil, err
	}
	switch {
	case existing == 0:
		rows := make([][]any, cfg.publishers)
		for i := range rows {
			rows[i] = []any{fmt.Sprintf("publisher_%06d", i+1), "!", now.Truncate(time.Second)}
		}
		if err := insertRows(ctx, cfg.data, "INSERT INTO users (username, password_hash, created_at) VALUES ", 3, rows); err != nil {
			return nil, err
		}
	case existing != cfg.publishers:
		return nil, fmt.Errorf("the database has %d publishers, not %d: start from a fresh one", existing, cfg.publishers)
	}
	pub := &publishing{run: now.Unix()}
	if pub.publishers, err = ids(ctx, cfg.data, `SELECT id FROM users WHERE username LIKE 'publisher\_%' ORDER BY id`); err != nil {
		return nil, err
	}
	if pub.sessions, err = createSessions(ctx, cfg.redis, pub.publishers); err != nil {
		return nil, err
	}
	return pub, nil
}

// addUploads adds n upload rows waiting to be published, upload i owned by publisher i mod publishers,
// and returns their saved names in that order.
func (cfg *churnConfig) addUploads(ctx context.Context, pub *publishing, n int) ([]string, error) {
	uploads := make([]string, n)
	rows := make([][]any, n)
	for i := range uploads {
		uploads[i] = fmt.Sprintf("churn-%d-%07d.mp4", pub.run, pub.added+i)
		rows[i] = []any{pub.publishers[i%len(pub.publishers)], uploads[i], "video", "pending"}
	}
	if n > 0 {
		if err := insertRows(ctx, cfg.data, "INSERT INTO uploads (user_id, saved_name, file_type, status) VALUES ", 4, rows); err != nil {
			return nil, err
		}
	}
	pub.added += n
	return uploads, nil
}

// publishingStep runs one step with readRate reads and publishRate publishes a second: it adds the
// uploads the step's publishes take, warm-up included, and signs fresh access tokens (they last 15
// minutes, and a run takes longer).
func (cfg *churnConfig) publishingStep(ctx context.Context, client *http.Client, pub *publishing, readRate, publishRate int) (churnStep, error) {
	uploads, err := cfg.addUploads(ctx, pub, perSecond(publishRate, cfg.warmup)+perSecond(publishRate, cfg.step))
	if err != nil {
		return churnStep{}, err
	}
	tokens, err := signTokens(pub.publishers, pub.sessions, cfg.secret)
	if err != nil {
		return churnStep{}, err
	}
	return cfg.runStep(ctx, client, readRate, publishRate, cfg.publish(client, tokens, uploads))
}

// publish returns the send of a step's publishes. Each takes the next upload (counted over the warm-up
// and the measured part together), publishes it as the publisher who owns it, upload i with token i
// mod tokens, and fails unless the API answers 201.
func (cfg *churnConfig) publish(client *http.Client, tokens, uploads []string) indexedSend {
	var next atomic.Int64
	return func(ctx context.Context, _ int) error {
		i := int(next.Add(1)) - 1
		if i >= len(uploads) {
			return errors.New("no upload left")
		}
		body, err := json.Marshal(map[string]string{"title": fmt.Sprintf("churn %s", uploads[i]), "play_url": "/media/videos/" + uploads[i], "cover_url": "/cover.svg"})
		if err != nil {
			return err
		}
		return call(ctx, client, http.MethodPost, cfg.api+"/videos", tokens[i%len(tokens)], body, http.StatusCreated)
	}
}

// runStep sends reads at readRate and publishes at publishRate, first for cfg.warmup unmeasured, then
// for cfg.step, and reads the API's counters on /metrics before and after the measured part. Then,
// with MySQL, it checks the newest videos; a check that fails is noted, not returned.
func (cfg *churnConfig) runStep(ctx context.Context, client *http.Client, readRate, publishRate int, publish indexedSend) (churnStep, error) {
	step := churnStep{readRate: readRate, publishRate: publishRate}
	read := request(client, http.MethodGet, fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit), nil, http.StatusOK)
	cfg.load(ctx, readRate, publishRate, cfg.warmup, read, publish)
	before, err := scrape(ctx, client, cfg.metrics)
	if err != nil {
		return step, err
	}
	var peak atomic.Int64
	step.start = time.Now()
	reads, publishes := cfg.load(ctx, readRate, publishRate, cfg.step, counted(read, &peak), publish)
	step.end = time.Now()
	step.elapsed = step.end.Sub(step.start)
	after, err := scrape(ctx, client, cfg.metrics)
	if err != nil {
		return step, err
	}
	step.reads, step.publishes = summarize(samplesOf(reads)), summarize(samplesOf(publishes))
	step.readLagP99, step.peakReads = lagPercentile(reads, 0.99), peak.Load()
	step.timeline = subtract(counterValues(after, readsMetric, "result"), counterValues(before, readsMetric, "result"))
	step.rebuilds = subtract(counterValues(after, rebuildsMetric, "result"), counterValues(before, rebuildsMetric, "result"))
	waitsBefore, _ := metricSum(before, poolWaits)
	waitsAfter, _ := metricSum(after, poolWaits)
	secondsBefore, _ := metricSum(before, poolWaitSeconds)
	secondsAfter, _ := metricSum(after, poolWaitSeconds)
	step.poolWaits, step.poolWaitSeconds = waitsAfter-waitsBefore, secondsAfter-secondsBefore
	if cfg.data != nil && cfg.checkVideos > 0 {
		check, err := cfg.checkNewest(ctx, client)
		if err != nil {
			step.newest = "没查成：" + errorKind(err)
		} else {
			step.newest = check.String()
		}
	}
	return step, nil
}

// newestCheck compares the newest videos a guest sees with MySQL's newest, in the same order.
type newestCheck struct {
	missing int  // among MySQL's newest, but not shown
	extra   int  // shown, but not among MySQL's newest
	inOrder bool // the same videos in the same order
}

func (c newestCheck) String() string {
	switch {
	case c.inOrder:
		return "一致"
	case c.missing == 0 && c.extra == 0:
		return "顺序不一样"
	case c.missing == c.extra:
		return fmt.Sprintf("漏了 %d 个", c.missing)
	}
	return fmt.Sprintf("漏了 %d 个、多了 %d 个", c.missing, c.extra)
}

// checkNewest walks the latest feed as a guest, page after page, until it has cfg.checkVideos videos or
// the feed ends, and compares them with MySQL's newest (by publish time, then ID, both descending).
// Every publish has come back by now, so the timeline must already show them: a timeline that answers
// fast but leaves new videos out would pass every other column of the report. Walking the pages rather
// than the first page only also finds a video missing further down.
func (cfg *churnConfig) checkNewest(ctx context.Context, client *http.Client) (newestCheck, error) {
	var shown []uint64
	cursor := ""
	for len(shown) < cfg.checkVideos {
		page, err := cfg.feedPage(ctx, client, cursor)
		if err != nil {
			return newestCheck{}, err
		}
		for _, video := range page.Videos {
			shown = append(shown, video.ID)
		}
		if !page.HasMore || page.NextCursor == "" || len(page.Videos) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	shown = shown[:min(len(shown), cfg.checkVideos)]
	newest, err := ids(ctx, cfg.data, fmt.Sprintf("SELECT id FROM videos ORDER BY created_at DESC, id DESC LIMIT %d", cfg.checkVideos))
	if err != nil {
		return newestCheck{}, err
	}
	check := newestCheck{inOrder: slices.Equal(shown, newest)}
	for _, id := range newest {
		if !slices.Contains(shown, id) {
			check.missing++
		}
	}
	for _, id := range shown {
		if !slices.Contains(newest, id) {
			check.extra++
		}
	}
	return check, nil
}

// feedPage is one page of a feed.
type feedPage struct {
	Videos []struct {
		ID uint64 `json:"id"`
	} `json:"videos"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

// feedPage reads the page after cursor ("" for the first) as a guest.
func (cfg *churnConfig) feedPage(ctx context.Context, client *http.Client, cursor string) (feedPage, error) {
	target := fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit)
	if cursor != "" {
		target += "&cursor=" + url.QueryEscape(cursor)
	}
	return readFeedPage(ctx, client, target, "")
}

// readFeedPage reads one page of a feed from target, with an access token ("" as a guest).
func readFeedPage(ctx context.Context, client *http.Client, target, token string) (feedPage, error) {
	var page feedPage
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return page, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(req)
	if err != nil {
		return page, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return page, fmt.Errorf("status %d", response.StatusCode)
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		return page, fmt.Errorf("feed page: %w", err)
	}
	return page, nil
}

// load sends reads at readRate and publishes at publishRate for d, the two open loops starting
// together, and returns once every request has come back.
func (cfg *churnConfig) load(ctx context.Context, readRate, publishRate int, d time.Duration, read, publish indexedSend) (reads, publishes []timedSample) {
	start := time.Now()
	var wg sync.WaitGroup
	if n := perSecond(publishRate, d); n > 0 {
		wg.Go(func() { publishes = openLoopN(ctx, publish, n, d, cfg.maxInFlight, start) })
	}
	reads = openLoopN(ctx, read, perSecond(readRate, d), d, cfg.maxInFlight, start)
	wg.Wait()
	return reads, publishes
}

// The timeline's read results, in the order the report shows them.
var timelineResults = []string{"hit", "rebuilt", "fallback", "error"}

// timelineCells prints a step's timeline reads by result, each with its share, and its rebuilds.
func timelineCells(s churnStep) string {
	total := 0.0
	for _, n := range s.timeline {
		total += n
	}
	cells := make([]string, 0, len(timelineResults)+1)
	for _, result := range timelineResults {
		cells = append(cells, share(s.timeline[result], total))
	}
	rebuilds := 0.0
	for _, n := range s.rebuilds {
		rebuilds += n
	}
	return strings.Join(append(cells, formatNumber(rebuilds, 0)), " | ")
}

// newestCell prints the check after a step.
func newestCell(s churnStep) string {
	if s.newest == "" {
		return "没查"
	}
	return s.newest
}

// timelineNotes explains the timeline's columns and the check.
func timelineNotes(w io.Writer, cfg *churnConfig) {
	fmt.Fprintln(w, "- 时间线的四列来自 API 的 `gostream_feed_timeline_reads_total{result}` 在测量前后相减：直接答出是 hit，等重建是 rebuilt（时间线不在，等它从 MySQL 重建好），回 MySQL 是 fallback，出错是 error。重建次数来自 `gostream_feed_timeline_rebuilds_total`：同一时刻很多请求没命中，一个进程只重建一次。")
	fmt.Fprintf(w, "- 每一级测完，游客从第一页往下翻，取最新的 %d 个视频，和 MySQL 里按发布时间、ID 倒序的前 %d 个逐个比对。答得快、却漏掉新视频的时间线，前面几列看不出来，要靠这一列。\n", cfg.checkVideos, cfg.checkVideos)
	fmt.Fprintln(w, "- 延迟从请求该发出的时刻算起（开环），失败的请求不算延迟，只计数。")
}

// failureNotes lists a step's failures by kind, and says when the load generator fell behind; it
// reports whether it wrote anything.
func failureNotes(w io.Writer, what string, s churnStep, maxInFlight int) bool {
	wrote := false
	for _, kinds := range []struct {
		what  string
		kinds map[string]int
	}{{"首页", s.reads.errorKinds}, {"发布", s.publishes.errorKinds}} {
		if len(kinds.kinds) == 0 {
			continue
		}
		var parts []string
		for _, kind := range slices.Sorted(maps.Keys(kinds.kinds)) {
			parts = append(parts, fmt.Sprintf("%s %d 个", kind, kinds.kinds[kind]))
		}
		fmt.Fprintf(w, "- %s，%s的失败：%s\n", what, kinds.what, strings.Join(parts, "，"))
		wrote = true
	}
	if s.readLagP99 > generatorLagLimit && s.peakReads < int64(maxInFlight) {
		fmt.Fprintf(w, "- %s，压测程序发首页请求的 p99 晚了 %s 毫秒：瓶颈可能在压测程序。\n", what, ms(s.readLagP99))
		wrote = true
	}
	return wrote
}

func writeChurnReport(w io.Writer, cfg *churnConfig, steps []churnStep) {
	fmt.Fprintln(w, "## 边发布边读")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "游客每秒读 %d 次首页第一页（`GET /feed?limit=%d`），同时每秒发布不同数量的视频：%d 个登录用户轮流发，走真实的发布接口（`POST /videos`）。每一档先按同样的速度预热 %s，再测 %s。\n\n",
		cfg.readRate, cfg.limit, cfg.publishers, cfg.warmup, cfg.step)
	fmt.Fprintf(w, "| 每秒发布 | 首页 p50（毫秒） | p90 | p99 | 首页失败 | 时间线直接答出 | 等重建 | 回 MySQL | 出错 | 重建次数 | 发布 p50（毫秒） | 发布 p99 | 发布失败 | 测完前 %d 个和 MySQL |\n", cfg.checkVideos)
	fmt.Fprintln(w, "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range steps {
		publishP50, publishP99 := "-", "-"
		if s.publishes.count > s.publishes.errors {
			publishP50, publishP99 = ms(s.publishes.p50), ms(s.publishes.p99)
		}
		fmt.Fprintf(w, "| %d | %s | %s | %s | %d / %d | %s | %s | %s | %d / %d | %s |\n",
			s.publishRate, ms(s.reads.p50), ms(s.reads.p90), ms(s.reads.p99), s.reads.errors, s.reads.count,
			timelineCells(s), publishP50, publishP99, s.publishes.errors, s.publishes.count, newestCell(s))
	}
	fmt.Fprintln(w)
	timelineNotes(w, cfg)
	for _, s := range steps {
		failureNotes(w, fmt.Sprintf("每秒发布 %d 那一档", s.publishRate), s, cfg.maxInFlight)
	}
	fmt.Fprintln(w)
}

// share prints n and its share of total, such as "1234（98.7%）", or "0" when n is 0.
func share(n, total float64) string {
	if n == 0 || total == 0 {
		return formatNumber(n, 0)
	}
	return fmt.Sprintf("%s（%s%%）", formatNumber(n, 0), formatNumber(n/total*100, 1))
}
