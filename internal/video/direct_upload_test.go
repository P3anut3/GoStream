package video

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gostream/internal/objectstore"
)

// fakeObjects is an object storage in memory. fail makes the calls of one method fail; every call is noted.
type fakeObjects struct {
	mu      sync.Mutex
	uploads map[string]*fakeObjectUpload // by upload ID
	objects map[string]string            // the content of every object, by key
	types   map[string]string
	fail    map[string]error
	calls   []string
	next    int
	onCall  func(name string)
	signed  []signedPart
}

type fakeObjectUpload struct {
	key, contentType string
	started          time.Time
	parts            map[int]string // content by number
}

type signedPart struct {
	key, uploadID string
	number        int
	size          int64
	md5           string
	expires       time.Duration
}

func (f *fakeObjects) call(name string) error {
	f.calls = append(f.calls, name)
	if f.onCall != nil {
		f.onCall(name)
	}
	return f.fail[name]
}

func (f *fakeObjects) StartParts(_ context.Context, key, contentType string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("start"); err != nil {
		return "", err
	}
	f.next++
	id := fmt.Sprintf("upload-%d", f.next)
	if f.uploads == nil {
		f.uploads = map[string]*fakeObjectUpload{}
	}
	f.uploads[id] = &fakeObjectUpload{key: key, contentType: contentType, started: chunkTestNow, parts: map[int]string{}}
	return id, nil
}

func (f *fakeObjects) SignPart(_ context.Context, key, uploadID string, number int, size int64, md5Hex string, expires time.Duration) (objectstore.SignedPart, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("sign"); err != nil {
		return objectstore.SignedPart{}, err
	}
	f.signed = append(f.signed, signedPart{key, uploadID, number, size, md5Hex, expires})
	return objectstore.SignedPart{URL: "/bucket/" + key, ContentMD5: "base64 of " + md5Hex}, nil
}

func (f *fakeObjects) Parts(_ context.Context, key, uploadID string) ([]objectstore.Part, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("parts"); err != nil {
		return nil, err
	}
	upload, ok := f.uploads[uploadID]
	if !ok || upload.key != key {
		return nil, fmt.Errorf("look: %w", objectstore.ErrNotFound)
	}
	var parts []objectstore.Part
	for number, content := range upload.parts {
		parts = append(parts, objectstore.Part{Number: number, Size: int64(len(content)), ETag: fmt.Sprintf("etag-%d", number)})
	}
	slices.SortFunc(parts, func(a, b objectstore.Part) int { return a.Number - b.Number })
	return parts, nil
}

func (f *fakeObjects) CompleteParts(_ context.Context, key, uploadID string, parts []objectstore.Part) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("complete"); err != nil {
		return err
	}
	upload, ok := f.uploads[uploadID]
	if !ok {
		return fmt.Errorf("complete: %w", objectstore.ErrNotFound)
	}
	content := ""
	for _, p := range parts {
		content += upload.parts[p.Number]
	}
	f.put(key, upload.contentType, content)
	delete(f.uploads, uploadID)
	return nil
}

func (f *fakeObjects) put(key, contentType, content string) {
	if f.objects == nil {
		f.objects, f.types = map[string]string{}, map[string]string{}
	}
	f.objects[key], f.types[key] = content, contentType
}

func (f *fakeObjects) AbortParts(_ context.Context, key, uploadID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("abort"); err != nil {
		return err
	}
	if upload, ok := f.uploads[uploadID]; ok && upload.key == key {
		delete(f.uploads, uploadID)
	}
	return nil
}

func (f *fakeObjects) Size(_ context.Context, key string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("size"); err != nil {
		return 0, err
	}
	content, ok := f.objects[key]
	if !ok {
		return 0, fmt.Errorf("size: %w", objectstore.ErrNotFound)
	}
	return int64(len(content)), nil
}

func (f *fakeObjects) ReadStart(_ context.Context, key string, n int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("read"); err != nil {
		return nil, err
	}
	content, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("read: %w", objectstore.ErrNotFound)
	}
	return []byte(content[:min(int(n), len(content))]), nil
}

func (f *fakeObjects) Delete(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := errors.Join(ctx.Err(), f.call("delete")); err != nil {
		return err
	}
	delete(f.objects, key)
	return nil
}

func (f *fakeObjects) Put(_ context.Context, key, contentType string, body io.ReadSeeker) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("put"); err != nil {
		return err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	f.put(key, contentType, string(data))
	return nil
}

func (f *fakeObjects) Uploads(_ context.Context, prefix string, limit int) ([]objectstore.Upload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("list"); err != nil {
		return nil, err
	}
	var uploads []objectstore.Upload
	for id, upload := range f.uploads {
		if strings.HasPrefix(upload.key, prefix) {
			uploads = append(uploads, objectstore.Upload{Key: upload.key, ID: id, Started: upload.started})
		}
	}
	slices.SortFunc(uploads, func(a, b objectstore.Upload) int { return strings.Compare(a.Key, b.Key) })
	return uploads[:min(limit, len(uploads))], nil
}

func (f *fakeObjects) counted(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(f.calls), func(call string) bool { return call != name }))
}

// directFixture is a service with fakes around it and an upload of mergeFile (three chunks) that user 7 has started.
type directFixture struct {
	service *DirectUploadService
	store   *fakeChunkStore
	uploads *fakeUploads
	objects *fakeObjects
	session ChunkSession
}

func newDirectFixture(t *testing.T) *directFixture {
	t.Helper()
	f := &directFixture{store: &fakeChunkStore{}, uploads: &fakeUploads{}, objects: &fakeObjects{}}
	f.service = NewDirectUploadService(f.store, f.uploads, f.objects)
	f.service.now = func() time.Time { return chunkTestNow }
	id, err := f.objects.StartParts(t.Context(), "videos/"+testChunkID(1)+".mp4", "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	f.session = mergeSession(1, 7)
	f.session.Received, f.session.ObjectUpload = nil, id
	f.store.sessions = map[string]ChunkSession{f.session.ID: f.session}
	f.objects.calls = nil
	return f
}

// send stores chunks of mergeFile, as the browser does.
func (f *directFixture) send(indexes ...int) {
	upload := f.objects.uploads[f.session.ObjectUpload]
	for _, index := range indexes {
		start := int(f.session.ChunkSize) * index
		upload.parts[index+1] = string(mergeFile[start : start+int(chunkLength(f.session, index))])
	}
}

func (f *directFixture) key() string { return "videos/" + f.session.ID + ".mp4" }

func (f *directFixture) state() string {
	session, ok := f.store.sessions[f.session.ID]
	if !ok {
		return "gone"
	}
	return session.State
}

func TestDirectUploadStart(t *testing.T) {
	store, objects := &fakeChunkStore{}, &fakeObjects{}
	service := NewDirectUploadService(store, &fakeUploads{}, objects)
	service.now = func() time.Time { return chunkTestNow }
	session, err := service.Start(t.Context(), 7, " 我的 demo.MP4 ", 2*ChunkSize+1, strings.ToUpper(testMD5))
	if err != nil {
		t.Fatal(err)
	}
	want := ChunkSession{ID: session.ID, UserID: 7, Filename: "我的 demo.MP4", Size: 2*ChunkSize + 1, ChunkSize: ChunkSize, Chunks: 3,
		MD5: testMD5, ExpiresAt: chunkTestNow.Add(24 * time.Hour), State: ChunkStateUploading, ObjectUpload: "upload-1"}
	if !isLowerHex32(session.ID) || !reflect.DeepEqual(session, want) || !reflect.DeepEqual(store.sessions[session.ID], want) {
		t.Fatalf("got %+v, stored %+v, want %+v", session, store.sessions[session.ID], want)
	}
	upload := objects.uploads["upload-1"]
	if upload == nil || upload.key != "videos/"+session.ID+".mp4" || upload.contentType != "video/mp4" {
		t.Fatalf("the upload in the storage must be for the session's video, got %+v", upload)
	}
}

func TestDirectUploadStartRefuses(t *testing.T) {
	down := errors.New("connection refused")
	for name, c := range map[string]struct {
		filename             string
		storeErr, storageErr error
		want                 error
		calls                []string
	}{
		// The same checks as for chunks on the disk; the storage is not even asked.
		"not a video":     {filename: "a.txt", want: ErrInvalidFilename},
		"storage is away": {filename: "a.mp4", storageErr: down, want: down, calls: []string{"start"}},
		// What was started in the storage is cancelled again.
		"too many uploads": {filename: "a.mp4", storeErr: ErrTooManyChunkSessions, want: ErrTooManyChunkSessions, calls: []string{"start", "abort"}},
		"redis is away":    {filename: "a.mp4", storeErr: down, want: down, calls: []string{"start", "abort"}},
	} {
		store, objects := &fakeChunkStore{err: c.storeErr}, &fakeObjects{fail: map[string]error{"start": c.storageErr}}
		session, err := NewDirectUploadService(store, &fakeUploads{}, objects).Start(t.Context(), 7, c.filename, 100, testMD5)
		if !errors.Is(err, c.want) || !reflect.DeepEqual(session, ChunkSession{}) || !slices.Equal(objects.calls, c.calls) || len(objects.uploads) != 0 || len(store.sessions) != 0 {
			t.Errorf("%s: %+v, %v, calls %v, %d uploads and %d sessions left", name, session, err, objects.calls, len(objects.uploads), len(store.sessions))
		}
	}
}

func TestDirectUploadStatus(t *testing.T) {
	f := newDirectFixture(t)
	received := func() []int {
		t.Helper()
		session, err := f.service.Status(t.Context(), 7, f.session.ID)
		if err != nil {
			t.Fatal(err)
		}
		return session.Received
	}
	if got := received(); got == nil || len(got) != 0 {
		t.Fatalf("nothing sent yet: %v", got)
	}
	f.send(2, 0)
	if got := received(); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("the storage has the first and the last chunk: %v", got)
	}
	// Neither a part of another length nor a number that the upload does not have counts.
	parts := f.objects.uploads[f.session.ObjectUpload].parts
	parts[2], parts[4], parts[0] = "short", "extra", "extra"
	if got := received(); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("with parts that do not belong there: %v", got)
	}
	// Someone else's session, a missing one and malformed IDs read alike, and the storage is not asked.
	f.objects.calls = nil
	for _, c := range []struct {
		user uint64
		id   string
	}{{8, f.session.ID}, {7, testChunkID(404)}, {7, ""}, {7, "../" + f.session.ID[3:]}} {
		if _, err := f.service.Status(t.Context(), c.user, c.id); !errors.Is(err, ErrChunkSessionNotFound) {
			t.Errorf("user %d, session %q: %v", c.user, c.id, err)
		}
	}
	// Merging starts only when every chunk is there; the parts may be gone by now.
	for _, state := range []string{ChunkStateMerging, ChunkStateCompleted} {
		session := f.session
		session.State = state
		f.store.sessions[session.ID] = session
		if got := received(); !slices.Equal(got, []int{0, 1, 2}) {
			t.Errorf("%s: %v", state, got)
		}
	}
	if len(f.objects.calls) != 0 {
		t.Errorf("the storage was asked: %v", f.objects.calls)
	}
}

func TestDirectUploadThatIsGoneFromTheStorage(t *testing.T) {
	// Put together by a request that crashed before it could say so: every chunk is there.
	f := newDirectFixture(t)
	f.send(0, 1, 2)
	parts, _ := f.objects.Parts(t.Context(), f.key(), f.session.ObjectUpload)
	if err := f.objects.CompleteParts(t.Context(), f.key(), f.session.ObjectUpload, parts); err != nil {
		t.Fatal(err)
	}
	session, err := f.service.Status(t.Context(), 7, f.session.ID)
	if err != nil || !slices.Equal(session.Received, []int{0, 1, 2}) || f.state() != ChunkStateUploading {
		t.Fatalf("%v, %v, %s", session.Received, err, f.state())
	}
	// Neither parts nor a file: the session is of no use any more, and its place is free.
	delete(f.objects.objects, f.key())
	if _, err := f.service.Status(t.Context(), 7, f.session.ID); !errors.Is(err, ErrChunkSessionNotFound) || f.state() != "gone" {
		t.Fatalf("%v, %s", err, f.state())
	}
	// A storage that does not answer says nothing about the upload.
	for _, method := range []string{"parts", "size"} {
		f := newDirectFixture(t)
		delete(f.objects.uploads, f.session.ObjectUpload)
		away := errors.New("connection refused")
		f.objects.fail = map[string]error{method: away}
		if _, err := f.service.Status(t.Context(), 7, f.session.ID); !errors.Is(err, away) || f.state() != ChunkStateUploading {
			t.Errorf("%s fails: %v, %s", method, err, f.state())
		}
	}
}

func TestDirectUploadSignChunk(t *testing.T) {
	f := newDirectFixture(t)
	for index, size := range map[int]int64{0: 32, 1: 32, 2: 6} {
		f.objects.signed = nil
		part, err := f.service.SignChunk(t.Context(), 7, f.session.ID, index, testMD5)
		if err != nil || part.URL != "/bucket/"+f.key() || part.ContentMD5 != "base64 of "+testMD5 {
			t.Fatalf("chunk %d: %+v, %v", index, part, err)
		}
		// The storage counts from 1. The length is signed too, so that nobody can send more.
		if want := []signedPart{{f.key(), f.session.ObjectUpload, index + 1, size, testMD5, 15 * time.Minute}}; !slices.Equal(f.objects.signed, want) {
			t.Fatalf("chunk %d: signed %+v, want %+v", index, f.objects.signed, want)
		}
	}
	f.objects.signed = nil
	merging := mergeSession(2, 7)
	merging.State = ChunkStateMerging
	f.store.sessions[merging.ID] = merging
	for name, c := range map[string]struct {
		user  uint64
		id    string
		index int
		md5   string
		want  error
	}{
		"someone else's":   {8, f.session.ID, 0, testMD5, ErrChunkSessionNotFound},
		"no such session":  {7, testChunkID(404), 0, testMD5, ErrChunkSessionNotFound},
		"already merging":  {7, merging.ID, 0, testMD5, ErrChunkSessionNotUploading},
		"before the first": {7, f.session.ID, -1, testMD5, ErrInvalidChunkIndex},
		"after the last":   {7, f.session.ID, 3, testMD5, ErrInvalidChunkIndex},
		"no MD5":           {7, f.session.ID, 0, "", ErrInvalidMD5},
		"half an MD5":      {7, f.session.ID, 0, testMD5[:16], ErrInvalidMD5},
	} {
		if _, err := f.service.SignChunk(t.Context(), c.user, c.id, c.index, c.md5); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if len(f.objects.signed) != 0 {
		t.Errorf("nothing may be signed, got %+v", f.objects.signed)
	}
}

func TestDirectUploadCancel(t *testing.T) {
	f := newDirectFixture(t)
	f.send(0)
	if err := f.service.Cancel(t.Context(), 8, f.session.ID); !errors.Is(err, ErrChunkSessionNotFound) || len(f.objects.uploads) != 1 {
		t.Fatalf("someone else's upload: %v", err)
	}
	if err := f.service.Cancel(t.Context(), 7, f.session.ID); err != nil || f.state() != "gone" || len(f.objects.uploads) != 0 {
		t.Fatalf("%v, session %s, %d uploads in the storage", err, f.state(), len(f.objects.uploads))
	}
	// With the storage away the place is free all the same; the cleanup cancels the rest later.
	f = newDirectFixture(t)
	f.objects.fail = map[string]error{"abort": errors.New("connection refused")}
	if err := f.service.Cancel(t.Context(), 7, f.session.ID); err != nil || f.state() != "gone" {
		t.Fatalf("%v, session %s", err, f.state())
	}
	// While it is being merged it cannot be cancelled, and its parts must stay.
	f = newDirectFixture(t)
	f.send(0, 1, 2)
	f.store.lock(f.session.ID, "another-request", chunkTestNow.Add(time.Minute))
	if err := f.service.Cancel(t.Context(), 7, f.session.ID); !errors.Is(err, ErrChunkSessionNotUploading) || len(f.objects.uploads) != 1 {
		t.Fatalf("%v, %d uploads in the storage", err, len(f.objects.uploads))
	}
}

func TestDirectUploadComplete(t *testing.T) {
	f := newDirectFixture(t)
	want := MergedVideo{Filename: "合并.mp4", SavedName: f.session.ID + ".mp4", Size: 70}
	f.send(0, 2)
	if _, err := f.service.Complete(t.Context(), 7, f.session.ID); !errors.Is(err, ErrChunksMissing) || len(f.store.begins) != 0 || len(f.uploads.calls()) != 0 {
		t.Fatalf("with a chunk missing: %v, %d locks, recorded %v", err, len(f.store.begins), f.uploads.calls())
	}
	f.send(1)
	if _, err := f.service.Complete(t.Context(), 8, f.session.ID); !errors.Is(err, ErrChunkSessionNotFound) {
		t.Fatalf("someone else's upload: %v", err)
	}
	// First the record, then the file, then the mark: whatever a crash leaves, somebody can find it.
	var order []string
	f.uploads.onAdd = func(context.Context, string) { order = append(order, "record") }
	f.objects.onCall = func(name string) { order = append(order, name) }
	f.store.onFinish = func(ChunkSession) { order = append(order, "finish") }
	got, err := f.service.Complete(t.Context(), 7, f.session.ID)
	if err != nil || got != want {
		t.Fatalf("%+v, %v, want %+v", got, err, want)
	}
	if want := []string{"parts", "record", "complete", "size", "read", "finish"}; !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
	if f.objects.objects[f.key()] != string(mergeFile) || f.objects.types[f.key()] != "video/mp4" {
		t.Errorf("the video must be the chunks in their order")
	}
	if calls := f.uploads.calls(); !slices.Equal(calls, []string{"7 " + f.session.ID + ".mp4"}) || len(f.uploads.removed) != 0 {
		t.Errorf("recorded %v, removed %v", calls, f.uploads.removed)
	}
	if f.state() != ChunkStateCompleted || len(f.store.begins) != 1 || !f.store.begins[0].lockUntil.Equal(chunkTestNow.Add(2*time.Minute)) || f.store.finishes[0].token != f.store.begins[0].token {
		t.Errorf("session %s, locks %+v, finished %+v", f.state(), f.store.begins, f.store.finishes)
	}
	// Once more, for a page that did not get the answer: the same result and nothing done.
	f.objects.calls = nil
	if again, err := f.service.Complete(t.Context(), 7, f.session.ID); err != nil || again != want || len(f.objects.calls) != 0 || len(f.store.begins) != 1 {
		t.Errorf("completing again: %+v, %v, calls %v", again, err, f.objects.calls)
	}
}

// Whatever step fails for a moment, the lock is free again and the next try finishes the work.
func TestDirectUploadCompleteAfterAFailure(t *testing.T) {
	away := errors.New("connection refused")
	for _, step := range []string{"parts", "record", "complete", "size", "read", "finish"} {
		f := newDirectFixture(t)
		f.send(0, 1, 2)
		f.objects.fail = map[string]error{step: away}
		switch step {
		case "record":
			f.uploads.err = away
		case "finish":
			f.store.finishErr = away
		}
		if _, err := f.service.Complete(t.Context(), 7, f.session.ID); !errors.Is(err, away) {
			t.Fatalf("%s fails: %v", step, err)
		}
		if f.state() != ChunkStateUploading || len(f.uploads.removed) != 0 || f.objects.counted("delete") != 0 {
			t.Fatalf("%s fails: session %s, removed %v; nothing may be thrown away", step, f.state(), f.uploads.removed)
		}
		f.objects.fail, f.uploads.err, f.store.finishErr = nil, nil, nil
		got, err := f.service.Complete(t.Context(), 7, f.session.ID)
		if err != nil || got.Size != 70 || f.state() != ChunkStateCompleted || f.objects.objects[f.key()] != string(mergeFile) {
			t.Fatalf("after %s failed once: %+v, %v, session %s", step, got, err, f.state())
		}
	}
}

func TestDirectUploadThatIsNoVideo(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*directFixture)
		want   error
	}{
		"not an MP4": {func(f *directFixture) {
			f.objects.uploads[f.session.ObjectUpload].parts[1] = strings.Repeat("x", 32)
		}, ErrNotMP4},
		"another size": {func(f *directFixture) {
			// The storage put together something else than it had listed.
			f.objects.onCall = func(name string) {
				if name == "complete" {
					f.objects.uploads[f.session.ObjectUpload].parts[2] = "short"
				}
			}
		}, ErrMergedFileMismatch},
	} {
		f := newDirectFixture(t)
		f.send(0, 1, 2)
		c.change(f)
		ctx, cancel := context.WithCancel(t.Context())
		f.uploads.onAdd = func(context.Context, string) { cancel() } // the browser has gone; that must not stop the tidying
		_, err := f.service.Complete(ctx, 7, f.session.ID)
		if !errors.Is(err, c.want) {
			t.Fatalf("%s: %v, want %v", name, err, c.want)
		}
		if _, exists := f.objects.objects[f.key()]; exists || f.state() != "gone" || !slices.Equal(f.uploads.removed, []string{"7 " + f.session.ID + ".mp4"}) {
			t.Errorf("%s: file there %v, session %s, removed records %v; none of it may stay", name, exists, f.state(), f.uploads.removed)
		}
	}
	// If the file cannot be deleted now, its record stays, so that the cleanup finds it.
	f := newDirectFixture(t)
	f.send(0, 1, 2)
	f.objects.uploads[f.session.ObjectUpload].parts[1] = strings.Repeat("x", 32)
	f.objects.fail = map[string]error{"delete": errors.New("connection refused")}
	if _, err := f.service.Complete(t.Context(), 7, f.session.ID); !errors.Is(err, ErrNotMP4) || len(f.uploads.removed) != 0 || f.state() != ChunkStateUploading {
		t.Fatalf("%v, removed records %v, session %s", err, f.uploads.removed, f.state())
	}
}

// The browser may be gone long before the storage has answered.
func TestDirectUploadCompleteOutlivesItsRequest(t *testing.T) {
	f := newDirectFixture(t)
	f.send(0, 1, 2)
	ctx, cancel := context.WithCancel(t.Context())
	f.uploads.onAdd = func(ctx context.Context, _ string) {
		cancel()
		if deadline, ok := ctx.Deadline(); ctx.Err() != nil || !ok || time.Until(deadline) > ChunkMergeTimeout {
			t.Errorf("the merge must go on without its request, but not forever: %v, deadline %v", ctx.Err(), deadline)
		}
	}
	if _, err := f.service.Complete(ctx, 7, f.session.ID); err != nil || f.state() != ChunkStateCompleted {
		t.Fatalf("%v, session %s", err, f.state())
	}
}

// The storage has put the parts together already: another instance did, whose lock had expired meanwhile.
func TestDirectUploadPutTogetherByAnother(t *testing.T) {
	f := newDirectFixture(t)
	f.send(0, 1, 2)
	f.uploads.onAdd = func(ctx context.Context, _ string) {
		parts, err := f.objects.Parts(ctx, f.key(), f.session.ObjectUpload)
		if err := errors.Join(err, f.objects.CompleteParts(ctx, f.key(), f.session.ObjectUpload, parts)); err != nil {
			t.Error(err)
		}
	}
	got, err := f.service.Complete(t.Context(), 7, f.session.ID)
	if err != nil || got.Size != 70 || f.state() != ChunkStateCompleted || f.objects.objects[f.key()] != string(mergeFile) {
		t.Fatalf("%+v, %v, session %s", got, err, f.state())
	}
}

// Two requests for the same upload, possibly on two instances: one of them does the work.
func TestDirectUploadCompleteAtTheSameTime(t *testing.T) {
	store, _ := newTestChunkStore(t)
	uploads, objects := &fakeUploads{}, &fakeObjects{}
	session := mergeSession(1, 7)
	id, _ := objects.StartParts(t.Context(), sessionKey(session.ID), "video/mp4")
	session.ObjectUpload, session.ExpiresAt = id, time.Now().Add(time.Hour)
	if err := store.Create(t.Context(), session, time.Now()); err != nil {
		t.Fatal(err)
	}
	(&directFixture{objects: objects, session: session}).send(0, 1, 2)
	const requests = 8
	results := make([]error, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			_, results[i] = NewDirectUploadService(store, uploads, objects).Complete(t.Context(), 7, session.ID)
		})
	}
	wg.Wait()
	done := 0
	for _, err := range results {
		switch {
		case err == nil:
			done++
		case !errors.Is(err, ErrChunkSessionMerging):
			t.Errorf("the others must be told to wait, got %v", err)
		}
	}
	if done == 0 || objects.counted("complete") != 1 || len(uploads.calls()) != 1 || !bytes.Equal([]byte(objects.objects[sessionKey(session.ID)]), mergeFile) {
		t.Fatalf("%d succeeded, put together %d times, recorded %v", done, objects.counted("complete"), uploads.calls())
	}
	stored, err := store.Get(t.Context(), session.ID)
	if err != nil || stored.State != ChunkStateCompleted || stored.ObjectUpload != id {
		t.Fatalf("%+v, %v", stored, err)
	}
}

func TestDirectUploadRoutes(t *testing.T) {
	f := newDirectFixture(t)
	f.send(0)
	router := newTestChunkRouterWith(NewDirectUploadHandler(f.service), 7)
	path := "/uploads/sessions/" + f.session.ID
	response := serveChunk(router, http.MethodGet, path, "")
	if fields := chunkJSON(t, response); response.Code != 200 || string(fields["direct"]) != "true" || string(fields["received"]) != "[0]" {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	response = serveChunk(router, http.MethodPost, path+"/parts/1", `{"md5":"`+testMD5+`"}`)
	if want := `{"content_md5":"base64 of ` + testMD5 + `","url":"/bucket/` + f.key() + `"}`; response.Code != 200 || response.Body.String() != want {
		t.Fatalf("%d %s, want %s", response.Code, response.Body, want)
	}
	if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("an address with a signature must not be cached: %q", got)
	}
	merging := mergeSession(2, 7)
	merging.State = ChunkStateMerging
	f.store.sessions[merging.ID] = merging
	good := `{"md5":"` + testMD5 + `"}`
	for name, c := range map[string]struct {
		path, body string
		signErr    error
		status     int
		message    string
	}{
		"no such upload":      {"/uploads/sessions/" + testChunkID(9) + "/parts/0", good, nil, 404, ErrChunkSessionNotFound.Error()},
		"merging already":     {"/uploads/sessions/" + merging.ID + "/parts/0", good, nil, 409, ErrChunkSessionNotUploading.Error()},
		"no such chunk":       {path + "/parts/3", good, nil, 400, ErrInvalidChunkIndex.Error()},
		"not a number":        {path + "/parts/x", good, nil, 400, ErrInvalidChunkIndex.Error()},
		"no MD5":              {path + "/parts/0", `{}`, nil, 400, ErrInvalidMD5.Error()},
		"not even JSON":       {path + "/parts/0", `{`, nil, 400, "请求体格式错误"},
		"it cannot be signed": {path + "/parts/0", good, errors.New("private details"), 503, "上传服务暂时不可用，请稍后再试"},
	} {
		f.objects.fail = map[string]error{"sign": c.signErr}
		response := serveChunk(router, http.MethodPost, c.path, c.body)
		if response.Code != c.status || !strings.Contains(response.Body.String(), c.message) || strings.Contains(response.Body.String(), "private") {
			t.Errorf("%s: %d %s, want %d %s", name, response.Code, response.Body, c.status, c.message)
		}
	}
	// A page that was opened before the change still sends its chunks to the API.
	if response := serveChunk(router, http.MethodPut, path+"/chunks/1", "data"); response.Code != 400 || !strings.Contains(response.Body.String(), "刷新页面") {
		t.Errorf("a chunk sent to the API: %d %s", response.Code, response.Body)
	}
	f.send(1, 2)
	if response := serveChunk(router, http.MethodPost, path+"/complete", ""); response.Code != 200 || !strings.Contains(response.Body.String(), `"play_url":"/media/videos/`+f.session.ID+`.mp4"`) {
		t.Errorf("complete: %d %s", response.Code, response.Body)
	}
}
