package breaker

import (
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// change is one call of OnChange.
type change struct{ from, to State }

// recorded returns a breaker that keeps every state change it reports.
func recorded(failures int, cooldown time.Duration) (*Breaker, *[]change) {
	changes := &[]change{}
	b := New(Settings{Failures: failures, Cooldown: cooldown, OnChange: func(from, to State) {
		*changes = append(*changes, change{from, to})
	}})
	return b, changes
}

// call asks b for a call and reports r when it is allowed; it says whether the call was allowed.
func call(b *Breaker, r Result) bool {
	done, ok := b.Allow()
	if ok {
		done(r)
	}
	return ok
}

func checkChanges(t *testing.T, got *[]change, want ...change) {
	t.Helper()
	if !slices.Equal(*got, want) {
		t.Fatalf("state changes %v, want %v", *got, want)
	}
}

func TestStateNames(t *testing.T) {
	for state, want := range map[State]string{Closed: "closed", Open: "open", HalfOpen: "half_open", State(7): "unknown"} {
		if got := state.String(); got != want {
			t.Errorf("State(%d).String() = %q, want %q", state, got, want)
		}
	}
}

// Only consecutive failures open the breaker: a success starts the count again, an ignored result
// neither counts nor starts it again.
func TestOpensAfterConsecutiveFailures(t *testing.T) {
	b, changes := recorded(3, time.Minute)
	for _, r := range []Result{Failure, Failure, Success, Failure, Ignore, Failure} {
		if !call(b, r) {
			t.Fatalf("a closed breaker rejected a call (after %v)", *changes)
		}
	}
	if b.State() != Closed {
		t.Fatalf("two failures in a row opened a breaker that needs three: %v", b.State())
	}
	if !call(b, Failure) || b.State() != Open {
		t.Fatalf("the third failure in a row must open the breaker, state %v", b.State())
	}
	checkChanges(t, changes, change{Closed, Open})
	if call(b, Success) || call(b, Success) {
		t.Fatal("an open breaker let a call through before its cooldown")
	}
	if got := b.Rejected(); got != 2 {
		t.Fatalf("Rejected() = %d, want 2", got)
	}
}

func TestIgnoredResultsNeverOpen(t *testing.T) {
	b, changes := recorded(1, time.Minute)
	for range 10 {
		call(b, Ignore)
	}
	if b.State() != Closed || len(*changes) != 0 {
		t.Fatalf("ignored results changed the state: %v", *changes)
	}
}

func TestFailuresBelowOneMeanOne(t *testing.T) {
	for _, failures := range []int{0, -3} {
		b := New(Settings{Failures: failures, Cooldown: time.Minute})
		call(b, Failure)
		if b.State() != Open {
			t.Errorf("Failures %d: one failure must open the breaker, state %v", failures, b.State())
		}
	}
}

// After the cooldown one call probes; while it is out every other call is rejected, and its success
// closes the breaker.
func TestProbeAfterTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, changes := recorded(1, 5*time.Second)
		call(b, Failure)
		time.Sleep(5*time.Second - time.Millisecond)
		if call(b, Success) {
			t.Fatal("a call got through a millisecond before the cooldown ended")
		}
		time.Sleep(time.Millisecond)
		probe, ok := b.Allow()
		if !ok || b.State() != HalfOpen {
			t.Fatalf("after the cooldown the next call must probe, allowed %v, state %v", ok, b.State())
		}
		if _, ok := b.Allow(); ok {
			t.Fatal("a second call got through while the probe was out")
		}
		probe(Success)
		if b.State() != Closed || !call(b, Success) {
			t.Fatalf("a probe that succeeded must close the breaker, state %v", b.State())
		}
		checkChanges(t, changes, change{Closed, Open}, change{Open, HalfOpen}, change{HalfOpen, Closed})
		if got := b.Rejected(); got != 2 {
			t.Fatalf("Rejected() = %d, want 2", got)
		}
	})
}

// A failed probe opens the breaker again, and the next cooldown counts from that failure.
func TestFailedProbeOpensAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, changes := recorded(1, 5*time.Second)
		call(b, Failure)
		time.Sleep(5 * time.Second)
		probe, _ := b.Allow()
		time.Sleep(2 * time.Second) // the probe waits for its timeout
		probe(Failure)
		if b.State() != Open {
			t.Fatalf("a failed probe must open the breaker again, state %v", b.State())
		}
		time.Sleep(5*time.Second - time.Millisecond)
		if call(b, Success) {
			t.Fatal("the cooldown must count from the failed probe, not from the first opening")
		}
		time.Sleep(time.Millisecond)
		if !call(b, Success) || b.State() != Closed {
			t.Fatalf("the next probe must get through and close the breaker, state %v", b.State())
		}
		checkChanges(t, changes, change{Closed, Open}, change{Open, HalfOpen}, change{HalfOpen, Open},
			change{Open, HalfOpen}, change{HalfOpen, Closed})
	})
}

// A probe that tells nothing (the caller gave up) leaves the breaker half open, and the next call
// probes instead.
func TestIgnoredProbeLetsTheNextCallProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, changes := recorded(1, time.Second)
		call(b, Failure)
		time.Sleep(time.Second)
		call(b, Ignore)
		if b.State() != HalfOpen {
			t.Fatalf("an ignored probe changed the state to %v", b.State())
		}
		if !call(b, Success) || b.State() != Closed {
			t.Fatalf("the next call must probe and close the breaker, state %v", b.State())
		}
		checkChanges(t, changes, change{Closed, Open}, change{Open, HalfOpen}, change{HalfOpen, Closed})
	})
}

// Calls let through in one round report into it only: a success that comes back after the breaker
// opened does not close it, and a failure from before does not count against the next round.
func TestLateResultsDoNotCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, changes := recorded(1, time.Second)
		lateSuccess, _ := b.Allow()
		lateFailure, _ := b.Allow()
		call(b, Failure)
		lateSuccess(Success)
		if b.State() != Open {
			t.Fatalf("a success of the closed round closed the open breaker, state %v", b.State())
		}
		time.Sleep(time.Second)
		probe, _ := b.Allow()
		lateFailure(Failure)
		if b.State() != HalfOpen {
			t.Fatalf("a failure of the closed round ended the probe, state %v", b.State())
		}
		probe(Success)
		if b.State() != Closed {
			t.Fatalf("state %v, want closed", b.State())
		}
		checkChanges(t, changes, change{Closed, Open}, change{Open, HalfOpen}, change{HalfOpen, Closed})
	})
}

// A failure reported for a call of an earlier round must not count in the closed round after it.
func TestFailureOfAnEarlierRoundAfterClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _ := recorded(1, time.Second)
		early, _ := b.Allow()
		call(b, Failure)
		time.Sleep(time.Second)
		call(b, Success)
		early(Failure)
		if b.State() != Closed {
			t.Fatalf("a failure from before the breaker opened opened it again, state %v", b.State())
		}
	})
}

// Closing starts the count of failures again: the failures that opened the breaker do not carry over.
func TestClosingStartsTheCountAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _ := recorded(2, time.Second)
		call(b, Failure)
		call(b, Failure)
		time.Sleep(time.Second)
		call(b, Success)
		call(b, Failure)
		if b.State() != Closed {
			t.Fatalf("one failure after closing opened a breaker that needs two, state %v", b.State())
		}
		call(b, Failure)
		if b.State() != Open {
			t.Fatalf("two failures in a row must open it again, state %v", b.State())
		}
	})
}

func TestWithoutOnChange(t *testing.T) {
	b := New(Settings{Failures: 1, Cooldown: time.Minute})
	call(b, Failure)
	if b.State() != Open {
		t.Fatalf("state %v, want open", b.State())
	}
}

// Many goroutines use one breaker at once (run with -race).
func TestConcurrentCalls(t *testing.T) {
	b := New(Settings{Failures: 3, Cooldown: time.Millisecond, OnChange: func(from, to State) {}})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 500 {
				if done, ok := b.Allow(); ok {
					done(Result(rand.IntN(3)))
				}
				_ = b.State()
				_ = b.Rejected()
			}
		})
	}
	wg.Wait()
	if s := b.State(); s != Closed && s != Open && s != HalfOpen {
		t.Fatalf("state %v", s)
	}
}
