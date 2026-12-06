package feed

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// recordingMetrics is a goroutine-safe TimelineMetrics that keeps every call.
type recordingMetrics struct {
	mu       sync.Mutex
	reads    []string
	rebuilds []error
}

func (m *recordingMetrics) Read(result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = append(m.reads, result)
}

func (m *recordingMetrics) Rebuild(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rebuilds = append(m.rebuilds, err)
}

func (m *recordingMetrics) calls() ([]string, []error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reads), slices.Clone(m.rebuilds)
}

// Every request records where its page came from, and every rebuild that ran records its outcome.
func TestTimelineMetricsRecordWhereEachPageCameFrom(t *testing.T) {
	failure := errors.New("redis down")
	for _, tc := range []struct {
		name         string
		timeline     *fakeTimeline
		failLimit    int
		wantRead     string
		wantRebuilds []bool // one entry per rebuild that ran: whether it failed
	}{
		{name: "hit", timeline: &fakeTimeline{window: 500, built: true, state: PageHit, rows: timelineRows(30, 29)}, wantRead: ReadHit},
		{name: "rebuilt", timeline: &fakeTimeline{window: 500, state: PageHit}, wantRead: ReadRebuilt, wantRebuilds: []bool{false}},
		{name: "beyond_the_window", timeline: &fakeTimeline{window: 500, built: true, state: PageBeyond}, wantRead: ReadFallback},
		{name: "still_missing_after_rebuild", timeline: &fakeTimeline{window: 500, stayMissing: true}, wantRead: ReadFallback, wantRebuilds: []bool{false}},
		{name: "redis_read_fails", timeline: &fakeTimeline{window: 500, pageErr: failure}, wantRead: ReadError},
		{name: "rebuild_query_fails", timeline: &fakeTimeline{window: 500}, failLimit: 501, wantRead: ReadError, wantRebuilds: []bool{true}},
		{name: "rebuild_write_fails", timeline: &fakeTimeline{window: 500, rebuildErr: failure}, wantRead: ReadError, wantRebuilds: []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := &recordingMetrics{}
			repo := &latestRepository{rows: timelineRows(30, 29), failLimit: tc.failLimit}
			if _, err := NewService(repo, testCursorCodec(t), tc.timeline, metrics).ListLatest(context.Background(), 10, ""); err != nil {
				t.Fatal(err)
			}
			reads, rebuilds := metrics.calls()
			if !slices.Equal(reads, []string{tc.wantRead}) {
				t.Fatalf("one request must record one read %q, got %v", tc.wantRead, reads)
			}
			if len(rebuilds) != len(tc.wantRebuilds) {
				t.Fatalf("expected %d rebuilds recorded, got %v", len(tc.wantRebuilds), rebuilds)
			}
			for i, failed := range tc.wantRebuilds {
				if (rebuilds[i] != nil) != failed {
					t.Fatalf("rebuild %d recorded %v, want failed=%v", i, rebuilds[i], failed)
				}
			}
		})
	}
}

// Twenty requests miss at once: each records that its page came after a rebuild, and the one rebuild
// they shared is recorded once.
func TestTimelineMetricsRecordOneRebuildForConcurrentMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		repo := &latestRepository{rows: timelineRows(30, 29, 28), release: release}
		metrics := &recordingMetrics{}
		service := NewService(repo, testCursorCodec(t), &fakeTimeline{window: 500, state: PageHit}, metrics)
		const callers = 20
		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				if _, err := service.ListLatest(context.Background(), 2, ""); err != nil {
					t.Errorf("ListLatest: %v", err)
				}
			})
		}
		synctest.Wait() // every caller found the timeline missing and waits for the one rebuild
		close(release)
		wg.Wait()
		reads, rebuilds := metrics.calls()
		if len(rebuilds) != 1 || rebuilds[0] != nil {
			t.Fatalf("%d concurrent misses share one rebuild and must record it once, got %v", callers, rebuilds)
		}
		if len(reads) != callers {
			t.Fatalf("every request records its read: want %d, got %d", callers, len(reads))
		}
		for _, read := range reads {
			if read != ReadRebuilt {
				t.Fatalf("every waiting request got its page after the rebuild, got %v", reads)
			}
		}
	})
}

// The following feed never uses the latest timeline, and without Redis there is no timeline at all:
// neither records anything.
func TestTimelineMetricsSkipFeedsWithoutTheTimeline(t *testing.T) {
	metrics := &recordingMetrics{}
	following := followingRepository{list: func(context.Context, uint64, *Position, int) ([]FeedItem, error) {
		return timelineRows(5), nil
	}}
	timeline := &fakeTimeline{window: 500, built: true, state: PageHit, rows: timelineRows(30)}
	if _, err := NewService(following, testCursorCodec(t), timeline, metrics).ListFollowing(context.Background(), 10, "", 7); err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(&latestRepository{rows: timelineRows(30)}, testCursorCodec(t), nil, metrics).ListLatest(context.Background(), 10, ""); err != nil {
		t.Fatal(err)
	}
	if reads, rebuilds := metrics.calls(); len(reads) != 0 || len(rebuilds) != 0 {
		t.Fatalf("nothing used the timeline, yet it recorded %v and %v", reads, rebuilds)
	}
}
