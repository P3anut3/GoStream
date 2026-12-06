package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// sample is one request: how long it took and whether it failed. In the open loop the latency
// counts from the moment the request was due, and lag is how late the load generator sent it.
type sample struct {
	latency time.Duration
	lag     time.Duration
	err     error
}

// sendFunc sends one request.
type sendFunc func(ctx context.Context) error

// getter returns a sendFunc that GETs url and fails on anything but 200. It reads the whole body,
// so that the connection goes back to the pool and is reused.
func getter(client *http.Client, url string) sendFunc {
	return func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", response.StatusCode)
		}
		return nil
	}
}

// openLoop sends rate requests per second for duration, each when it is due, whether or not the
// earlier ones have come back, and measures every latency from the moment the request was due.
// A server that stalls therefore shows in every request that fell due during the stall, instead of
// in the single one a closed loop would have waiting (coordinated omission). At most maxInFlight
// requests run at once; when they do, the next one waits, and the wait is part of its latency.
func openLoop(ctx context.Context, send sendFunc, rate int, duration time.Duration, maxInFlight int) []sample {
	interval := time.Second / time.Duration(rate)
	total := int(duration / interval)
	samples := make([]sample, total)
	slots := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range total {
		due := start.Add(time.Duration(i) * interval)
		time.Sleep(time.Until(due))
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			sent := time.Now()
			err := send(ctx)
			samples[i] = sample{latency: time.Since(due), lag: sent.Sub(due), err: err}
		})
	}
	wg.Wait()
	return samples
}

// closedLoop runs concurrency workers that each send the next request as soon as their previous one
// is back, for duration, and returns the samples and the time it took. It shows how many requests
// per second the server can take; latencies count from sending.
func closedLoop(ctx context.Context, send sendFunc, concurrency int, duration time.Duration) ([]sample, time.Duration) {
	start := time.Now()
	deadline := start.Add(duration)
	perWorker := make([][]sample, concurrency)
	var wg sync.WaitGroup
	for worker := range concurrency {
		wg.Go(func() {
			for time.Now().Before(deadline) {
				sent := time.Now()
				err := send(ctx)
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
	return samples, elapsed
}

// sequential sends n requests one after another and calls before ahead of each one, outside the
// measurement: for the cache miss, before deletes the timeline.
func sequential(ctx context.Context, send sendFunc, n int, before func(context.Context) error) ([]sample, error) {
	samples := make([]sample, 0, n)
	for range n {
		if err := before(ctx); err != nil {
			return nil, err
		}
		sent := time.Now()
		err := send(ctx)
		samples = append(samples, sample{latency: time.Since(sent), err: err})
	}
	return samples, nil
}

// burst calls before, then releases size requests at the same moment and measures each one from that
// moment: right after the timeline is deleted, they all miss together.
func burst(ctx context.Context, send sendFunc, size int, before func(context.Context) error) ([]sample, error) {
	if err := before(ctx); err != nil {
		return nil, err
	}
	samples := make([]sample, size)
	release := make(chan struct{})
	var ready, done sync.WaitGroup
	var released time.Time
	for i := range size {
		ready.Add(1)
		done.Go(func() {
			ready.Done()
			<-release
			err := send(ctx)
			samples[i] = sample{latency: time.Since(released), err: err}
		})
	}
	ready.Wait()
	released = time.Now()
	close(release)
	done.Wait()
	return samples, nil
}
