package observe

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
)

func TestContextHandlerAddsTheRequestID(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := WithRequestID(context.Background(), "req-1")
	logger.InfoContext(ctx, "with context", "k", "v")
	logger.Info("without context")
	logger.With("component", "test").WarnContext(ctx, "with attrs")
	logger.WithGroup("g").ErrorContext(ctx, "with group", "k", "v")
	lines := logLines(t, buf)
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d", len(lines))
	}
	if lines[0]["request_id"] != "req-1" || lines[0]["k"] != "v" || lines[0]["msg"] != "with context" {
		t.Fatalf("a log with the request's context must carry its ID: %v", lines[0])
	}
	if _, ok := lines[1]["request_id"]; ok {
		t.Fatalf("a log without a request ID in its context must not have the field: %v", lines[1])
	}
	// logger.With and logger.WithGroup make new handlers; they must keep adding the ID.
	if lines[2]["request_id"] != "req-1" || lines[2]["component"] != "test" {
		t.Fatalf("logger.With must keep the request ID: %v", lines[2])
	}
	group, _ := lines[3]["g"].(map[string]any)
	if group["request_id"] != "req-1" || group["k"] != "v" {
		t.Fatalf("logger.WithGroup must keep the request ID: %v", lines[3])
	}
}

func TestContextHandlerKeepsTheLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewContextHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	ctx := WithRequestID(context.Background(), "req-1")
	if logger.Handler().Enabled(ctx, slog.LevelInfo) || !logger.Handler().Enabled(ctx, slog.LevelWarn) {
		t.Fatal("the wrapper must ask the inner handler which levels it writes")
	}
	logger.InfoContext(ctx, "dropped")
	logger.WarnContext(ctx, "kept")
	if lines := logLines(t, &buf); len(lines) != 1 || lines[0]["msg"] != "kept" {
		t.Fatalf("only WARN and above may be written, got %v", lines)
	}
}
