package feed

import "errors"

var (
	ErrInvalidLimit  = errors.New("limit 不能为负数")
	ErrInvalidCursor = errors.New("无效的视频流游标")
	ErrVideoNotFound = errors.New("视频不存在")
	// ErrInvalidEvent 表示事件本身有问题，重试也没用。
	ErrInvalidEvent = errors.New("无效的事件")
)
