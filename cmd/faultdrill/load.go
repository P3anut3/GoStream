package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sample is one request of a drill and how it ended.
type sample struct {
	kind    string
	start   time.Time
	latency time.Duration
	outcome string // the status code, or what went wrong when no complete answer came
}

// outcomeOf turns what a request returned into a sample's outcome.
func outcomeOf(status int, err error) string {
	if err == nil {
		return strconv.Itoa(status)
	}
	return errorKind(err)
}

// errorKind sorts a failed request: the client gave up (timeout), the connection was refused or cut,
// or something else.
func errorKind(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "超时"
	case errors.Is(err, errNoPairs):
		return "没有可点赞的视频"
	}
	text := err.Error()
	switch {
	case strings.Contains(text, "refused"):
		return "连接被拒"
	case strings.Contains(text, "reset"), strings.Contains(text, "EOF"), strings.Contains(text, "forcibly closed"):
		return "连接断开"
	}
	return "其他错误"
}

// prober sends requests in the background and keeps a sample of each.
type prober struct {
	mu      sync.Mutex
	samples []sample
	wg      sync.WaitGroup
	slots   chan struct{} // bounds the requests in flight
	dropped atomic.Int64  // requests not sent because every slot was taken
}

func newProber(maxInFlight int) *prober {
	return &prober{slots: make(chan struct{}, maxInFlight)}
}

// every sends a request of kind every interval until ctx ends. Each request runs in a goroutine of
// its own, so a slow answer does not delay the next one: the load stays the same while a service
// hangs, as it would with real users.
func (p *prober) every(ctx context.Context, kind string, interval time.Duration, send func() (int, error)) {
	p.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.fire(kind, send)
			}
		}
	})
}

// fire sends one request in the background.
func (p *prober) fire(kind string, send func() (int, error)) {
	select {
	case p.slots <- struct{}{}:
	default:
		p.dropped.Add(1)
		return
	}
	p.wg.Go(func() {
		defer func() { <-p.slots }()
		p.once(kind, send)
	})
}

// once sends one request, waits for it, records it and returns its outcome.
func (p *prober) once(kind string, send func() (int, error)) string {
	start := time.Now()
	status, err := send()
	s := sample{kind: kind, start: start, latency: time.Since(start), outcome: outcomeOf(status, err)}
	p.mu.Lock()
	p.samples = append(p.samples, s)
	p.mu.Unlock()
	return s.outcome
}

// wait waits for every loop and request; the loops end with their contexts.
func (p *prober) wait() []sample {
	p.wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sample(nil), p.samples...)
}

// point is one reading of a sampler.
type point struct {
	at    time.Time
	value int
}

// sampler reads a number in the background, every interval, until finish.
type sampler struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	points []point
}

func startSampler(interval time.Duration, read func(context.Context) (int, error)) *sampler {
	ctx, cancel := context.WithCancel(context.Background())
	s := &sampler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for {
			if value, err := read(ctx); err == nil {
				s.mu.Lock()
				s.points = append(s.points, point{at: time.Now(), value: value})
				s.mu.Unlock()
			}
			if sleep(ctx, interval) != nil {
				return
			}
		}
	}()
	return s
}

// finish stops the sampler and returns its readings.
func (s *sampler) finish() []point {
	s.cancel()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]point(nil), s.points...)
}

// peak returns the largest reading; ok is false without readings.
func peak(points []point) (p point, ok bool) {
	for i, q := range points {
		if i == 0 || q.value > p.value {
			p = q
		}
	}
	return p, len(points) > 0
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// sleepUntil waits until t or until ctx ends.
func sleepUntil(ctx context.Context, t time.Time) error {
	return sleep(ctx, time.Until(t))
}

// waitFor calls ok every interval until it returns true and returns that moment. It gives up after
// timeout.
func waitFor(ctx context.Context, timeout, interval time.Duration, ok func(context.Context) bool) (time.Time, error) {
	deadline := time.Now().Add(timeout)
	for {
		if ok(ctx) {
			return time.Now(), nil
		}
		if time.Now().After(deadline) {
			return time.Time{}, fmt.Errorf("not within %s", timeout)
		}
		if err := sleep(ctx, interval); err != nil {
			return time.Time{}, err
		}
	}
}
