package outbox

// 事件类型。第 2 步发到 RabbitMQ 时，它也是消息的 routing key。
const (
	TypeLikeCreated    = "like.created"
	TypeLikeChanged    = "like.changed"
	TypeCommentCreated = "comment.created"
	TypeVideoPublished = "video.published"
	TypeFollowCreated  = "follow.created"
	// TypeHeartbeat 不是业务事件，也不进发件箱：它由投递员自己发，见 Heartbeat。
	TypeHeartbeat = "relay.heartbeat"
)

// LikeCreated: ActorID 给 AuthorID 的视频点赞了
// 事件只记录 ID：用户名、标题这些会变化的内容，展示通知时再查
type LikeCreated struct {
	ActorID  uint64 `json:"actor_id"`
	AuthorID uint64 `json:"author_id"` //视频作者，也就是接收通知的人
	VideoID  uint64 `json:"video_id"`
}

// LikeChanged: VideoID 的点赞变了，但没有人要通知：取消点赞，或者给自己的视频点赞。
// 只有计数用它。计数是把赞重新数一遍，所以不用说多了还是少了，知道是哪个视频就够。
type LikeChanged struct {
	VideoID uint64 `json:"video_id"`
}

// CommentCreated: ActorID 评论了 AuthorID 的视频。
type CommentCreated struct {
	ActorID   uint64 `json:"actor_id"`
	AuthorID  uint64 `json:"author_id"`
	VideoID   uint64 `json:"video_id"`
	CommentID uint64 `json:"comment_id"`
}

// VideoPublished: AuthorID 发布了 VideoID。worker 把它推进粉丝的关注流收件箱。
type VideoPublished struct {
	VideoID  uint64 `json:"video_id"`
	AuthorID uint64 `json:"author_id"`
}

// FollowCreated: FollowerID 关注了 FolloweeID。FollowerID 的收件箱里没有对方以前的视频，要删掉重建。
type FollowCreated struct {
	FollowerID uint64 `json:"follower_id"`
	FolloweeID uint64 `json:"followee_id"`
}

// Heartbeat 是投递员的心跳：Until 以前提交的事件都已经发出去了，而且排在它的前面。
// 消费者按顺序处理，处理到它的时候，就知道自己跟到了哪个时刻。
type Heartbeat struct {
	Until int64 `json:"until"` // 毫秒
}
