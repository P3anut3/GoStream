package observe

import (
	"fmt"
	"io"
	"log/slog"
)

// NewJSONLogger 返回把日志写成 JSON 的 logger（一行一条），带请求 ID 的 ctx 写出的日志多一个 request_id 字段。
// level 来自环境变量 GOSTREAM_LOG_LEVEL：debug、info、warn 或 error（不分大小写），空字符串表示 info。
// 把它设成 slog 的默认 logger 以后，标准库 log.Printf 写的日志也会变成 JSON（级别是 INFO，没有请求 ID）。
func NewJSONLogger(w io.Writer, level string) (*slog.Logger, error) {
	var minimum slog.Level // 零值就是 INFO
	if level != "" {
		if err := minimum.UnmarshalText([]byte(level)); err != nil {
			return nil, fmt.Errorf("GOSTREAM_LOG_LEVEL 只能是 debug、info、warn 或 error，现在是 %q", level)
		}
	}
	return slog.New(NewContextHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: minimum}))), nil
}
