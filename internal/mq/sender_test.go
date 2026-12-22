package mq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gostream/internal/outbox"
)

// syncBuffer is a log destination that the test can read while the sender still writes to it.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// captureLogs sends the default logger's lines, of every level, to the returned buffer.
func captureLogs(t *testing.T) *syncBuffer {
	logs, before := &syncBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	return logs
}

func like(id uint64) outbox.Event {
	return outbox.Event{ID: id, Type: "like.op", Payload: fmt.Appendf(nil, `{"user_id":%d}`, id), CreatedAt: messageTime}
}

// runSender runs s until the test ends or stop is called, which waits for Run to return.
func runSender(t *testing.T, s *Sender) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	stop = func() {
		t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after its context was canceled")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 15 seconds in vain: %s", what)
		}
	}
}

// TestSenderWithoutRabbitMQ: nothing waits for a broker that is not there. The sender keeps trying in the
// background; one line says so, the attempts after it are only for debugging, and none has the password.
func TestSenderWithoutRabbitMQ(t *testing.T) {
	logs := captureLogs(t)
	s := &Sender{URL: "amqp://gostream:s3cret@127.0.0.1:1/", Queue: LikesQueue, Timeout: 200 * time.Millisecond, MaxBackoff: 10 * time.Millisecond}
	if err := s.Send(context.Background(), like(1)); !errors.Is(err, ErrNotConnected) || s.Connected() {
		t.Fatalf("before Run: %v", err)
	}
	stop := runSender(t, s)
	waitUntil(t, "three attempts", func() bool { return strings.Count(logs.String(), "level=DEBUG") >= 3 })
	start := time.Now()
	if err := s.Send(context.Background(), like(1)); !errors.Is(err, ErrNotConnected) || s.Connected() {
		t.Fatalf("while Run is trying: %v", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("without a connection Send must fail at once, it took %v", took)
	}
	stop()
	if got := logs.String(); strings.Count(got, "level=WARN") != 1 || strings.Contains(got, "s3cret") {
		t.Errorf("want one warning and no password:\n%s", got)
	}
}

func TestSenderDefaults(t *testing.T) {
	s := &Sender{}
	if s.channels() != 4 || s.timeout() != time.Second || s.maxBackoff() != 5*time.Second || s.firstBackoff() != time.Second {
		t.Errorf("defaults: %d channels, timeout %v, backoff %v to %v", s.channels(), s.timeout(), s.firstBackoff(), s.maxBackoff())
	}
	s = &Sender{Channels: 2, Timeout: time.Minute, MaxBackoff: time.Millisecond}
	if s.channels() != 2 || s.timeout() != time.Minute || s.maxBackoff() != time.Millisecond || s.firstBackoff() != time.Millisecond {
		t.Errorf("settings: %d channels, timeout %v, backoff %v to %v", s.channels(), s.timeout(), s.firstBackoff(), s.maxBackoff())
	}
}

// likesChannel opens a channel of its own to the disposable broker, with an empty likes queue.
func likesChannel(t *testing.T) (brokerURL string, ch *amqp.Channel) {
	t.Helper()
	brokerURL = os.Getenv("GOSTREAM_TEST_AMQP_URL")
	if brokerURL == "" {
		t.Skip("set GOSTREAM_TEST_AMQP_URL to a disposable RabbitMQ")
	}
	conn, err := amqp.Dial(brokerURL)
	if err != nil {
		t.Fatal("cannot connect to the disposable RabbitMQ")
	}
	t.Cleanup(func() { conn.Close() })
	if ch, err = conn.Channel(); err != nil {
		t.Fatal(err)
	}
	if err := DeclareTopology(ch); err != nil {
		t.Fatal(err)
	}
	purge := func() {
		if _, err := ch.QueuePurge(LikesQueue, false); err != nil {
			t.Error(err)
		}
	}
	purge()
	t.Cleanup(purge)
	return brokerURL, ch
}

// take takes n messages from the likes queue and returns them by their ID.
func take(t *testing.T, ch *amqp.Channel, n int) map[string]amqp.Delivery {
	t.Helper()
	messages := make(map[string]amqp.Delivery)
	deadline := time.Now().Add(10 * time.Second)
	for got := 0; got < n; {
		message, ok, err := ch.Get(LikesQueue, true)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			if time.Now().After(deadline) {
				t.Fatalf("found %d messages, want %d", got, n)
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		got++
		messages[message.MessageId] = message
	}
	return messages
}

// TestSenderRabbitMQIntegration: hundreds of requests send at once, and whatever was reported as sent is in
// the queue, stored on disk. A queue that somebody deleted is noticed, not mistaken for success, and made
// again. A request that gives up says nothing about the broker. GOSTREAM_TEST_AMQP_URL must point to a
// disposable broker; the test empties and deletes its likes queue.
func TestSenderRabbitMQIntegration(t *testing.T) {
	brokerURL, ch := likesChannel(t)
	logs := captureLogs(t)
	s := &Sender{URL: brokerURL, Queue: LikesQueue, Timeout: 5 * time.Second, MaxBackoff: 50 * time.Millisecond}
	stop := runSender(t, s)
	waitUntil(t, "the connection", s.Connected)
	ctx := context.Background()

	const requests = 400
	errs := make(chan error, requests)
	for id := uint64(1); id <= requests; id++ {
		go func() { errs <- s.Send(ctx, like(id)) }()
	}
	for range requests {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	messages := take(t, ch, requests)
	if len(messages) != requests {
		t.Fatalf("%d different messages, want %d", len(messages), requests)
	}
	if m := messages["7"]; m.Type != "like.op" || string(m.Body) != `{"user_id":7}` || m.DeliveryMode != amqp.Persistent ||
		m.ContentType != "application/json" || !m.Timestamp.Equal(messageTime) || m.Exchange != "" || m.RoutingKey != LikesQueue {
		t.Fatalf("the message arrived as %+v", m)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Send(canceled, like(500)); !errors.Is(err, context.Canceled) || !s.Connected() {
		t.Fatalf("a request that has given up: %v, connected %v", err, s.Connected())
	}

	if _, err := ch.QueueDelete(LikesQueue, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, like(501)); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("without its queue the message is lost, Send returned %v", err)
	}
	waitUntil(t, "the queue is back", func() bool { return s.Send(ctx, like(502)) == nil })
	if messages := take(t, ch, 1); messages["502"].MessageId != "502" {
		t.Fatalf("found %v", messages)
	}
	if got := strings.Count(logs.String(), "已连上 RabbitMQ"); got != 2 {
		t.Errorf("connected %d times, want 2:\n%s", got, logs)
	}

	stop()
	if err := s.Send(ctx, like(503)); !errors.Is(err, ErrNotConnected) || s.Connected() {
		t.Fatalf("after the stop: %v", err)
	}
}

// TestSenderRefusedMessage: a queue that is full refuses the message. That is a failure of this message only:
// the connection is fine, and once there is room the next one goes through.
func TestSenderRefusedMessage(t *testing.T) {
	brokerURL, ch := likesChannel(t)
	captureLogs(t)
	const full = "gostream.test.full"
	if _, err := ch.QueueDeclare(full, true, false, false, false, amqp.Table{
		amqp.QueueTypeArg: amqp.QueueTypeClassic, "x-max-length": 1, "x-overflow": "reject-publish",
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ch.QueueDelete(full, false, false, false) })
	s := &Sender{URL: brokerURL, Queue: full, Timeout: 5 * time.Second}
	runSender(t, s)
	waitUntil(t, "the connection", s.Connected)
	ctx := context.Background()
	refused := false
	for id := uint64(1); id <= 10 && !refused; id++ { // the queue may take a few more before it notices
		refused = s.Send(ctx, like(id)) != nil
	}
	if !refused || !s.Connected() {
		t.Fatalf("a full queue refused a message: %v, still connected: %v", refused, s.Connected())
	}
	if _, err := ch.QueuePurge(full, false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "there is room again", func() bool { return s.Send(ctx, like(11)) == nil })
}

// proxy forwards connections to the broker until it is frozen: then nothing gets through in either
// direction, but the connections stay and new ones are accepted, as with a broker that hangs.
type proxy struct {
	net.Listener
	target string
	gate   sync.RWMutex // locked while frozen
}

func newProxy(t *testing.T, brokerURL string) (p *proxy, throughProxy string) {
	t.Helper()
	u, err := url.Parse(brokerURL)
	if err != nil {
		t.Fatal("GOSTREAM_TEST_AMQP_URL is not a URL")
	}
	p = &proxy{target: u.Host}
	if p.Listener, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	go func() {
		for {
			client, err := p.Accept()
			if err != nil {
				return
			}
			go p.connect(client)
		}
	}()
	u.Host = p.Addr().String()
	return p, u.String()
}

func (p *proxy) connect(client net.Conn) {
	defer client.Close()
	broker, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer broker.Close()
	go p.pipe(broker, client)
	p.pipe(client, broker)
}

func (p *proxy) pipe(to, from net.Conn) {
	defer to.Close()
	buffer := make([]byte, 32<<10)
	for {
		n, err := from.Read(buffer)
		p.gate.RLock() // waits while the proxy is frozen
		_, writeErr := to.Write(buffer[:n])
		p.gate.RUnlock()
		if err != nil || writeErr != nil {
			return
		}
	}
}

// TestSenderWhenRabbitMQHangs: with a broker that no longer answers, the requests that are waiting give up
// after the timeout, together, and the ones after them do not wait at all. Once the broker answers again,
// so does Send, without anybody having to try it first.
func TestSenderWhenRabbitMQHangs(t *testing.T) {
	brokerURL, ch := likesChannel(t)
	captureLogs(t)
	p, through := newProxy(t, brokerURL)
	const timeout = 500 * time.Millisecond
	s := &Sender{URL: through, Queue: LikesQueue, Timeout: timeout, MaxBackoff: 50 * time.Millisecond}
	runSender(t, s)
	waitUntil(t, "the connection", s.Connected)
	ctx := context.Background()
	if err := s.Send(ctx, like(1)); err != nil {
		t.Fatal(err)
	}

	p.gate.Lock()
	start := time.Now()
	const waiting = 50
	errs := make(chan error, waiting)
	for id := uint64(100); id < 100+waiting; id++ {
		go func() { errs <- s.Send(ctx, like(id)) }()
	}
	for range waiting {
		if err := <-errs; err == nil {
			t.Error("nothing was confirmed")
		}
	}
	if took := time.Since(start); took < timeout/2 || took > 2*timeout {
		t.Errorf("the waiting requests gave up after %v, want about %v", took, timeout)
	}
	start = time.Now()
	for range 100 {
		if err := s.Send(ctx, like(200)); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("while the broker hangs: %v", err)
		}
	}
	if took := time.Since(start); took > timeout/2 {
		t.Errorf("100 requests after the first failure took %v: they must not wait", took)
	}
	p.gate.Unlock()
	waitUntil(t, "sending works again", func() bool { return s.Send(ctx, like(300)) == nil })
	waitUntil(t, "the message", func() bool {
		message, ok, err := ch.Get(LikesQueue, true)
		if err != nil {
			t.Fatal(err)
		}
		return ok && message.MessageId == "300"
	})
}

// TestSenderKeepsItsConnectionWhenRequestsLeave: requests whose clients have gone stop waiting, but the
// others keep the connection.
func TestSenderKeepsItsConnectionWhenRequestsLeave(t *testing.T) {
	brokerURL, ch := likesChannel(t)
	captureLogs(t)
	p, through := newProxy(t, brokerURL)
	s := &Sender{URL: through, Queue: LikesQueue, Timeout: 10 * time.Second}
	runSender(t, s)
	waitUntil(t, "the connection", s.Connected)

	p.gate.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	left, stayed := make(chan error, 1), make(chan error, 1)
	go func() { left <- s.Send(ctx, like(1)) }()
	go func() { stayed <- s.Send(context.Background(), like(2)) }()
	if err := <-left; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	p.gate.Unlock()
	if err := <-stayed; err != nil || !s.Connected() {
		t.Fatalf("the request that stayed: %v", err)
	}
	// The message of the request that left was on its way already: it is in the queue all the same.
	if messages := take(t, ch, 2); messages["1"].MessageId == "" || messages["2"].MessageId == "" {
		t.Fatalf("found %v", messages)
	}
}

// TestLaneReturns: returned messages are found whatever the order in which their requests ask, each once.
func TestLaneReturns(t *testing.T) {
	l := &lane{returns: make(chan amqp.Return, 10), returned: make(map[string]bool)}
	for _, id := range []string{"1", "2", "3"} {
		l.returns <- amqp.Return{MessageId: id}
	}
	var wg sync.WaitGroup
	for id := 1; id <= 5; id++ {
		wg.Go(func() {
			if got := l.wasReturned(strconv.Itoa(id)); got != (id <= 3) {
				t.Errorf("message %d returned: %v", id, got)
			}
		})
	}
	wg.Wait()
	if len(l.returned) != 0 || l.wasReturned("1") {
		t.Errorf("a return must be forgotten once its request has seen it: %v", l.returned)
	}
	close(l.returns)
	if l.wasReturned("4") {
		t.Error("a closed channel returns nothing")
	}
}
