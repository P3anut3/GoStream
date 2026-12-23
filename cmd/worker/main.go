// cmd/worker 是和 API 分开运行的后台进程，同时做五件事：
//   - 点赞消费者：从点赞队列取出点赞、取消点赞，攒一批写进 MySQL，同时把事件写进发件箱；
//   - 投递员：把点赞、评论写进发件箱的事件发到 RabbitMQ；
//   - 通知消费者：从通知队列取出事件，写成视频作者的通知，再经 Redis 提示 API "这个作者有新通知"；
//     提示发不出去时记下来，Redis 恢复后补发；
//   - 计数消费者：从计数队列取出事件，把点赞变了的视频重新数一遍，写进 video_stats；另外定时对账；
//   - 收件箱消费者：从收件箱队列取出事件，把刚发布的视频推进粉丝的关注流收件箱（Redis）。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"gostream/internal/breaker"
	"gostream/internal/config"
	"gostream/internal/database"
	"gostream/internal/mq"
	"gostream/internal/notification"
	"gostream/internal/observe"
	"gostream/internal/outbox"
	"gostream/internal/video"
)

func main() {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatal("加载 .env 失败")
	}
	// 日志和 API 一样写成 JSON（一行一条）；这里用的 log.Printf 也会经过它。
	logger, err := observe.NewJSONLogger(os.Stdout, os.Getenv("GOSTREAM_LOG_LEVEL"))
	if err != nil {
		log.Fatal(err)
	}
	slog.SetDefault(logger)
	cfg, err := config.LoadWorker()
	if err != nil {
		log.Fatal(err)
	}
	// Ctrl+C 或 docker stop（SIGTERM）会取消 ctx，投递员和消费者做完手头的事就退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, nil); err != nil {
		log.Fatal(err)
	}
}

// workerPool 是 worker 的数据库连接池。投递员、四个消费者和对账各用一个连接，同时用不了几个；
// 上限 10 个，加上发布新版本时最多三个 API 实例各 40 个，一共 130 个，低于 MySQL 默认的 151 个。用完的连接都留着，3 分钟换一次，空闲 1 分钟就关。
var workerPool = database.Pool{MaxOpen: 10, MaxIdle: 10, MaxLifetime: 3 * time.Minute, MaxIdleTime: time.Minute}

// run 连接数据库，然后同时运行投递员、四个消费者和对账，直到 ctx 被取消、全部停下来。
// tune 让测试可以缩短等待时间，正式运行时为 nil。
func run(ctx context.Context, cfg config.WorkerConfig, tune func(*outbox.Relay, ...*mq.Consumer)) error {
	db, err := database.OpenGORM(cfg.DSN, workerPool)
	if err != nil {
		return errors.New("连接数据库失败，请检查配置和 MySQL 服务")
	}
	if pool, err := db.DB(); err == nil {
		defer pool.Close()
	}
	publisher := &mq.Publisher{URL: cfg.AMQPURL, Timeout: 5 * time.Second}
	defer publisher.Close()
	relay := outbox.NewRelay(db, publisher)
	relay.Heartbeat = feedHeartbeat
	notifications := notification.NewService(&notification.GORMRepository{DB: db})
	signals, closeSignals := newSignals(ctx, cfg.Redis)
	defer closeSignals()
	consumer := &mq.Consumer{
		URL:          cfg.AMQPURL,
		Handler:      handleEvent(notifications, signals),
		BatchHandler: handleEvents(notifications, signals),
	}
	likeCounts := &video.LikeCounts{DB: db}
	counter := &mq.Consumer{
		URL:          cfg.AMQPURL,
		Queue:        mq.LikeCountsQueue,
		Handler:      recountLike(likeCounts),
		BatchHandler: recountLikes(likeCounts),
		BatchSize:    likeCountBatch,
		BatchWait:    likeCountWait,
	}
	likes := &video.SQLLikeRepository{DB: db}
	liker := &mq.Consumer{
		URL:          cfg.AMQPURL,
		Queue:        mq.LikesQueue,
		Handler:      saveLike(likes),
		BatchHandler: saveLikes(likes),
		BatchSize:    likeBatch,
		BatchWait:    likeWait,
		MaxBackoff:   likeMaxBackoff,
	}
	inboxes, closeInboxes := newFanout(db, cfg.Redis)
	defer closeInboxes()
	inboxer := &mq.Consumer{
		URL:        cfg.AMQPURL,
		Queue:      mq.FeedInboxQueue,
		Handler:    updateInbox(inboxes),
		MaxBackoff: inboxMaxBackoff,
	}
	if tune != nil {
		tune(relay, consumer, counter, liker, inboxer)
	}

	log.Printf("GoStream worker 已启动：把队列里的点赞写进 MySQL，投递发件箱里的事件，把事件写成通知，重新数点赞数，把新视频推进关注流收件箱")
	var wg sync.WaitGroup
	wg.Go(func() { relay.Run(ctx) }) // wg.Go 启动一个 goroutine，并让 wg.Wait 等它结束
	wg.Go(func() { consumer.Run(ctx) })
	wg.Go(func() { counter.Run(ctx) })
	wg.Go(func() { liker.Run(ctx) })
	wg.Go(func() { inboxer.Run(ctx) })
	wg.Go(func() { reconcileLikes(ctx, likeCounts, reconcileInterval) })
	wg.Wait()
	log.Printf("GoStream worker 已停止")
	return nil
}

// newSignals 返回给 API 发"有新通知"提示的工具，和用完以后关闭它的函数。发不出去的提示由补发器记下，
// 补发器在后台每秒补发一轮，直到 ctx 结束；关闭函数先等补发停下，再关掉 Redis 客户端。
// 没配置 Redis 时返回无类型的 nil 接口：把 nil 指针装进接口的话，signals != nil 也会成立，
// handleEvent 就会去用一个不存在的客户端。
func newSignals(ctx context.Context, cfg config.RedisConfig) (signaler, func()) {
	if cfg.Addr == "" {
		log.Printf("未配置 Redis：通知照常写入，但不提示 API，页面要等下一次轮询（最多 60 秒）才看到")
		return nil, func() {}
	}
	client := newRedisClient(cfg)
	client.AddHook(breaker.RedisHook{Breaker: newRedisBreaker()})
	retrier := notification.NewRetrier(&notification.RedisSignals{Client: client}, signalRetryInterval, signalRetryLimit)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { retrier.Run(ctx) })
	return retrier, func() {
		cancel()
		wg.Wait()
		client.Close()
	}
}

// 补发提示每秒一轮：熔断打开时补发会被立刻拒绝，不碰网络；冷却时间一到，补发的那次调用就是试探，
// 所以 Redis 恢复后最多大约一个冷却期加一秒，作者就能收到提示。最多记 1 万个接收者，这么大的集合大约占 300 KB 内存。
const (
	signalRetryInterval = time.Second
	signalRetryLimit    = 10000
)

// worker 的 Redis 熔断器参数和 API 的一样：连续 5 次调用失败就打开，5 秒后放一个调用去试探。
// worker 只用 Redis 发提示；熔断打开时提示直接失败（记下来等补发），消费者不用每条通知都等满超时。
const (
	redisBreakerFailures = 5
	redisBreakerCooldown = 5 * time.Second
)

// newRedisBreaker 创建 worker 的 Redis 熔断器。worker 没有指标端口，状态变化只记日志：
// 打开是 WARN，其余是 INFO。
func newRedisBreaker() *breaker.Breaker {
	return breaker.New(breaker.Settings{
		Failures: redisBreakerFailures,
		Cooldown: redisBreakerCooldown,
		OnChange: func(from, to breaker.State) {
			switch to {
			case breaker.Open:
				reason := fmt.Sprintf("连续 %d 次调用失败", redisBreakerFailures)
				if from == breaker.HalfOpen {
					reason = "试探失败"
				}
				slog.Warn("Redis 熔断打开：暂时不发新通知的提示", "reason", reason, "cooldown", redisBreakerCooldown.String())
			case breaker.HalfOpen:
				slog.Info("Redis 熔断半开：放一个调用去试探")
			case breaker.Closed:
				slog.Info("Redis 熔断关闭：试探成功，恢复发提示")
			}
		},
	})
}

// newRedisClient 和 API 的配置原则一样：提示只是锦上添花，超时要短、失败不重试，不能拖慢消费。
func newRedisClient(cfg config.RedisConfig) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:          cfg.Addr,
		Password:      cfg.Password,
		DialTimeout:   time.Second,
		ReadTimeout:   300 * time.Millisecond,
		WriteTimeout:  300 * time.Millisecond,
		MaxRetries:    -1, // 命令失败不重试
		DialerRetries: 1,  // 建连也只试一次（<= 0 会按默认的 5 次处理）
	})
}

// signaler 是 handleEvent 发提示需要的能力；notification.RedisSignals 实现了它，测试里换成假的。
type signaler interface {
	Publish(ctx context.Context, recipientID uint64) error
}

// handleEvent 把通知服务接到消费者上：事件本身有问题（notification.ErrInvalidEvent）时，
// 让消费者拒绝这条消息、移进死信队列；其他错误原样返回，消费者会稍后重试。
// 通知写好以后再提示 API（signals 为 nil 时不提示）：浏览器收到提示来查时，一定查得到这条通知。
// 这样 notification 包不需要知道 RabbitMQ，mq 包也不需要知道通知。
func handleEvent(s *notification.Service, signals signaler) mq.Handler {
	return func(ctx context.Context, e outbox.Event) error {
		err := s.HandleEvent(ctx, e)
		if errors.Is(err, notification.ErrInvalidEvent) {
			return fmt.Errorf("%w: %w", mq.ErrReject, err)
		}
		if err != nil {
			return err
		}
		if signals != nil {
			notify(ctx, signals, e)
		}
		return nil
	}
}

// handleEvents 是 handleEvent 的批量版：一批通知一起写好以后，再提示 API。
// 出错时一条都没有写进去，消费者会把这一批拆开再试，剩一条时交给 handleEvent，所以这里不用分辨错误的种类。
func handleEvents(s *notification.Service, signals signaler) mq.BatchHandler {
	return func(ctx context.Context, events []outbox.Event) error {
		if err := s.HandleEvents(ctx, events); err != nil {
			return err
		}
		if signals != nil {
			notify(ctx, signals, events...)
		}
		return nil
	}
}

// notify 告诉 API：这些事件的接收者有新通知了；同一个人在一批里有很多条，也只提示一次。
// 通知已经写进数据库，所以发送失败只记一行日志、照常确认消息：重新处理也只会重复写同样的通知。
// 发不出去的提示由补发器记下，Redis 恢复后补发。
func notify(ctx context.Context, signals signaler, events ...outbox.Event) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	told := make(map[uint64]bool)
	failed := 0
	var lastErr error
	for _, e := range events {
		n, err := notification.FromEvent(e)
		if err != nil || told[n.RecipientID] {
			continue // 这些事件刚刚写成了通知，不会转换失败
		}
		told[n.RecipientID] = true
		if err := signals.Publish(ctx, n.RecipientID); err != nil {
			failed++
			lastErr = err
		}
	}
	if failed > 0 {
		log.Printf("提示 API 有新通知失败（%d 个人），等 Redis 恢复后补发: %v", failed, lastErr)
	}
}
