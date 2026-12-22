package mq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// ErrNotConnected 表示现在没有连着 RabbitMQ：还没连上，或者断开了、后台正在重连。
var ErrNotConnected = errors.New("没有连上 RabbitMQ")

// Sender 把消息发进一个队列，等 RabbitMQ 确认存好了才返回。很多请求可以同时调用 Send，各等各的确认。
// Publisher 是给投递员用的，一次发一批、发完再发下一批；Sender 给 API 用，每个请求只发自己的那一条。
//
// 连接由 Run 在后台建立和维护，Send 从来不自己连：没有连着就马上返回 ErrNotConnected，
// 让调用方走别的路。这样 RabbitMQ 停了，也没有哪个请求要替大家去试连接。
type Sender struct {
	URL        string        // amqp://用户名:密码@主机:端口/，里面有密码，不能打印
	Queue      string        // 发进哪个队列，必须是 DeclareTopology 声明过的
	Channels   int           // 开几条通道轮流用；为 0 时用 4
	Timeout    time.Duration // 建立连接、等一条消息的确认，各自最多等多久；为 0 时用 1 秒
	MaxBackoff time.Duration // 重连最长隔多久；为 0 时用 5 秒

	link atomic.Pointer[link] // 正在用的连接；nil 表示没有连着
}

// link 是一条连接，和它上面轮流用的几条通道。坏了就整条换掉，不修。
type link struct {
	conn  *amqp.Connection
	lanes []*lane
	turn  atomic.Uint64 // 下一条消息轮到哪条通道
	used  atomic.Bool   // 真的发成功过

	once sync.Once
	down chan struct{} // 关上表示这条连接不能再用了
	err  error         // 为什么不能用；down 关上以后才能读
}

// lane 是一条打开了确认模式的通道，和它上面被退回来的消息。
type lane struct {
	ch      *amqp.Channel
	returns chan amqp.Return

	mu       sync.Mutex
	returned map[string]bool // 已经从 returns 里取出来、还没有人认领的
}

// Connected 说明现在有没有连着 RabbitMQ。
func (s *Sender) Connected() bool { return s.link.Load() != nil }

// Send 把一条消息发进队列，RabbitMQ 确认已经存好才返回 nil。消息是持久化的，message_id 是 e.ID，
// 同时在发的消息不能有相同的 ID。
// 返回错误时，消息可能没有发出去，也可能已经存好、只是没等到确认：调用方要保证再处理一遍也没关系。
func (s *Sender) Send(ctx context.Context, e outbox.Event) error {
	l := s.link.Load()
	if l == nil {
		return ErrNotConnected
	}
	lane, id := l.next(), strconv.FormatUint(e.ID, 10)
	// 交换机写空字符串：直接发进和 routing key 同名的队列。
	// mandatory 为 true：队列不在了，消息会被退回来，不会被 RabbitMQ 悄悄丢掉。
	confirmation, err := lane.ch.PublishWithDeferredConfirmWithContext(ctx, "", s.Queue, true, false, amqp.Publishing{
		MessageId:    id,
		Type:         e.Type,
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    e.CreatedAt,
		Body:         e.Payload,
	})
	if err != nil {
		if ctx.Err() == nil {
			l.fail(fmt.Errorf("发送失败: %w", err))
		}
		return fmt.Errorf("发进队列 %s 失败: %w", s.Queue, err)
	}
	timer := time.NewTimer(s.timeout())
	defer timer.Stop()
	select {
	case <-confirmation.Done():
	case <-l.down:
		return fmt.Errorf("等 RabbitMQ 确认时连接断了: %w", l.err)
	case <-ctx.Done():
		return ctx.Err() // 是请求自己不等了，不能说明 RabbitMQ 有问题
	case <-timer.C:
		// 等满了还没确认，多半是 RabbitMQ 卡住了：这条连接不再用，正在等的、后来的都马上改走别的路，
		// 不用每个请求都等满一次。后台会重新连接，连上了再用。
		l.fail(fmt.Errorf("%v 内没有等到确认", s.timeout()))
		return fmt.Errorf("RabbitMQ 在 %v 内没有确认", s.timeout())
	}
	if !confirmation.Acked() {
		return errors.New("RabbitMQ 没有存下这条消息（拒收，或者连接断了）")
	}
	// 退回也会确认，而且先退回、后确认，所以收到确认时，退回来的消息一定已经到了。
	if lane.wasReturned(id) {
		err := fmt.Errorf("队列 %s 不存在，消息被退回", s.Queue)
		l.fail(err) // 重新连接时会把队列重新建好
		return err
	}
	l.used.Store(true)
	return nil
}

// Run 在后台保持连接，直到 ctx 被取消。连不上或者断开以后等 1、2、4 秒再连，最长隔 MaxBackoff；
// 上一条连接真的发成功过，就从头开始算。
// 连上、断开各记一条日志；断开期间每次重连失败只记 DEBUG，RabbitMQ 停很久也不会刷屏。
func (s *Sender) Run(ctx context.Context) {
	backoff := s.firstBackoff()
	level := slog.LevelWarn
	for {
		l, err := s.connect()
		if err == nil {
			s.link.Store(l)
			slog.Info("已连上 RabbitMQ，消息可以发进队列", "queue", s.Queue)
			level = slog.LevelWarn
			select {
			case <-ctx.Done():
			case <-l.down:
				err = l.err
			}
			s.link.Store(nil)
			_ = l.conn.CloseDeadline(time.Now().Add(s.timeout()))
			if l.used.Load() {
				backoff = s.firstBackoff()
			}
		}
		if ctx.Err() != nil {
			return
		}
		slog.Log(ctx, level, "没有连着 RabbitMQ，消息暂时发不进队列，后台继续重连", "queue", s.Queue, "error", err, "retry_in", backoff.String())
		level = slog.LevelDebug
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, s.maxBackoff())
	}
}

// connect 建立连接，声明交换机和队列，打开几条确认模式的通道。
func (s *Sender) connect() (*link, error) {
	conn, err := amqp.DialConfig(s.URL, amqp.Config{Dial: amqp.DefaultDial(s.timeout())})
	if err != nil {
		return nil, fmt.Errorf("连接 RabbitMQ 失败: %w", err)
	}
	l := &link{conn: conn, down: make(chan struct{})}
	for i := range s.channels() {
		ch, err := conn.Channel()
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("打开 RabbitMQ 通道失败: %w", err)
		}
		if i == 0 {
			if err := DeclareTopology(ch); err != nil {
				conn.Close()
				return nil, err
			}
		}
		if err := ch.Confirm(false); err != nil {
			conn.Close()
			return nil, fmt.Errorf("开启发布确认失败: %w", err)
		}
		l.lanes = append(l.lanes, &lane{ch: ch, returns: ch.NotifyReturn(make(chan amqp.Return, 1024)), returned: make(map[string]bool)})
		// 通道或者整条连接被关掉时，这里会收到原因。
		closed := ch.NotifyClose(make(chan *amqp.Error, 1))
		go func() {
			if reason := <-closed; reason != nil {
				l.fail(reason)
				return
			}
			l.fail(amqp.ErrClosed)
		}()
	}
	return l, nil
}

// next 轮流取一条通道。一条通道里的消息要排队等确认，分到几条上，同时等着的就多几倍。
func (l *link) next() *lane { return l.lanes[l.turn.Add(1)%uint64(len(l.lanes))] }

// fail 记下这条连接不能用的原因，通知所有正在等确认的；只有第一个原因算数。
func (l *link) fail(err error) {
	l.once.Do(func() {
		l.err = err
		close(l.down)
	})
}

// wasReturned 说明 id 这条消息是不是被退回来了。很多请求同时在等，取出来的可能是别人的，先记在 returned 里。
func (l *lane) wasReturned(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		select {
		case message, open := <-l.returns:
			if open {
				l.returned[message.MessageId] = true
				continue
			}
		default:
		}
		break // 取完了，或者通道已经关掉
	}
	found := l.returned[id]
	delete(l.returned, id)
	return found
}

func (s *Sender) channels() int {
	if s.Channels <= 0 {
		return 4
	}
	return s.Channels
}

func (s *Sender) timeout() time.Duration {
	if s.Timeout <= 0 {
		return time.Second
	}
	return s.Timeout
}

func (s *Sender) maxBackoff() time.Duration {
	if s.MaxBackoff <= 0 {
		return 5 * time.Second
	}
	return s.MaxBackoff
}

// firstBackoff 是第一次重连前等的时间：1 秒；MaxBackoff 比 1 秒还短时用 MaxBackoff（测试里用）。
func (s *Sender) firstBackoff() time.Duration { return min(time.Second, s.maxBackoff()) }
