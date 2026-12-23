package video

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Upload struct {
	ID        uint64    `json:"id"`
	UserID    uint64    `json:"user_id"`
	SavedName string    `json:"saved_name"`
	FileType  string    `json:"file_type"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at" gorm:"->"`
}
type SQLUploadRepository struct{ DB *gorm.DB }

func (r *SQLUploadRepository) ListExpiredPending(ctx context.Context, before time.Time, limit int) ([]Upload, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("查询数量必须为 1～1000")
	}
	uploads := make([]Upload, 0)
	// Retain the correlated reference checks as SQL while GORM manages scanning.
	err := r.DB.WithContext(ctx).Raw(`SELECT u.id,u.user_id,u.saved_name,u.file_type,u.status,u.created_at
 FROM uploads AS u WHERE u.status='pending' AND u.created_at < ? AND (
 (u.file_type='video' AND NOT EXISTS(SELECT 1 FROM videos v WHERE v.play_url=CONCAT('/media/videos/',u.saved_name)))
 OR (u.file_type='cover' AND NOT EXISTS(SELECT 1 FROM videos v WHERE v.cover_url=CONCAT('/media/covers/',u.saved_name))))
 ORDER BY u.created_at ASC,u.id ASC LIMIT ?`, before, limit).Scan(&uploads).Error
	if err != nil {
		return nil, fmt.Errorf("查询过期上传记录失败: %w", err)
	}
	return uploads, nil
}
func (r *SQLUploadRepository) ClaimExpired(ctx context.Context, uploadID uint64, before time.Time) (Upload, bool, error) {
	tx := r.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return Upload{}, false, fmt.Errorf("开启清理事务失败: %w", tx.Error)
	}
	defer tx.Rollback()
	var upload Upload
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", uploadID).Take(&upload).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Upload{}, false, nil
	}
	if err != nil {
		return Upload{}, false, fmt.Errorf("锁定上传记录失败: %w", err)
	}
	if upload.Status != "pending" || !upload.CreatedAt.Before(before) {
		return Upload{}, false, nil
	}
	var query, url string
	switch upload.FileType {
	case "video":
		query = `SELECT EXISTS(SELECT 1 FROM videos WHERE play_url=?)`
		url = "/media/videos/" + upload.SavedName
	case "cover":
		query = `SELECT EXISTS(SELECT 1 FROM videos WHERE cover_url=?)`
		url = "/media/covers/" + upload.SavedName
	default:
		return Upload{}, false, nil
	}
	var referenced bool
	if err := tx.Raw(query, url).Row().Scan(&referenced); err != nil {
		return Upload{}, false, fmt.Errorf("检查上传文件引用失败: %w", err)
	}
	if referenced {
		return Upload{}, false, nil
	}
	if err := tx.Model(&Upload{}).Where("id = ?", upload.ID).Update("status", "deleting").Error; err != nil {
		return Upload{}, false, fmt.Errorf("标记上传文件清理状态失败: %w", err)
	}
	if err := tx.Commit().Error; err != nil {
		return Upload{}, false, fmt.Errorf("提交清理事务失败: %w", err)
	}
	upload.Status = "deleting"
	return upload, true, nil
}
func (r *SQLUploadRepository) DeleteClaimed(ctx context.Context, uploadID uint64) error {
	err := r.DB.WithContext(ctx).Where("id = ? AND status = ?", uploadID, "deleting").Delete(&Upload{}).Error
	if err != nil {
		return fmt.Errorf("删除上传记录失败: %w", err)
	}
	return nil
}
func (r *SQLUploadRepository) GetDeleting(ctx context.Context, uploadID uint64) (Upload, bool, error) {
	var upload Upload
	err := r.DB.WithContext(ctx).Where("id = ? AND status = ?", uploadID, "deleting").Take(&upload).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Upload{}, false, nil
	}
	if err != nil {
		return Upload{}, false, fmt.Errorf("查询待重试上传记录失败: %w", err)
	}
	return upload, true, nil
}
func (r *SQLUploadRepository) ListDeleting(ctx context.Context, limit int) ([]Upload, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("查询数量必须为 1～1000")
	}
	uploads := make([]Upload, 0)
	err := r.DB.WithContext(ctx).Where("status = ?", "deleting").Order("id ASC").Limit(limit).Find(&uploads).Error
	if err != nil {
		return nil, fmt.Errorf("查询待重试记录失败: %w", err)
	}
	return uploads, nil
}

// RemoveMergedVideo 删掉 AddMergedVideo 刚记下的记录：文件没有通过检查，已经删掉了。已经发布的不删。
func (r *SQLUploadRepository) RemoveMergedVideo(ctx context.Context, userID uint64, savedName string) error {
	err := r.DB.WithContext(ctx).Where("saved_name = ? AND user_id = ? AND file_type = ? AND status = ?", savedName, userID, "video", "pending").Delete(&Upload{}).Error
	if err != nil {
		return fmt.Errorf("删除上传记录失败: %w", err)
	}
	return nil
}

// AddMergedVideo 给 userID 记一条 pending 的视频上传记录，和普通上传写的一样，之后照常发布、照常清理。
// 这条记录已经有了 (唯一键冲突 1062) 也算成功：合并做第二遍时，上一遍已经写过它。文件名由会话 ID 决定，
// 会话只属于创建它的用户，所以撞上的只会是同一个用户的同一个文件；就算不是，发布时也会查记录属于谁
func (r *SQLUploadRepository) AddMergedVideo(ctx context.Context, userID uint64, savedName string) error {
	record := Upload{UserID: userID, SavedName: savedName, FileType: "video"}
	err := r.DB.WithContext(ctx).Select("UserID", "SavedName", "FileType").Create(&record).Error
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("保存上传记录失败: %w", err)
	}
	return nil
}
