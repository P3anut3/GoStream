package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gostream/internal/database"
	"gostream/internal/testutil/mysqltest"
)

// beat is one confirmed heartbeat: when it was sent, and how long before that everything had been sent.
type beat struct{ at, behind time.Duration }

// relayRun is what a relay did in the time it was watched.
type relayRun struct {
	beats  []beat
	claims []time.Duration
	logged string
}

// watchRelay runs a relay that sends a heartbeat every 2 seconds on a fake clock. prepare may change its
// surroundings first; since tells how long the relay has been running.
func watchRelay(t *testing.T, run time.Duration, prepare func(db *relayTestDB, publisher *fakePublisher, relay *Relay, since func() time.Duration)) (watched relayRun) {
	t.Helper()
	var logs bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(writer)
	synctest.Test(t, func(t *testing.T) {
		db, publisher := &relayTestDB{}, &fakePublisher{}
		relay, pool := newTestRelay(db, publisher)
		defer pool.Close()
		relay.Heartbeat = 2 * time.Second
		start := time.Now()
		if prepare != nil {
			prepare(db, publisher, relay, func() time.Duration { return time.Since(start) })
		}
		refuse := publisher.decide // here it only says which calls fail
		publisher.decide = func(call int, events []Event) (confirmed []uint64, err error) {
			if refuse != nil {
				if _, err := refuse(call, events); err != nil {
					return nil, err
				}
			}
			for _, event := range events {
				confirmed = append(confirmed, event.ID)
			}
			if events[0].Type != TypeHeartbeat {
				return confirmed, nil
			}
			var heartbeat Heartbeat
			if err := json.Unmarshal(events[0].Payload, &heartbeat); err != nil || len(events) != 1 {
				t.Errorf("a heartbeat goes alone and carries its time: %+v, %v", events, err)
			}
			// A consumer rejects a message without a numeric ID and replaces a missing time.
			if events[0].ID == 0 || !events[0].CreatedAt.Equal(time.Now()) {
				t.Errorf("a heartbeat needs an ID and the time it was sent: %+v", events[0])
			}
			watched.beats = append(watched.beats, beat{at: time.Since(start), behind: time.Since(time.UnixMilli(heartbeat.Until))})
			return confirmed, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { relay.Run(ctx); close(done) }()
		time.Sleep(run)
		cancel()
		<-done
		watched.claims = db.claimTimes(start)
	})
	watched.logged = logs.String()
	return watched
}

// TestRunSendsHeartbeats: a heartbeat says how far the relay is. Everything committed before that time is in
// the queue already, in front of the heartbeat.
func TestRunSendsHeartbeats(t *testing.T) {
	const s = time.Second
	onTime := []beat{{0, 0}, {2 * s, 0}, {4 * s, 0}, {6 * s, 0}}
	for _, tc := range []struct {
		name    string
		prepare func(db *relayTestDB, publisher *fakePublisher, relay *Relay, since func() time.Duration)
		want    []beat
	}{
		{name: "nothing_waits", want: onTime},
		{name: "what_waited_is_sent_first", want: onTime,
			prepare: func(db *relayTestDB, publisher *fakePublisher, _ *Relay, _ func() time.Duration) {
				db.pending = pendingEvents(1, 2)
				publisher.decide = func(call int, events []Event) ([]uint64, error) {
					if (call == 1) != (events[0].Type == TypeLikeCreated) {
						t.Errorf("call %d sent %s", call, events[0].Type)
					}
					return nil, nil
				}
			}},
		// The other relay sends it after 3 seconds.
		{name: "another_relay_holds_an_older_event", want: []beat{{0, 30 * s}, {2 * s, 32 * s}, {4 * s, 0}, {6 * s, 0}},
			prepare: func(db *relayTestDB, _ *fakePublisher, _ *Relay, since func() time.Duration) {
				written := time.Now().Add(-30 * s)
				db.held = func() (time.Time, error) {
					if since() > 3*s {
						return time.Time{}, nil
					}
					return written, nil
				}
			}},
		// MySQL's clock is ahead of this machine's: the relay must not claim to know the future.
		{name: "an_event_from_the_future", want: onTime,
			prepare: func(db *relayTestDB, _ *fakePublisher, _ *Relay, _ func() time.Duration) {
				db.held = func() (time.Time, error) { return time.Now().Add(time.Hour), nil }
			}},
		{name: "polling_less_often_than_that", want: []beat{{0, 0}, {5 * s, 0}},
			prepare: func(_ *relayTestDB, _ *fakePublisher, relay *Relay, _ func() time.Duration) {
				relay.PollInterval = 5 * s
			}},
		{name: "not_asked_for",
			prepare: func(_ *relayTestDB, _ *fakePublisher, relay *Relay, _ func() time.Duration) { relay.Heartbeat = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchRelay(t, 7*s+500*time.Millisecond, tc.prepare); !slices.Equal(got.beats, tc.want) {
				t.Fatalf("heartbeats %v, want %v", got.beats, tc.want)
			}
		})
	}
}

// TestRunWithoutHeartbeats: while events cannot be sent there is no heartbeat, since it would say that they were.
// A heartbeat that fails does not slow the delivery of events down, and one outage is one line in the log.
func TestRunWithoutHeartbeats(t *testing.T) {
	const s = time.Second
	down := errors.New("unavailable")
	got := watchRelay(t, 8*s+500*time.Millisecond, func(db *relayTestDB, publisher *fakePublisher, relay *Relay, since func() time.Duration) {
		db.pending, relay.MaxBackoff = pendingEvents(1), s
		publisher.decide = func(_ int, events []Event) ([]uint64, error) {
			if since() >= 5*s {
				return nil, nil
			}
			if events[0].Type == TypeHeartbeat {
				t.Error("a heartbeat was sent while an event could not be")
			}
			return nil, down
		}
	})
	if want := []beat{{5 * s, 0}, {7 * s, 0}}; !slices.Equal(got.beats, want) {
		t.Fatalf("events sent from the fifth second on: heartbeats %v, want %v", got.beats, want)
	}

	broken := func(since func() time.Duration) bool { return since() < 5*s || since() > 9*s && since() < 11*s }
	for name, prepare := range map[string]func(db *relayTestDB, publisher *fakePublisher, relay *Relay, since func() time.Duration){
		"it_cannot_be_sent": func(_ *relayTestDB, publisher *fakePublisher, _ *Relay, since func() time.Duration) {
			publisher.decide = func(int, []Event) ([]uint64, error) {
				if broken(since) {
					return nil, down
				}
				return nil, nil
			}
		},
		"the_oldest_event_is_unknown": func(db *relayTestDB, _ *fakePublisher, _ *Relay, since func() time.Duration) {
			db.held = func() (time.Time, error) {
				if broken(since) {
					return time.Time{}, down
				}
				return time.Time{}, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := watchRelay(t, 13*s+500*time.Millisecond, prepare)
			// Tried every 2 seconds: at 0, 2 and 4 in the first outage, at 10 in the second.
			if want := []beat{{6 * s, 0}, {8 * s, 0}, {12 * s, 0}}; !slices.Equal(got.beats, want) {
				t.Errorf("heartbeats %v, want %v", got.beats, want)
			}
			for i, at := range got.claims {
				if at != time.Duration(i)*s {
					t.Fatalf("claims at %v, want one a second", got.claims)
				}
			}
			if lines := strings.Count(got.logged, "发送心跳失败"); len(got.claims) != 14 || lines != 2 {
				t.Errorf("%d claims, want 14; %d lines about two outages:\n%s", len(got.claims), lines, got.logged)
			}
		})
	}
}

// TestHeartbeatMySQLIntegration asks a real MySQL for the oldest unsent event: one that another relay has locked
// counts and is not waited for, and it counts until its transaction is committed.
func TestHeartbeatMySQLIntegration(t *testing.T) {
	test := mysqltest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	publisher := &fakePublisher{}
	relay := NewRelay(database.WrapSQL(test.DB), publisher)
	expectBehind := func(when string, want time.Duration) {
		t.Helper()
		quick, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if err := relay.beat(quick); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		var heartbeat Heartbeat
		if err := json.Unmarshal(publisher.calls[len(publisher.calls)-1][0].Payload, &heartbeat); err != nil {
			t.Fatal(err)
		}
		if behind := time.Since(time.UnixMilli(heartbeat.Until)); behind < want || behind > want+5*time.Second {
			t.Fatalf("%s: everything was sent %v ago, want about %v", when, behind, want)
		}
	}
	expectBehind("an empty outbox", 0)
	if _, err := test.DB.ExecContext(ctx, `INSERT INTO outbox_events (id, event_type, payload, created_at, published_at) VALUES
		(1, 'like.created', '{}', NOW() - INTERVAL 1 HOUR, NOW()),
		(2, 'like.created', '{}', NOW() - INTERVAL 30 SECOND, NULL),
		(3, 'like.created', '{}', NOW() - INTERVAL 10 SECOND, NULL)`); err != nil {
		t.Fatal(err)
	}
	other, err := test.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback()
	var held int
	if err := other.QueryRowContext(ctx, "SELECT id FROM outbox_events WHERE published_at IS NULL ORDER BY id LIMIT 1 FOR UPDATE").Scan(&held); err != nil || held != 2 {
		t.Fatalf("the other relay holds event %d, %v", held, err)
	}
	expectBehind("an event another relay holds", 30*time.Second)
	if _, err := other.ExecContext(ctx, "UPDATE outbox_events SET published_at = NOW() WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	expectBehind("an event marked but not committed", 30*time.Second)
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	expectBehind("the next event", 10*time.Second)
	if _, err := test.DB.ExecContext(ctx, "UPDATE outbox_events SET published_at = NOW()"); err != nil {
		t.Fatal(err)
	}
	expectBehind("everything sent", 0)
}
