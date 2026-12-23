package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gostream/internal/objectstore"
	"gostream/internal/objectstore/objecttest"
)

// fakeStore keeps the objects in a map.
type fakeStore struct {
	bucket  bool
	objects map[string]string // key to "content type|content"
	puts    int
	err     map[string]error // by key, for Size and Put
}

func (f *fakeStore) EnsureBucket(context.Context) error { f.bucket = true; return f.err["bucket"] }

func (f *fakeStore) Size(_ context.Context, key string) (int64, error) {
	if err := f.err[key]; err != nil {
		return 0, err
	}
	object, ok := f.objects[key]
	if !ok {
		return 0, objectstore.ErrNotFound
	}
	_, content, _ := strings.Cut(object, "|")
	return int64(len(content)), nil
}

func (f *fakeStore) Put(_ context.Context, key, contentType string, body io.ReadSeeker) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	f.puts++
	f.objects[key] = contentType + "|" + string(data)
	return nil
}

func name(c, extension string) string { return strings.Repeat(c, 32) + extension }

// media makes a video directory with three uploads and two files that are none, and a cover directory with one.
func media(t *testing.T) []source {
	t.Helper()
	root := t.TempDir()
	videos, covers := filepath.Join(root, "videos"), filepath.Join(root, "covers")
	for path, content := range map[string]string{
		filepath.Join(videos, name("a", ".mp4")): "first video",
		filepath.Join(videos, name("b", ".mp4")): "second video",
		filepath.Join(videos, name("c", ".mp4")): "third video",
		filepath.Join(videos, "notes.txt"):       "not an upload",
		filepath.Join(videos, name("d", ".png")): "a picture among the videos",
		filepath.Join(covers, name("e", ".jpg")): "a cover",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(videos, name("f", ".mp4")), 0o755); err != nil { // a directory is no upload either
		t.Fatal(err)
	}
	return []source{{"video", "视频", videos}, {"cover", "封面", covers}}
}

func command(t *testing.T, sources []source, store objects, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, &out, &errOut, func() ([]source, objects, error) { return sources, store, nil })
	return code, out.String(), errOut.String()
}

func TestCopy(t *testing.T) {
	sources := media(t)
	// The second video is there already; the third was cut short in an earlier run.
	store := &fakeStore{objects: map[string]string{"videos/" + name("b", ".mp4"): "video/mp4|second video", "videos/" + name("c", ".mp4"): "video/mp4|third"}}
	code, out, errOut := command(t, sources, store)
	if code != 0 || errOut != "" || !strings.Contains(out, "只看不改") || !strings.Contains(out, "视频：要复制 2 个，已经有 1 个，名字不认识 3 个，没查到 0 个") ||
		!strings.Contains(out, "封面：要复制 1 个，已经有 0 个") {
		t.Fatalf("preview: %d\n%s%s", code, out, errOut)
	}
	if store.puts != 0 || store.bucket {
		t.Fatal("a preview must not change anything")
	}
	code, out, errOut = command(t, sources, store, "--execute")
	if code != 0 || errOut != "" || !strings.Contains(out, "视频：复制了 2 个，已经有 1 个，名字不认识 3 个，失败 0 个") || !strings.Contains(out, "封面：复制了 1 个") {
		t.Fatalf("copy: %d\n%s%s", code, out, errOut)
	}
	for key, want := range map[string]string{
		"videos/" + name("a", ".mp4"): "video/mp4|first video",
		"videos/" + name("c", ".mp4"): "video/mp4|third video",
		"covers/" + name("e", ".jpg"): "image/jpeg|a cover",
	} {
		if store.objects[key] != want {
			t.Errorf("%s is %q, want %q", key, store.objects[key], want)
		}
	}
	if len(store.objects) != 4 || !store.bucket {
		t.Errorf("only uploads may be copied, into a bucket that exists: %v", store.objects)
	}
	// Once more: nothing is left to do, and the files are still on the disk.
	if _, out, _ = command(t, sources, store, "--execute"); store.puts != 3 || !strings.Contains(out, "视频：复制了 0 个，已经有 3 个") {
		t.Errorf("a second run must copy nothing: %d puts\n%s", store.puts, out)
	}
	if _, err := os.Stat(filepath.Join(sources[0].dir, name("a", ".mp4"))); err != nil {
		t.Errorf("the files on the disk must stay: %v", err)
	}
}

func TestCopyGoesOnAfterAFailure(t *testing.T) {
	sources := media(t)
	store := &fakeStore{objects: map[string]string{}, err: map[string]error{"videos/" + name("a", ".mp4"): errors.New("the storage is busy")}}
	code, out, errOut := command(t, sources, store, "--execute")
	if code != 1 || !strings.Contains(out, "视频：复制了 2 个，已经有 0 个，名字不认识 3 个，失败 1 个") || !strings.Contains(out, "封面：复制了 1 个") ||
		!strings.Contains(errOut, name("a", ".mp4")+": the storage is busy") {
		t.Fatalf("%d\n%s%s", code, out, errOut)
	}
}

func TestCopyStopsWhereItCannotGoOn(t *testing.T) {
	opened := false
	fail := func() ([]source, objects, error) { opened = true; return nil, nil, errors.New("no settings") }
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"extra"}, &out, &errOut, fail); code != 2 || opened {
		t.Errorf("an argument it does not know: %d, opened %v", code, opened)
	}
	if code := run(context.Background(), []string{"--what"}, &out, &errOut, fail); code != 2 || opened {
		t.Errorf("a flag it does not know: %d, opened %v", code, opened)
	}
	if code := run(context.Background(), []string{"-h"}, &out, &errOut, fail); code != 0 || opened {
		t.Errorf("help: %d, opened %v", code, opened)
	}
	if code := run(context.Background(), nil, &out, &errOut, fail); code != 1 || !strings.Contains(errOut.String(), "no settings") {
		t.Errorf("no settings: %d %s", code, errOut.String())
	}
	store := &fakeStore{objects: map[string]string{}, err: map[string]error{"bucket": errors.New("no bucket")}}
	if code, _, errText := command(t, media(t), store, "--execute"); code != 1 || store.puts != 0 || !strings.Contains(errText, "no bucket") {
		t.Errorf("no bucket: %d, %d puts, %s", code, store.puts, errText)
	}
	// Nobody has uploaded anything yet: the directories do not exist.
	none := []source{{"video", "视频", filepath.Join(t.TempDir(), "videos")}}
	if code, text, errText := command(t, none, &fakeStore{}); code != 0 || !strings.Contains(text, "视频：要复制 0 个") {
		t.Errorf("no directory: %d %s%s", code, text, errText)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	store = &fakeStore{objects: map[string]string{}}
	if code := run(stopped, []string{"--execute"}, &out, &errOut, func() ([]source, objects, error) { return media(t), store, nil }); code != 1 || store.puts != 0 {
		t.Errorf("Ctrl+C: %d, %d puts", code, store.puts)
	}
}

func TestCopyToARealStorage(t *testing.T) {
	store := objecttest.Open(t)
	sources := media(t)
	for i, want := range []string{"视频：复制了 3 个，已经有 0 个", "视频：复制了 0 个，已经有 3 个"} {
		code, out, errOut := command(t, sources, store, "--execute")
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("run %d: %d\n%s%s", i+1, code, out, errOut)
		}
	}
	if start, err := store.ReadStart(t.Context(), "covers/"+name("e", ".jpg"), 100); err != nil || string(start) != "a cover" {
		t.Fatalf("the copied cover: %q, %v", start, err)
	}
}
