// Command feedbench measures the API and prints Markdown reports. "run" compares the latest feed
// (GET /feed) of two APIs, one with the Redis timeline and one without (scripts/feed-benchmark.sh).
// "hot" measures one hot video: how its growing likes slow the pages that count them, how many likes
// per second it takes, and a minute of 100,000 likes; "drain" then times the worker catching up with
// the notifications (scripts/hot-benchmark.sh). "ramp" raises the load on one endpoint at a time,
// step by step, until it is more than the endpoint can take, and "mix" does the same with many kinds of
// request mixed (scripts/capacity-benchmark.sh): the most requests per second within a latency
// objective. "churn" reads the latest feed at a fixed rate while videos are published at rising rates
// (scripts/churn-benchmark.sh): what publishing does to the Redis timeline; "churn-limits" raises the
// reads at fixed publish rates, and the publishes at a fixed read rate, step by step until a step is
// more than the API can take, so that two builds can be compared by their limits. "following" measures the
// following feed for readers who follow few and many authors (scripts/following-benchmark.sh). "scale" raises the
// mixed load on one, two or three API instances behind the gateway, "gateway" measures what the gateway itself adds,
// and "upload" uploads a large file while others read (scripts/instances-benchmark.sh). The scripts
// run it on disposable Compose projects; it is not meant for the dev stack, since it writes many rows and
// deletes the timeline, likes and events.
//
//	feedbench seed [-users 1000 -authors 200 -videos 10000 -likes 30000 ...]
//	feedbench run -api http://api:8080 -nocache http://api-nocache:8080 [-rate 200 ...]
//	feedbench hot -api http://api:8080 -redis redis:6379 [-fans 100000 -levels 0,1000,10000,100000 ...]
//	feedbench drain [-timeout 20m ...]
//	feedbench ramp -api http://api:8080 -redis redis:6379 [-endpoints feed,following,detail,like ...]
//	feedbench mix -api http://api:8080 -redis redis:6379 [-steps 1000,2000,4000 ...]
//	feedbench churn -api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379 [-publish-rates 0,1,5,20,50 ...]
//	feedbench churn-limits -api http://api:8080 -api-metrics http://api:6060/metrics -redis redis:6379 [-read-ladders 0,50,200,800 -publish-ladders 2000 ...]
//	feedbench following -api http://api:8080 -redis redis:6379 [-groups 20,200,1000 -concurrency 1,64 ...]
//	feedbench scale -api http://gateway:8080 -redis redis:6379 -instances 2 [-steps 500,1000,1500 ...]
//	feedbench gateway -api http://gateway:8080 -direct http://api:8080 -redis redis:6379 [-rates 1000,5000 ...]
//	feedbench upload -api http://gateway:8080 [-size 1073741824 -parallel 3 -rate 100 ...]
//
// Secrets come from the environment, never from flags: FEEDBENCH_MYSQL_DSN (a root DSN without a
// database, for seeding and for performance_schema), FEEDBENCH_REDIS_PASSWORD and, for every command but
// "seed", "run", "drain" and "upload", FEEDBENCH_JWT_SECRET (the API's JWT_SECRET, to sign the users' tokens).
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

func main() {
	const usage = "usage: feedbench seed|run|hot|drain|ramp|mix|churn|churn-limits|following|scale|gateway|upload [flags]"
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "seed":
		err = runSeed(os.Args[2:])
	case "run":
		err = runBenchmark(os.Args[2:])
	case "hot":
		err = runHot(os.Args[2:])
	case "drain":
		err = runDrain(os.Args[2:])
	case "ramp":
		err = runRamp(os.Args[2:])
	case "mix":
		err = runMix(os.Args[2:])
	case "churn":
		err = runChurn(os.Args[2:])
	case "churn-limits":
		err = runChurnLimits(os.Args[2:])
	case "following":
		err = runFollowing(os.Args[2:])
	case "scale":
		err = runScale(os.Args[2:])
	case "gateway":
		err = runGateway(os.Args[2:])
	case "upload":
		err = runUpload(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "feedbench:", err)
		os.Exit(1)
	}
}

var schemaName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// openMySQL opens the root DSN from FEEDBENCH_MYSQL_DSN with database as its default schema ("" for
// none) and checks the connection.
func openMySQL(database string) (*sql.DB, error) {
	dsn := os.Getenv("FEEDBENCH_MYSQL_DSN")
	if dsn == "" {
		return nil, errors.New("set FEEDBENCH_MYSQL_DSN to a root DSN without a database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("FEEDBENCH_MYSQL_DSN is not a valid DSN")
	}
	cfg.DBName, cfg.ParseTime = database, true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to MySQL: %w", err)
	}
	return db, nil
}

func runSeed(args []string) error {
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	database := flags.String("database", "gostream", "database to fill")
	var opts seedOptions
	flags.IntVar(&opts.users, "users", 1000, "users")
	flags.IntVar(&opts.authors, "authors", 200, "how many of the users publish videos")
	flags.IntVar(&opts.videos, "videos", 10000, "videos, spread over -days")
	flags.IntVar(&opts.likes, "likes", 30000, "likes between random users and videos")
	flags.IntVar(&opts.days, "days", 30, "the videos were published over the last this many days")
	flags.Uint64Var(&opts.seed, "seed", 1, "random seed: the same seed gives the same data")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !schemaName.MatchString(*database) {
		return errors.New("-database may only contain letters, digits and _")
	}
	db, err := openMySQL(*database)
	if err != nil {
		return err
	}
	defer db.Close()
	start := time.Now()
	counts, err := seed(context.Background(), db, opts, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "seeded %d users, %d videos and %d likes in %s\n", counts.users, counts.videos, counts.likes, time.Since(start).Round(time.Millisecond))
	return nil
}

func runBenchmark(args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	var cfg config
	var redisAddr string
	flags.StringVar(&cfg.api, "api", "", "base URL of the API with the Redis timeline")
	flags.StringVar(&cfg.nocache, "nocache", "", "base URL of the API without Redis")
	flags.StringVar(&cfg.apiMetrics, "api-metrics", "", "/metrics URL of the API with Redis (empty: no server-side numbers)")
	flags.StringVar(&cfg.nocacheMetrics, "nocache-metrics", "", "/metrics URL of the API without Redis")
	flags.StringVar(&redisAddr, "redis", "", "address of the Redis that holds the timeline (password in FEEDBENCH_REDIS_PASSWORD)")
	flags.StringVar(&cfg.schema, "database", "gostream", "the APIs' database, for the row counts in the report")
	flags.StringVar(&cfg.mysqlUser, "mysql-user", "gostream", "the APIs' MySQL user, whose statements are counted")
	flags.IntVar(&cfg.limit, "limit", 10, "videos per page")
	flags.IntVar(&cfg.rate, "rate", 200, "requests per second in the fixed-rate scenarios")
	flags.DurationVar(&cfg.duration, "duration", 30*time.Second, "length of a fixed-rate round")
	flags.DurationVar(&cfg.warmup, "warmup", 3*time.Second, "unmeasured requests at the fixed rate before every scenario")
	flags.IntVar(&cfg.rounds, "rounds", 3, "rounds of every scenario")
	flags.IntVar(&cfg.sequential, "sequential", 200, "requests per round of the cache miss, each after deleting the timeline")
	flags.IntVar(&cfg.burstSize, "burst", 50, "requests released together after deleting the timeline")
	flags.IntVar(&cfg.bursts, "bursts", 20, "bursts per round")
	flags.IntVar(&cfg.concurrency, "concurrency", 32, "workers in the throughput scenarios")
	flags.DurationVar(&cfg.throughputDuration, "throughput-duration", 20*time.Second, "length of a throughput round")
	flags.IntVar(&cfg.maxInFlight, "max-in-flight", 2000, "most requests the fixed-rate scenarios keep open at once")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if cfg.api == "" || cfg.nocache == "" || redisAddr == "" {
		return errors.New("-api, -nocache and -redis are required")
	}
	if cfg.rate < 1 || cfg.rounds < 1 || cfg.sequential < 1 || cfg.burstSize < 1 || cfg.bursts < 1 || cfg.concurrency < 1 || cfg.maxInFlight < 1 || cfg.limit < 1 {
		return errors.New("counts and the rate must be at least 1")
	}
	if !schemaName.MatchString(cfg.schema) {
		return errors.New("-database may only contain letters, digits and _")
	}
	cfg.redis = redis.NewClient(&redis.Options{Addr: redisAddr, Password: os.Getenv("FEEDBENCH_REDIS_PASSWORD")})
	defer cfg.redis.Close()
	env := reportEnv{goVersion: runtime.Version(), cpus: runtime.NumCPU()}
	if os.Getenv("FEEDBENCH_MYSQL_DSN") != "" {
		db, err := openMySQL("")
		if err != nil {
			return err
		}
		defer db.Close()
		cfg.stats = db
		query := fmt.Sprintf("SELECT (SELECT COUNT(*) FROM `%[1]s`.users), (SELECT COUNT(*) FROM `%[1]s`.videos), (SELECT COUNT(*) FROM `%[1]s`.video_likes)", cfg.schema)
		if err := db.QueryRow(query).Scan(&env.users, &env.videos, &env.likes); err != nil {
			return err
		}
		env.hasData = true
	}
	transport := &http.Transport{MaxIdleConns: 4096, MaxIdleConnsPerHost: 4096, IdleConnTimeout: 90 * time.Second}
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	results, err := runPlan(context.Background(), cfg, client, os.Stderr)
	if err != nil {
		return err
	}
	writeReport(os.Stdout, cfg, env, results)
	return nil
}
