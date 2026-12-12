package notification

import (
	"context"
	"log"
	"log/slog"
	"sync"
	"time"
)

// Publisher 发"有新通知"的提示；RedisSignals 实现了它。
type Publisher interface {
	Publish(ctx context.Context, recipientID uint64) error
}

// retryTimeout 是补发一个提示最多等多久。
const retryTimeout = time.Second

// Retrier 包在 Publisher 外面：提示发不出去时记下接收者，Run 每隔一段时间补发一轮。
// 提示只是让页面去查一下未读数，所以同一个人不管漏了几个提示，只记一次、补发一次。
// 可以被多个 goroutine 同时使用。
type Retrier struct {
	publisher Publisher
	interval  time.Duration
	limit     int

	mu      sync.Mutex
	pending map[uint64]struct{} // 等着补发的接收者
}

// NewRetrier 创建补发器：每隔 interval 补发一轮，最多记下 limit 个接收者。
func NewRetrier(p Publisher, interval time.Duration, limit int) *Retrier {
	return &Retrier{publisher: p, interval: interval, limit: limit, pending: make(map[uint64]struct{})}
}

// Publish 发一个提示；发不出去就记下接收者，等 Run 补发。错误照样返回，调用方可以记日志。
func (r *Retrier) Publish(ctx context.Context, recipientID uint64) error {
	err := r.publisher.Publish(ctx, recipientID)
	if err != nil {
		r.add(recipientID)
	}
	return err
}

// Run 每隔 interval 补发一轮，直到 ctx 结束。
func (r *Retrier) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.retry(ctx)
		}
	}
}

// Pending 返回还有几个接收者等着补发。
func (r *Retrier) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// retry 补发一轮：逐个取出接收者重发，遇到第一次失败就把它放回去、结束这一轮
// （Redis 还没好，后面的也发不出去，下一轮再试）。
func (r *Retrier) retry(ctx context.Context) {
	sent := 0
	for {
		// 先从集合里删掉，再发。反过来（先发后删）的话：发的时候这个人又有一个提示发失败、被记下，
		// 发完却被这里删掉，那个提示就再也不会补发了。
		id, ok := r.take()
		if !ok {
			break
		}
		if err := r.send(ctx, id); err != nil {
			r.add(id)
			break
		}
		sent++
	}
	if sent > 0 {
		log.Printf("补发了 %d 个新通知的提示", sent)
	}
}

// send 补发一个提示，最多等 retryTimeout。
func (r *Retrier) send(ctx context.Context, recipientID uint64) error {
	ctx, cancel := context.WithTimeout(ctx, retryTimeout)
	defer cancel()
	return r.publisher.Publish(ctx, recipientID)
}

// take 从集合里取出一个接收者，同时删掉它；集合是空的时返回 false。
func (r *Retrier) take() (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.pending {
		delete(r.pending, id)
		return id, true
	}
	return 0, false
}

// add 记下一个接收者。已经记着的不用再记；记满了就不记，这个人要等页面下一次轮询或重新连接才看到新通知。
func (r *Retrier) add(recipientID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.pending[recipientID]; ok {
		return
	}
	if len(r.pending) >= r.limit {
		slog.Warn("等着补发的人太多，这个提示不补发了：作者要等页面下一次轮询或重连才看到新通知",
			"limit", r.limit, "recipient_id", recipientID)
		return
	}
	r.pending[recipientID] = struct{}{}
}
