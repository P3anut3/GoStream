package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// "feedbench following" measures the following feed for readers who follow few and many authors: how many
// first pages per second the API answers, and how long one page takes. Every group of readers follows its
// own number of authors, picked at random among those with videos; the readers are signed in the way the
// login endpoint does. Afterwards the first pages of some readers are compared with MySQL, read the plain
// way (all the videos of the followed authors, sorted): a feed that is fast but shows the wrong videos
// would pass every other column of the report.

type followingConfig struct {
	meter
	api              string
	redis            *redis.Client // the API's Redis: the readers' sessions
	data             *sql.DB       // root on the API's database: the setup and the check
	secret           []byte        // the API's JWT_SECRET, to sign the readers' access tokens
	groups           []int         // how many authors the readers of each group follow
	readers          int           // readers in each group
	concurrency      []int         // requests at once, one closed loop each
	limit            int           // videos per page
	duration, warmup time.Duration // of a measured loop, and of the unmeasured load before it
	rounds           int
	checkReaders     int // readers of each group whose first pages are compared with MySQL (0: none)
	checkPages       int // and how many pages of each
	seed             uint64
}

// readerGroup is the readers who follow the same number of authors, and their sessions.
type readerGroup struct {
	follows  int
	readers  []uint64
	sessions []string
}

// followingResult is one closed loop: one group, one number of requests at once, one round.
type followingResult struct {
	observation
	follows, concurrency, round int
	summary                     summary
	elapsed                     time.Duration
	apiCPU, redisCPU            float64 // CPU time each used meanwhile, in milliseconds; NaN when unknown
}

func (r followingResult) requests() float64 { return float64(r.summary.count) }

// followingRun is everything one run measured.
type followingRun struct {
	goVersion                       string
	cpus                            int
	settings                        mysqlSettings
	setup                           time.Duration // adding the readers and their follows, and logging them in
	users, authors, videos, follows int
	results                         []followingResult
	checked, wrong                  int // pages compared with MySQL, and how many of them differed
}

func runFollowing(args []string) error {
	flags := flag.NewFlagSet("following", flag.ContinueOnError)
	cfg := &followingConfig{}
	var redisAddr, groups, concurrency string
	flags.StringVar(&cfg.api, "api", "", "base URL of the API")
	flags.StringVar(&cfg.metrics, "api-metrics", "", "/metrics URL of the API (empty: the API's CPU is unknown)")
	flags.StringVar(&redisAddr, "redis", "", "address of the API's Redis (password in FEEDBENCH_REDIS_PASSWORD)")
	flags.StringVar(&cfg.schema, "database", "gostream", "the API's database")
	flags.StringVar(&cfg.mysqlUser, "mysql-user", "gostream", "the API's MySQL user, whose statements are counted")
	flags.StringVar(&groups, "groups", "20,200,1000", "how many authors the readers of each group follow")
	flags.IntVar(&cfg.readers, "readers", 200, "readers in each group")
	flags.StringVar(&concurrency, "concurrency", "1,64", "requests at once, one closed loop each")
	flags.IntVar(&cfg.limit, "limit", 10, "videos per page")
	flags.DurationVar(&cfg.duration, "duration", 3*time.Second, "length of a measured loop")
	flags.DurationVar(&cfg.warmup, "warmup", 500*time.Millisecond, "unmeasured load before every measured loop")
	flags.IntVar(&cfg.rounds, "rounds", 3, "rounds of every loop")
	flags.IntVar(&cfg.checkReaders, "check-readers", 20, "after the rounds, compare the first pages of this many readers of each group with MySQL (0: no check)")
	flags.IntVar(&cfg.checkPages, "check-pages", 3, "how many pages of each of them")
	flags.Uint64Var(&cfg.seed, "seed", 1, "random seed: the same seed gives the same follows")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(redisAddr, groups, concurrency); err != nil {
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
	run, err := cfg.run(context.Background(), benchClient(), os.Stderr)
	if err != nil {
		return err
	}
	writeFollowingReport(os.Stdout, cfg, run)
	return nil
}

// check validates the flags and parses the lists.
func (cfg *followingConfig) check(redisAddr, groups, concurrency string) error {
	if cfg.api == "" || redisAddr == "" {
		return errors.New("-api and -redis are required")
	}
	if !schemaName.MatchString(cfg.schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	var err error
	if cfg.groups, err = parseSteps("-groups", groups); err != nil {
		return err
	}
	if cfg.concurrency, err = parseSteps("-concurrency", concurrency); err != nil {
		return err
	}
	if cfg.readers < 1 || cfg.limit < 1 || cfg.rounds < 1 || cfg.checkReaders < 0 || cfg.checkPages < 1 {
		return errors.New("-readers, -limit, -rounds and -check-pages must be at least 1, -check-readers at least 0")
	}
	if cfg.duration <= 0 || cfg.warmup < 0 {
		return errors.New("-duration must be positive, -warmup at least 0")
	}
	return nil
}

// run adds the readers, measures every group and compares the pages.
func (cfg *followingConfig) run(ctx context.Context, client *http.Client, progress io.Writer) (*followingRun, error) {
	run := &followingRun{goVersion: runtime.Version(), cpus: runtime.NumCPU()}
	if err := enableStatementCPU(ctx, cfg.stats); err != nil {
		return nil, fmt.Errorf("turn on the CPU time of statements: %w", err)
	}
	var err error
	if run.settings, err = readSettings(ctx, cfg.stats); err != nil {
		return nil, err
	}
	start := time.Now()
	groups, err := cfg.prepareReaders(ctx, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	run.setup = time.Since(start)
	err = cfg.data.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(DISTINCT author_id) FROM videos), (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM follows)").
		Scan(&run.users, &run.authors, &run.videos, &run.follows)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "%d readers ready, logged in, in %s\n", cfg.readers*len(groups), run.setup.Round(time.Millisecond))
	for round := 1; round <= cfg.rounds; round++ {
		for _, group := range groups {
			// Access tokens last 15 minutes: fresh ones for every group in every round.
			tokens, err := signTokens(group.readers, group.sessions, cfg.secret)
			if err != nil {
				return nil, err
			}
			send := request(client, http.MethodGet, cfg.pageURL(""), tokens, http.StatusOK)
			for _, workers := range cfg.concurrency {
				claimLoop(ctx, send, math.MaxInt, workers, cfg.warmup)
				r := followingResult{follows: group.follows, concurrency: workers, round: round}
				var samples []sample
				o, err := observe(ctx, &cfg.meter, client, func(ctx context.Context) error {
					apiBefore, redisBefore := cfg.cpuTimes(ctx, client)
					samples, r.elapsed, _ = claimLoop(ctx, send, math.MaxInt, workers, cfg.duration)
					apiAfter, redisAfter := cfg.cpuTimes(ctx, client)
					r.apiCPU, r.redisCPU = apiAfter-apiBefore, redisAfter-redisBefore
					return nil
				})
				if err != nil {
					return nil, fmt.Errorf("readers of %d authors, %d at once, round %d: %w", group.follows, workers, round, err)
				}
				r.observation, r.summary = o, summarize(samples)
				fmt.Fprintf(progress, "round %d, following %4d, %3d at once: %6.0f/s ok, %d errors, p50 %s ms, p99 %s ms\n",
					round, r.follows, workers, achieved(r.summary, r.elapsed), r.summary.errors, ms(r.summary.p50), ms(r.summary.p99))
				run.results = append(run.results, r)
			}
		}
	}
	for _, group := range groups {
		checked, wrong, err := cfg.comparePages(ctx, client, group)
		if err != nil {
			return nil, err
		}
		run.checked, run.wrong = run.checked+checked, run.wrong+wrong
	}
	return run, nil
}

// prepareReaders adds the readers of every group (users nobody can log in as with a password), lets each
// follow its own random authors, and logs them all in. It refuses a database that has readers already.
func (cfg *followingConfig) prepareReaders(ctx context.Context, now time.Time) ([]readerGroup, error) {
	existing, err := countRows(ctx, cfg.data, `SELECT COUNT(*) FROM users WHERE username LIKE 'reader\_%'`)
	if err != nil {
		return nil, err
	}
	if existing > 0 {
		return nil, fmt.Errorf("the database already has %d readers: start from a fresh one", existing)
	}
	authors, err := ids(ctx, cfg.data, "SELECT DISTINCT author_id FROM videos ORDER BY author_id")
	if err != nil {
		return nil, err
	}
	if most := cfg.groups[len(cfg.groups)-1]; most > len(authors) {
		return nil, fmt.Errorf("%d authors have videos, fewer than the %d a reader should follow: seed more", len(authors), most)
	}
	rng := rand.New(rand.NewPCG(cfg.seed, cfg.seed+4))
	groups := make([]readerGroup, len(cfg.groups))
	for g, follows := range cfg.groups {
		users := make([][]any, cfg.readers)
		for i := range users {
			users[i] = []any{fmt.Sprintf("reader_%d_%05d", follows, i+1), "!", now.Truncate(time.Second)}
		}
		if err := insertRows(ctx, cfg.data, "INSERT INTO users (username, password_hash, created_at) VALUES ", 3, users); err != nil {
			return nil, err
		}
		group := readerGroup{follows: follows}
		if group.readers, err = ids(ctx, cfg.data, fmt.Sprintf(`SELECT id FROM users WHERE username LIKE 'reader\_%d\_%%' ORDER BY id`, follows)); err != nil {
			return nil, err
		}
		rows := make([][]any, 0, len(group.readers)*follows)
		for _, reader := range group.readers {
			// The first follows authors of a fresh shuffle: distinct authors for every reader.
			for i := range follows {
				j := i + rng.IntN(len(authors)-i)
				authors[i], authors[j] = authors[j], authors[i]
				rows = append(rows, []any{reader, authors[i]})
			}
		}
		if err := insertRowsAtOnce(ctx, cfg.data, "INSERT INTO follows (follower_id, followee_id) VALUES ", 2, rows); err != nil {
			return nil, err
		}
		if group.sessions, err = createSessions(ctx, cfg.redis, group.readers); err != nil {
			return nil, err
		}
		groups[g] = group
	}
	_, err = cfg.data.ExecContext(ctx, "ANALYZE TABLE users, follows")
	return groups, err
}

// pageURL is the following feed's page after cursor ("" for the first).
func (cfg *followingConfig) pageURL(cursor string) string {
	target := fmt.Sprintf("%s/feed/following?limit=%d", cfg.api, cfg.limit)
	if cursor != "" {
		target += "&cursor=" + url.QueryEscape(cursor)
	}
	return target
}

// comparePages walks the first pages of some readers of a group and compares them with MySQL.
func (cfg *followingConfig) comparePages(ctx context.Context, client *http.Client, group readerGroup) (checked, wrong int, err error) {
	n := min(cfg.checkReaders, len(group.readers))
	tokens, err := signTokens(group.readers[:n], group.sessions[:n], cfg.secret)
	if err != nil {
		return 0, 0, err
	}
	for i, token := range tokens {
		want, err := ids(ctx, cfg.data, fmt.Sprintf(`SELECT v.id FROM videos AS v JOIN follows AS f ON f.followee_id = v.author_id
			WHERE f.follower_id = %d ORDER BY v.created_at DESC, v.id DESC LIMIT %d`, group.readers[i], cfg.checkPages*cfg.limit))
		if err != nil {
			return checked, wrong, err
		}
		cursor := ""
		for range cfg.checkPages {
			page, err := readFeedPage(ctx, client, cfg.pageURL(cursor), token)
			if err != nil {
				return checked, wrong, fmt.Errorf("a page of a reader of %d authors: %w", group.follows, err)
			}
			shown := make([]uint64, len(page.Videos))
			for j, video := range page.Videos {
				shown[j] = video.ID
			}
			due := want[:min(cfg.limit, len(want))]
			want = want[len(due):]
			checked++
			if !slices.Equal(shown, due) {
				wrong++
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}
	return checked, wrong, nil
}

// cpuTimes reads how much CPU time the API and Redis have used since they started, in milliseconds: from
// the API's /metrics and from Redis' INFO. The difference around a loop is exact, while docker stats has a
// reading only every 2 seconds. NaN stands for a number that cannot be read.
func (cfg *followingConfig) cpuTimes(ctx context.Context, client *http.Client) (api, redisServer float64) {
	api, redisServer = math.NaN(), math.NaN()
	if cfg.metrics != "" {
		if samples, err := scrape(ctx, client, cfg.metrics); err == nil {
			if seconds, ok := metricSum(samples, "process_cpu_seconds_total"); ok {
				api = seconds * 1000
			}
		}
	}
	if info, err := cfg.redis.Info(ctx, "cpu").Result(); err == nil {
		if seconds, ok := redisCPUTime(info); ok {
			redisServer = seconds * 1000
		}
	}
	return api, redisServer
}

// redisCPUTime adds up the seconds Redis itself used, in the kernel and outside it, from its INFO text.
func redisCPUTime(info string) (total float64, ok bool) {
	found := 0
	for line := range strings.Lines(info) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		if name != "used_cpu_sys" && name != "used_cpu_user" {
			continue
		}
		if seconds, err := strconv.ParseFloat(value, 64); err == nil {
			total += seconds
			found++
		}
	}
	return total, found == 2
}

// writeFollowingReport prints the run as Markdown: the parameters, a table with a row per group and
// number of requests at once (medians over the rounds), and the comparison with MySQL.
func writeFollowingReport(w io.Writer, cfg *followingConfig, run *followingRun) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	s := run.settings
	p("## 参数")
	p("")
	p("- 数据：users %d 行，videos %d 行（%d 个作者），follows %d 行；加读者、关注和会话用了 %s",
		run.users, run.videos, run.authors, run.follows, run.setup.Round(time.Millisecond))
	p("- 读者：每组 %d 个，各组的人分别关注 %s 个作者（从发过视频的作者里随机挑，每个人不一样）；会话和 access token 由压测程序直接建好，不走登录接口",
		cfg.readers, joinInts(cfg.groups))
	p("- 每一轮：每组读者轮流请求 `GET /feed/following?limit=%d` 的第一页，闭环（前一个回来才发下一个），同时 %s 个，每次 %s，之前预热 %s 不计入；一共 %d 轮",
		cfg.limit, joinInts(cfg.concurrency), cfg.duration, cfg.warmup, cfg.rounds)
	p("- MySQL %s：缓冲池 %d MiB，隔离级别 %s，时区 %s；performance_schema 打开了语句的 CPU 统计", s.version, s.bufferPool>>20, s.isolation, s.timeZone)
	p("- 压测程序：%s，看到 %d 个 CPU，和被测的服务在同一台机器上，会抢 CPU", run.goVersion, run.cpus)
	p("- 延迟的单位都是毫秒；失败的请求只计数，不算进延迟。表里是各轮的中位数，括号里是最低和最高的一轮")
	p("- 每页的 CPU：MySQL 是 performance_schema 记的这一轮里 API 发的语句一共用掉的 CPU，API 和 Redis 是进程自己记的累计 CPU 在这一轮前后的差，都除以请求数")
	p("")
	p("## 关注流的第一页")
	p("")
	p("| 关注的作者 | 同时的请求 | 每秒完成 | p50 | p99 | 失败 | 每页读的行和索引项 | 每页 MySQL 的 CPU | 每页 API 的 CPU | 每页 Redis 的 CPU |")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, follows := range cfg.groups {
		for _, workers := range cfg.concurrency {
			var rs []followingResult
			for _, r := range run.results {
				if r.follows == follows && r.concurrency == workers {
					rs = append(rs, r)
				}
			}
			show := func(f func(followingResult) float64, format func(float64) string) string {
				return spreadBy(rs, f, format)
			}
			p("| %s |", strings.Join([]string{
				fmt.Sprint(follows), fmt.Sprint(workers),
				show(func(r followingResult) float64 { return achieved(r.summary, r.elapsed) }, decimals(0)),
				show(func(r followingResult) float64 { return msOf(r.summary.p50) }, formatMS),
				show(func(r followingResult) float64 { return msOf(r.summary.p99) }, formatMS),
				show(func(r followingResult) float64 { return float64(r.summary.errors) }, decimals(0)),
				show(func(r followingResult) float64 { return statusPer(r.observation, rowsRead, r.requests()) }, decimals(0)),
				show(func(r followingResult) float64 { return per(digestSum(r.observation, digestCPU), r.requests()) }, formatMS),
				show(func(r followingResult) float64 { return per(r.apiCPU, r.requests()) }, formatMS),
				show(func(r followingResult) float64 { return per(r.redisCPU, r.requests()) }, formatMS),
			}, " | "))
		}
	}
	p("")
	kinds := map[string]int{}
	for _, r := range run.results {
		for kind, n := range r.summary.errorKinds {
			kinds[kind] += n
		}
	}
	if len(kinds) > 0 {
		p("失败的请求：%s", formatKinds(kinds))
		p("")
	}
	p("## 内容对不对")
	p("")
	switch {
	case run.checked == 0:
		p("- 没有比（-check-readers 0）")
	case run.wrong == 0:
		p("- 测完以后，每组取 %d 个读者，各翻 %d 页，和直接查 MySQL 的结果（把关注的作者的视频全部读出来排序）比：%d 页全部一致",
			min(cfg.checkReaders, cfg.readers), cfg.checkPages, run.checked)
	default:
		p("- **不对**：测完以后，和直接查 MySQL 的结果比了 %d 页，有 %d 页不一样", run.checked, run.wrong)
	}
	p("")
}
