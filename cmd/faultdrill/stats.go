package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// phase is a stretch of a drill, such as "故障中"; it lasts until the next phase starts.
type phase struct {
	name  string
	start time.Time
}

// phaseOf returns the index of the phase t falls in: the last one that started at or before t. It
// returns -1 for a time before the first phase.
func phaseOf(phases []phase, t time.Time) int {
	index := -1
	for i, p := range phases {
		if !t.Before(p.start) {
			index = i
		}
	}
	return index
}

// cell is what the requests of one kind did in one phase.
type cell struct {
	outcomes  map[string]int
	latencies []time.Duration // sorted
}

func (c *cell) count() int {
	return len(c.latencies)
}

// summarize sorts the samples by kind and by the phase in which they started.
func summarize(samples []sample, phases []phase) map[string][]*cell {
	cells := make(map[string][]*cell)
	for _, s := range samples {
		i := phaseOf(phases, s.start)
		if i < 0 {
			continue
		}
		row := cells[s.kind]
		if row == nil {
			row = make([]*cell, len(phases))
			cells[s.kind] = row
		}
		if row[i] == nil {
			row[i] = &cell{outcomes: make(map[string]int)}
		}
		row[i].outcomes[s.outcome]++
		row[i].latencies = append(row[i].latencies, s.latency)
	}
	for _, row := range cells {
		for _, c := range row {
			if c != nil {
				slices.Sort(c.latencies)
			}
		}
	}
	return cells
}

// between keeps the samples of kind that started in [from, to).
func between(samples []sample, kind string, from, to time.Time) []sample {
	var kept []sample
	for _, s := range samples {
		if s.kind == kind && !s.start.Before(from) && s.start.Before(to) {
			kept = append(kept, s)
		}
	}
	return kept
}

// outcomes counts the outcomes of samples.
func outcomes(samples []sample) map[string]int {
	counts := make(map[string]int)
	for _, s := range samples {
		counts[s.outcome]++
	}
	return counts
}

// latencies returns the sorted latencies of samples.
func latencies(samples []sample) []time.Duration {
	list := make([]time.Duration, 0, len(samples))
	for _, s := range samples {
		list = append(list, s.latency)
	}
	slices.Sort(list)
	return list
}

// percentile returns the nearest-rank percentile p (0 to 1) of sorted, or 0 when it is empty.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// formatOutcomes writes outcome counts as "200×95、503×3、超时×2": status codes in ascending order
// first, then the failures without an answer.
func formatOutcomes(counts map[string]int) string {
	if len(counts) == 0 {
		return "没有请求"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		x, errA := strconv.Atoi(a)
		y, errB := strconv.Atoi(b)
		switch {
		case errA == nil && errB == nil:
			return cmp.Compare(x, y)
		case errA == nil:
			return -1
		case errB == nil:
			return 1
		}
		return cmp.Compare(a, b)
	})
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s×%d", key, counts[key]))
	}
	return strings.Join(parts, "、")
}

// formatLatency writes a latency with a precision that suits its size.
func formatLatency(d time.Duration) string {
	ms := float64(d) / float64(time.Millisecond)
	switch {
	case ms < 10:
		return fmt.Sprintf("%.1f ms", ms)
	case ms < 1000:
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.2f s", d.Seconds())
}

// formatSeconds writes a duration in seconds: whole from 10 seconds on, with one decimal below.
func formatSeconds(d time.Duration) string {
	if d >= 10*time.Second {
		return fmt.Sprintf("%.0f 秒", d.Seconds())
	}
	return fmt.Sprintf("%.1f 秒", d.Seconds())
}
