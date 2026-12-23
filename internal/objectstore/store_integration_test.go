package objectstore_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gostream/internal/objectstore"
	"gostream/internal/objectstore/objecttest"
)

func digest(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func random(n int) []byte {
	data := make([]byte, n)
	_, _ = rand.Read(data)
	return data
}

func TestObjectsOnARealStorage(t *testing.T) {
	store := objecttest.Open(t)
	ctx := t.Context()
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("a bucket that is there already: %v", err)
	}
	cover := random(300_000)
	if err := store.Put(ctx, "covers/a.png", "image/png", bytes.NewReader(cover)); err != nil {
		t.Fatal(err)
	}
	if size, err := store.Size(ctx, "covers/a.png"); err != nil || size != int64(len(cover)) {
		t.Fatalf("size %d, %v", size, err)
	}
	if start, err := store.ReadStart(ctx, "covers/a.png", 512); err != nil || !bytes.Equal(start, cover[:512]) {
		t.Fatalf("the first 512 bytes: %d bytes, %v", len(start), err)
	}
	if err := store.Put(ctx, "covers/tiny.png", "image/png", strings.NewReader("tiny")); err != nil {
		t.Fatal(err)
	}
	if start, err := store.ReadStart(ctx, "covers/tiny.png", 512); err != nil || string(start) != "tiny" {
		t.Fatalf("an object shorter than what is asked for: %q, %v", start, err)
	}
	for range 2 { // the second time it is already gone
		if err := store.Delete(ctx, "covers/a.png"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Size(ctx, "covers/a.png"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the size of a deleted object: %v", err)
	}
	if _, err := store.ReadStart(ctx, "covers/a.png", 1); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the start of a deleted object: %v", err)
	}
}

// What the service relies on when the browser sends the parts itself: an address is good for one part with one
// content only, and the storage is the one that knows which parts have arrived.
func TestPartsOnARealStorage(t *testing.T) {
	endpoint := objecttest.Endpoint(t)
	store := objecttest.Open(t)
	ctx := t.Context()
	const key, partSize = "videos/a.mp4", 5 << 20
	file := random(2*partSize + 1000)
	bodies := [][]byte{file[:partSize], file[partSize : 2*partSize], file[2*partSize:]}
	upload, err := store.StartParts(ctx, key, "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	sign := func(number int, body []byte, expires time.Duration) objectstore.SignedPart {
		t.Helper()
		part, err := store.SignPart(ctx, key, upload, number, int64(len(body)), digest(body), expires)
		if err != nil {
			t.Fatal(err)
		}
		return part
	}
	first := sign(1, bodies[0], time.Minute)
	changed := bytes.Clone(bodies[0])
	changed[4321] ^= 1
	short := sign(1, bodies[0], time.Second)
	for name, c := range map[string]struct {
		address string
		md5     string
		body    []byte
		want    int
	}{
		"a changed byte":                 {first.URL, first.ContentMD5, changed, http.StatusBadRequest},
		"a changed byte and its own MD5": {first.URL, sign(1, changed, time.Minute).ContentMD5, changed, http.StatusForbidden},
		"without Content-MD5":            {first.URL, "", bodies[0], http.StatusForbidden},
		"one byte more":                  {first.URL, first.ContentMD5, append(bytes.Clone(bodies[0]), 1), http.StatusForbidden},
		"sent as another part":           {strings.Replace(first.URL, "partNumber=1", "partNumber=2", 1), first.ContentMD5, bodies[0], http.StatusForbidden},
		"to another object":              {strings.Replace(first.URL, "a.mp4", "b.mp4", 1), first.ContentMD5, bodies[0], http.StatusForbidden},
		"without a signature":            {strings.Split(first.URL, "?")[0], first.ContentMD5, bodies[0], http.StatusForbidden},
	} {
		if got := objecttest.PutWith(t, endpoint+c.address, map[string]string{"Content-MD5": c.md5}, c.body); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	time.Sleep(2100 * time.Millisecond)
	if got := objecttest.Put(t, endpoint, short, bodies[0]); got != http.StatusForbidden {
		t.Errorf("an expired address: %d, want 403", got)
	}
	numbers := func() string {
		t.Helper()
		parts, err := store.Parts(ctx, key, upload)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for _, p := range parts {
			list = append(list, fmt.Sprintf("%d:%d", p.Number, p.Size))
		}
		return strings.Join(list, " ")
	}
	if got := numbers(); got != "" {
		t.Fatalf("no refused part may count, got %q", got)
	}
	// In any order, and one of them twice.
	for _, number := range []int{3, 1, 1, 2} {
		if got := objecttest.Put(t, endpoint, sign(number, bodies[number-1], time.Minute), bodies[number-1]); got != http.StatusOK {
			t.Fatalf("part %d: %d", number, got)
		}
	}
	if got, want := numbers(), "1:5242880 2:5242880 3:1000"; got != want {
		t.Fatalf("parts %q, want %q", got, want)
	}
	if _, err := store.Size(ctx, key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the object must not exist before its parts are put together: %v", err)
	}
	parts, err := store.Parts(ctx, key, upload)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteParts(ctx, key, upload, parts); err != nil {
		t.Fatal(err)
	}
	if size, err := store.Size(ctx, key); err != nil || size != int64(len(file)) {
		t.Fatalf("the object has %d bytes, %v", size, err)
	}
	if start, err := store.ReadStart(ctx, key, partSize+10); err != nil || !bytes.Equal(start, file[:partSize+10]) {
		t.Fatalf("the parts must follow each other in the object: %v", err)
	}
	if _, err := store.Parts(ctx, key, upload); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the parts of a finished upload: %v", err)
	}
	if got := objecttest.Put(t, endpoint, first, bodies[0]); got == http.StatusOK {
		t.Error("an address must not work after its upload has finished")
	}
	// Finishing it again either succeeds or says that the upload is gone; the object stays as it is.
	if err := store.CompleteParts(ctx, key, upload, parts); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("finishing again: %v", err)
	}
}

func TestUnfinishedUploadsOnARealStorage(t *testing.T) {
	store := objecttest.Open(t)
	ctx := t.Context()
	if uploads, err := store.Uploads(ctx, "videos/", 10); err != nil || len(uploads) != 0 {
		t.Fatalf("an empty bucket: %v, %v", uploads, err)
	}
	ids := map[string]string{}
	for _, key := range []string{"videos/a.mp4", "videos/b.mp4", "videos/c.mp4", "covers/d.png"} {
		id, err := store.StartParts(ctx, key, "video/mp4")
		if err != nil {
			t.Fatal(err)
		}
		ids[key] = id
	}
	keys := func(limit int) []string {
		t.Helper()
		uploads, err := store.Uploads(ctx, "videos/", limit)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for _, u := range uploads {
			if u.ID != ids[u.Key] || time.Since(u.Started) > time.Minute || time.Until(u.Started) > time.Minute {
				t.Errorf("upload %+v, want ID %s and to have started just now", u, ids[u.Key])
			}
			list = append(list, u.Key)
		}
		slices.Sort(list)
		return list
	}
	if got := keys(10); !slices.Equal(got, []string{"videos/a.mp4", "videos/b.mp4", "videos/c.mp4"}) {
		t.Fatalf("unfinished uploads %v", got)
	}
	if got := keys(2); len(got) != 2 {
		t.Fatalf("at most 2, got %v", got)
	}
	for range 2 { // the second time it is already gone
		if err := store.AbortParts(ctx, "videos/b.mp4", ids["videos/b.mp4"]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Parts(ctx, "videos/b.mp4", ids["videos/b.mp4"]); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("the parts of an aborted upload: %v", err)
	}
	if got := keys(10); !slices.Equal(got, []string{"videos/a.mp4", "videos/c.mp4"}) {
		t.Fatalf("after one was aborted: %v", got)
	}
}

func TestStorageThatDoesNotAnswer(t *testing.T) {
	store, err := objectstore.New(objectstore.Config{Endpoint: "http://127.0.0.1:1", Region: "us-east-1", Bucket: "b", AccessKey: "k", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := store.StartParts(ctx, "videos/a.mp4", "video/mp4"); err == nil || errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(began); took > 8*time.Second {
		t.Fatalf("a storage that is away must be reported soon, took %v", took)
	}
}
