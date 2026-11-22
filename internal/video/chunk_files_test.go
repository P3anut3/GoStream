package video

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// dirNames lists the names in dir, sorted; a missing directory has none.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func expectFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s holds %q (%v), want %q", path, got, err, want)
	}
}

func TestSaveChunk(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	data := bytes.Repeat([]byte("片"), 1000)
	if err := saveChunk(dir, 3, int64(len(data)), md5Hex(data), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	expectFile(t, filepath.Join(dir, "3.part"), data)
	if names := dirNames(t, dir); !slices.Equal(names, []string{"3.part"}) {
		t.Fatalf("only the chunk may be left, found %v", names)
	}
	// Uploading the chunk again replaces it with what came last.
	again := bytes.Repeat([]byte("b"), len(data))
	if err := saveChunk(dir, 3, int64(len(again)), md5Hex(again), bytes.NewReader(again)); err != nil {
		t.Fatal(err)
	}
	expectFile(t, filepath.Join(dir, "3.part"), again)
	if names := dirNames(t, dir); !slices.Equal(names, []string{"3.part"}) {
		t.Fatalf("only the chunk may be left, found %v", names)
	}
}

func TestSaveChunkRejectsBadChunks(t *testing.T) {
	data := []byte("0123456789")
	for _, tc := range []struct {
		name   string
		body   []byte
		digest string
		want   error
	}{
		{name: "too_short", body: data[:9], digest: md5Hex(data), want: ErrInvalidChunkSize},
		{name: "too_long", body: append(slices.Clone(data), 'x'), digest: md5Hex(data), want: ErrInvalidChunkSize},
		{name: "empty", body: nil, digest: md5Hex(data), want: ErrInvalidChunkSize},
		{name: "wrong_md5", body: data, digest: md5Hex([]byte("9876543210")), want: ErrChunkMD5Mismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "session")
			// A good copy from an earlier upload survives a bad one.
			if err := saveChunk(dir, 0, 10, md5Hex(data), bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			err := saveChunk(dir, 0, 10, tc.digest, bytes.NewReader(tc.body))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == ErrInvalidChunkSize && !strings.Contains(err.Error(), "第 0 片应该正好是 10 字节") {
				t.Fatalf("the error must say how long the chunk has to be, got %q", err)
			}
			expectFile(t, filepath.Join(dir, "0.part"), data)
			if names := dirNames(t, dir); !slices.Equal(names, []string{"0.part"}) {
				t.Fatalf("a refused chunk must leave nothing behind, found %v", names)
			}
		})
	}
}

// countingReader counts the bytes read from it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestSaveChunkReadsAtMostOneByteTooMany(t *testing.T) {
	// A body far longer than the chunk is cut off right after one byte too many, not read to its end.
	body := &countingReader{r: bytes.NewReader(bytes.Repeat([]byte("x"), 1<<20))}
	err := saveChunk(filepath.Join(t.TempDir(), "session"), 0, 10, md5Hex([]byte("xxxxxxxxxx")), body)
	if !errors.Is(err, ErrInvalidChunkSize) {
		t.Fatalf("got %v, want ErrInvalidChunkSize", err)
	}
	if body.n != 11 {
		t.Fatalf("%d bytes were read, want 11", body.n)
	}
}

func TestSaveChunkWritesATemporaryFileFirst(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	old := []byte("old chunk!")
	if err := saveChunk(dir, 2, 10, md5Hex(old), bytes.NewReader(old)); err != nil {
		t.Fatal(err)
	}
	// waitForTemporary returns once half of a new upload sits in a temporary file next to 2.part.
	waitForTemporary := func() {
		t.Helper()
		temporary := regexp.MustCompile(`^2\.[0-9]+\.tmp$`)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			for _, name := range dirNames(t, dir) {
				if info, err := os.Stat(filepath.Join(dir, name)); temporary.MatchString(name) && err == nil && info.Size() == 5 {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("no temporary file with the first half, found %v", dirNames(t, dir))
			}
		}
	}
	upload := func(body io.Reader) <-chan error {
		done := make(chan error, 1)
		go func() { done <- saveChunk(dir, 2, 10, md5Hex([]byte("new chunk!")), body) }()
		return done
	}
	// While the new chunk is being written, 2.part is still the complete old one.
	reader, writer := io.Pipe()
	done := upload(reader)
	writer.Write([]byte("new c"))
	waitForTemporary()
	expectFile(t, filepath.Join(dir, "2.part"), old)
	writer.Write([]byte("hunk!"))
	writer.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	expectFile(t, filepath.Join(dir, "2.part"), []byte("new chunk!"))
	// An upload broken off halfway (the client went away) leaves the chunk as it was, and no
	// temporary file.
	reader, writer = io.Pipe()
	done = upload(reader)
	writer.Write([]byte("half "))
	waitForTemporary()
	writer.CloseWithError(errors.New("connection reset"))
	if err := <-done; err == nil || errors.Is(err, ErrInvalidChunkSize) {
		t.Fatalf("a broken upload must fail with its read error, got %v", err)
	}
	expectFile(t, filepath.Join(dir, "2.part"), []byte("new chunk!"))
	if names := dirNames(t, dir); !slices.Equal(names, []string{"2.part"}) {
		t.Fatalf("a broken upload must leave nothing behind, found %v", names)
	}
}

func TestSaveChunkFailsWhenTheDirectoryCannotBeMade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data := []byte("0123")
	err := saveChunk(filepath.Join(file, "session"), 0, 4, md5Hex(data), bytes.NewReader(data))
	if err == nil || errors.Is(err, ErrInvalidChunkSize) || errors.Is(err, ErrChunkMD5Mismatch) {
		t.Fatalf("a directory that cannot be made must be an error of its own, got %v", err)
	}
}

// TestSaveChunkConcurrently uploads one chunk from many goroutines at once, as a client retrying
// a slow request does: each writes its own temporary file, and the chunk ends up complete. Linux
// renames over a file atomically; Windows refuses a rename onto a file that another rename is
// replacing at that moment ("Access is denied"), so there one of the requests would fail and be
// retried. The API runs on Linux in its container.
func TestSaveChunkConcurrently(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses concurrent renames onto one file; the API runs on Linux")
	}
	dir := filepath.Join(t.TempDir(), "session")
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := saveChunk(dir, 0, int64(len(data)), md5Hex(data), bytes.NewReader(data)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	expectFile(t, filepath.Join(dir, "0.part"), data)
	if names := dirNames(t, dir); !slices.Equal(names, []string{"0.part"}) {
		t.Fatalf("only the chunk may be left, found %v", names)
	}
}

func TestChunkFileName(t *testing.T) {
	if chunkFileName(0) != "0.part" || chunkFileName(204) != "204.part" {
		t.Fatalf("chunk files are named by their index, got %q and %q", chunkFileName(0), chunkFileName(204))
	}
}
