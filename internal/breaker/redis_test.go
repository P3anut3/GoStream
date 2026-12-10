package breaker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want Result
	}{
		{"no error", nil, Success},
		{"no such key", redis.Nil, Success},
		{"wrapped no such key", fmt.Errorf("读缓存: %w", redis.Nil), Success},
		{"transaction conflict", redis.TxFailedErr, Success},
		{"caller canceled", context.Canceled, Ignore},
		{"wrapped cancel", fmt.Errorf("查询会话: %w", context.Canceled), Ignore},
		{"deadline while waiting for Redis", context.DeadlineExceeded, Failure},
		{"connection closed", io.EOF, Failure},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}, Failure},
		{"pool timeout", redis.ErrPoolTimeout, Failure},
	} {
		if got := classify(c.err); got != c.want {
			t.Errorf("%s: classify(%v) = %d, want %d", c.name, c.err, got, c.want)
		}
	}
}

func TestConnectionSetupCommands(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		cmd  redis.Cmder
		want bool
	}{
		{redis.NewMapStringInterfaceCmd(ctx, "HELLO", 3, "AUTH", "default", "secret"), true},
		{redis.NewStatusCmd(ctx, "auth", "secret"), true},
		{redis.NewStatusCmd(ctx, "select", 0), true},
		{redis.NewStatusCmd(ctx, "client", "setinfo", "LIB-NAME", "go-redis"), true},
		{redis.NewStringCmd(ctx, "get", "k"), false},
		{redis.NewStatusCmd(ctx, "ping"), false},
		{redis.NewIntCmd(ctx, "publish", "ch", "x"), false},
	} {
		if got := connectionSetup(c.cmd); got != c.want {
			t.Errorf("connectionSetup(%s) = %v, want %v", c.cmd.Name(), got, c.want)
		}
	}
	setup := []redis.Cmder{redis.NewStatusCmd(ctx, "client", "setinfo", "LIB-NAME", "x"), redis.NewStatusCmd(ctx, "client", "setinfo", "LIB-VER", "1")}
	if !allConnectionSetup(setup) {
		t.Error("a pipeline of CLIENT SETINFO is connection setup")
	}
	if allConnectionSetup(append(setup, redis.NewStringCmd(ctx, "get", "k"))) || allConnectionSetup(nil) {
		t.Error("a pipeline with an ordinary command, or an empty one, is not connection setup")
	}
}

// client returns a client of addr with short timeouts and no retries, like the API's, the breaker b
// hooked in, and a counter of its dial attempts.
func client(t *testing.T, addr, password string, b *Breaker) (*redis.Client, *atomic.Int64) {
	t.Helper()
	dials := &atomic.Int64{}
	c := redis.NewClient(&redis.Options{
		Addr:          addr,
		Password:      password,
		DialTimeout:   200 * time.Millisecond,
		ReadTimeout:   100 * time.Millisecond,
		WriteTimeout:  100 * time.Millisecond,
		MaxRetries:    -1,
		DialerRetries: 1,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, network, addr)
		},
	})
	c.AddHook(RedisHook{Breaker: b})
	t.Cleanup(func() { c.Close() })
	return c, dials
}

// refusedAddr returns an address nothing listens on.
func refusedAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	return addr
}

// Answers and error replies mean that Redis works, however many there are.
func TestHookPassesAnswersAndErrorReplies(t *testing.T) {
	server := miniredis.RunT(t)
	b := New(Settings{Failures: 2, Cooldown: time.Minute})
	c, _ := client(t, server.Addr(), "", b)
	ctx := context.Background()
	for range 5 {
		if err := c.Get(ctx, "missing").Err(); !errors.Is(err, redis.Nil) {
			t.Fatalf("GET of a missing key: %v, want redis.Nil", err)
		}
		if err := c.Set(ctx, "k", "v", 0).Err(); err != nil {
			t.Fatal(err)
		}
		if err := c.LPush(ctx, "k", "x").Err(); err == nil || errors.Is(err, ErrOpen) {
			t.Fatalf("LPUSH on a string must be a WRONGTYPE reply, got %v", err)
		}
	}
	if b.State() != Closed {
		t.Fatalf("answers and error replies opened the breaker: %v", b.State())
	}
}

// While Redis is down the breaker opens, and then calls fail with ErrOpen without dialing at all.
func TestHookStopsDialingOnceOpen(t *testing.T) {
	b := New(Settings{Failures: 3, Cooldown: time.Minute})
	c, dials := client(t, refusedAddr(t), "", b)
	ctx := context.Background()
	for i := range 3 {
		if err := c.Get(ctx, "k").Err(); err == nil || errors.Is(err, ErrOpen) {
			t.Fatalf("call %d: %v, want the refused connection", i+1, err)
		}
	}
	if b.State() != Open {
		t.Fatalf("three refused connections must open the breaker, state %v", b.State())
	}
	before := dials.Load()
	cmd := c.Get(ctx, "k")
	if !errors.Is(cmd.Err(), ErrOpen) {
		t.Fatalf("an open breaker must answer ErrOpen, got %v", cmd.Err())
	}
	if err := c.Publish(ctx, "ch", "x").Err(); !errors.Is(err, ErrOpen) {
		t.Fatalf("PUBLISH: %v, want ErrOpen", err)
	}
	if dials.Load() != before || b.Rejected() != 2 {
		t.Fatalf("rejected calls must not dial: %d new dials, %d rejected", dials.Load()-before, b.Rejected())
	}
}

// A pipeline and a MULTI transaction are one call each; rejected, every command of them has ErrOpen.
func TestHookRejectsPipelinesAndTransactions(t *testing.T) {
	server := miniredis.RunT(t)
	b := New(Settings{Failures: 1, Cooldown: time.Minute})
	c, dials := client(t, server.Addr(), "", b)
	ctx := context.Background()
	if _, err := c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Incr(ctx, "n")
		p.Expire(ctx, "n", time.Minute)
		return nil
	}); err != nil {
		t.Fatalf("a transaction through a closed breaker: %v", err)
	}
	call(b, Failure)
	before := dials.Load()
	for name, run := range map[string]func(func(redis.Pipeliner) error) ([]redis.Cmder, error){
		"pipeline": func(f func(redis.Pipeliner) error) ([]redis.Cmder, error) { return c.Pipelined(ctx, f) },
		"MULTI":    func(f func(redis.Pipeliner) error) ([]redis.Cmder, error) { return c.TxPipelined(ctx, f) },
	} {
		var get *redis.StringCmd
		var incr *redis.IntCmd
		_, err := run(func(p redis.Pipeliner) error {
			get = p.Get(ctx, "k")
			incr = p.Incr(ctx, "n")
			return nil
		})
		if !errors.Is(err, ErrOpen) || !errors.Is(get.Err(), ErrOpen) || !errors.Is(incr.Err(), ErrOpen) {
			t.Errorf("%s through an open breaker: %v (GET %v, INCR %v), want ErrOpen for all", name, err, get.Err(), incr.Err())
		}
	}
	if dials.Load() != before {
		t.Fatal("rejected pipelines dialed")
	}
}

// silentServer accepts connections, reads what comes and never answers, like a paused Redis.
func silentServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

// A Redis that does not answer costs every call its timeout, until the breaker opens; then calls fail
// at once.
func TestHookOpensWhenRedisHangs(t *testing.T) {
	b := New(Settings{Failures: 2, Cooldown: time.Minute})
	c, _ := client(t, silentServer(t), "", b)
	ctx := context.Background()
	for i := range 2 {
		start := time.Now()
		err := c.Get(ctx, "k").Err()
		if err == nil || errors.Is(err, ErrOpen) || time.Since(start) < 90*time.Millisecond {
			t.Fatalf("call %d: %v after %v, want a timeout after about 100ms", i+1, err, time.Since(start))
		}
	}
	start := time.Now()
	if err := c.Get(ctx, "k").Err(); !errors.Is(err, ErrOpen) {
		t.Fatalf("after two timeouts: %v, want ErrOpen", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
		t.Fatalf("an open breaker must answer at once, took %v", elapsed)
	}
}

// The probe after the cooldown needs a new connection, and go-redis sends the connection's HELLO and
// AUTH through the hooks, inside the probe. They must not count as a second probe: otherwise every
// probe fails on its own setup and the breaker never closes.
func TestProbeOnANewConnectionCloses(t *testing.T) {
	server := miniredis.RunT(t)
	server.RequireAuth("secret")
	b := New(Settings{Failures: 1, Cooldown: 100 * time.Millisecond})
	c, _ := client(t, server.Addr(), "secret", b)
	ctx := context.Background()
	if err := c.Set(ctx, "k", "v", 0).Err(); err != nil {
		t.Fatal(err)
	}
	server.Close()
	if err := c.Get(ctx, "k").Err(); err == nil || b.State() != Open {
		t.Fatalf("with Redis gone: %v, state %v, want an error and an open breaker", err, b.State())
	}
	if err := server.Restart(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := c.Set(ctx, "k", "v2", 0).Err(); err != nil {
		t.Fatalf("the probe on a new connection: %v", err)
	}
	if b.State() != Closed {
		t.Fatalf("a probe that worked must close the breaker, state %v", b.State())
	}
}

// A call whose context has already ended goes to go-redis untouched, which gives up without the
// network; it neither counts nor gets ErrOpen.
func TestHookLeavesEndedContextsAlone(t *testing.T) {
	b := New(Settings{Failures: 1, Cooldown: time.Minute})
	c, _ := client(t, refusedAddr(t), "", b)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Get(ctx, "k").Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("GET with a canceled context: %v", err)
	}
	if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error { p.Get(ctx, "k"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("pipeline with a canceled context: %v", err)
	}
	if b.State() != Closed {
		t.Fatalf("a canceled call counted as a failure, state %v", b.State())
	}
	call(b, Failure)
	if err := c.Get(ctx, "k").Err(); !errors.Is(err, context.Canceled) || b.Rejected() != 0 {
		t.Fatalf("an open breaker with a canceled context: %v, %d rejected", err, b.Rejected())
	}
	if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error { p.Get(ctx, "k"); return nil }); !errors.Is(err, context.Canceled) || b.Rejected() != 0 {
		t.Fatalf("an open breaker with a canceled pipeline: %v, %d rejected", err, b.Rejected())
	}
}

// Failed pipelines count like failed commands.
func TestPipelineFailuresOpenTheBreaker(t *testing.T) {
	b := New(Settings{Failures: 2, Cooldown: time.Minute})
	c, _ := client(t, refusedAddr(t), "", b)
	ctx := context.Background()
	for i := range 2 {
		if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error { p.Get(ctx, "k"); return nil }); err == nil || errors.Is(err, ErrOpen) {
			t.Fatalf("pipeline %d: %v, want the refused connection", i+1, err)
		}
	}
	if b.State() != Open {
		t.Fatalf("two failed pipelines must open the breaker, state %v", b.State())
	}
}

// Subscribing does not go through the hooks except for the connection's setup, so the API keeps its
// notification channel while the breaker is open.
func TestSubscriptionsWorkWhileOpen(t *testing.T) {
	server := miniredis.RunT(t)
	b := New(Settings{Failures: 1, Cooldown: time.Minute})
	c, _ := client(t, server.Addr(), "", b)
	call(b, Failure)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	subscription := c.Subscribe(ctx, "signals")
	defer subscription.Close()
	if _, err := subscription.Receive(ctx); err != nil {
		t.Fatalf("subscribing with an open breaker: %v", err)
	}
	publisher := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer publisher.Close()
	if err := publisher.Publish(ctx, "signals", "hi").Err(); err != nil {
		t.Fatal(err)
	}
	if message, err := subscription.ReceiveMessage(ctx); err != nil || message.Payload != "hi" {
		t.Fatalf("message %v, %v", message, err)
	}
}
