package video

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gostream/internal/outbox"
)

var ErrLikeVideoNotFound = errors.New("视频不存在")

type SQLLikeRepository struct{ DB *gorm.DB }

// likeRow 是 video_likes 里的一行：Liked 和 Version 记的是最后一次操作。
type likeRow struct {
	UserID  uint64
	VideoID uint64
	Liked   bool
	Version uint64
}

// saveLikesAttempts 是碰到别的事务抢先一步时，一共试几次。只写一个赞时，重来一次就看得到对方写的那一行了；
// 写一批时，每次重来都可能又撞上新的一行。试满了还不行就返回错误，worker 会把这一批拆小了再试。
const saveLikesAttempts = 5

// SaveLikes 把一批点赞、取消点赞写进 video_likes，同时给真的有变化的写发件箱事件：
// 要么都写进去，要么都不写。worker 从队列里攒一批来写，RabbitMQ 用不了时 API 自己写一个，用的都是它。
//
// 每一行记着最后一次操作的 Version，比它旧的、和它一样的都跳过。所以操作的先后乱了、
// 同一个操作写了两遍，结果都不变，也不会多出事件。视频已经删除的操作没有意义，也跳过。
func (r *SQLLikeRepository) SaveLikes(ctx context.Context, ops []LikeOp) error {
	ops = latestLikeOps(ops)
	if len(ops) == 0 {
		return nil
	}
	for attempt := 1; ; attempt++ {
		err := r.saveLikes(ctx, ops)
		if attempt == saveLikesAttempts || !lostRace(err) {
			return err
		}
	}
}

// saveLikes 在一个事务里写完 ops；ops 已经去过重、排好序。
// 函数里每一条 SQL 都要用 tx；用 r.DB 会走另一个连接，不在这个事务里。
// 事务用“读已提交”：默认的“可重复读”查不到行时会加间隙锁，别人给别的视频点赞也要跟着等。
func (r *SQLLikeRepository) saveLikes(ctx context.Context, ops []LikeOp) error {
	// 回调返回 nil 就提交，返回 error 就回滚，这个 error 会原样返回给调用方。
	return r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 1、查出这些视频的作者，并加共享锁：这个事务结束之前，视频删不掉。
		// 先锁视频、再锁点赞记录，和删除视频的顺序一样，两边不会互相等成死锁。
		authors, err := lockLikedVideos(tx, ops)
		if err != nil {
			return err
		}
		// 2、查出已经有的点赞记录，并锁住：别的事务也要改同一行时，后来的等前一个写完再看。
		current, err := lockLikes(tx, ops)
		if err != nil {
			return err
		}
		// 3、和现在的记录比一比：哪些要新增，哪些要改，哪些真的有变化、要写事件。
		var added, updated []likeRow
		var events []outbox.Draft
		for _, op := range ops {
			author, exists := authors[op.VideoID]
			row, stored := current[op.key()] // 没有记录时 row 全是零值：没点过赞，Version 是 0
			if !exists || op.Version <= row.Version {
				continue // 视频已经删除；或者更新的操作（也可能就是这一次）已经写过了
			}
			next := likeRow{UserID: op.UserID, VideoID: op.VideoID, Liked: op.Liked, Version: op.Version}
			if stored {
				updated = append(updated, next)
			} else {
				added = append(added, next) // 取消点赞也要新增一行，记住时间：晚到的旧点赞才不会把它点上
			}
			if op.Liked != row.Liked {
				events = append(events, likeEvent(op, author))
			}
		}
		// 4、写点赞记录。还没有的行没法在第 2 步锁住，所以新增时可能撞上别人刚插入的同一行。用普通 INSERT，
		// 撞上了会报错，整个回滚重来；悄悄跳过的话，这边以为是自己写的，会多写一个事件，作者收到两条通知。
		if len(added) > 0 {
			if err := tx.Table("video_likes").Create(&added).Error; err != nil {
				return saveLikesError(err)
			}
		}
		// 要改的行都已经锁住，一定还在，所以这一条只会走 UPDATE：一条语句改完一批，不用一行一条。
		if len(updated) > 0 {
			if err := tx.Table("video_likes").Clauses(clause.OnConflict{
				DoUpdates: clause.AssignmentColumns([]string{"liked", "version"}),
			}).Create(&updated).Error; err != nil {
				return saveLikesError(err)
			}
		}
		// 5、写事件：通知作者、重新数点赞数都从它开始。
		return outbox.AddBatch(tx, events)
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// lockLikedVideos 查出 ops 里的视频各是谁的，并给这些视频加共享锁；已经删除的视频不在结果里。
func lockLikedVideos(tx *gorm.DB, ops []LikeOp) (map[uint64]uint64, error) {
	ids := make([]uint64, len(ops))
	for i, op := range ops {
		ids[i] = op.VideoID
	}
	slices.Sort(ids)
	var videos []struct{ ID, AuthorID uint64 }
	if err := tx.Raw(`SELECT id, author_id FROM videos WHERE id IN ? ORDER BY id FOR SHARE`, slices.Compact(ids)).Scan(&videos).Error; err != nil {
		return nil, fmt.Errorf("查询视频作者失败: %w", err)
	}
	authors := make(map[uint64]uint64, len(videos))
	for _, v := range videos {
		authors[v.ID] = v.AuthorID
	}
	return authors, nil
}

// lockLikes 查出 ops 对应的点赞记录，并锁住；从来没操作过的没有记录，不在结果里。
func lockLikes(tx *gorm.DB, ops []LikeOp) (map[likeKey]likeRow, error) {
	keys := make([][]any, len(ops))
	for i, op := range ops {
		keys[i] = []any{op.UserID, op.VideoID}
	}
	var rows []likeRow
	if err := tx.Raw(`SELECT user_id, video_id, liked, version FROM video_likes
		WHERE (user_id, video_id) IN ? ORDER BY user_id, video_id FOR UPDATE`, keys).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("查询点赞记录失败: %w", err)
	}
	current := make(map[likeKey]likeRow, len(rows))
	for _, row := range rows {
		current[likeKey{row.UserID, row.VideoID}] = row
	}
	return current, nil
}

// likeEvent 是一次有变化的操作要写的事件。给别人的视频点赞，要通知作者，也要重新数点赞数；
// 取消点赞、给自己的视频点赞，没有人要通知，只重新数。
func likeEvent(op LikeOp, authorID uint64) outbox.Draft {
	if op.Liked && authorID != op.UserID {
		return outbox.Draft{Type: outbox.TypeLikeCreated, Payload: outbox.LikeCreated{ActorID: op.UserID, AuthorID: authorID, VideoID: op.VideoID}}
	}
	return outbox.Draft{Type: outbox.TypeLikeChanged, Payload: outbox.LikeChanged{VideoID: op.VideoID}}
}

// 写点赞记录时要分辨的 MySQL 错误号。
const (
	mysqlDuplicateKey = 1062 // 主键重复
	mysqlDeadlock     = 1213 // 死锁，MySQL 选中这个事务回滚
	mysqlNoParentRow  = 1452 // 外键指向的行不存在
)

// saveLikesError 给写点赞记录的错误加上说明。视频已经锁住、肯定还在，所以外键报错只能是用户不存在，重试也没用。
func saveLikesError(err error) error {
	if isMySQLError(err, mysqlNoParentRow) {
		return fmt.Errorf("%w: 用户不存在: %w", ErrInvalidLikeOp, err)
	}
	return fmt.Errorf("写入点赞记录失败: %w", err)
}

// lostRace 说明事务失败是不是因为别的事务抢先了一步：它刚好插入了同一行，或者两边死锁、MySQL 让这一边回滚。
// 这时什么都没写进去，重来一遍就行。
func lostRace(err error) bool { return isMySQLError(err, mysqlDuplicateKey, mysqlDeadlock) }

func isMySQLError(err error, numbers ...uint16) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && slices.Contains(numbers, mysqlErr.Number)
}

// GetLikeStatus 查点赞数和 userID 点过没有：“点过没有”按主键查 video_likes，点赞数读 video_stats 里 worker 数好的，
// 不在这里现数。点赞先进队列、再由 worker 写库，所以刚点完就来查，两样都可能还是旧的：
// “点过没有”平时晚 0.1 秒左右，点赞数还要再晚一两秒。
func (r *SQLLikeRepository) GetLikeStatus(ctx context.Context, userID, videoID uint64) (LikeStatus, error) {
	var status LikeStatus
	err := r.DB.WithContext(ctx).Raw(`SELECT COALESCE(s.like_count, 0),
 EXISTS(SELECT 1 FROM video_likes WHERE user_id = ? AND video_id = v.id AND liked = 1)
 FROM videos AS v LEFT JOIN video_stats AS s ON s.video_id = v.id WHERE v.id = ?`, userID, videoID).Row().Scan(&status.LikeCount, &status.Liked)
	if errors.Is(err, sql.ErrNoRows) {
		return LikeStatus{}, ErrLikeVideoNotFound
	}
	if err != nil {
		return LikeStatus{}, fmt.Errorf("查询点赞状态失败: %w", err)
	}
	return status, nil
}
