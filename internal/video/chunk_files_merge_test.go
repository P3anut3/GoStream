package video

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mergeTestFile returns size bytes that sniff as MP4: a minimal ftyp box, then filler. It is not a
// playable video; the browser acceptance plays a real one.
func mergeTestFile(size int) []byte {
	file := make([]byte, size)
	for i := range file {
		file[i] = byte(i % 251)
	}
	copy(file, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'})
	return file
}

// mergeFile is the 70-byte file the merge tests upload in chunks of 32 bytes: 32, 32 and 6.
var mergeFile = mergeTestFile(70)

func mergeChunk(index int) []byte { return mergeFile[index*32 : min(index*32+32, len(mergeFile))] }

// mergeSession is a session for mergeFile with every chunk received.
func mergeSession(n int, userID uint64) ChunkSession {
	return ChunkSession{ID: testChunkID(n), UserID: userID, Filename: "合并.mp4", Size: 70, ChunkSize: 32, Chunks: 3,
		MD5: md5Hex(mergeFile), ExpiresAt: chunkTestNow.Add(ChunkSessionTTL), State: ChunkStateUploading, Received: []int{0, 1, 2}}
}

// writeMergeChunks saves the chunks of mergeFile into dir, as uploading them would.
func writeMergeChunks(t *testing.T, dir string) {
	t.Helper()
	for index := range 3 {
		chunk := mergeChunk(index)
		if err := saveChunk(dir, index, int64(len(chunk)), md5Hex(chunk), bytes.NewReader(chunk)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSniffMP4(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The same check as the plain upload: a file of 5 MiB and one shorter than the 512 bytes read.
	for name, data := range map[string][]byte{"big.part": mergeTestFile(5 << 20), "short.part": mergeTestFile(100)} {
		if err := sniffMP4(write(name, data)); err != nil {
			t.Fatalf("%s must sniff as MP4: %v", name, err)
		}
	}
	for name, data := range map[string][]byte{
		"text.part":  []byte(strings.Repeat("not a video ", 100)),
		"empty.part": nil,
		"html.part":  []byte("<!DOCTYPE html><html><body>video</body></html>"),
	} {
		if err := sniffMP4(write(name, data)); !errors.Is(err, ErrNotMP4) {
			t.Fatalf("%s: got %v, want ErrNotMP4", name, err)
		}
	}
	// A chunk that cannot be read is an error of its own, not a file of the wrong type.
	if err := sniffMP4(filepath.Join(dir, "missing.part")); err == nil || errors.Is(err, ErrNotMP4) {
		t.Fatalf("a missing chunk must be an error of its own, got %v", err)
	}
}

func TestAppendChunk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.part")
	if err := os.WriteFile(path, []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	var merged bytes.Buffer
	merged.WriteString("0123")
	if err := appendChunk(&merged, path, 4); err != nil || merged.String() != "0123abcd" {
		t.Fatalf("the chunk must be appended, got %q (%v)", merged.String(), err)
	}
	// Too short and too long are both the wrong file; the error names the chunk and both lengths.
	for _, tc := range []struct {
		length int64
		want   string
	}{{5, "1.part 有 4 字节，应该是 5 字节"}, {3, "1.part 有 4 字节，应该是 3 字节"}} {
		err := appendChunk(&bytes.Buffer{}, path, tc.length)
		if !errors.Is(err, ErrMergedFileMismatch) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("length %d: got %v, want ErrMergedFileMismatch saying %q", tc.length, err, tc.want)
		}
	}
	// A chunk far too long is read only up to one byte too many.
	big := filepath.Join(dir, "2.part")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	var cut bytes.Buffer
	if err := appendChunk(&cut, big, 10); !errors.Is(err, ErrMergedFileMismatch) || cut.Len() != 11 {
		t.Fatalf("got %v after reading %d bytes, want ErrMergedFileMismatch after 11", err, cut.Len())
	}
	if err := appendChunk(&bytes.Buffer{}, filepath.Join(dir, "missing.part"), 4); err == nil || errors.Is(err, ErrMergedFileMismatch) {
		t.Fatalf("a missing chunk must be an error of its own, got %v", err)
	}
}

func TestMergeChunks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	writeMergeChunks(t, dir)
	session := mergeSession(1, 7)
	merged, err := mergeChunks(context.Background(), dir, session)
	if err != nil {
		t.Fatal(err)
	}
	// The merged file is a temporary file in the session's own directory, never in the public video
	// directory, and holds the chunks in order; the chunks themselves stay as they were.
	if filepath.Dir(merged) != dir || !strings.HasPrefix(filepath.Base(merged), "merge-") || !strings.HasSuffix(merged, ".tmp") {
		t.Fatalf("the merged file must be a merge-*.tmp file in the session's directory, got %s", merged)
	}
	expectFile(t, merged, mergeFile)
	for index := range 3 {
		expectFile(t, filepath.Join(dir, chunkFileName(index)), mergeChunk(index))
	}
}

func TestMergeChunksRefusesTheWrongFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir string, session *ChunkSession)
		want   error
	}{
		{name: "not_an_mp4", want: ErrNotMP4, damage: func(t *testing.T, dir string, _ *ChunkSession) {
			writeFile(t, filepath.Join(dir, "0.part"), bytes.Repeat([]byte("x"), 32))
		}},
		{name: "a_chunk_too_short", want: ErrMergedFileMismatch, damage: func(t *testing.T, dir string, _ *ChunkSession) {
			writeFile(t, filepath.Join(dir, "1.part"), mergeChunk(1)[:31])
		}},
		{name: "the_last_chunk_too_long", want: ErrMergedFileMismatch, damage: func(t *testing.T, dir string, _ *ChunkSession) {
			writeFile(t, filepath.Join(dir, "2.part"), append(slices.Clone(mergeChunk(2)), 'x'))
		}},
		{name: "another_md5", want: ErrMergedFileMismatch, damage: func(_ *testing.T, _ string, session *ChunkSession) {
			session.MD5 = md5Hex([]byte("another file"))
		}},
		// Every length right, one chunk's bytes changed on disk: only the MD5 of the whole file shows it.
		{name: "a_chunk_changed_on_disk", want: ErrMergedFileMismatch, damage: func(t *testing.T, dir string, _ *ChunkSession) {
			writeFile(t, filepath.Join(dir, "1.part"), bytes.Repeat([]byte{7}, 32))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "session")
			writeMergeChunks(t, dir)
			session := mergeSession(1, 7)
			tc.damage(t, dir, &session)
			if _, err := mergeChunks(context.Background(), dir, session); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			// No temporary file is left behind.
			if names := dirNames(t, dir); !slices.Equal(names, []string{"0.part", "1.part", "2.part"}) {
				t.Fatalf("only the chunks may be left, found %v", names)
			}
		})
	}
}

func TestMergeChunksStopsWhenCancelled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	writeMergeChunks(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := mergeChunks(ctx, dir, mergeSession(1, 7))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMergedFileMismatch) {
		t.Fatalf("got %v, want the context's error", err)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"0.part", "1.part", "2.part"}) {
		t.Fatalf("a stopped merge must leave nothing behind, found %v", names)
	}
	// A missing chunk is an error of its own too, which the service treats as temporary.
	if err := os.Remove(filepath.Join(dir, "1.part")); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeChunks(context.Background(), dir, mergeSession(1, 7)); err == nil || errors.Is(err, ErrMergedFileMismatch) || errors.Is(err, ErrNotMP4) {
		t.Fatalf("a missing chunk must be an error of its own, got %v", err)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"0.part", "2.part"}) {
		t.Fatalf("a failed merge must leave nothing behind, found %v", names)
	}
}

// TestMergeChunksOfFullSize merges three real 5 MiB chunks, the size every upload but the last
// chunk of a file uses.
func TestMergeChunksOfFullSize(t *testing.T) {
	file := mergeTestFile(2*ChunkSize + 1000)
	dir := filepath.Join(t.TempDir(), "session")
	session := ChunkSession{ID: testChunkID(1), Size: int64(len(file)), ChunkSize: ChunkSize, Chunks: 3, MD5: md5Hex(file)}
	for index := range 3 {
		chunk := file[index*ChunkSize : min((index+1)*ChunkSize, len(file))]
		if err := saveChunk(dir, index, int64(len(chunk)), md5Hex(chunk), bytes.NewReader(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	merged, err := mergeChunks(context.Background(), dir, session)
	if err != nil {
		t.Fatal(err)
	}
	expectFile(t, merged, file)
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
