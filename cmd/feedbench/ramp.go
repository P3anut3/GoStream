package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

// The endpoints "ramp" measures, one at a time.
const (
	endpointFeed      = "feed"      // GET /feed?limit=10 as a guest
	endpointFollowing = "following" // GET /feed/following?limit=10, signed in
	endpointDetail    = "detail"    // GET /videos/:id, popular videos more often
	endpointLike      = "like"      // PUT /videos/:id/like, every like a new pair of visitor and video
)

// rampLadder is one endpoint's ladder: its steps, up to the first one that was more than it could take.
type rampLadder struct {
	endpoint string
	steps    []ladderStep
}

// capacityEnv is what the reports say about where the benchmark ran and on what data.
type capacityEnv struct {
	goVersion                               string
	cpus                                    int
	settings                                mysqlSettings
	setup                                   time.Duration // adding what was missing and logging the visitors in
	users, videos, likes, follows, comments int
}

func runRamp(args []string) error {
	cfg := &capacityConfig{}
	flags, redisAddr, slos := capacityFlags("ramp", cfg)
	var endpoints, readSteps, followingSteps, likeSteps string
	flags.StringVar(&endpoints, "endpoints", "feed,following,detail,like", "the endpoints to measure, in this order")
	flags.StringVar(&readSteps, "read-steps", "1000,2000,4000,6000,8000,10000,12000,14000,16000,20000", "requests per second of the latest feed's and the details' steps")
	flags.StringVar(&followingSteps, "following-steps", "250,500,750,1000,1500,2000,3000,4000", "requests per second of the following feed's steps")
	flags.StringVar(&likeSteps, "like-steps", "250,500,1000,1500,2000,2500,3000,3500", "likes per second of the like endpoint's steps")
	flags.DurationVar(&cfg.step, "step", 20*time.Second, "length of a measured step")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(*redisAddr, *slos); err != nil {
		return err
	}
	var err error
	if cfg.endpoints, err = parseEndpoints(endpoints); err != nil {
		return err
	}
	if cfg.readSteps, err = parseSteps("-read-steps", readSteps); err != nil {
		return err
	}
	if cfg.followingSteps, err = parseSteps("-following-steps", followingSteps); err != nil {
		return err
	}
	if cfg.likeSteps, err = parseSteps("-like-steps", likeSteps); err != nil {
		return err
	}
	closeAll, err := cfg.open(*redisAddr)
	if err != nil {
		return err
	}
	defer closeAll()
	ctx := context.Background()
	client := benchClient()
	env, data, err := cfg.prepare(ctx, os.Stderr)
	if err != nil {
		return err
	}
	ladders, err := runLadders(ctx, cfg, client, data, os.Stderr)
	if err != nil {
		return err
	}
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	for _, ladder := range ladders {
		attachStepCPU(ladder.steps, cpu)
	}
	writeRampReport(os.Stdout, cfg, env, ladders, len(cpu) > 0)
	return nil
}

// parseEndpoints reads the list of endpoints, which must be known and not repeat.
func parseEndpoints(list string) ([]string, error) {
	var endpoints []string
	seen := map[string]bool{}
	for _, field := range strings.Split(list, ",") {
		endpoint := strings.TrimSpace(field)
		switch endpoint {
		case endpointFeed, endpointFollowing, endpointDetail, endpointLike:
		default:
			return nil, fmt.Errorf("-endpoints: unknown endpoint %q (feed, following, detail, like)", endpoint)
		}
		if seen[endpoint] {
			return nil, fmt.Errorf("-endpoints: %s twice", endpoint)
		}
		seen[endpoint] = true
		endpoints = append(endpoints, endpoint)
	}
	return endpoints, nil
}

// benchClient keeps enough idle connections that thousands of requests per second reuse them.
func benchClient() *http.Client {
	transport := &http.Transport{MaxIdleConns: 8192, MaxIdleConnsPerHost: 8192, IdleConnTimeout: 90 * time.Second}
	return &http.Client{Timeout: 10 * time.Second, Transport: transport}
}

// prepare turns on the statements' CPU time, reads the MySQL settings, adds what the database lacks
// and logs the visitors in.
func (cfg *capacityConfig) prepare(ctx context.Context, progress io.Writer) (capacityEnv, capacityData, error) {
	env := capacityEnv{goVersion: runtime.Version(), cpus: runtime.NumCPU()}
	if err := enableStatementCPU(ctx, cfg.stats); err != nil {
		return env, capacityData{}, fmt.Errorf("turn on the CPU time of statements: %w", err)
	}
	var err error
	if env.settings, err = readSettings(ctx, cfg.stats); err != nil {
		return env, capacityData{}, err
	}
	start := time.Now()
	data, err := prepareCapacity(ctx, cfg.data, cfg.redis, cfg.visitors, cfg.follows, cfg.comments, cfg.seed, time.Now().UTC())
	if err != nil {
		return env, data, err
	}
	env.setup = time.Since(start)
	err = cfg.data.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(*) FROM videos), (SELECT COUNT(*) FROM video_likes),
		(SELECT COUNT(*) FROM follows), (SELECT COUNT(*) FROM video_comments)`).
		Scan(&env.users, &env.videos, &env.likes, &env.follows, &env.comments)
	if err != nil {
		return env, data, err
	}
	fmt.Fprintf(progress, "%d visitors ready (each following %d authors, %d comments a video), logged in, in %s\n",
		len(data.visitors), cfg.follows, cfg.comments, env.setup.Round(time.Millisecond))
	return env, data, nil
}

// runLadders raises each endpoint's load step by step until a step is more than it can take, with a
// rest between endpoints. The like ladder's outbox events go afterwards: a mixed workload that follows
// would otherwise start with a worker busy working them off.
func runLadders(ctx context.Context, cfg *capacityConfig, client *http.Client, data capacityData, progress io.Writer) ([]rampLadder, error) {
	pop := newPopularity(data.videos, cfg.zipfS, cfg.seed)
	likes := 0 // likes sent so far: each takes the next pair of visitor and video
	var ladders []rampLadder
	for e, endpoint := range cfg.endpoints {
		// Access tokens last 15 minutes: fresh ones for every ladder.
		tokens, err := signTokens(data.visitors, data.sessions, cfg.secret)
		if err != nil {
			return nil, err
		}
		steps := cfg.readSteps
		switch endpoint {
		case endpointFollowing:
			steps = cfg.followingSteps
		case endpointLike:
			steps = cfg.likeSteps
		}
		ladder := rampLadder{endpoint: endpoint}
		for n, target := range steps {
			seed := cfg.seed + uint64(1000*(e+1)+10*n)
			warm := cfg.endpointSend(client, endpoint, tokens, data, pop, perSecond(target, cfg.warmup), seed, &likes)
			send := cfg.endpointSend(client, endpoint, tokens, data, pop, perSecond(target, cfg.step), seed+1, &likes)
			s, err := cfg.runStep(ctx, client, target, warm, send)
			if err != nil {
				return nil, fmt.Errorf("%s at %d a second: %w", endpoint, target, err)
			}
			fmt.Fprintf(progress, "%s-%s %-9s %6d/s: %7.0f/s ok, %d errors, p50 %s ms, p99 %s ms, lag p99 %s ms, in flight %d %s\n",
				s.start.Format(time.TimeOnly), s.end.Format(time.TimeOnly), endpoint, target, achieved(s.summary, s.elapsed),
				s.summary.errors, ms(s.summary.p50), ms(s.summary.p99), ms(s.lagP99), s.peakInFlight, s.overload)
			ladder.steps = append(ladder.steps, s)
			if s.overload != "" {
				break
			}
		}
		ladders = append(ladders, ladder)
		time.Sleep(cfg.pause)
		// A step that was too much leaves thousands of connections open, each with a goroutine in the
		// API: close them, so that the next ladder's goroutine counts are its own.
		client.CloseIdleConnections()
	}
	if _, err := cfg.data.ExecContext(ctx, "DELETE FROM outbox_events"); err != nil {
		return nil, err
	}
	return ladders, nil
}

// endpointSend builds n requests to one endpoint: as a guest, or as visitor i mod visitors; on videos
// picked by popularity; for likes, the next n pairs of visitor and video, so that every like inserts.
// The URLs are made up front, so that the load generator does less while it measures.
func (cfg *capacityConfig) endpointSend(client *http.Client, endpoint string, tokens []string, data capacityData, pop popularity, n int, seed uint64, likes *int) indexedSend {
	switch endpoint {
	case endpointFeed:
		url := fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit)
		return func(ctx context.Context, i int) error {
			return call(ctx, client, http.MethodGet, url, "", nil, http.StatusOK)
		}
	case endpointFollowing:
		url := fmt.Sprintf("%s/feed/following?limit=%d", cfg.api, cfg.limit)
		return func(ctx context.Context, i int) error {
			return call(ctx, client, http.MethodGet, url, tokens[i%len(tokens)], nil, http.StatusOK)
		}
	case endpointDetail:
		urls := make([]string, n)
		for i, video := range pop.picks(n, seed) {
			urls[i] = fmt.Sprintf("%s/videos/%d", cfg.api, video)
		}
		return func(ctx context.Context, i int) error {
			return call(ctx, client, http.MethodGet, urls[i], "", nil, http.StatusOK)
		}
	default: // endpointLike
		urls, owners := make([]string, n), make([]string, n)
		for i := range n {
			visitor, video := likePair(*likes+i, len(data.visitors), len(data.videos))
			urls[i], owners[i] = fmt.Sprintf("%s/videos/%d/like", cfg.api, data.videos[video]), tokens[visitor]
		}
		*likes += n
		return func(ctx context.Context, i int) error {
			return call(ctx, client, http.MethodPut, urls[i], owners[i], nil, http.StatusNoContent)
		}
	}
}

// attachStepCPU gives every step the docker stats readings taken while it ran.
func attachStepCPU(steps []ladderStep, cpu []cpuSample) {
	if len(cpu) == 0 {
		return
	}
	for i := range steps {
		steps[i].cpu = cpuBetween(cpu, steps[i].start, steps[i].end)
	}
}
