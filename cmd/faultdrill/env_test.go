package main

import (
	"testing"
	"time"
)

func TestPairPoolTakesFansInTurn(t *testing.T) {
	fans := []*account{{name: "a"}, {name: "b"}}
	pool := newPairPool(fans, []uint64{10, 20})
	var got []string
	for {
		fan, video, ok := pool.take()
		if !ok {
			break
		}
		got = append(got, fan.name+":"+map[uint64]string{10: "10", 20: "20"}[video])
	}
	want := []string{"a:10", "b:10", "a:20", "b:20"}
	if len(got) != len(want) {
		t.Fatalf("took %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("took %q, want %q", got, want)
		}
	}
	if _, _, ok := pool.take(); ok {
		t.Error("took a pair after all were used")
	}
}

func TestPairPoolSkipsFansThatAreDone(t *testing.T) {
	fans := []*account{{name: "a"}, {name: "b"}}
	pool := newPairPool(fans, []uint64{1, 2, 3})
	pool.next[0] = 3 // a liked every video already
	for i := 0; i < 3; i++ {
		fan, _, ok := pool.take()
		if !ok || fan.name != "b" {
			t.Fatalf("take %d: %v, %v", i, fan, ok)
		}
	}
}

func TestLoginWaitKeepsNineAMinute(t *testing.T) {
	now := t0.Add(time.Hour)
	var recent []time.Time
	for i := 8; i >= 1; i-- { // eight logins, 1 to 8 seconds ago
		recent = append(recent, now.Add(-time.Duration(i)*time.Second))
	}
	if got := loginWait(recent, now); got != 0 {
		t.Errorf("with 8 recent logins: wait %v", got)
	}
	recent = append([]time.Time{now.Add(-50 * time.Second)}, recent...) // nine, the oldest 50 seconds ago
	if got, want := loginWait(recent, now), 10*time.Second+100*time.Millisecond; got != want {
		t.Errorf("with 9 recent logins: wait %v, want %v", got, want)
	}
	old := append([]time.Time{now.Add(-61 * time.Second), now.Add(-60 * time.Second)}, recent...)
	if got := recentLogins(old, now); len(got) != 9 {
		t.Errorf("recentLogins kept %d, want 9", len(got))
	}
}
