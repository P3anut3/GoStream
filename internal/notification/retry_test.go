package notification

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// errDown is what the fake publisher answers while "Redis" is down.
var errDown = errors.New("redis is down")

// fakePublisher answers every Publish through answer (no answer means success) and remembers the
// calls.
type fakePublisher struct {
	mu     sync.Mutex
	answer func(ctx context.Context, recipientID uint64) error
	calls  int
	sent   []uint64 // the recipients of the calls that succeeded, in order
}

func (p *fakePublisher) Publish(ctx context.Context, recipientID uint64) error {
	p.mu.Lock()
	p.calls++
	answer := p.answer
	p.mu.Unlock()
	var err error
	if answer != nil {
		err = answer(ctx, recipientID) // outside the lock: an answer may publish again
	}
	if err == nil {
		p.mu.Lock()
		p.sent = append(p.sent, recipientID)
		p.mu.Unlock()
	}
	return err
}

// set makes every later call answer err.
func (p *fakePublisher) set(err error) {
	p.setAnswer(func(context.Context, uint64) error { return err })
}

func (p *fakePublisher) setAnswer(answer func(ctx context.Context, recipientID uint64) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

// callCount returns how many calls there were.
func (p *fakePublisher) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// sentTo returns the recipients of the calls that succeeded, sorted.
func (p *fakePublisher) sentTo() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	sent := slices.Clone(p.sent)
	slices.Sort(sent)
	return sent
}

// logBuffer keeps what the log package writes; Run writes from its own goroutine.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog sends what the log package writes, and with it slog's default logger, into the
// returned buffer for this test.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	writer := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(writer) })
	return logs
}

// runRetrier runs r in its own goroutine; the returned channel is closed once Run returned.
func runRetrier(ctx context.Context, r *Retrier) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	return done
}

func returned(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// Publish hands the caller's context to the publisher and returns its answer; a failed signal
// leaves its recipient waiting, once however often their signals failed.
func TestRetrierPublishRemembersFailedSignals(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "the caller's")
	var contexts []any
	p := &fakePublisher{}
	p.setAnswer(func(ctx context.Context, recipientID uint64) error {
		contexts = append(contexts, ctx.Value(key{}))
		if recipientID == 1 {
			return nil
		}
		return errDown
	})
	r := NewRetrier(p, time.Second, 10)
	if err := r.Publish(ctx, 1); err != nil || r.Pending() != 0 {
		t.Fatalf("a signal that got through: %v, %d waiting", err, r.Pending())
	}
	for _, id := range []uint64{2, 3, 2, 2} {
		if err := r.Publish(ctx, id); !errors.Is(err, errDown) {
			t.Fatalf("the signal for user %d: %v, want the publisher's error", id, err)
		}
	}
	if got := r.Pending(); got != 2 {
		t.Fatalf("%d waiting, want 2: users 2 and 3, once each", got)
	}
	if len(contexts) != 5 || slices.ContainsFunc(contexts, func(v any) bool { return v != "the caller's" }) {
		t.Fatalf("every call must get the caller's context, got %v", contexts)
	}
}

// Run resends once every interval. While Redis is down a round stops at its first failure, and the
// recipient it tried waits again; once Redis is back a round sends to everyone, and with nobody
// left the rounds send and log nothing. Run returns once its context ends.
func TestRetrierResendsEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t)
		p := &fakePublisher{}
		p.set(errDown)
		r := NewRetrier(p, time.Second, 10)
		ctx, cancel := context.WithCancel(context.Background())
		for _, id := range []uint64{1, 2, 3} {
			_ = r.Publish(ctx, id)
		}
		done := runRetrier(ctx, r)

		time.Sleep(time.Second - time.Millisecond)
		synctest.Wait()
		if calls := p.callCount(); calls != 3 {
			t.Fatalf("nothing may be resent before the first interval passed, %d calls", calls)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if calls := p.callCount(); calls != 4 || r.Pending() != 3 {
			t.Fatalf("while Redis is down a round must stop at its first failure and keep everyone: %d calls, %d waiting", calls, r.Pending())
		}

		p.set(nil)
		time.Sleep(time.Second)
		synctest.Wait()
		if got := p.sentTo(); !slices.Equal(got, []uint64{1, 2, 3}) || r.Pending() != 0 {
			t.Fatalf("once Redis is back a round must resend to everyone: sent to %v, %d waiting", got, r.Pending())
		}
		if !strings.Contains(logs.String(), "补发了 3 个新通知的提示") {
			t.Fatalf("the round must log how many signals it resent, logs: %q", logs.String())
		}

		time.Sleep(5 * time.Second)
		synctest.Wait()
		if calls := p.callCount(); calls != 7 {
			t.Fatalf("with nobody waiting the rounds must send nothing, %d calls", calls)
		}
		if n := strings.Count(logs.String(), "补发了"); n != 1 {
			t.Fatalf("only a round that resent something may log, %d lines: %q", n, logs.String())
		}
		cancel()
		synctest.Wait()
		if !returned(done) {
			t.Fatal("Run must return once its context ends")
		}
	})
}

// A recipient leaves the set before their signal is resent. If another signal of theirs fails while
// the resend is on its way, they are remembered again and get one more, so that signal is not lost:
// with "resend, then remove" the second failure would find them still in the set, and the removal
// after the resend would drop it.
func TestRetrierKeepsASignalThatFailsDuringItsResend(t *testing.T) {
	captureLog(t)
	ctx := context.Background()
	p := &fakePublisher{}
	p.set(errDown)
	r := NewRetrier(p, time.Second, 10)
	_ = r.Publish(ctx, 7)
	nested := false
	p.setAnswer(func(ctx context.Context, recipientID uint64) error {
		if nested {
			return errDown
		}
		nested = true
		// While the resend is on its way, the worker stores another notification for user 7, and
		// its signal fails: Redis went away again.
		if err := r.Publish(ctx, recipientID); !errors.Is(err, errDown) {
			t.Errorf("the nested signal must fail, got %v", err)
		}
		return nil // the resend itself got through
	})
	r.retry(ctx)
	if got := r.Pending(); got != 1 {
		t.Fatalf("the signal that failed during the resend must wait for the next round, %d waiting", got)
	}
	p.set(nil)
	r.retry(ctx)
	if got := p.sentTo(); !slices.Equal(got, []uint64{7, 7}) || r.Pending() != 0 {
		t.Fatalf("user 7 must get two resent signals, got %v, %d waiting", got, r.Pending())
	}
}

// At most limit recipients wait. When the set is full, a failed signal for someone else is dropped
// with a warning, while one for a recipient already waiting is no news; once the set has room again,
// failed signals are remembered again.
func TestRetrierRemembersAtMostLimitRecipients(t *testing.T) {
	logs := captureLog(t)
	ctx := context.Background()
	p := &fakePublisher{}
	p.set(errDown)
	r := NewRetrier(p, time.Second, 2)
	for _, id := range []uint64{1, 2, 3, 1, 2} {
		_ = r.Publish(ctx, id)
	}
	if got := r.Pending(); got != 2 {
		t.Fatalf("%d waiting, want the limit of 2", got)
	}
	text := logs.String()
	if n := strings.Count(text, "WARN 等着补发的人太多"); n != 1 || !strings.Contains(text, "limit=2 recipient_id=3") {
		t.Fatalf("only user 3's signal may be dropped, with one warning that names the user: %q", text)
	}
	p.set(nil)
	r.retry(ctx)
	if got := p.sentTo(); !slices.Equal(got, []uint64{1, 2}) {
		t.Fatalf("the resent signals went to %v, want users 1 and 2", got)
	}
	p.set(errDown)
	_ = r.Publish(ctx, 3)
	if got := r.Pending(); got != 1 {
		t.Fatalf("with room again a failed signal must be remembered, %d waiting", got)
	}
}

// A resend that hangs is given up after a second, and its recipient waits for the next round. Run
// returns as soon as its context ends, even in the middle of a resend.
func TestRetrierGivesUpAHangingResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePublisher{}
		p.set(errDown)
		r := NewRetrier(p, 10*time.Second, 10)
		ctx, cancel := context.WithCancel(context.Background())
		_ = r.Publish(ctx, 5)
		var mu sync.Mutex
		var waited []time.Duration
		p.setAnswer(func(ctx context.Context, _ uint64) error {
			start := time.Now()
			<-ctx.Done() // Redis never answers
			mu.Lock()
			waited = append(waited, time.Since(start))
			mu.Unlock()
			return ctx.Err()
		})
		waits := func() []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(waited)
		}
		done := runRetrier(ctx, r)

		time.Sleep(11 * time.Second) // the first round starts at 10 s
		synctest.Wait()
		if got := waits(); !slices.Equal(got, []time.Duration{time.Second}) || r.Pending() != 1 {
			t.Fatalf("a hanging resend must be given up after a second and wait again: waited %v, %d waiting", got, r.Pending())
		}
		time.Sleep(9*time.Second + 500*time.Millisecond) // the second round started at 20 s
		cancel()
		synctest.Wait()
		if !returned(done) {
			t.Fatal("Run must return at once when its context ends during a resend")
		}
		if got := waits(); !slices.Equal(got, []time.Duration{time.Second, 500 * time.Millisecond}) || r.Pending() != 1 {
			t.Fatalf("the resend must end with Run's context: waited %v, %d waiting", got, r.Pending())
		}
	})
}

// Signals fail on many goroutines while Run keeps trying; once Redis is back, every recipient gets
// exactly one resent signal and nobody is left waiting. With -race this also checks the locking.
func TestRetrierConcurrentUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		var down atomic.Bool
		down.Store(true)
		p := &fakePublisher{}
		p.setAnswer(func(context.Context, uint64) error {
			if down.Load() {
				return errDown
			}
			return nil
		})
		r := NewRetrier(p, 100*time.Millisecond, 1000)
		ctx, cancel := context.WithCancel(context.Background())
		done := runRetrier(ctx, r)
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Go(func() {
				for i := range 40 {
					_ = r.Publish(ctx, uint64(g*10+i%10)) // ten recipients per goroutine, each four times
					time.Sleep(10 * time.Millisecond)
				}
			})
		}
		wg.Wait()
		synctest.Wait()
		if got := r.Pending(); got != 80 {
			t.Fatalf("%d waiting, want all 80 recipients", got)
		}
		down.Store(false)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		want := make([]uint64, 80)
		for i := range want {
			want[i] = uint64(i)
		}
		if got := p.sentTo(); !slices.Equal(got, want) || r.Pending() != 0 {
			t.Fatalf("every recipient must get exactly one resent signal: sent to %v, %d waiting", got, r.Pending())
		}
		cancel()
		<-done
	})
}
