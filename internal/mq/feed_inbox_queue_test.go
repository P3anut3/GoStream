package mq

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// handled records the events one consumer was given; hold, when set, keeps the consumer in an event.
type handled struct {
	mu   sync.Mutex
	ids  []uint64
	hold func(ctx context.Context, id uint64) error
}

func (h *handled) handle(ctx context.Context, e outbox.Event) error {
	h.mu.Lock()
	h.ids = append(h.ids, e.ID)
	h.mu.Unlock()
	if h.hold != nil {
		return h.hold(ctx, e.ID)
	}
	return nil
}

func (h *handled) got() []uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ids)
}

// TestFeedInboxQueueRabbitMQIntegration: a heartbeat only means something when everything sent before it has been
// handled before it. So one consumer at a time takes from the inbox queue, in order, however many are connected;
// when it goes away in the middle, the next one starts with the event that was not finished and keeps the order.
// GOSTREAM_TEST_AMQP_URL must point to a disposable broker; the test empties its queues.
func TestFeedInboxQueueRabbitMQIntegration(t *testing.T) {
	url := os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if url == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	writer := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(writer) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal("cannot connect to the disposable RabbitMQ")
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := DeclareTopology(ch); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.QueuePurge(FeedInboxQueue, false); err != nil {
		t.Fatal(err)
	}
	publisher := &Publisher{URL: url}
	defer publisher.Close()
	send := func(from, to uint64) {
		t.Helper()
		var events []outbox.Event
		for id := from; id <= to; id++ {
			events = append(events, outbox.Event{ID: id, Type: FeedInboxEventTypes[id%3], Payload: json.RawMessage("{}"), CreatedAt: time.Now()})
		}
		if confirmed, err := publisher.Publish(ctx, events); err != nil || len(confirmed) != len(events) {
			t.Fatalf("confirmed %d of %d: %v", len(confirmed), len(events), err)
		}
	}
	numbers := func(from, to uint64) (ids []uint64) {
		for id := from; id <= to; id++ {
			ids = append(ids, id)
		}
		return ids
	}

	first := &handled{hold: func(ctx context.Context, id uint64) error {
		if id == 20 {
			<-ctx.Done() // stopped in the middle of event 20, with ten more already delivered to it
			return ctx.Err()
		}
		return nil
	}}
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstDone := make(chan struct{})
	go func() {
		(&Consumer{URL: url, Queue: FeedInboxQueue, Handler: first.handle}).Run(firstCtx)
		close(firstDone)
	}()
	send(1, 1)
	waitUntil(t, "the first consumer took the first event", func() bool { return len(first.got()) == 1 })
	// The second one subscribes here in the test: Consume returns once RabbitMQ has confirmed the subscription.
	second := &handled{}
	if err := ch.Qos(10, 0, false); err != nil {
		t.Fatal(err)
	}
	deliveries, err := ch.Consume(FeedInboxQueue, "", false, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for d := range deliveries {
			event, err := toEvent(d)
			if err != nil {
				t.Error(err)
			}
			_ = second.handle(ctx, event)
			_ = d.Ack(false)
		}
	}()
	send(2, 60)
	waitUntil(t, "the first consumer is in event 20", func() bool { return len(first.got()) == 20 })
	time.Sleep(300 * time.Millisecond)
	if got := first.got(); !slices.Equal(got, numbers(1, 20)) || len(second.got()) != 0 {
		t.Fatalf("the first consumer got %v, and the second, which must wait, %v", got, second.got())
	}
	cancelFirst()
	<-firstDone
	waitUntil(t, "the second consumer took over", func() bool { return len(second.got()) >= 41 })
	if got := second.got(); !slices.Equal(got, numbers(20, 60)) {
		t.Fatalf("the second consumer must go on with event 20, in order, got %v", got)
	}
}
