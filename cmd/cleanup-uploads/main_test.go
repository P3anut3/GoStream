package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gostream/internal/video"
)

type commandRepository struct {
	deleting func(context.Context, int) ([]video.Upload, error)
	expired  func(context.Context, time.Time, int) ([]video.Upload, error)
}

func (r commandRepository) ListDeleting(ctx context.Context, limit int) ([]video.Upload, error) {
	return r.deleting(ctx, limit)
}
func (r commandRepository) ListExpiredPending(ctx context.Context, before time.Time, limit int) ([]video.Upload, error) {
	return r.expired(ctx, before, limit)
}

type commandRunner func(context.Context, time.Time, int) (video.CleanupReport, error)

func (f commandRunner) RunOnce(ctx context.Context, before time.Time, limit int) (video.CleanupReport, error) {
	return f(ctx, before, limit)
}

func TestPreviewNeverExecutesCleanup(t *testing.T) {
	for _, args := range [][]string{nil, {"--limit=20", "--timeout=2s"}, {"--execute=false"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			wantLimit := 100
			if len(args) > 0 && args[0] == "--limit=20" {
				wantLimit = 20
			}
			calls, closed := 0, false
			var cutoff time.Time
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun: chunkDirs,
					repository: commandRepository{
						deleting: func(ctx context.Context, limit int) ([]video.Upload, error) {
							calls++
							if limit != wantLimit {
								t.Error("incorrect retry limit")
							}
							if _, ok := ctx.Deadline(); !ok {
								t.Error("command needs timeout")
							}
							return []video.Upload{{ID: 1, Status: "deleting", FileType: "video", SavedName: "fixture.mp4"}}, nil
						},
						expired: func(_ context.Context, before time.Time, limit int) ([]video.Upload, error) {
							calls++
							cutoff = before
							if limit != wantLimit {
								t.Error("incorrect candidate limit")
							}
							return []video.Upload{}, nil
						},
					},
					runner: commandRunner(func(context.Context, time.Time, int) (video.CleanupReport, error) {
						t.Fatal("preview must not call RunOnce")
						return video.CleanupReport{}, nil
					}),
					close: func() { closed = true },
				}, nil
			}
			var out, errOut bytes.Buffer
			if code := run(context.Background(), args, &out, &errOut, factory); code != 0 {
				t.Fatalf("code=%d err=%s", code, &errOut)
			}
			if calls != 2 || !closed || time.Since(cutoff) < 24*time.Hour || time.Since(cutoff) > 24*time.Hour+time.Minute {
				t.Fatal("incorrect preview queries, retention cutoff or resource cleanup")
			}
			if !strings.Contains(out.String(), "预览模式") || !strings.Contains(out.String(), "ID=1") || !strings.Contains(out.String(), "过期上传候选：0 条") {
				t.Fatal("preview must describe mode and results")
			}
		})
	}
}

func TestExecuteReportsSuccessAndPartialFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "partial_failure"
		}
		t.Run(name, func(t *testing.T) {
			calls, closed := 0, false
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun: chunkDirs,
					runner: commandRunner(func(ctx context.Context, before time.Time, limit int) (video.CleanupReport, error) {
						calls++
						if limit != 7 || time.Since(before) < 24*time.Hour {
							t.Error("incorrect execute parameters")
						}
						if _, ok := ctx.Deadline(); !ok {
							t.Error("missing timeout")
						}
						report := video.CleanupReport{Succeeded: 2, Skipped: 1}
						if fail {
							report.Failed = 1
							return report, errors.New("cleanup failed")
						}
						return report, nil
					}), close: func() { closed = true },
				}, nil
			}
			var out, errOut bytes.Buffer
			code := run(context.Background(), []string{"--execute", "--limit=7"}, &out, &errOut, factory)
			wantCode := 0
			if fail {
				wantCode = 1
			}
			if code != wantCode || calls != 1 || !closed {
				t.Fatal("incorrect execution branch or resource cleanup")
			}
			if !strings.Contains(out.String(), "成功=2 跳过=1") || !strings.Contains(out.String(), "执行模式") {
				t.Fatal("must display partial result even when cleanup returns error")
			}
			if fail && !strings.Contains(errOut.String(), "cleanup failed") {
				t.Fatal("failure must reach stderr")
			}
		})
	}
}

func TestInvalidArgumentsNeverOpenDatabase(t *testing.T) {
	for _, args := range [][]string{{"--limit=0"}, {"--limit=1001"}, {"--timeout=0s"}, {"--timeout=-1s"}, {"--unknown"}, {"extra"}, {"--execute=bad"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(context.Background(), args, &out, &errOut, func() (cleanupRuntime, error) {
				t.Fatal("invalid arguments must not open database")
				return cleanupRuntime{}, nil
			})
			if code != 2 {
				t.Fatalf("expected usage exit code 2, got %d", code)
			}
		})
	}
}

func TestHelpAndCanceledContextNeverOpenDatabase(t *testing.T) {
	factory := func() (cleanupRuntime, error) { t.Fatal("must not initialize runtime"); return cleanupRuntime{}, nil }
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"--help"}, &out, &errOut, factory); code != 0 {
		t.Fatal("help must succeed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if code := run(ctx, nil, &out, &errOut, factory); code != 1 {
		t.Fatal("canceled command must fail without database access")
	}
}

func TestPreviewQueryErrorsAndTimeout(t *testing.T) {
	for _, phase := range []string{"retry", "pending", "timeout"} {
		t.Run(phase, func(t *testing.T) {
			closed := false
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun: chunkDirs,
					repository: commandRepository{
						deleting: func(ctx context.Context, _ int) ([]video.Upload, error) {
							if phase == "retry" {
								return nil, errors.New("retry query failed")
							}
							if phase == "timeout" {
								<-ctx.Done()
								return nil, ctx.Err()
							}
							return nil, nil
						},
						expired: func(context.Context, time.Time, int) ([]video.Upload, error) {
							if phase != "pending" {
								t.Error("should not query candidates after retry query failure")
							}
							return nil, errors.New("candidate query failed")
						},
					}, close: func() { closed = true },
				}, nil
			}
			var out, errOut bytes.Buffer
			if code := run(context.Background(), []string{"--timeout=10ms"}, &out, &errOut, factory); code != 1 || !closed || errOut.Len() == 0 {
				t.Fatal("query failure must close runtime and return failure")
			}
		})
	}
}

func TestConfigurationFailure(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), nil, &out, &errOut, func() (cleanupRuntime, error) { return cleanupRuntime{}, errors.New("configuration unavailable") }); code != 1 || !strings.Contains(errOut.String(), "configuration unavailable") {
		t.Fatal("configuration errors must fail the command")
	}
}

// commandChunks is a fake chunk cleaner.
type commandChunks struct {
	find func(context.Context, time.Time, int) ([]video.ChunkLeftover, error)
	run  func(context.Context, time.Time, int) (video.CleanupReport, error)
}

func (c commandChunks) FindLeftovers(ctx context.Context, now time.Time, limit int) ([]video.ChunkLeftover, error) {
	return c.find(ctx, now, limit)
}
func (c commandChunks) RunOnce(ctx context.Context, now time.Time, limit int) (video.CleanupReport, error) {
	return c.run(ctx, now, limit)
}

// emptyRepository finds no upload records to retry or clean.
func emptyRepository() commandRepository {
	return commandRepository{
		deleting: func(context.Context, int) ([]video.Upload, error) { return nil, nil },
		expired:  func(context.Context, time.Time, int) ([]video.Upload, error) { return nil, nil },
	}
}

func TestPreviewListsChunkLeftovers(t *testing.T) {
	modified := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	for _, fail := range []bool{false, true} {
		name := "listed"
		if fail {
			name = "sessions_unreadable"
		}
		t.Run(name, func(t *testing.T) {
			var seen time.Time
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun:  chunkDirs,
					repository: emptyRepository(),
					runner: commandRunner(func(context.Context, time.Time, int) (video.CleanupReport, error) {
						t.Fatal("preview must not clean uploads")
						return video.CleanupReport{}, nil
					}),
					chunks: commandChunks{
						find: func(ctx context.Context, now time.Time, limit int) ([]video.ChunkLeftover, error) {
							seen = now
							if limit != 20 {
								t.Error("incorrect chunk directory limit")
							}
							if _, ok := ctx.Deadline(); !ok {
								t.Error("command needs timeout")
							}
							if fail {
								return []video.ChunkLeftover{{ID: strings.Repeat("a", 32), Reason: video.ChunkLeftoverGone, ModTime: modified}}, errors.New("redis is down")
							}
							return []video.ChunkLeftover{
								{ID: strings.Repeat("a", 32), Reason: video.ChunkLeftoverGone, ModTime: modified},
								{ID: strings.Repeat("b", 32), Reason: video.ChunkLeftoverCompleted, ModTime: modified},
							}, nil
						},
						run: func(context.Context, time.Time, int) (video.CleanupReport, error) {
							t.Fatal("preview must not remove chunk directories")
							return video.CleanupReport{}, nil
						},
					},
					close: func() {},
				}, nil
			}
			var out, errOut bytes.Buffer
			code := run(context.Background(), []string{"--limit=20"}, &out, &errOut, factory)
			if age := time.Since(seen); age < 0 || age > time.Minute {
				t.Fatal("the grace period must be judged from the current time")
			}
			want := []string{"残留分片目录（10 分钟内有改动的不算）：2 个", "会话=" + strings.Repeat("a", 32) + " 原因=过期或已取消 最后改动=2026-12-03T08:00:00Z", "会话=" + strings.Repeat("b", 32) + " 原因=已经合并好"}
			if fail {
				want = []string{"残留分片目录（10 分钟内有改动的不算）：1 个", "会话=" + strings.Repeat("a", 32)}
				if code != 1 || !strings.Contains(errOut.String(), "查找残留分片目录失败: redis is down") {
					t.Fatalf("an unreadable session must fail the preview, code=%d err=%s", code, &errOut)
				}
			} else if code != 0 {
				t.Fatalf("code=%d err=%s", code, &errOut)
			}
			for _, text := range append(want, "过期上传候选：0 条") {
				if !strings.Contains(out.String(), text) {
					t.Fatalf("preview must show %q:\n%s", text, &out)
				}
			}
		})
	}
}

func TestWithoutRedisChunkDirectoriesAreLeftAlone(t *testing.T) {
	for _, args := range [][]string{nil, {"--execute"}} {
		t.Run(strings.Join(append([]string{"preview"}, args...), " "), func(t *testing.T) {
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun:  chunkDirs,
					repository: emptyRepository(),
					runner:     commandRunner(func(context.Context, time.Time, int) (video.CleanupReport, error) { return video.CleanupReport{}, nil }),
					close:      func() {},
				}, nil
			}
			var out, errOut bytes.Buffer
			if code := run(context.Background(), args, &out, &errOut, factory); code != 0 {
				t.Fatalf("code=%d err=%s", code, &errOut)
			}
			if !strings.Contains(out.String(), "未配置 Redis：不知道哪些分片上传还在进行，跳过残留的分片目录。") || strings.Contains(out.String(), "分片目录：") {
				t.Fatalf("without Redis the command must say it skipped the chunk directories:\n%s", &out)
			}
		})
	}
}

func TestExecuteRemovesChunkDirectoriesAfterUploads(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		uploadsFail, chunksFail bool
		wantCode                int
	}{
		{name: "success", wantCode: 0},
		{name: "uploads_fail", uploadsFail: true, wantCode: 1},
		{name: "chunks_fail", chunksFail: true, wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var cutoff, chunkNow time.Time
			factory := func() (cleanupRuntime, error) {
				return cleanupRuntime{
					chunkNoun: chunkDirs,
					runner: commandRunner(func(_ context.Context, before time.Time, _ int) (video.CleanupReport, error) {
						calls, cutoff = append(calls, "uploads"), before
						if tc.uploadsFail {
							return video.CleanupReport{Failed: 1}, errors.New("upload cleanup failed")
						}
						return video.CleanupReport{Succeeded: 1}, nil
					}),
					chunks: commandChunks{
						find: func(context.Context, time.Time, int) ([]video.ChunkLeftover, error) {
							t.Fatal("execute removes through RunOnce")
							return nil, nil
						},
						run: func(ctx context.Context, now time.Time, limit int) (video.CleanupReport, error) {
							calls, chunkNow = append(calls, "chunks"), now
							if limit != 7 {
								t.Error("incorrect chunk directory limit")
							}
							if _, ok := ctx.Deadline(); !ok {
								t.Error("missing timeout")
							}
							report := video.CleanupReport{Succeeded: 2, Failed: 1}
							if tc.chunksFail {
								return report, errors.New("chunk cleanup failed")
							}
							return report, nil
						},
					},
					close: func() {},
				}, nil
			}
			var out, errOut bytes.Buffer
			code := run(context.Background(), []string{"--execute", "--limit=7"}, &out, &errOut, factory)
			if code != tc.wantCode || strings.Join(calls, ",") != "uploads,chunks" {
				t.Fatalf("code=%d calls=%v; the chunk directories must be cleaned after the uploads, whatever happened to them", code, calls)
			}
			if !cutoff.Add(24 * time.Hour).Equal(chunkNow) {
				t.Fatal("both cleanups must use the same reading of the clock")
			}
			if !strings.Contains(out.String(), "分片目录：删除=2 失败=1") || !strings.Contains(out.String(), "最后删除残留的分片目录") {
				t.Fatalf("execute must report the chunk directories:\n%s", &out)
			}
			if tc.uploadsFail != strings.Contains(errOut.String(), "upload cleanup failed") || tc.chunksFail != strings.Contains(errOut.String(), "chunk cleanup failed") {
				t.Fatalf("each failure, and only a failure, must reach stderr: %s", &errOut)
			}
		})
	}
}
