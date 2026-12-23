package main

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"time"
)

// mixKind is one kind of request in the mixed workload.
type mixKind struct {
	key, title string
	perMille   int  // of every 1000 requests
	write      bool // commits a transaction, and so waits for the log to reach the disk
}

// mixKinds and their shares: an assumption about a community app, about 95 reads to 5 writes, not
// measured traffic.
var mixKinds = []mixKind{
	{"feed-guest", "首页最新流（游客）", 250, false},
	{"feed-user", "首页最新流（登录）", 150, false},
	{"detail", "视频详情", 150, false},
	{"following", "关注流", 100, false},
	{"like-status", "点赞状态", 100, false},
	{"comments", "评论列表", 100, false},
	{"unread", "未读通知数", 100, false},
	{"like", "点赞", 30, true},
	{"comment", "发评论", 15, true},
	{"follow", "关注", 5, true},
}

// mixRequest is one request of the mixed workload, decided before the step starts.
type mixRequest struct {
	kind    int    // index into mixKinds
	visitor int    // whose token, for the signed-in kinds
	video   uint64 // picked by popularity
	author  uint64 // whom to follow
	like    int    // like number, for likePair
}

// mixStep is one step of the mixed workload: all requests together, each kind on its own, and the
// outbox and the notifications when it ended (to see whether the worker keeps up).
type mixStep struct {
	ladderStep
	kinds                          []summary // in the order of mixKinds
	pending, events, notifications int
}

func runMix(args []string) error {
	cfg := &capacityConfig{}
	flags, redisAddr, slos := capacityFlags("mix", cfg)
	var steps string
	flags.StringVar(&steps, "steps", "1000,2000,3000,4000,5000,6000,7000,8000,10000,12000", "requests per second in all, step by step")
	flags.DurationVar(&cfg.step, "step", 30*time.Second, "length of a measured step")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := cfg.check(*redisAddr, *slos); err != nil {
		return err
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
	client := benchClient()
	env, data, err := cfg.prepare(ctx, os.Stderr)
	if err != nil {
		return err
	}
	// The mix's likes start halfway through the pairs, far from those a ramp in the same database used.
	results, err := runMixLadder(ctx, cfg, client, data, len(data.visitors)*len(data.videos)/2, os.Stderr)
	if err != nil {
		return err
	}
	cpu, err := loadCPU(cfg.statsFile)
	if err != nil {
		return err
	}
	for i := range results {
		if len(cpu) > 0 {
			results[i].cpu = cpuBetween(cpu, results[i].start, results[i].end)
		}
	}
	writeMixReport(os.Stdout, cfg, env, results, len(cpu) > 0)
	return nil
}

// makeMixPlan decides n requests: the kind by its share, the visitor at random, the video by popularity,
// the author to follow at random, and for likes the next pairs from *likes on.
func makeMixPlan(n int, seed uint64, data capacityData, pop popularity, likes *int) []mixRequest {
	rng := rand.New(rand.NewPCG(seed, seed+4))
	videos := pop.picks(n, seed)
	plan := make([]mixRequest, n)
	for i := range plan {
		r := mixRequest{visitor: rng.IntN(len(data.visitors)), video: videos[i], author: data.authors[rng.IntN(len(data.authors))]}
		roll := rng.IntN(1000)
		for k, kind := range mixKinds {
			if roll < kind.perMille {
				r.kind = k
				break
			}
			roll -= kind.perMille
		}
		if mixKinds[r.kind].key == "like" {
			r.like = *likes
			*likes++
		}
		plan[i] = r
	}
	return plan
}

// mixCall is one request of the plan, ready to send: the method, URL, token, body and the status it
// answers when it succeeds.
type mixCall struct {
	method, url, token string
	body               []byte
	want               int
}

// mixCalls turns the plan into requests ready to send, before the step starts, so that the load
// generator does less while it measures.
func (cfg *capacityConfig) mixCalls(tokens []string, data capacityData, plan []mixRequest) []mixCall {
	commentBody := []byte(`{"content":"bench comment"}`)
	feed := fmt.Sprintf("%s/feed?limit=%d", cfg.api, cfg.limit)
	following := fmt.Sprintf("%s/feed/following?limit=%d", cfg.api, cfg.limit)
	calls := make([]mixCall, len(plan))
	for i, r := range plan {
		token := tokens[r.visitor]
		switch mixKinds[r.kind].key {
		case "feed-guest":
			calls[i] = mixCall{http.MethodGet, feed, "", nil, http.StatusOK}
		case "feed-user":
			calls[i] = mixCall{http.MethodGet, feed, token, nil, http.StatusOK}
		case "detail":
			calls[i] = mixCall{http.MethodGet, fmt.Sprintf("%s/videos/%d", cfg.api, r.video), "", nil, http.StatusOK}
		case "following":
			calls[i] = mixCall{http.MethodGet, following, token, nil, http.StatusOK}
		case "like-status":
			calls[i] = mixCall{http.MethodGet, fmt.Sprintf("%s/videos/%d/like", cfg.api, r.video), token, nil, http.StatusOK}
		case "comments":
			calls[i] = mixCall{http.MethodGet, fmt.Sprintf("%s/videos/%d/comments?page=1&page_size=10", cfg.api, r.video), "", nil, http.StatusOK}
		case "unread":
			calls[i] = mixCall{http.MethodGet, cfg.api + "/notifications/unread-count", token, nil, http.StatusOK}
		case "like":
			visitor, video := likePair(r.like, len(data.visitors), len(data.videos))
			calls[i] = mixCall{http.MethodPut, fmt.Sprintf("%s/videos/%d/like", cfg.api, data.videos[video]), tokens[visitor], nil, http.StatusNoContent}
		case "comment":
			calls[i] = mixCall{http.MethodPost, fmt.Sprintf("%s/videos/%d/comments", cfg.api, r.video), token, commentBody, http.StatusCreated}
		default: // follow
			calls[i] = mixCall{http.MethodPut, fmt.Sprintf("%s/users/%d/follow", cfg.api, r.author), token, nil, http.StatusNoContent}
		}
	}
	return calls
}

// mixSend sends request i of calls.
func mixSend(client *http.Client, calls []mixCall) indexedSend {
	return func(ctx context.Context, i int) error {
		c := calls[i]
		return call(ctx, client, c.method, c.url, c.token, c.body, c.want)
	}
}

// runMixLadder raises the mixed workload step by step until a step is more than the API can take: the
// whole step by the usual rules, or any one kind with a p99 over stopP99. likes is the number of the first
// like it sends (see likePair).
func runMixLadder(ctx context.Context, cfg *capacityConfig, client *http.Client, data capacityData, likes int, progress io.Writer) ([]mixStep, error) {
	pop := newPopularity(data.videos, cfg.zipfS, cfg.seed)
	var results []mixStep
	for n, target := range cfg.mixSteps {
		tokens, err := signTokens(data.visitors, data.sessions, cfg.secret)
		if err != nil {
			return nil, err
		}
		seed := cfg.seed + uint64(5000+10*n)
		warm := makeMixPlan(perSecond(target, cfg.warmup), seed, data, pop, &likes)
		plan := makeMixPlan(perSecond(target, cfg.step), seed+1, data, pop, &likes)
		s, err := cfg.runStep(ctx, client, target, mixSend(client, cfg.mixCalls(tokens, data, warm)), mixSend(client, cfg.mixCalls(tokens, data, plan)))
		if err != nil {
			return nil, fmt.Errorf("mix at %d a second: %w", target, err)
		}
		m := mixStep{ladderStep: s, kinds: kindSummaries(s.samples, plan)}
		for k, kind := range m.kinds {
			if kind.p99 > cfg.stopP99 {
				m.overload = joinReasons(m.overload, fmt.Sprintf("%s的 p99 %s 毫秒", mixKinds[k].title, ms(kind.p99)))
			}
		}
		err = cfg.data.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM outbox_events WHERE published_at IS NULL),
			(SELECT COUNT(*) FROM outbox_events), (SELECT COUNT(*) FROM notifications)`).Scan(&m.pending, &m.events, &m.notifications)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "%s-%s mix %6d/s: %7.0f/s ok, %d errors, p99 %s ms, lag p99 %s ms, in flight %d, pending %d %s\n",
			s.start.Format(time.TimeOnly), s.end.Format(time.TimeOnly), target, achieved(s.summary, s.elapsed), s.summary.errors,
			ms(s.summary.p99), ms(s.lagP99), s.peakInFlight, m.pending, m.overload)
		results = append(results, m)
		if m.overload != "" {
			break
		}
	}
	return results, nil
}

// kindSummaries summarizes the samples of each kind of request on its own.
func kindSummaries(samples []timedSample, plan []mixRequest) []summary {
	groups := make([][]sample, len(mixKinds))
	for i, s := range samples {
		k := plan[i].kind
		groups[k] = append(groups[k], s.sample)
	}
	summaries := make([]summary, len(mixKinds))
	for k := range groups {
		summaries[k] = summarize(groups[k])
	}
	return summaries
}

// joinReasons adds a reason to a list of them.
func joinReasons(reasons, more string) string {
	if reasons == "" {
		return more
	}
	return reasons + "；" + more
}

// meetsMix says whether a mixed step met a latency objective: no failures of any kind, at least
// minShare of the target achieved, and the p99 of every kind of read within slo, and of every kind of
// write too when writes is true. Writes wait for the log to reach the disk, so they can miss an
// objective every read meets.
func (cfg *capacityConfig) meetsMix(m mixStep, slo time.Duration, writes bool) bool {
	if m.summary.errors > 0 || achieved(m.summary, m.elapsed) < cfg.minShare*float64(m.target) {
		return false
	}
	for k, kind := range m.kinds {
		if (writes || !mixKinds[k].write) && kind.p99 > slo {
			return false
		}
	}
	return true
}
