package mq

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// ErrReject 表示这条消息处理不了，重试也没用：消费者拒绝它，RabbitMQ 把它移进死信队列。
// Handler 返回的错误用 errors.Is 能判断出 ErrReject 时生效。
var ErrReject = errors.New("消息无法处理")

// Handler 处理一条消息还原出来的事件。
//   - 返回 nil：处理完了，确认（ACK），RabbitMQ 删除这条消息；
//   - 返回包含 ErrReject 的错误：拒绝，消息进死信队列；
//   - 返回其他错误（比如数据库连不上）：消息本身没问题，等一会儿再处理同一条，不退回队列。
type Handler func(ctx context.Context, e outbox.Event) error

// BatchHandler 一次处理一批事件：要么全部处理完，返回 nil；要么一条都不算处理过，返回错误。
// 返回错误时不用说明是哪一条的问题：消费者会把这一批对半拆开再试，拆到只剩一条时交给 Handler 分辨。
type BatchHandler func(ctx context.Context, events []outbox.Event) error

// Consumer 从一个队列取消息，处理完再确认。设了 BatchHandler 就攒成一批一起处理、一起确认，
// 没设就一条一条来。RabbitMQ 连不上或者连接断了，它等一会儿重新连接，不会退出。
type Consumer struct {
	URL          string        // amqp://用户名:密码@主机:端口/，里面有密码，不能打印
	Queue        string        // 从哪个队列取；为空时用通知队列
	Handler      Handler       // 处理每条消息；攒批时也必须有，一批只有一条、或者拆到只剩一条时用它
	BatchHandler BatchHandler  // 一次处理一批；为 nil 时不攒批
	BatchSize    int           // 一批最多多少条；为 0 时用 200
	BatchWait    time.Duration // 拿到一批的第一条以后，最多再等多久；为 0 时用 20 毫秒
	Prefetch     int           // 最多同时拿着多少条还没确认的消息；为 0 时用 10，攒批时用两批的量
	MaxBackoff   time.Duration // 重连、重试最长等多久；为 0 时用 30 秒
	Timeout      time.Duration // 建立连接最多等多久；为 0 时用 5 秒
}

// Run 一直消费，直到 ctx 被取消（收到停止信号）才返回。
// 连不上或者断开时等 1、2、4……秒再连，最长 MaxBackoff；订阅成功过一次，就从头开始算。
func (c *Consumer) Run(ctx context.Context) {
	backoff := c.firstBackoff()
	for {
		subscribed, err := c.consume(ctx)
		if ctx.Err() != nil {
			return // 收到停止信号：还没确认的消息随连接关闭回到队列，下次启动再处理
		}
		if subscribed {
			backoff = c.firstBackoff()
		}
		log.Printf("消费队列 %s 中断: %v，%v 后重连", c.queue(), err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, c.maxBackoff())
	}
}

// consume 连接 RabbitMQ、订阅队列，然后一批一批（没设 BatchHandler 时一条一条）处理，
// 直到连接出问题或 ctx 被取消。subscribed 表示这次订阅成功过。
// 返回时关闭连接，还没确认的消息会回到队列。
func (c *Consumer) consume(ctx context.Context) (subscribed bool, err error) {
	conn, err := amqp.DialConfig(c.URL, amqp.Config{Dial: amqp.DefaultDial(c.timeout())})
	if err != nil {
		return false, fmt.Errorf("连接 RabbitMQ 失败: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return false, fmt.Errorf("打开 RabbitMQ 通道失败: %w", err)
	}
	if err := DeclareTopology(ch); err != nil {
		return false, err
	}
	// prefetch：RabbitMQ 最多先推这么多条还没确认的消息过来，确认一条再补一条。
	if err := ch.Qos(c.prefetch(), 0, false); err != nil {
		return false, fmt.Errorf("设置 prefetch 失败: %w", err)
	}
	// autoAck 为 false：处理完由我们确认；没确认的消息在连接断开后回到队列，不会丢。
	deliveries, err := ch.Consume(c.queue(), "", false, false, false, false, nil)
	if err != nil {
		return false, fmt.Errorf("订阅队列 %s 失败: %w", c.queue(), err)
	}
	for {
		// 停止信号来的时候，手里那条可能没处理完，不能接着处理后面的，否则顺序就乱了。只靠下面的 select 不够：
		// 停止信号和下一条消息都到了的话，它是随便挑一个的。
		if ctx.Err() != nil {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return true, nil
		case d, open := <-deliveries:
			if !open {
				return true, errors.New("RabbitMQ 关闭了连接或取消了订阅")
			}
			if c.BatchHandler == nil {
				err = c.handle(ctx, d)
			} else {
				err = c.handleBatch(ctx, c.collect(ctx, d, deliveries))
			}
			if err != nil {
				return true, err
			}
		}
	}
}

// collect 从第一条消息开始攒一批：攒够 BatchSize 条，或者从拿到第一条起等满 BatchWait，就不再等了。
// 这一小会儿不能省：消息是一条一条送到的，不等的话，几乎每次都只有一条，等于没有攒。
func (c *Consumer) collect(ctx context.Context, first amqp.Delivery, deliveries <-chan amqp.Delivery) []amqp.Delivery {
	batch := []amqp.Delivery{first}
	timer := time.NewTimer(c.batchWait())
	defer timer.Stop()
	for len(batch) < c.batchSize() {
		select {
		case d, open := <-deliveries:
			if !open {
				return batch // 连接断了：照样处理，但确认会失败；重连以后 RabbitMQ 会再送一次
			}
			batch = append(batch, d)
		case <-timer.C:
			return batch
		case <-ctx.Done():
			return batch
		}
	}
	return batch
}

// handleBatch 处理一批消息：一起处理，一起确认。
// 有消息还原不了，或者这一批处理失败，就对半拆开，两半依次再试，直到只剩一条，交给 Handler 分辨：
//   - 一批里有一条坏的：拆几次就能把它单独分出来送进死信队列，好的大多还是成批处理；
//   - 数据库连不上：拆到第一条，在它上面原地重试；恢复以后剩下的还是一批一批处理，不会变成一条一条。
//
// 返回错误表示确认或拒绝没有送到（通道断了），需要重新连接；RabbitMQ 会重新投递没确认的消息。
func (c *Consumer) handleBatch(ctx context.Context, batch []amqp.Delivery) error {
	if ctx.Err() != nil {
		return nil // 收到停止信号：不确认，连接关闭后消息回到队列
	}
	if len(batch) == 1 {
		return c.handle(ctx, batch[0])
	}
	if err := c.tryBatch(ctx, batch); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("一次处理 %d 个事件失败，对半拆开再试: %v", len(batch), err)
		half := len(batch) / 2
		if err := c.handleBatch(ctx, batch[:half]); err != nil {
			return err
		}
		return c.handleBatch(ctx, batch[half:])
	}
	// 先处理完（数据库已经提交），再确认。multiple 为 true：这一条和它前面所有还没确认的，一次全部确认；
	// 更早的都已经确认或拒绝过了，所以正好是这一批。
	if err := batch[len(batch)-1].Ack(true); err != nil {
		return fmt.Errorf("确认 %d 个事件失败: %w", len(batch), err)
	}
	return nil
}

// tryBatch 把一批消息还原成事件，一起交给 BatchHandler。
func (c *Consumer) tryBatch(ctx context.Context, batch []amqp.Delivery) error {
	events := make([]outbox.Event, len(batch))
	for i, d := range batch {
		event, err := toEvent(d)
		if err != nil {
			return err
		}
		events[i] = event
	}
	return c.BatchHandler(ctx, events)
}

// handle 处理一条消息，直到确认、拒绝，或者 ctx 被取消。
// 返回错误表示确认或拒绝没有送到（通道断了），需要重新连接；RabbitMQ 会重新投递这条消息。
func (c *Consumer) handle(ctx context.Context, d amqp.Delivery) error {
	event, err := toEvent(d)
	if err != nil {
		log.Printf("拒绝消息，移进死信队列: %v", err)
		if err := d.Reject(false); err != nil {
			return fmt.Errorf("拒绝消息失败: %w", err)
		}
		return nil
	}
	backoff := c.firstBackoff()
	for {
		err := c.Handler(ctx, event)
		switch {
		case err == nil:
			// 先处理完（数据库已经提交），再确认：确认之前进程挂了，消息会重新投递，不会丢。
			if err := d.Ack(false); err != nil {
				return fmt.Errorf("确认事件 %d 失败: %w", event.ID, err)
			}
			return nil
		case errors.Is(err, ErrReject):
			log.Printf("事件 %d 无法处理，移进死信队列: %v", event.ID, err)
			if err := d.Reject(false); err != nil {
				return fmt.Errorf("拒绝事件 %d 失败: %w", event.ID, err)
			}
			return nil
		case ctx.Err() != nil:
			return nil // 收到停止信号：不确认，连接关闭后消息回到队列
		}
		// 暂时的错误：消息拿在手里，等一会儿再试同一条。不退回队列，因为退回一次就算一次投递，
		// 数据库停机几秒钟，就可能把没问题的消息送进死信队列。
		log.Printf("处理事件 %d 失败: %v，%v 后重试", event.ID, err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, c.maxBackoff())
	}
}

// toEvent 把消息还原成发件箱事件：message_id 是事件 ID，type 是事件类型，消息体是事件内容，
// timestamp 是事件发生的时间。message_id 不是事件 ID 的消息无法处理。
// 消息没带时间，或者时间比现在晚一小时以上（时钟明显不对），就用现在的时间；
// 两台机器的时钟差几秒很正常，这种情况保留消息里的时间。
func toEvent(d amqp.Delivery) (outbox.Event, error) {
	id, err := strconv.ParseUint(d.MessageId, 10, 64)
	if err != nil || id == 0 {
		return outbox.Event{}, fmt.Errorf("message_id %q 不是事件 ID", d.MessageId)
	}
	createdAt, now := d.Timestamp, time.Now()
	if createdAt.Unix() <= 0 || createdAt.After(now.Add(time.Hour)) {
		createdAt = now
	}
	return outbox.Event{ID: id, Type: d.Type, Payload: d.Body, CreatedAt: createdAt}, nil
}

func (c *Consumer) queue() string {
	if c.Queue == "" {
		return NotificationsQueue
	}
	return c.Queue
}

func (c *Consumer) batchSize() int {
	if c.BatchSize <= 0 {
		return 200
	}
	return c.BatchSize
}

func (c *Consumer) batchWait() time.Duration {
	if c.BatchWait <= 0 {
		return 20 * time.Millisecond
	}
	return c.BatchWait
}

// prefetch 攒批时默认是两批的量：至少要有一批，不然永远凑不满；多出一批，是为了写这一批的时候，
// 下一批已经送到手边了。
func (c *Consumer) prefetch() int {
	switch {
	case c.Prefetch > 0:
		return c.Prefetch
	case c.BatchHandler != nil:
		return 2 * c.batchSize()
	default:
		return 10
	}
}

func (c *Consumer) maxBackoff() time.Duration {
	if c.MaxBackoff <= 0 {
		return 30 * time.Second
	}
	return c.MaxBackoff
}

// firstBackoff 是第一次等待的时间：1 秒；MaxBackoff 比 1 秒还短时用 MaxBackoff（测试里用）。
func (c *Consumer) firstBackoff() time.Duration {
	return min(time.Second, c.maxBackoff())
}

func (c *Consumer) timeout() time.Duration {
	if c.Timeout <= 0 {
		return 5 * time.Second
	}
	return c.Timeout
}
