package video

import (
	"errors"
	"slices"
	"testing"
	"time"

	"gostream/internal/outbox"
)

// TestLikeOpMessage: the message carries everything the worker needs, under the names that messages in the
// queue already use, and reads back as the same operation.
func TestLikeOpMessage(t *testing.T) {
	at := time.Date(2026, 12, 22, 10, 0, 0, 123456000, time.UTC)
	for _, tc := range []struct {
		op   LikeOp
		want string
	}{
		{LikeOp{UserID: 7, VideoID: 42, Liked: true, Version: uint64(at.UnixMicro())}, `{"user_id":7,"video_id":42,"liked":true,"version":1797933600123456}`},
		{LikeOp{UserID: 7, VideoID: 18446744073709551615, Version: uint64(at.UnixMicro())}, `{"user_id":7,"video_id":18446744073709551615,"liked":false,"version":1797933600123456}`},
	} {
		message, err := tc.op.Message()
		if err != nil || string(message.Payload) != tc.want {
			t.Fatalf("message %s (%v), want %s", message.Payload, err, tc.want)
		}
		// The consumer refuses a message whose ID is not a number.
		if message.ID != tc.op.Version || message.Type != "like.op" || !message.CreatedAt.Equal(at) {
			t.Errorf("message %+v", message)
		}
		if got, err := LikeOpFromMessage(message); err != nil || got != tc.op {
			t.Errorf("read back %+v, %v; want %+v", got, err, tc.op)
		}
	}
}

func TestLikeOpFromMessageRefusesWhatItCannotUse(t *testing.T) {
	for _, payload := range []string{
		``, `{`, `[]`, `{}`,
		`{"video_id":42,"liked":true,"version":1}`,
		`{"user_id":7,"liked":true,"version":1}`,
		`{"user_id":7,"video_id":42,"liked":true}`,
		`{"user_id":-7,"video_id":42,"liked":true,"version":1}`,
		`{"user_id":7,"video_id":42,"liked":"yes","version":1}`,
	} {
		if op, err := LikeOpFromMessage(outbox.Event{ID: 1, Payload: []byte(payload)}); !errors.Is(err, ErrInvalidLikeOp) || op != (LikeOp{}) {
			t.Errorf("%s: got %+v, %v", payload, op, err)
		}
	}
}

// TestLatestLikeOps: one operation is left for every user and video, the newest, in the order in which the
// rows are locked; the caller's slice is not touched.
func TestLatestLikeOps(t *testing.T) {
	ops := []LikeOp{{2, 1, true, 5}, {1, 2, true, 1}, {1, 1, true, 3}, {1, 2, false, 9}, {1, 1, false, 2}, {1, 2, true, 4}}
	given := slices.Clone(ops)
	want := []LikeOp{{1, 1, true, 3}, {1, 2, false, 9}, {2, 1, true, 5}}
	if got := latestLikeOps(ops); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !slices.Equal(ops, given) {
		t.Fatal("the given operations must stay as they were")
	}
	if got := latestLikeOps(nil); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
