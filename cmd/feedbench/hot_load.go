package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// indexedSend sends request i. In the hot-video benchmark, i picks the fan whose token the request
// carries, so that no fan likes twice in a round.
type indexedSend func(ctx context.Context, i int) error

// request returns an indexedSend that sends method to url and fails on any status but want. With
// tokens, request i carries tokens[i] (wrapping around a shorter list) as its access token; with nil,
// it goes out as a guest. It reads the whole body, so that the connection goes back to the pool.
func request(client *http.Client, method, url string, tokens []string, want int) indexedSend {
	return func(ctx context.Context, i int) error {
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			return err
		}
		if tokens != nil {
			req.Header.Set("Authorization", "Bearer "+tokens[i%len(tokens)])
		}
		response, err := client.Do(req)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			return err
		}
		if response.StatusCode != want {
			return fmt.Errorf("status %d", response.StatusCode)
		}
		return nil
	}
}

// claimLoop is closedLoop for requests that must not repeat: concurrency workers each send the next
// request as soon as their previous one is back, and every request claims the next of the indexes
// 0 to n-1. It stops at the end of duration or when the indexes run out, whichever comes first, and
// says whether they ran out. Latencies count from sending.
func claimLoop(ctx context.Context, send indexedSend, n, concurrency int, duration time.Duration) ([]sample, time.Duration, bool) {
	start := time.Now()
	deadline := start.Add(duration)
	var next atomic.Int64
	var ranOut atomic.Bool
	perWorker := make([][]sample, concurrency)
	var wg sync.WaitGroup
	for worker := range concurrency {
		wg.Go(func() {
			for time.Now().Before(deadline) {
				i := next.Add(1) - 1
				if i >= int64(n) {
					ranOut.Store(true)
					return
				}
				sent := time.Now()
				err := send(ctx, int(i))
				perWorker[worker] = append(perWorker[worker], sample{latency: time.Since(sent), err: err})
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	var samples []sample
	for _, s := range perWorker {
		samples = append(samples, s...)
	}
	return samples, elapsed, ranOut.Load()
}

// timedSample is a sample together with the moment its request fell due, counted from the start of
// the run, so that the replay can tell what happened when.
type timedSample struct {
	sample
	due time.Duration
}

// openLoopN is openLoop with a number of requests instead of a rate: it sends n requests spread evenly
// over duration, request i at start + i·duration/n and with index i, whether or not the earlier ones
// have come back. Every latency counts from the moment the request was due (no coordinated omission),
// and at most maxInFlight requests run at once; while they do, the next one waits, and the wait is
// part of its latency.
func openLoopN(ctx context.Context, send indexedSend, n int, duration time.Duration, maxInFlight int, start time.Time) []timedSample {
	samples := make([]timedSample, n)
	slots := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	for i := range n {
		offset := time.Duration(int64(duration) * int64(i) / int64(n))
		due := start.Add(offset)
		time.Sleep(time.Until(due))
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			sent := time.Now()
			err := send(ctx, i)
			samples[i] = timedSample{sample: sample{latency: time.Since(due), lag: sent.Sub(due), err: err}, due: offset}
		})
	}
	wg.Wait()
	return samples
}

// samplesOf drops the due times.
func samplesOf(timed []timedSample) []sample {
	samples := make([]sample, len(timed))
	for i, t := range timed {
		samples[i] = t.sample
	}
	return samples
}
