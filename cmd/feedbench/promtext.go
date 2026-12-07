package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// promSample is one sample line of the Prometheus text format: a name, its labels and its value.
type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

// scrape fetches and parses a /metrics page.
func scrape(ctx context.Context, client *http.Client, url string) ([]promSample, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", url, response.StatusCode)
	}
	return parsePromText(response.Body)
}

// parsePromText reads the text exposition format and keeps the samples (not the # comments). It is
// written for the API's own /metrics, not for every corner of the format.
func parsePromText(r io.Reader) ([]promSample, error) {
	var samples []promSample
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, err := parsePromLine(line)
		if err != nil {
			return nil, fmt.Errorf("metrics line %q: %w", line, err)
		}
		samples = append(samples, s)
	}
	return samples, scanner.Err()
}

func parsePromLine(line string) (promSample, error) {
	s := promSample{labels: map[string]string{}}
	end := strings.IndexAny(line, "{ ")
	if end <= 0 {
		return s, errors.New("no metric name")
	}
	s.name, line = line[:end], line[end:]
	if strings.HasPrefix(line, "{") {
		i := 1
		for {
			for i < len(line) && (line[i] == ',' || line[i] == ' ') {
				i++
			}
			if i >= len(line) {
				return s, errors.New("labels not closed")
			}
			if line[i] == '}' {
				i++
				break
			}
			eq := strings.IndexByte(line[i:], '=')
			if eq <= 0 || i+eq+1 >= len(line) || line[i+eq+1] != '"' {
				return s, errors.New("label without a quoted value")
			}
			key := line[i : i+eq]
			i += eq + 2
			var value strings.Builder
			for {
				if i >= len(line) {
					return s, errors.New("label value not closed")
				}
				c := line[i]
				if c == '\\' && i+1 < len(line) {
					if line[i+1] == 'n' {
						value.WriteByte('\n')
					} else {
						value.WriteByte(line[i+1])
					}
					i += 2
					continue
				}
				i++
				if c == '"' {
					break
				}
				value.WriteByte(c)
			}
			s.labels[key] = value.String()
		}
		line = line[i:]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return s, errors.New("no value")
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return s, err
	}
	s.value = value
	return s, nil
}

// hasLabels reports whether labels include every pair in match.
func hasLabels(labels, match map[string]string) bool {
	for key, value := range match {
		if labels[key] != value {
			return false
		}
	}
	return true
}

// histogram is a cumulative histogram: bucket upper bounds in ascending order (the last is +Inf),
// the cumulative count of each bucket, and the sum of the observations.
type histogram struct {
	bounds []float64
	counts []float64
	sum    float64
}

// findHistogram collects the series of histogram name whose labels include match.
func findHistogram(samples []promSample, name string, match map[string]string) histogram {
	type bucket struct{ le, count float64 }
	var buckets []bucket
	var h histogram
	for _, s := range samples {
		if !hasLabels(s.labels, match) {
			continue
		}
		switch s.name {
		case name + "_bucket":
			if le, err := strconv.ParseFloat(s.labels["le"], 64); err == nil {
				buckets = append(buckets, bucket{le, s.value})
			}
		case name + "_sum":
			h.sum = s.value
		}
	}
	slices.SortFunc(buckets, func(a, b bucket) int { return compareFloat(a.le, b.le) })
	for _, b := range buckets {
		h.bounds = append(h.bounds, b.le)
		h.counts = append(h.counts, b.count)
	}
	return h
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// since returns the observations made between before and h, both read from the same cumulative
// histogram. A histogram that did not exist yet counts as empty.
func (h histogram) since(before histogram) histogram {
	d := histogram{bounds: h.bounds, counts: slices.Clone(h.counts), sum: h.sum - before.sum}
	if len(before.counts) == len(h.counts) {
		for i := range d.counts {
			d.counts[i] -= before.counts[i]
		}
	}
	return d
}

// total is the number of observations.
func (h histogram) total() float64 {
	if len(h.counts) == 0 {
		return 0
	}
	return h.counts[len(h.counts)-1]
}

// quantile estimates the q-quantile the way Prometheus' histogram_quantile does: find the bucket the
// q-th observation falls in and interpolate linearly between its lower and upper bound. If that is
// the +Inf bucket it returns the highest finite bound. NaN when there is no observation.
func (h histogram) quantile(q float64) float64 {
	total := h.total()
	if total == 0 {
		return math.NaN()
	}
	rank := q * total
	for i, count := range h.counts {
		if count < rank {
			continue
		}
		if math.IsInf(h.bounds[i], 1) {
			if i == 0 {
				return math.NaN()
			}
			return h.bounds[i-1]
		}
		lower, below := 0.0, 0.0
		if i > 0 {
			lower, below = h.bounds[i-1], h.counts[i-1]
		}
		if count == below {
			return h.bounds[i]
		}
		return lower + (h.bounds[i]-lower)*(rank-below)/(count-below)
	}
	return math.NaN()
}

// counterValues returns the values of counter name, keyed by the value of its label key.
func counterValues(samples []promSample, name, key string) map[string]float64 {
	values := map[string]float64{}
	for _, s := range samples {
		if s.name == name {
			values[s.labels[key]] += s.value
		}
	}
	return values
}

// metricSum adds up every series of metric name, and says whether there was any.
func metricSum(samples []promSample, name string) (float64, bool) {
	sum, found := 0.0, false
	for _, s := range samples {
		if s.name == name {
			sum, found = sum+s.value, true
		}
	}
	return sum, found
}

// subtract returns after minus before for every key of after.
func subtract(after, before map[string]float64) map[string]float64 {
	d := make(map[string]float64, len(after))
	for key, value := range after {
		d[key] = value - before[key]
	}
	return d
}
