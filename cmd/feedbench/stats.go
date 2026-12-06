package main

import (
	"errors"
	"math"
	"net/url"
	"regexp"
	"slices"
	"time"
)

// summary describes a set of samples. The latencies are those of the requests that succeeded;
// failed ones are only counted, by kind, since a refused connection comes back fast and would
// flatter them.
type summary struct {
	count, errors int
	errorKinds    map[string]int // what the failures were, such as "status 500"
	p50, p90, p99 time.Duration
	max           time.Duration
	maxLag        time.Duration
}

func summarize(samples []sample) summary {
	s := summary{count: len(samples)}
	latencies := make([]time.Duration, 0, len(samples))
	for _, x := range samples {
		s.maxLag = max(s.maxLag, x.lag)
		if x.err != nil {
			s.errors++
			if s.errorKinds == nil {
				s.errorKinds = map[string]int{}
			}
			s.errorKinds[errorKind(x.err)]++
			continue
		}
		latencies = append(latencies, x.latency)
	}
	slices.Sort(latencies)
	s.p50, s.p90, s.p99 = percentile(latencies, 0.50), percentile(latencies, 0.90), percentile(latencies, 0.99)
	if len(latencies) > 0 {
		s.max = latencies[len(latencies)-1]
	}
	return s
}

// localPort matches the client's side of a connection in a transport error ("read tcp
// 172.18.0.6:41234->172.18.0.5:8080: ..."), whose port differs from one connection to the next.
var localPort = regexp.MustCompile(`:\d+->`)

// errorKind names a failure without the details that differ from one request to the next: an HTTP
// error is its status; a transport error loses the URL and the client's port. At most 100 runes.
func errorKind(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	kind := []rune(localPort.ReplaceAllString(err.Error(), ":*->"))
	if len(kind) > 100 {
		kind = kind[:100]
	}
	return string(kind)
}

// percentile returns the nearest-rank q-quantile of sorted: the smallest value that at least a
// fraction q of the samples do not exceed. It is an exact sample, not an interpolation.
func percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(q * float64(len(sorted))))
	return sorted[max(rank, 1)-1]
}
