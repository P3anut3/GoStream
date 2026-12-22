package feed

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestInbox(t *testing.T, size int) (*RedisInbox, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { client.Close() })
	return &RedisInbox{Client: client, Size: size, TTL: time.Hour}, server
}

// at is a video's place in the feeds: published at publishedAt(second), with this ID.
func at(second int, id uint64) Position { return Position{CreatedAt: publishedAt(second), ID: id} }

// each gives every video the second that is its ID.
func each(ids ...int) []Position {
	videos := make([]Position, len(ids))
	for i, id := range ids {
		videos[i] = at(id, uint64(id))
	}
	return videos
}

// inboxTest does one thing after the other to the inbox of one reader and fails the test when Redis does.
type inboxTest struct {
	t     *testing.T
	inbox *RedisInbox
	user  uint64
}

func (b inboxTest) claim() string {
	b.t.Helper()
	token, err := b.inbox.Claim(context.Background(), b.user)
	if err != nil {
		b.t.Fatal(err)
	}
	return token
}

func (b inboxTest) fill(token string, newest []Position) bool {
	b.t.Helper()
	filled, err := b.inbox.Fill(context.Background(), b.user, token, newest)
	if err != nil {
		b.t.Fatal(err)
	}
	return filled
}

// build leaves a complete inbox with these videos, newest first.
func (b inboxTest) build(newest []Position) {
	b.t.Helper()
	if token := b.claim(); token == "" || !b.fill(token, newest) {
		b.t.Fatal("the inbox was not built")
	}
}

func (b inboxTest) push(video Position) int {
	b.t.Helper()
	pushed, err := b.inbox.Push(context.Background(), []uint64{b.user}, video)
	if err != nil {
		b.t.Fatal(err)
	}
	return pushed
}

func (b inboxTest) drop() {
	b.t.Helper()
	if err := b.inbox.Drop(context.Background(), b.user); err != nil {
		b.t.Fatal(err)
	}
}

func (b inboxTest) alive() {
	b.t.Helper()
	if err := b.inbox.MarkAlive(context.Background(), time.Now()); err != nil {
		b.t.Fatal(err)
	}
}

// members reads what is stored, lowest score first; nil when there is no inbox.
func (b inboxTest) members() []string {
	b.t.Helper()
	stored, err := b.inbox.Client.ZRange(context.Background(), inboxKey(b.user), 0, -1).Result()
	if err != nil {
		b.t.Fatal(err)
	}
	return stored
}

func entryIDs(entries []Position) []uint64 {
	ids := make([]uint64, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	return ids
}

// TestInboxEntries: what a page gets from the inbox, and whether that can be trusted.
func TestInboxEntries(t *testing.T) {
	after := func(second int, id uint64) *Position { p := at(second, id); return &p }
	// 9 and 10 share a second with 11 and 100: the order of equal times is that of the numbers, not of the text.
	sameTime := []Position{at(7, 200), at(5, 100), at(5, 11), at(5, 10), at(5, 9), at(3, 300)}
	for _, tc := range []struct {
		name     string
		prepare  func(b inboxTest)
		position *Position
		n        int
		want     []uint64
		state    InboxState
	}{
		{name: "none", prepare: func(b inboxTest) { b.alive() }, n: 2, state: InboxMissing},
		{name: "pushes_do_not_keep_up", prepare: func(b inboxTest) { b.build(each(3, 2, 1)) }, n: 2, state: InboxStale},
		{name: "none_and_pushes_do_not_keep_up", prepare: func(inboxTest) {}, n: 2, state: InboxStale},
		// Two videos came in while it is being built: enough for a page, but older ones may be missing between them.
		{name: "being_built", prepare: func(b inboxTest) {
			b.alive()
			b.claim()
			b.push(at(9, 9))
			b.push(at(5, 5))
		}, n: 2, state: InboxMissing},
		{name: "first_page", prepare: func(b inboxTest) { b.alive(); b.build(each(4, 3, 2, 1)) }, n: 2, want: []uint64{4, 3}, state: InboxFull},
		{name: "next_page", prepare: func(b inboxTest) { b.alive(); b.build(each(4, 3, 2, 1)) }, position: after(3, 3), n: 1, want: []uint64{2}, state: InboxFull},
		{name: "last_page", prepare: func(b inboxTest) { b.alive(); b.build(each(4, 3, 2, 1)) }, position: after(3, 3), n: 3, want: []uint64{2, 1}, state: InboxEnd},
		{name: "after_the_last", prepare: func(b inboxTest) { b.alive(); b.build(each(4, 3, 2, 1)) }, position: after(1, 1), n: 3, state: InboxEnd},
		{name: "nothing_was_ever_published", prepare: func(b inboxTest) { b.alive(); b.build(nil) }, n: 3, state: InboxEnd},
		{name: "older_ones_are_in_mysql", prepare: func(b inboxTest) { b.alive(); b.build(each(9, 8, 7, 6, 5, 4, 3)) }, position: after(6, 6), n: 3, want: []uint64{5, 4}, state: InboxMore},
		{name: "the_cursor_is_not_in_it", prepare: func(b inboxTest) { b.alive(); b.build(each(9, 5, 1)) }, position: after(6, 77), n: 1, want: []uint64{5}, state: InboxFull},
		{name: "equal_times", prepare: func(b inboxTest) { b.alive(); b.build(sameTime) }, n: 5, want: []uint64{200, 100, 11, 10, 9}, state: InboxFull},
		{name: "a_cursor_among_equal_times", prepare: func(b inboxTest) { b.alive(); b.build(sameTime) }, position: after(5, 11), n: 3, want: []uint64{10, 9, 300}, state: InboxEnd},
		{name: "a_cursor_among_equal_times_and_a_short_page", prepare: func(b inboxTest) { b.alive(); b.build(sameTime) }, position: after(5, 100), n: 2, want: []uint64{11, 10}, state: InboxFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox, _ := newTestInbox(t, 6)
			tc.prepare(inboxTest{t, inbox, 7})
			entries, state, err := inbox.Entries(context.Background(), 7, tc.position, tc.n)
			if err != nil || state != tc.state || !slices.Equal(entryIDs(entries), tc.want) {
				t.Fatalf("got %v, state %d, %v; want %v, state %d", entryIDs(entries), state, err, tc.want, tc.state)
			}
			for _, entry := range entries {
				if entry.CreatedAt.Before(publishedAt(1)) || entry.CreatedAt.After(publishedAt(9)) {
					t.Errorf("video %d: published at %v", entry.ID, entry.CreatedAt)
				}
			}
		})
	}
	inbox, _ := newTestInbox(t, 6)
	b := inboxTest{t, inbox, 7}
	b.alive()
	b.build(each(2, 1))
	if _, state, err := inbox.Entries(context.Background(), 8, nil, 2); err != nil || state != InboxMissing {
		t.Fatalf("everybody has an inbox of their own: state %d, %v", state, err)
	}
	inbox.Client.ZAdd(context.Background(), inboxKey(7), redis.Z{Score: 1e15, Member: "nonsense"})
	if _, _, err := inbox.Entries(context.Background(), 7, nil, 2); err == nil {
		t.Fatal("a member that is no video must be reported")
	}
}

// TestInboxPush: where a new video goes in an inbox of up to 3 videos.
func TestInboxPush(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(b inboxTest)
		video  Position
		want   []string
		pushed int
	}{
		{"nobody_reads_it", func(inboxTest) {}, at(5, 5), []string{}, 0},
		{"the_newest", func(b inboxTest) { b.build(each(2, 1)) }, at(3, 3), members(sentinelEnd, 1, 2, 3), 1},
		// Its transaction took longer than that of a newer video.
		{"not_the_newest", func(b inboxTest) { b.build(each(3, 1)) }, at(2, 2), members(sentinelEnd, 1, 2, 3), 1},
		{"the_oldest_where_nothing_is_missing", func(b inboxTest) { b.build(each(3, 2)) }, at(1, 1), members(sentinelEnd, 1, 2, 3), 1},
		{"a_second_time", func(b inboxTest) { b.build(each(3, 2)) }, at(3, 3), members(sentinelEnd, 2, 3), 0},
		{"the_first_of_all", func(b inboxTest) { b.build(nil) }, at(1, 1), members(sentinelEnd, 1), 1},
		{"one_too_many", func(b inboxTest) { b.build(each(3, 2, 1)) }, at(4, 4), members(sentinelMore, 2, 3, 4), 1},
		{"older_than_what_a_full_one_keeps", func(b inboxTest) { b.build(each(4, 3, 2)) }, at(1, 1), members(sentinelMore, 2, 3, 4), 1},
		{"into_a_window", func(b inboxTest) { b.build(each(9, 8, 5, 4)) }, at(6, 6), members(sentinelMore, 6, 8, 9), 1},
		// Between it and the window there may be others, which are only in MySQL.
		{"below_a_window", func(b inboxTest) { b.build(each(9, 8, 5, 4)) }, at(3, 3), members(sentinelMore, 5, 8, 9), 0},
		{"just_below_a_window", func(b inboxTest) { b.build([]Position{at(9, 9), at(8, 8), at(5, 5), at(4, 4)}) }, at(5, 3), members(sentinelMore, 5, 8, 9), 0},
		{"just_inside_a_window", func(b inboxTest) { b.build([]Position{at(9, 9), at(8, 8), at(5, 5), at(4, 4)}) }, at(5, 6), members(sentinelMore, 6, 8, 9), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox, _ := newTestInbox(t, 3)
			b := inboxTest{t, inbox, 7}
			tc.before(b)
			if pushed := b.push(tc.video); pushed != tc.pushed {
				t.Errorf("pushed into %d inboxes, want %d", pushed, tc.pushed)
			}
			if got := b.members(); !slices.Equal(got, tc.want) {
				t.Errorf("inbox %q, want %q", got, tc.want)
			}
		})
	}

	// While it is being built nothing is cut off: what is the oldest here may belong into the list that is being read.
	inbox, server := newTestInbox(t, 3)
	b := inboxTest{t, inbox, 7}
	mark := inboxBuilding + b.claim()
	for id := 1; id <= 5; id++ {
		b.push(at(id, uint64(id)))
	}
	if got := b.members(); !slices.Equal(got, members(mark, 1, 2, 3, 4, 5)) {
		t.Errorf("while being built: %q", got)
	}
	// A push does not make an inbox live longer: it is built anew after TTL, whatever was lost until then.
	b.user = 8
	b.build(each(1))
	server.FastForward(50 * time.Minute)
	b.push(at(2, 2))
	if ttl := server.TTL(inboxKey(8)); ttl != 10*time.Minute {
		t.Errorf("after a push the inbox expires in %v, want 10 minutes", ttl)
	}
}

// TestInboxPushReachesEveryFan: more fans than one script takes, and only those with an inbox are counted.
func TestInboxPushReachesEveryFan(t *testing.T) {
	inbox, server := newTestInbox(t, 3)
	var fans []uint64
	for user := uint64(1); user <= 2*inboxPushBatch+50; user++ {
		fans = append(fans, user)
		if user%5 != 0 {
			inboxTest{t, inbox, user}.build(nil)
		}
	}
	pushed, err := inbox.Push(context.Background(), fans, at(4, 4))
	if want := len(fans) * 4 / 5; err != nil || pushed != want {
		t.Fatalf("pushed into %d inboxes, %v; want %d", pushed, err, want)
	}
	for _, user := range fans {
		if user%5 == 0 {
			if server.Exists(inboxKey(user)) {
				t.Fatalf("reader %d had no inbox and got one", user)
			}
			continue
		}
		if got := (inboxTest{t, inbox, user}).members(); !slices.Equal(got, members(sentinelEnd, 4)) {
			t.Fatalf("reader %d: %q", user, got)
		}
	}
	if pushed, err := inbox.Push(context.Background(), nil, at(5, 5)); err != nil || pushed != 0 {
		t.Fatalf("an author without fans: %d, %v", pushed, err)
	}
}

// TestInboxFill: the list from MySQL is put together with whatever came in since the inbox was claimed.
func TestInboxFill(t *testing.T) {
	for _, tc := range []struct {
		name      string
		read      []Position
		meanwhile func(b inboxTest)
		want      []string // nil: there is no inbox, or it is somebody else's
		filled    bool
	}{
		{"everything_fits", each(3, 2, 1), nil, members(sentinelEnd, 1, 2, 3), true},
		{"there_are_more", each(4, 3, 2, 1), nil, members(sentinelMore, 2, 3, 4), true},
		{"nothing_at_all", nil, nil, members(sentinelEnd), true},
		{"a_new_video", each(2, 1), func(b inboxTest) { b.push(at(3, 3)) }, members(sentinelEnd, 1, 2, 3), true},
		{"a_new_video_that_was_read_as_well", each(2, 1), func(b inboxTest) { b.push(at(2, 2)) }, members(sentinelEnd, 1, 2), true},
		{"the_first_video", nil, func(b inboxTest) { b.push(at(3, 3)) }, members(sentinelEnd, 3), true},
		{"too_many_new_ones", each(2, 1), func(b inboxTest) { b.push(at(3, 3)); b.push(at(4, 4)) }, members(sentinelMore, 2, 3, 4), true},
		{"a_new_one_above_a_window", each(9, 8, 7, 6), func(b inboxTest) { b.push(at(10, 10)) }, members(sentinelMore, 8, 9, 10), true},
		// Video 6 lies between them and is only in MySQL: with 5 in the inbox, a reader would never see 6.
		{"an_old_one_below_a_window", each(9, 8, 7, 6), func(b inboxTest) { b.push(at(5, 5)) }, members(sentinelMore, 7, 8, 9), true},
		{"an_old_one_where_nothing_is_missing", each(9, 8), func(b inboxTest) { b.push(at(5, 5)) }, members(sentinelEnd, 5, 8, 9), true},
		{"the_reader_follows_somebody_new", each(3, 2, 1), func(b inboxTest) { b.drop() }, []string{}, false},
		{"and_a_new_video_comes", each(3, 2, 1), func(b inboxTest) { b.drop(); b.push(at(4, 4)) }, []string{}, false},
		{"and_somebody_else_builds", each(3, 2, 1), func(b inboxTest) { b.drop(); b.claim() }, nil, false},
		{"and_somebody_else_has_built", each(3, 2, 1), func(b inboxTest) { b.drop(); b.build(each(9)) }, members(sentinelEnd, 9), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox, server := newTestInbox(t, 3)
			b := inboxTest{t, inbox, 7}
			token := b.claim()
			if tc.meanwhile != nil {
				tc.meanwhile(b)
			}
			if filled := b.fill(token, tc.read); filled != tc.filled {
				t.Errorf("filled %v, want %v", filled, tc.filled)
			}
			got := b.members()
			if tc.want == nil {
				if len(got) != 1 || got[0] == inboxBuilding+token || got[0][:len(inboxBuilding)] != inboxBuilding {
					t.Errorf("the other one's claim must stay as it is, got %q", got)
				}
			} else if !slices.Equal(got, tc.want) {
				t.Errorf("inbox %q, want %q", got, tc.want)
			}
			if ttl := server.TTL(inboxKey(7)); tc.filled && ttl != time.Hour {
				t.Errorf("a complete inbox expires in %v, want an hour", ttl)
			}
			// The list was read before the inbox was complete: it must not be put in twice.
			if tc.filled && b.fill(token, each(1)) {
				t.Error("an inbox can only be filled once for a claim")
			}
		})
	}
}

// TestInboxClaim: whoever comes while it is being built builds the same inbox; a claim that is not used expires.
func TestInboxClaim(t *testing.T) {
	inbox, server := newTestInbox(t, 3)
	b := inboxTest{t, inbox, 7}
	first := b.claim()
	if first == "" || b.claim() != first {
		t.Fatal("two that build at the same time must share a claim")
	}
	if ttl := server.TTL(inboxKey(7)); ttl != inboxClaimTTL {
		t.Fatalf("a claim expires in %v, want %v", ttl, inboxClaimTTL)
	}
	if inboxClaimTTL <= buildTimeout {
		t.Fatal("a claim must outlive the build it was made for")
	}
	server.FastForward(inboxClaimTTL)
	second := b.claim()
	if second == "" || second == first {
		t.Fatalf("a claim after the first one expired: %q after %q", second, first)
	}
	if b.fill(first, each(1)) || !b.fill(second, each(2)) {
		t.Fatal("only the claim that is still there may be used")
	}
	if again := b.claim(); again != "" {
		t.Fatalf("a complete inbox needs no building, got %q", again)
	}
}

// TestInboxMarkAlive: the inboxes can be used until PushValid after the time up to which all pushes are done.
func TestInboxMarkAlive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		until time.Duration // from now
		want  time.Duration
	}{
		{"just_now", 0, PushValid},
		{"a_little_behind", -4 * time.Second, PushValid - 4*time.Second},
		{"far_behind", -PushValid, 0},
		{"an_old_backlog", -time.Hour, 0},
		{"another_clock_is_ahead", time.Hour, PushValid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox, server := newTestInbox(t, 3)
			if err := inbox.MarkAlive(context.Background(), time.Now().Add(tc.until)); err != nil {
				t.Fatal(err)
			}
			if server.Exists(pushAliveKey) != (tc.want > 0) {
				t.Fatalf("marked: %v", server.Exists(pushAliveKey))
			}
			if ttl := server.TTL(pushAliveKey); tc.want > 0 && (ttl > tc.want || ttl < tc.want-time.Second) {
				t.Fatalf("valid for %v, want %v", ttl, tc.want)
			}
		})
	}
	// An old heartbeat out of a backlog does not take away what a newer one has said.
	inbox, server := newTestInbox(t, 3)
	for _, until := range []time.Time{time.Now(), time.Now().Add(-time.Minute)} {
		if err := inbox.MarkAlive(context.Background(), until); err != nil {
			t.Fatal(err)
		}
	}
	if !server.Exists(pushAliveKey) {
		t.Fatal("the newer heartbeat was forgotten")
	}
}

// late has Redis run every command some time after it was sent.
type late struct{ by time.Duration }

func (l late) DialHook(next redis.DialHook) redis.DialHook { return next }

func (l late) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		time.Sleep(l.by)
		return next(ctx, cmd)
	}
}

func (l late) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestInboxMarkAliveRunLate: while Redis hangs, commands wait in its buffers and run when it goes on. Counted from
// then on, an old heartbeat would have the inboxes trusted although nothing was pushed all the while.
func TestInboxMarkAliveRunLate(t *testing.T) {
	inbox, server := newTestInbox(t, 3)
	inbox.Client.AddHook(late{by: 500 * time.Millisecond})
	if err := inbox.MarkAlive(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if ttl := server.TTL(pushAliveKey); ttl <= 0 || ttl > PushValid-450*time.Millisecond {
		t.Fatalf("the mark lives for another %v, half a second after the time that it is about; want %v", ttl, PushValid-500*time.Millisecond)
	}
}

func TestInboxReportsRedisFailures(t *testing.T) {
	ctx := context.Background()
	inbox, server := newTestInbox(t, 3)
	server.Close()
	if _, state, err := inbox.Entries(ctx, 7, nil, 2); err == nil || state == InboxFull || state == InboxEnd {
		t.Errorf("Entries: state %d, %v", state, err)
	}
	if _, err := inbox.Claim(ctx, 7); err == nil {
		t.Error("Claim hides the failure")
	}
	if filled, err := inbox.Fill(ctx, 7, "token", each(1)); err == nil || filled {
		t.Errorf("Fill: %v, %v", filled, err)
	}
	if _, err := inbox.Push(ctx, []uint64{7}, at(1, 1)); err == nil {
		t.Error("Push hides the failure")
	}
	if err := inbox.Drop(ctx, 7); err == nil {
		t.Error("Drop hides the failure")
	}
	if err := inbox.MarkAlive(ctx, time.Now()); err == nil {
		t.Error("MarkAlive hides the failure")
	}
}

// inboxWorld is a tiny MySQL for one reader: which authors they follow, and who published which video.
// A video's ID is also the second it was published in.
type inboxWorld struct {
	follows map[int]bool
	videos  map[int]int
}

func (w *inboxWorld) feed() []int {
	var ids []int
	for video, author := range w.videos {
		if w.follows[author] {
			ids = append(ids, video)
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	return ids
}

// everyOrder returns every order of the steps of several tasks in which each task's own steps stay in order; an
// order is a list of task numbers.
func everyOrder(steps []int) [][]int {
	left := slices.Clone(steps)
	var orders [][]int
	var walk func(order []int)
	walk = func(order []int) {
		done := true
		for task := range left {
			if left[task] > 0 {
				done = false
				left[task]--
				walk(append(order, task))
				left[task]++
			}
		}
		if done {
			orders = append(orders, slices.Clone(order))
		}
	}
	walk(nil)
	return orders
}

// TestInboxIsRightInEveryOrder runs the steps of building an inbox, of a publish and of a follow in every possible
// order, as they could happen in several processes at once. Afterwards the inbox is either not there, which is no
// harm, since then MySQL is asked, or it has exactly the newest videos of the feed, and says rightly whether there
// are older ones.
func TestInboxIsRightInEveryOrder(t *testing.T) {
	ctx := context.Background()
	const window = 3
	type run struct {
		world  *inboxWorld
		b      inboxTest
		tokens [2]string
		read   [2][]Position
	}
	build := func(i int) []func(r *run) {
		return []func(r *run){
			func(r *run) { r.tokens[i] = r.b.claim() },
			func(r *run) {
				if feed := r.world.feed(); r.tokens[i] != "" {
					r.read[i] = each(feed[:min(window+1, len(feed))]...)
				}
			},
			func(r *run) {
				if r.tokens[i] != "" {
					r.b.fill(r.tokens[i], r.read[i])
				}
			},
		}
	}
	publish := func(video int) []func(r *run) {
		return []func(r *run){
			func(r *run) { r.world.videos[video] = 1 },
			func(r *run) { r.b.push(at(video, uint64(video))) },
		}
	}
	follow := []func(r *run){
		func(r *run) { r.world.follows[2] = true },
		func(r *run) { r.b.drop() },
	}
	for _, tc := range []struct {
		name   string
		videos []int // of author 1, whom the reader follows
		tasks  [][]func(r *run)
		orders int
	}{
		{"few_videos", []int{10}, [][]func(r *run){build(0), publish(30), follow}, 210},
		{"many_videos", []int{10, 11, 12, 13}, [][]func(r *run){build(0), publish(30), follow}, 210},
		// Committed late: when its push comes, newer videos are in the inbox already.
		{"an_older_video", []int{10, 11, 21, 22, 23}, [][]func(r *run){build(0), publish(15), follow}, 210},
		{"two_builds_and_a_publish", []int{10, 11, 12, 13}, [][]func(r *run){build(0), build(1), publish(30)}, 560},
		{"two_builds_and_a_follow", []int{10, 11}, [][]func(r *run){build(0), build(1), follow}, 560},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox, _ := newTestInbox(t, window)
			steps := make([]int, len(tc.tasks))
			for i, task := range tc.tasks {
				steps[i] = len(task)
			}
			orders := everyOrder(steps)
			if len(orders) != tc.orders {
				t.Fatalf("%d orders, want %d", len(orders), tc.orders)
			}
			usable := 0
			for i, order := range orders {
				// Author 2, who may be followed on the way, published video 20 long ago.
				r := &run{world: &inboxWorld{follows: map[int]bool{1: true}, videos: map[int]int{20: 2}}, b: inboxTest{t, inbox, uint64(i + 1)}}
				for _, video := range tc.videos {
					r.world.videos[video] = 1
				}
				done := make([]int, len(tc.tasks))
				for _, task := range order {
					tc.tasks[task][done[task]](r)
					done[task]++
				}
				r.b.alive()
				entries, state, err := inbox.Entries(ctx, r.b.user, nil, window+1)
				if err != nil {
					t.Fatal(err)
				}
				if state == InboxMissing {
					continue
				}
				usable++
				want := r.world.feed()
				if state == InboxMore && len(entries) == window && len(want) > window {
					want = want[:window]
				}
				if got := fmt.Sprint(entryIDs(entries)); got != fmt.Sprint(want) || state != InboxMore && state != InboxEnd {
					t.Fatalf("order %v: inbox %v (state %d), the feed is %v", order, got, state, r.world.feed())
				}
			}
			if usable < 20 { // when the follow comes after the build has begun, there is rightly none
				t.Fatalf("only %d of %d orders left an inbox to check", usable, len(orders))
			}
			t.Logf("%d orders, %d left a complete inbox", len(orders), usable)
		})
	}
}
