package video

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"gostream/internal/outbox"
)

// LikeOp 是一次点赞或者取消点赞：把 UserID 对 VideoID 的状态设成 Liked。
// Version 是操作的时间（微秒）。同一个人对同一个视频的几次操作，不管按什么顺序写、每次写几遍，
// 最后算数的都是 Version 最大的那一次。
type LikeOp struct {
	UserID  uint64 `json:"user_id"`
	VideoID uint64 `json:"video_id"`
	Liked   bool   `json:"liked"`
	Version uint64 `json:"version"`
}

// ErrInvalidLikeOp 表示这个点赞操作写不进去，重试多少次都没用：消息的内容不对，或者用户不存在。
var ErrInvalidLikeOp = errors.New("点赞操作无效")

// likeOpType 是点赞操作在队列里的消息类型。
const likeOpType = "like.op"

// Message 把操作变成要发进队列的消息；LikeOpFromMessage 是反过来。消息的格式只写在这个文件里。
// 消息 ID 用 Version：它是数字，同一个 API 进程发出的不会重复。
func (op LikeOp) Message() (outbox.Event, error) {
	body, err := json.Marshal(op)
	if err != nil {
		return outbox.Event{}, fmt.Errorf("点赞操作无法编码: %w", err)
	}
	return outbox.Event{ID: op.Version, Type: likeOpType, Payload: body, CreatedAt: time.UnixMicro(int64(op.Version))}, nil
}

// LikeOpFromMessage 把队列里的消息还原成操作；内容解析不了，或者缺了 ID、时间，返回 ErrInvalidLikeOp。
func LikeOpFromMessage(message outbox.Event) (LikeOp, error) {
	var op LikeOp
	if err := json.Unmarshal(message.Payload, &op); err != nil {
		return LikeOp{}, fmt.Errorf("%w: 消息 %d 的内容无法解析: %v", ErrInvalidLikeOp, message.ID, err)
	}
	if op.UserID == 0 || op.VideoID == 0 || op.Version == 0 {
		return LikeOp{}, fmt.Errorf("%w: 消息 %d 缺少 user_id、video_id 或 version", ErrInvalidLikeOp, message.ID)
	}
	return op, nil
}

// likeKey 说明是谁对哪个视频。
type likeKey struct{ UserID, VideoID uint64 }

func (op LikeOp) key() likeKey { return likeKey{op.UserID, op.VideoID} }

// latestLikeOps 同一个人对同一个视频只留最新的一次操作，并按（用户，视频）排好序。
// 排好序，几个事务就都按同样的顺序锁行，不会互相等成死锁。不改动传进来的切片。
func latestLikeOps(ops []LikeOp) []LikeOp {
	ops = slices.Clone(ops)
	slices.SortFunc(ops, func(a, b LikeOp) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.VideoID, b.VideoID), cmp.Compare(b.Version, a.Version))
	})
	return slices.CompactFunc(ops, func(a, b LikeOp) bool { return a.key() == b.key() })
}
