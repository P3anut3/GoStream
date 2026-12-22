// Package mq 负责和 RabbitMQ 打交道：声明交换机和队列，发消息，收消息。
package mq

import (
	"fmt"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// 交换机和队列的名字。
const (
	// EventsExchange 收所有业务事件，按 routing key（事件类型）分发到各个队列。
	EventsExchange = "gostream.events"
	// NotificationsQueue 是通知队列：第 3 步的消费者从这里取点赞、评论事件，写成通知。
	NotificationsQueue = "gostream.notifications"
	// LikeCountsQueue 是计数队列：点赞、取消点赞的事件从这里取，把视频的赞重新数一遍。
	LikeCountsQueue = "gostream.like-counts"
	// LikesQueue 是点赞队列：API 把点赞、取消点赞存进来就回复用户，worker 从这里取，攒一批写进 MySQL。
	// 里面的是“要做的事”，不是已经发生的事件，只有一个去处，所以不经过 EventsExchange，直接发进队列。
	LikesQueue = "gostream.likes"
	// FeedInboxQueue 是收件箱队列：视频发布以后推进粉丝的关注流收件箱，关注了新的人以后删掉收件箱。
	// 它靠顺序说明推送跟到了哪里（见 outbox.Heartbeat），所以同一时刻只让一个消费者取：别的 worker 连着等，
	// 正在取的那个断开了才接上。
	FeedInboxQueue = "gostream.feed-inbox"
	// DeadLetterExchange 和 DeadLetterQueue 隔离处理不了的消息。几个队列共用一个死信队列，
	// 名字是只有通知队列时起的；消息头 x-death 里写着它原来在哪个队列。
	DeadLetterExchange = "gostream.events.dead"
	DeadLetterQueue    = "gostream.notifications.dead"
	// MaxDeliveries：一条消息最多投递这么多次，还没被处理掉就移进死信队列。
	MaxDeliveries = 5
)

// NotificationEventTypes 是通知队列接收的事件类型，也就是它绑定的 routing key。
// LikeCountEventTypes 是计数队列接收的：别人点赞的事件两个队列都要，取消点赞和给自己点赞的只有计数要。
// FeedInboxEventTypes 是收件箱队列接收的，最后一种是投递员的心跳。
// 新增事件类型时至少要加在一个里面，否则发布会被退回、留在发件箱里。
var (
	NotificationEventTypes = []string{outbox.TypeLikeCreated, outbox.TypeCommentCreated}
	LikeCountEventTypes    = []string{outbox.TypeLikeCreated, outbox.TypeLikeChanged}
	FeedInboxEventTypes    = []string{outbox.TypeVideoPublished, outbox.TypeFollowCreated, outbox.TypeHeartbeat}
)

// DeclareTopology 声明交换机、通知队列、计数队列、点赞队列、收件箱队列和死信队列，并把它们绑在一起。
// 声明是幂等的：已经存在且参数相同就什么都不做，所以每次连接时都可以调用。
// 队列的参数建好以后就改不了（参数不同会报 PRECONDITION_FAILED），所以死信设置在这一步一起建好。
func DeclareTopology(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(EventsExchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("声明交换机 %s 失败: %w", EventsExchange, err)
	}
	if err := ch.ExchangeDeclare(DeadLetterExchange, amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("声明交换机 %s 失败: %w", DeadLetterExchange, err)
	}
	if _, err := ch.QueueDeclare(DeadLetterQueue, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeQuorum,
	}); err != nil {
		return fmt.Errorf("声明队列 %s 失败: %w", DeadLetterQueue, err)
	}
	if err := ch.QueueBind(DeadLetterQueue, "", DeadLetterExchange, false, nil); err != nil {
		return fmt.Errorf("绑定队列 %s 失败: %w", DeadLetterQueue, err)
	}
	// quorum 队列：数据写进磁盘并且可以多节点复制，重启不丢；超过投递次数的消息进死信交换机。
	for _, queue := range []struct {
		name        string
		eventTypes  []string
		oneConsumer bool // 同一时刻只有一个消费者取，消息严格按顺序处理
	}{
		{NotificationsQueue, NotificationEventTypes, false},
		{LikeCountsQueue, LikeCountEventTypes, false},
		{LikesQueue, nil, false},
		{FeedInboxQueue, FeedInboxEventTypes, true},
	} {
		args := amqp.Table{
			amqp.QueueTypeArg:        amqp.QueueTypeQuorum,
			"x-dead-letter-exchange": DeadLetterExchange,
			"x-delivery-limit":       MaxDeliveries,
		}
		if queue.oneConsumer {
			args[amqp.SingleActiveConsumerArg] = true
		}
		if _, err := ch.QueueDeclare(queue.name, true, false, false, false, args); err != nil {
			return fmt.Errorf("声明队列 %s 失败: %w", queue.name, err)
		}
		for _, eventType := range queue.eventTypes {
			if err := ch.QueueBind(queue.name, eventType, EventsExchange, false, nil); err != nil {
				return fmt.Errorf("绑定 %s 到队列 %s 失败: %w", eventType, queue.name, err)
			}
		}
	}
	return nil
}
