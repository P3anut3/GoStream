package video

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gostream/internal/auth"

	"github.com/gin-gonic/gin"
	ut "gostream/internal/testutil"
)

// likeStub stands in for everything LikeService uses. It records what it was asked, and answers with the
// given errors. hang makes the lookup of the video, or the queue, wait until its context ends.
type likeStub struct {
	videoErr, queueErr, saveErr error
	hangVideo, hangQueue        bool

	mu            sync.Mutex
	looked        []uint64
	queued, saved []LikeOp
	accepted      []string
}

func (s *likeStub) GetVideo(ctx context.Context, id uint64) (Video, error) {
	s.mu.Lock()
	s.looked = append(s.looked, id)
	s.mu.Unlock()
	if s.hangVideo {
		<-ctx.Done()
		return Video{}, ctx.Err()
	}
	return Video{ID: id, AuthorID: 99}, s.videoErr
}

func (s *likeStub) Enqueue(ctx context.Context, op LikeOp) error {
	s.mu.Lock()
	s.queued = append(s.queued, op)
	s.mu.Unlock()
	if s.hangQueue {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.queueErr
}

func (s *likeStub) SaveLikes(_ context.Context, ops []LikeOp) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = append(s.saved, ops...)
	return s.saveErr
}

func (s *likeStub) GetLikeStatus(context.Context, uint64, uint64) (LikeStatus, error) {
	return LikeStatus{}, errors.New("nothing here may ask for the status")
}

func (s *likeStub) Accepted(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepted = append(s.accepted, path)
}

// TestLikeServiceSave: a like goes into the queue and nowhere else; without a queue, or when the queue
// fails, the same operation, with the same version, is written directly. Only what was kept is counted.
func TestLikeServiceSave(t *testing.T) {
	queueDown, databaseDown := errors.New("not connected"), errors.New("database unavailable")
	for _, tc := range []struct {
		name                        string
		videoErr, queueErr, saveErr error
		noQueue                     bool
		want                        error
		wantQueued, wrote           bool
		wantAccepted                []string
	}{
		{name: "queued", wantQueued: true, wantAccepted: []string{"queue"}},
		{name: "queue_down", queueErr: queueDown, wantQueued: true, wrote: true, wantAccepted: []string{"direct"}},
		{name: "no_queue", noQueue: true, wrote: true, wantAccepted: []string{"direct"}},
		{name: "both_down", queueErr: queueDown, saveErr: databaseDown, want: databaseDown, wantQueued: true, wrote: true},
		// Whether the video exists cannot be found out: the like is taken, and checked again when it is written.
		{name: "lookup_fails", videoErr: databaseDown, wantQueued: true, wantAccepted: []string{"queue"}},
	} {
		for _, liked := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%v", tc.name, liked), func(t *testing.T) {
				stub := &likeStub{videoErr: tc.videoErr, queueErr: tc.queueErr, saveErr: tc.saveErr}
				var queue LikeQueue = stub
				if tc.noQueue {
					queue = nil
				}
				service := NewLikeService(stub, stub, queue, stub)
				call := service.UnLikeVideo
				if liked {
					call = service.LikeVideo
				}
				before := uint64(time.Now().UnixMicro())
				if err := call(context.Background(), 12, 34); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
				after := uint64(time.Now().UnixMicro())
				if len(stub.queued) != btoi(tc.wantQueued) || len(stub.saved) != btoi(tc.wrote) {
					t.Fatalf("queued %v, written directly %v", stub.queued, stub.saved)
				}
				if tc.wantQueued && tc.wrote && stub.queued[0] != stub.saved[0] {
					t.Errorf("the queue got %+v, MySQL %+v: the worker could not tell that they are the same", stub.queued[0], stub.saved[0])
				}
				op := slices.Concat(stub.queued, stub.saved)[0]
				if op.UserID != 12 || op.VideoID != 34 || op.Liked != liked || op.Version < before || op.Version > after {
					t.Errorf("operation %+v, between %d and %d", op, before, after)
				}
				if !slices.Equal(stub.accepted, tc.wantAccepted) {
					t.Errorf("counted %v, want %v", stub.accepted, tc.wantAccepted)
				}
				// Unliking a video that does not exist is fine, so nobody looks for it.
				if len(stub.looked) != btoi(liked) || liked && stub.looked[0] != 34 {
					t.Errorf("looked for videos %v", stub.looked)
				}
			})
		}
	}
	// Metrics are optional.
	if err := NewLikeService(&likeStub{}, &likeStub{}, &likeStub{}, nil).LikeVideo(context.Background(), 12, 34); err != nil {
		t.Fatal(err)
	}
}

func TestLikeServiceMissingVideo(t *testing.T) {
	stub := &likeStub{videoErr: fmt.Errorf("lookup: %w", ErrVideoNotFound)}
	if err := NewLikeService(stub, stub, stub, stub).LikeVideo(context.Background(), 12, 34); !errors.Is(err, ErrLikeVideoNotFound) {
		t.Fatalf("got %v", err)
	}
	if len(stub.queued)+len(stub.saved)+len(stub.accepted) != 0 {
		t.Fatalf("a like for a missing video must go nowhere: %+v", stub)
	}
}

// TestLikeServiceDoesNotWait: a lookup that hangs, as with a cold cache and a stuck MySQL, holds a like up
// for 300 ms only. A client that has gone is not worth a second attempt.
func TestLikeServiceDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &likeStub{hangVideo: true}
		start := time.Now()
		if err := NewLikeService(stub, stub, stub, stub).LikeVideo(context.Background(), 12, 34); err != nil || len(stub.queued) != 1 {
			t.Fatalf("got %v, queued %v", err, stub.queued)
		}
		if took := time.Since(start); took != 300*time.Millisecond {
			t.Fatalf("the like took %v", took)
		}

		stub = &likeStub{hangQueue: true}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := NewLikeService(stub, stub, stub, stub).LikeVideo(ctx, 12, 34); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
		if len(stub.saved)+len(stub.accepted) != 0 {
			t.Fatalf("after the request has ended nothing can be written: %+v", stub)
		}
	})
}

// TestLikeServiceVersions: a later operation always has a greater version, also when the clock has not
// moved in between (inside the bubble it stands still), and no two are the same.
func TestLikeServiceVersions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &likeStub{}
		service := NewLikeService(stub, stub, stub, stub)
		now := uint64(time.Now().UnixMicro())
		for range 3 {
			_ = service.LikeVideo(context.Background(), 12, 34)
			_ = service.UnLikeVideo(context.Background(), 12, 34)
		}
		time.Sleep(time.Second)
		_ = service.LikeVideo(context.Background(), 12, 34)
		var got []uint64
		for _, op := range stub.queued {
			got = append(got, op.Version-now)
		}
		if want := []uint64{0, 1, 2, 3, 4, 5, 1000000}; !slices.Equal(got, want) {
			t.Fatalf("versions %v after the start, want %v", got, want)
		}
	})
	stub := &likeStub{}
	service := NewLikeService(stub, stub, stub, stub)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 100 {
				_ = service.UnLikeVideo(context.Background(), 12, 34)
			}
		})
	}
	wg.Wait()
	seen := make(map[uint64]bool)
	for _, op := range stub.queued {
		seen[op.Version] = true
	}
	if len(seen) != 2000 {
		t.Fatalf("2000 operations at once share %d versions", len(seen))
	}
}

// TestLikeHTTPResponses: what the page gets to see. A failure is reported without its details.
func TestLikeHTTPResponses(t *testing.T) {
	secret := []byte("test-only-secret-key-at-least-32-bytes")
	token, err := auth.GenerateToken(12, "", secret)
	if err != nil {
		t.Fatal(err)
	}
	private := errors.New("private database details")
	for _, tc := range []struct {
		name, method string
		stub         *likeStub
		want         int
		message      string
	}{
		{name: "like", method: http.MethodPut, stub: &likeStub{}, want: 204},
		{name: "like_written_directly", method: http.MethodPut, stub: &likeStub{queueErr: private}, want: 204},
		{name: "like_missing_video", method: http.MethodPut, stub: &likeStub{videoErr: ErrVideoNotFound}, want: 404, message: "视频不存在"},
		{name: "like_fails", method: http.MethodPut, stub: &likeStub{queueErr: private, saveErr: private}, want: 500, message: "点赞失败"},
		{name: "unlike", method: http.MethodDelete, stub: &likeStub{}, want: 204},
		{name: "unlike_missing_video", method: http.MethodDelete, stub: &likeStub{videoErr: ErrVideoNotFound}, want: 204},
		{name: "unlike_fails", method: http.MethodDelete, stub: &likeStub{queueErr: private, saveErr: private}, want: 500, message: "取消点赞失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &Handler{LikeService: NewLikeService(tc.stub, tc.stub, tc.stub, tc.stub)}
			h := gin.New()
			h.PUT("/videos/:id/like", auth.JWTAuth(secret, nil), handler.Like)
			h.DELETE("/videos/:id/like", auth.JWTAuth(secret, nil), handler.UnLike)
			for range 2 { // doing it again gets the same answer
				resp := ut.PerformRequest(h, tc.method, "/videos/34/like", nil, ut.Header{Key: "Authorization", Value: "Bearer " + token}).Result()
				if resp.StatusCode() != tc.want {
					t.Fatalf("expected %d, got %d", tc.want, resp.StatusCode())
				}
				if tc.want == 204 {
					if len(resp.Body()) != 0 {
						t.Error("204 must have no body")
					}
					continue
				}
				var failure struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(resp.Body(), &failure); err != nil || failure.Error != tc.message || strings.Contains(string(resp.Body()), "private") {
					t.Errorf("got %s, want %q", resp.Body(), tc.message)
				}
			}
			for _, op := range tc.stub.queued {
				if op.UserID != 12 || op.VideoID != 34 || op.Liked != (tc.method == http.MethodPut) {
					t.Errorf("the identity comes from the token and the video from the path, got %+v", op)
				}
			}
		})
	}
}
