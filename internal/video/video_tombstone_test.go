package video

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// heldVideoRepository is the videos table as two API instances see it: one shared table, and a
// read that can be held after the row has been read (a GC pause, a slow network on the way back).
type heldVideoRepository struct {
	mu     sync.Mutex
	videos map[uint64]Video
	finds  int
	hold   bool // the next FindByID reports on read once it has the row, then waits for resume
	read   chan struct{}
	resume chan struct{}
}

func (r *heldVideoRepository) FindByID(_ context.Context, id uint64) (Video, error) {
	r.mu.Lock()
	video, ok := r.videos[id]
	r.finds++
	hold := r.hold
	r.hold = false
	r.mu.Unlock()
	if hold {
		r.read <- struct{}{}
		<-r.resume
	}
	if !ok {
		return Video{}, ErrVideoNotFound
	}
	return video, nil
}

func (r *heldVideoRepository) DeleteOwned(_ context.Context, id, authorID uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if video, ok := r.videos[id]; !ok || video.AuthorID != authorID {
		return ErrVideoNotFound
	}
	delete(r.videos, id)
	return nil
}

func (r *heldVideoRepository) findCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finds
}

// A reader on instance B misses the cache, reads the row from MySQL and stalls; meanwhile the author
// deletes the video through instance A. When the reader resumes, it writes back what it read. The
// tombstone the delete left in Redis must survive that write-back on both layers, so every later read
// is a 404 without a MySQL query. With a plain DEL and a plain SET, Redis would serve the deleted
// video for 10 to 11 minutes.
func TestDeleteTombstoneSurvivesStaleWriteBack(t *testing.T) {
	redisCache, server := newTestVideoCache(t)
	stored := storedTestVideo()
	repo := &heldVideoRepository{videos: map[uint64]Video{42: stored}, hold: true, read: make(chan struct{}), resume: make(chan struct{})}
	instanceA := NewVideoService(repo, NewLocalVideoCache(redisCache, time.Minute))
	instanceB := NewVideoService(repo, NewLocalVideoCache(redisCache, time.Minute))
	ctx := context.Background()

	type outcome struct {
		video Video
		err   error
	}
	reader := make(chan outcome, 1)
	go func() {
		video, err := instanceB.GetVideo(ctx, 42)
		reader <- outcome{video, err}
	}()
	select {
	case <-repo.read: // B has read the row and is stalled before writing it back
	case <-time.After(5 * time.Second):
		t.Fatal("the reader never reached MySQL")
	}
	if err := instanceA.DeleteVideo(ctx, 42, stored.AuthorID); err != nil {
		t.Fatal(err)
	}
	close(repo.resume)
	// The reader started before the delete, so getting the old video this once is correct.
	if got := <-reader; got.err != nil || got.video != stored {
		t.Fatalf("the stalled reader must still get what it read: %+v, %v", got.video, got.err)
	}
	if value, err := server.Get("gostream:video:v1:42"); err != nil || value != "missing" {
		t.Fatalf("the late write-back replaced the tombstone in Redis: %q, %v", value, err)
	}
	finds := repo.findCount()
	for _, instance := range []struct {
		name    string
		service *VideoService
	}{{"A (deleted it)", instanceA}, {"B (wrote back late)", instanceB}} {
		if _, err := instance.service.GetVideo(ctx, 42); !errors.Is(err, ErrVideoNotFound) {
			t.Fatalf("instance %s must answer 404 after the delete, got %v", instance.name, err)
		}
	}
	if extra := repo.findCount() - finds; extra != 0 {
		t.Fatalf("the tombstone must answer without MySQL, %d extra queries", extra)
	}
}
