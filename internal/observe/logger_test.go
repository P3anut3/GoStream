package observe

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestNewJSONLogger(t *testing.T) {
	for _, tc := range []struct {
		level             string
		debug, info, warn bool
	}{
		{"", false, true, true},
		{"debug", true, true, true},
		{"INFO", false, true, true},
		{"warn", false, false, true},
		{"Error", false, false, false},
	} {
		var buf bytes.Buffer
		logger, err := NewJSONLogger(&buf, tc.level)
		if err != nil {
			t.Fatalf("level %q: %v", tc.level, err)
		}
		ctx := context.Background()
		if logger.Enabled(ctx, slog.LevelDebug) != tc.debug || logger.Enabled(ctx, slog.LevelInfo) != tc.info || logger.Enabled(ctx, slog.LevelWarn) != tc.warn {
			t.Fatalf("level %q enables the wrong levels", tc.level)
		}
	}
	if _, err := NewJSONLogger(&bytes.Buffer{}, "verbose"); err == nil || !strings.Contains(err.Error(), "GOSTREAM_LOG_LEVEL") {
		t.Fatalf("an unknown level must be refused, naming the variable: %v", err)
	}
	// JSON lines, with the request ID from the context.
	var buf bytes.Buffer
	logger, err := NewJSONLogger(&buf, "")
	if err != nil {
		t.Fatal(err)
	}
	logger.ErrorContext(WithRequestID(context.Background(), "req-9"), "保存视频失败", "error", "boom")
	lines := logLines(t, &buf)
	if len(lines) != 1 || lines[0]["request_id"] != "req-9" || lines[0]["msg"] != "保存视频失败" || lines[0]["error"] != "boom" || lines[0]["level"] != "ERROR" {
		t.Fatalf("unexpected log line: %v", lines)
	}
}
