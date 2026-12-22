package mq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// tagged is a message with its own delivery tag, as the consumer sees them in a batch.
func tagged(a *answers, tag uint64, id string) amqp.Delivery {
	d := message(a, id)
	d.DeliveryTag = tag
	return d
}

func eventIDs(events []outbox.Event) []uint64 {
	ids := make([]uint64, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	return ids
}

func messageIDs(batch []amqp.Delivery) []string {
	ids := make([]string, len(batch))
	for i, d := range batch {
		ids[i] = d.MessageId
	}
	return ids
}

// TestCollect: a batch ends when it is full, when BatchWait has passed since its first message, when
// the connection is gone or when the worker stops, whichever comes first.
func TestCollect(t *testing.T) {
	a := &answers{}
	for _, tc := range []struct {
		name     string
		size     int
		arrivals []time.Duration // when messages 2, 3, … arrive; message 1 is there at 0
		closeAt  time.Duration   // when the connection closes; 0: never
		stopAt   time.Duration   // when the worker stops; 0: never
		want     []string
		wantTime time.Duration
	}{
		{name: "full_batch_does_not_wait", size: 3, arrivals: []time.Duration{0, 0, 0, 0}, want: []string{"1", "2", "3"}},
		{name: "batch_of_one_does_not_wait", size: 1, arrivals: []time.Duration{0}, want: []string{"1"}},
		{name: "alone_after_the_wait", size: 3, want: []string{"1"}, wantTime: 20 * time.Millisecond},
		// The wait counts from the first message: a steady trickle must not stretch it.
		{name: "wait_is_not_extended", size: 9, arrivals: []time.Duration{15 * time.Millisecond, 25 * time.Millisecond}, want: []string{"1", "2"}, wantTime: 20 * time.Millisecond},
		{name: "full_before_the_wait_is_over", size: 2, arrivals: []time.Duration{5 * time.Millisecond}, want: []string{"1", "2"}, wantTime: 5 * time.Millisecond},
		{name: "connection_closed", size: 9, arrivals: []time.Duration{5 * time.Millisecond}, closeAt: 10 * time.Millisecond, want: []string{"1", "2"}, wantTime: 10 * time.Millisecond},
		{name: "worker_stops", size: 9, arrivals: []time.Duration{5 * time.Millisecond}, stopAt: 10 * time.Millisecond, want: []string{"1", "2"}, wantTime: 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				deliveries := make(chan amqp.Delivery, 16)
				start := time.Now()
				go func() { // one goroutine delivers in order and closes last, like the RabbitMQ client
					for i, at := range tc.arrivals {
						time.Sleep(at - time.Since(start))
						deliveries <- tagged(a, uint64(i+2), strconv.Itoa(i+2))
					}
					if tc.closeAt > 0 {
						time.Sleep(tc.closeAt - time.Since(start))
						close(deliveries)
					}
				}()
				if tc.stopAt > 0 {
					time.AfterFunc(tc.stopAt, cancel)
				}
				c := &Consumer{BatchSize: tc.size, BatchWait: 20 * time.Millisecond}
				batch := c.collect(ctx, tagged(a, 1, "1"), deliveries)
				if got := messageIDs(batch); !slices.Equal(got, tc.want) {
					t.Errorf("got messages %v, want %v", got, tc.want)
				}
				if took := time.Since(start); took != tc.wantTime {
					t.Errorf("took %v, want %v", took, tc.wantTime)
				}
				time.Sleep(50 * time.Millisecond) // let the late arrivals finish inside the bubble
			})
		})
	}
}

// TestHandleBatchAcknowledgesOnce: the whole batch goes to the batch handler in order, and one
// acknowledgement, sent after it is done, covers every message.
func TestHandleBatchAcknowledgesOnce(t *testing.T) {
	discardLogs(t)
	a := &answers{}
	var got []outbox.Event
	c := &Consumer{
		Handler: func(context.Context, outbox.Event) error {
			t.Error("a batch that succeeds must not be handled again one by one")
			return nil
		},
		BatchHandler: func(_ context.Context, events []outbox.Event) error {
			got = events
			a.add("handled")
			return nil
		},
	}
	batch := []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42"), tagged(a, 7, "43")}
	if err := c.handleBatch(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if log := a.entries(); !slices.Equal(log, []string{"handled", "ack 7 multiple=true"}) {
		t.Fatalf("answers: %v", log)
	}
	if ids := eventIDs(got); !slices.Equal(ids, []uint64{41, 42, 43}) {
		t.Fatalf("the batch handler got events %v", ids)
	}
	if e := got[1]; e.Type != outbox.TypeLikeCreated || string(e.Payload) != `{"actor_id":1}` || !e.CreatedAt.Equal(messageTime) {
		t.Fatalf("event 42 arrived as %+v", e)
	}
}

// TestHandleBatchSplitsWhatFails: one bad message must not take the good ones with it, so a batch that
// cannot be handled as a whole is split in halves, down to the bad message; everything else is still
// handled in batches, in order.
func TestHandleBatchSplitsWhatFails(t *testing.T) {
	discardLogs(t)
	batchOf := func(a *answers, n int) []amqp.Delivery {
		batch := make([]amqp.Delivery, n)
		for i := range batch {
			batch[i] = tagged(a, uint64(i+1), strconv.Itoa(100+i+1))
		}
		return batch
	}
	t.Run("one_bad_event_among_eight", func(t *testing.T) {
		a := &answers{}
		c := &Consumer{
			Handler: func(_ context.Context, e outbox.Event) error {
				a.add(fmt.Sprintf("single %d", e.ID))
				if e.ID == 106 {
					return fmt.Errorf("%w: unknown type", ErrReject)
				}
				return nil
			},
			BatchHandler: func(_ context.Context, events []outbox.Event) error {
				ids := eventIDs(events)
				if slices.Contains(ids, 106) {
					a.add(fmt.Sprintf("failed %v", ids))
					return errors.New("one of them is invalid")
				}
				a.add(fmt.Sprintf("batch %v", ids))
				return nil
			},
		}
		if err := c.handleBatch(context.Background(), batchOf(a, 8)); err != nil {
			t.Fatal(err)
		}
		if want := []string{
			"failed [101 102 103 104 105 106 107 108]",
			"batch [101 102 103 104]", "ack 4 multiple=true",
			"failed [105 106 107 108]",
			"failed [105 106]",
			"single 105", "ack 5 multiple=false",
			"single 106", "reject 6 requeue=false",
			"batch [107 108]", "ack 8 multiple=true",
		}; !slices.Equal(a.entries(), want) {
			t.Fatalf("got\n%v\nwant\n%v", a.entries(), want)
		}
	})
	// While the database is down the batch shrinks to its first message, which is retried in place;
	// once it is back the rest goes on in batches again, not one by one.
	t.Run("database_back_after_a_while", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &answers{}
			start := time.Now()
			down := func() bool { return time.Since(start) < 2500*time.Millisecond }
			batches, singles := 0, 0
			c := &Consumer{
				Handler: func(context.Context, outbox.Event) error {
					if down() {
						return errors.New("database unavailable")
					}
					singles++
					return nil
				},
				BatchHandler: func(context.Context, []outbox.Event) error {
					if down() {
						return errors.New("database unavailable")
					}
					batches++
					return nil
				},
			}
			if err := c.handleBatch(context.Background(), batchOf(a, 1024)); err != nil {
				t.Fatal(err)
			}
			if singles != 2 || batches != 9 {
				t.Fatalf("got %d single messages and %d batches, want messages 1 and 2 alone and then batches of 2, 4, … 512", singles, batches)
			}
			if log := a.entries(); len(log) != 11 || log[10] != "ack 1024 multiple=true" {
				t.Fatalf("answers: %v", log)
			}
			if waited := time.Since(start); waited != 3*time.Second {
				t.Fatalf("waited %v, want the first message retried after 1 s and 2 s more", waited)
			}
		})
	})
	// A single message goes straight to Handler, which tells a bad message from a temporary failure.
	t.Run("a_batch_of_one", func(t *testing.T) {
		a := &answers{}
		c := &Consumer{
			Handler: func(context.Context, outbox.Event) error { return ErrReject },
			BatchHandler: func(context.Context, []outbox.Event) error {
				t.Error("one message is no batch")
				return nil
			},
		}
		if err := c.handleBatch(context.Background(), batchOf(a, 1)); err != nil {
			t.Fatal(err)
		}
		if log := a.entries(); !slices.Equal(log, []string{"reject 1 requeue=false"}) {
			t.Fatalf("answers: %v", log)
		}
	})
	t.Run("a_message_without_an_event_id", func(t *testing.T) {
		a := &answers{}
		var single []uint64
		c := &Consumer{
			Handler: func(_ context.Context, e outbox.Event) error { single = append(single, e.ID); return nil },
			BatchHandler: func(context.Context, []outbox.Event) error {
				t.Error("the batch handler must not see a batch with an unreadable message")
				return nil
			},
		}
		batch := []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "not-an-id"), tagged(a, 7, "43")}
		if err := c.handleBatch(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		if log := a.entries(); !slices.Equal(log, []string{"ack 5 multiple=false", "reject 6 requeue=false", "ack 7 multiple=false"}) {
			t.Fatalf("answers: %v", log)
		}
		if !slices.Equal(single, []uint64{41, 43}) {
			t.Fatalf("handled one by one: %v", single)
		}
	})
	t.Run("an_event_that_cannot_be_handled", func(t *testing.T) {
		a := &answers{}
		c := &Consumer{
			Handler: func(_ context.Context, e outbox.Event) error {
				if e.ID == 42 {
					return fmt.Errorf("%w: unknown type", ErrReject)
				}
				return nil
			},
			BatchHandler: func(context.Context, []outbox.Event) error { return errors.New("one of them is invalid") },
		}
		batch := []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42"), tagged(a, 7, "43")}
		if err := c.handleBatch(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		if log := a.entries(); !slices.Equal(log, []string{"ack 5 multiple=false", "reject 6 requeue=false", "ack 7 multiple=false"}) {
			t.Fatalf("only event 42 may go to the dead-letter queue, answers: %v", log)
		}
	})
	// While the database is down the batch stops at its first message and retries it in place, as
	// without batches; nothing goes back to the queue.
	t.Run("database_down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &answers{}
			tries := 0
			c := &Consumer{
				Handler: func(_ context.Context, e outbox.Event) error {
					if e.ID == 41 {
						if tries++; tries <= 2 {
							return errors.New("database unavailable")
						}
					}
					return nil
				},
				BatchHandler: func(context.Context, []outbox.Event) error { return errors.New("database unavailable") },
			}
			start := time.Now()
			if err := c.handleBatch(context.Background(), []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42")}); err != nil {
				t.Fatal(err)
			}
			if log := a.entries(); !slices.Equal(log, []string{"ack 5 multiple=false", "ack 6 multiple=false"}) {
				t.Fatalf("answers: %v", log)
			}
			if waited := time.Since(start); waited != 3*time.Second || tries != 3 {
				t.Fatalf("event 41 took %d tries over %v, want 3 over 1 s + 2 s", tries, waited)
			}
		})
	})
}

// TestHandleBatchStopsWithoutAnswering: what is not finished when the worker stops goes back to the
// queue when the connection closes.
func TestHandleBatchStopsWithoutAnswering(t *testing.T) {
	discardLogs(t)
	t.Run("while_handling_the_batch", func(t *testing.T) {
		a := &answers{}
		ctx, cancel := context.WithCancel(context.Background())
		c := &Consumer{
			Handler: func(context.Context, outbox.Event) error {
				t.Error("a stopping worker must not start over one by one")
				return nil
			},
			BatchHandler: func(ctx context.Context, _ []outbox.Event) error { cancel(); return ctx.Err() },
		}
		if err := c.handleBatch(ctx, []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42")}); err != nil {
			t.Fatal(err)
		}
		if log := a.entries(); len(log) != 0 {
			t.Fatalf("answers: %v", log)
		}
	})
	t.Run("between_two_single_messages", func(t *testing.T) {
		a := &answers{}
		ctx, cancel := context.WithCancel(context.Background())
		var single []uint64
		c := &Consumer{
			Handler:      func(_ context.Context, e outbox.Event) error { single = append(single, e.ID); cancel(); return nil },
			BatchHandler: func(context.Context, []outbox.Event) error { return errors.New("one of them is invalid") },
		}
		if err := c.handleBatch(ctx, []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42")}); err != nil {
			t.Fatal(err)
		}
		if log := a.entries(); !slices.Equal(log, []string{"ack 5 multiple=false"}) || !slices.Equal(single, []uint64{41}) {
			t.Fatalf("event 41 was finished and 42 not started, got answers %v for events %v", log, single)
		}
	})
}

// TestHandleBatchReportsALostChannel: when an answer cannot be sent the consumer must reconnect, and
// it does not go on with the rest of the batch.
func TestHandleBatchReportsALostChannel(t *testing.T) {
	discardLogs(t)
	lost := errors.New("channel/connection is not open")
	for name, batchError := range map[string]error{"whole_batch": nil, "one_by_one": errors.New("one of them is invalid")} {
		t.Run(name, func(t *testing.T) {
			a := &answers{fail: lost}
			c := &Consumer{
				Handler:      func(context.Context, outbox.Event) error { return nil },
				BatchHandler: func(context.Context, []outbox.Event) error { return batchError },
			}
			err := c.handleBatch(context.Background(), []amqp.Delivery{tagged(a, 5, "41"), tagged(a, 6, "42")})
			if !errors.Is(err, lost) {
				t.Fatalf("expected the channel error, got %v", err)
			}
			if log := a.entries(); len(log) != 1 {
				t.Fatalf("one answer fails, then nothing more is tried: %v", log)
			}
		})
	}
}

func TestConsumerBatchDefaults(t *testing.T) {
	handler := func(context.Context, []outbox.Event) error { return nil }
	c := &Consumer{BatchHandler: handler}
	if c.batchSize() != 200 || c.batchWait() != 20*time.Millisecond || c.prefetch() != 400 {
		t.Fatalf("defaults: size %d, wait %v, prefetch %d", c.batchSize(), c.batchWait(), c.prefetch())
	}
	c = &Consumer{BatchHandler: handler, BatchSize: 50, BatchWait: 5 * time.Millisecond}
	if c.batchSize() != 50 || c.batchWait() != 5*time.Millisecond || c.prefetch() != 100 {
		t.Fatalf("settings: size %d, wait %v, prefetch %d", c.batchSize(), c.batchWait(), c.prefetch())
	}
	if c.Prefetch = 7; c.prefetch() != 7 {
		t.Fatalf("an explicit prefetch must win, got %d", c.prefetch())
	}
	if c = (&Consumer{BatchSize: 50}); c.prefetch() != 10 {
		t.Fatalf("without a batch handler prefetch stays at 10, got %d", c.prefetch())
	}
}

// TestConsumerBatchRabbitMQIntegration consumes batches from a real RabbitMQ: a full queue arrives in
// full batches, in order and once; one acknowledgement empties the queue; an event nobody can handle
// is the only one to be dead-lettered; and a batch that is not finished goes back to the queue.
// GOSTREAM_TEST_AMQP_URL must point to a disposable broker; the test empties its queues.
func TestConsumerBatchRabbitMQIntegration(t *testing.T) {
	url := os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if url == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	discardLogs(t)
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
	for _, queue := range []string{NotificationsQueue, LikeCountsQueue, DeadLetterQueue} {
		if _, err := ch.QueuePurge(queue, false); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { purgeLikeCounts(t, url) }) // the like events below reach that queue too
	ready := func(queue string) int {
		t.Helper()
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return q.Messages
	}
	waitUntil := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %s", what)
			}
		}
	}
	p := &Publisher{URL: url, Timeout: 10 * time.Second}
	defer p.Close()
	publish := func(from, to uint64) {
		t.Helper()
		var events []outbox.Event
		for id := from; id <= to; id++ {
			events = append(events, outbox.Event{ID: id, Type: outbox.TypeLikeCreated, Payload: fmt.Appendf(nil, `{"n":%d}`, id), CreatedAt: messageTime})
		}
		if confirmed, err := p.Publish(ctx, events); err != nil || len(confirmed) != len(events) {
			t.Fatalf("publishing %d to %d: %d confirmed, %v", from, to, len(confirmed), err)
		}
		waitUntil("the messages are queued", func() bool { return ready(NotificationsQueue) == len(events) })
	}
	start := func(c *Consumer) func() {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { c.Run(runCtx); close(done) }()
		return func() {
			t.Helper()
			stop()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the consumer did not stop after its context was canceled")
			}
		}
	}

	var mu sync.Mutex
	var batches [][]uint64
	var single []uint64
	const poison = 1050
	consumer := &Consumer{URL: url, BatchSize: 100, BatchWait: time.Second, MaxBackoff: 50 * time.Millisecond,
		BatchHandler: func(_ context.Context, events []outbox.Event) error {
			mu.Lock()
			defer mu.Unlock()
			ids := eventIDs(events)
			if slices.Contains(ids, poison) {
				return errors.New("one of them is invalid")
			}
			batches = append(batches, ids)
			return nil
		},
		Handler: func(_ context.Context, e outbox.Event) error {
			mu.Lock()
			defer mu.Unlock()
			if e.ID == poison {
				return ErrReject
			}
			single = append(single, e.ID)
			return nil
		}}
	counts := func() (inBatches, alone int) {
		mu.Lock()
		defer mu.Unlock()
		for _, ids := range batches {
			inBatches += len(ids)
		}
		return inBatches, len(single)
	}

	// 1000 waiting messages arrive in ten full batches, in the order they were sent.
	publish(1, 1000)
	stop := start(consumer)
	waitUntil("1000 events are handled", func() bool { n, _ := counts(); return n >= 1000 })
	stop() // whatever was not acknowledged would now go back to the queue
	time.Sleep(300 * time.Millisecond)
	if n := ready(NotificationsQueue); n != 0 {
		t.Fatalf("one acknowledgement must cover the whole batch, %d messages came back", n)
	}
	if len(batches) != 10 || len(single) != 0 {
		t.Fatalf("got %d batches and %d single events, want 10 full batches", len(batches), len(single))
	}
	if all := slices.Concat(batches...); !slices.IsSorted(all) || all[0] != 1 || all[999] != 1000 || len(slices.Compact(slices.Clone(all))) != 1000 {
		t.Fatalf("every event must arrive once and in order, got %d from %d to %d", len(all), all[0], all[len(all)-1])
	}

	// Event 1050 spoils its batch, which is split until 1050 is on its own: only its neighbour 1049 ends
	// up alone too, the other 98 are still handled in batches, only 1050 is dead-lettered, and the next
	// batch is whole again.
	batches = nil
	publish(1001, 1200)
	stop = start(consumer)
	waitUntil("199 events are handled", func() bool { inBatches, alone := counts(); return inBatches+alone >= 199 })
	stop()
	if inBatches, alone := counts(); inBatches != 198 || !slices.Equal(single, []uint64{1049}) {
		t.Fatalf("got %d events in batches and %d alone (%v), want 198 and event 1049", inBatches, alone, single)
	}
	waitUntil("event 1050 is dead-lettered", func() bool { return ready(DeadLetterQueue) == 1 })
	if d, ok, err := ch.Get(DeadLetterQueue, true); err != nil || !ok || d.MessageId != strconv.Itoa(poison) {
		t.Fatalf("the dead-letter queue must hold event %d, got %q, %v, %v", poison, d.MessageId, ok, err)
	}
	if n := ready(NotificationsQueue); n != 0 {
		t.Fatalf("%d messages are still queued", n)
	}

	// The worker stops in the middle of a batch: nothing was acknowledged, so everything is back.
	received := make(chan int, 10)
	unfinished := &Consumer{URL: url, BatchSize: 50, BatchWait: time.Second, MaxBackoff: 50 * time.Millisecond, Handler: consumer.Handler,
		BatchHandler: func(ctx context.Context, events []outbox.Event) error {
			received <- len(events)
			<-ctx.Done()
			return ctx.Err()
		}}
	publish(2001, 2050)
	stop = start(unfinished)
	select {
	case n := <-received:
		if n != 50 {
			t.Fatalf("the batch had %d events, want 50", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no batch arrived")
	}
	stop()
	waitUntil("the unfinished batch is back in the queue", func() bool { return ready(NotificationsQueue) == 50 })

	// A consumer of the other queue gets the same like events from there, and leaves this queue alone.
	counted := make(chan int, 100)
	counter := &Consumer{URL: url, Queue: LikeCountsQueue, BatchSize: 5000, BatchWait: 300 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		Handler:      func(context.Context, outbox.Event) error { counted <- 1; return nil },
		BatchHandler: func(_ context.Context, events []outbox.Event) error { counted <- len(events); return nil }}
	stop = start(counter)
	total := 0
	for deadline := time.After(10 * time.Second); total < 1250; {
		select {
		case n := <-counted:
			total += n
		case <-deadline:
			t.Fatalf("%s delivered %d of 1250 like events", LikeCountsQueue, total)
		}
	}
	stop()
	if left := ready(NotificationsQueue); total != 1250 || left != 50 {
		t.Fatalf("got %d events from %s and %d left in %s, want 1250 and 50", total, LikeCountsQueue, left, NotificationsQueue)
	}
	if _, err := ch.QueuePurge(NotificationsQueue, false); err != nil {
		t.Fatal(err)
	}
}

// purgeLikeCounts empties the like-counts queue of the disposable broker: every like event a test
// publishes reaches it as well, and the next package's tests must not find it there.
func purgeLikeCounts(t *testing.T, url string) {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Error("cannot connect to the disposable RabbitMQ")
		return
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Error(err)
		return
	}
	if _, err := ch.QueuePurge(LikeCountsQueue, false); err != nil {
		t.Error(err)
	}
}
