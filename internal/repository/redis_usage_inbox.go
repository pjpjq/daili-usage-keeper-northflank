package repository

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"cpa-usage-keeper/internal/models"
	"gorm.io/gorm"
)

const (
	RedisUsageInboxStatusPending       = "pending"
	RedisUsageInboxStatusProcessed     = "processed"
	RedisUsageInboxStatusDecodeFailed  = "decode_failed"
	RedisUsageInboxStatusProcessFailed = "process_failed"
	RedisUsageInboxStatusDiscarded     = "discarded"

	redisUsageInboxMaxErrorLength     = 1024
	redisUsageInboxMaxProcessAttempts = 5
)

type RedisInboxInsert struct {
	QueueKey   string
	RawMessage string
	PoppedAt   time.Time
}

type RedisInboxProcessedUpdate struct {
	ID       uint
	EventKey string
}

type RedisUsageInboxCleanupResult struct {
	ProcessedDeleted int64
	FailedDeleted    int64
}

func InsertRedisUsageInboxMessages(db *gorm.DB, inputs []RedisInboxInsert) ([]models.RedisUsageInbox, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	rows := make([]models.RedisUsageInbox, 0, len(inputs))
	for _, input := range inputs {
		hash := sha256.Sum256([]byte(input.RawMessage))
		rows = append(rows, models.RedisUsageInbox{
			QueueKey:     strings.TrimSpace(input.QueueKey),
			MessageHash:  fmt.Sprintf("%x", hash),
			RawMessage:   input.RawMessage,
			Status:       RedisUsageInboxStatusPending,
			AttemptCount: 0,
			PoppedAt:     input.PoppedAt.UTC(),
		})
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Create(&rows).Error
	}); err != nil {
		return nil, err
	}
	return rows, nil
}

func MarkRedisUsageInboxProcessed(db *gorm.DB, id uint, eventKey string, processedAt time.Time) error {
	return db.Model(&models.RedisUsageInbox{}).Where("id = ?", id).Updates(map[string]any{
		"status":          RedisUsageInboxStatusProcessed,
		"usage_event_key": eventKey,
		"processed_at":    processedAt.UTC(),
		"last_error":      "",
	}).Error
}

// MarkRedisUsageInboxBatchProcessed 批量标记沉淀消息，Postgres 用单条 UPDATE ... FROM (VALUES ...) 避免每行一次往返。
func MarkRedisUsageInboxBatchProcessed(db *gorm.DB, updates []RedisInboxProcessedUpdate, processedAt time.Time) error {
	if db == nil {
		return fmt.Errorf("database is nil")
	}
	if len(updates) == 0 {
		return nil
	}

	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		const batchSize = 500
		for start := 0; start < len(updates); start += batchSize {
			end := min(start+batchSize, len(updates))
			batch := updates[start:end]
			var builder strings.Builder
			builder.WriteString("UPDATE redis_usage_inboxes AS i SET status = ?, processed_at = ?, last_error = '', usage_event_key = u.event_key FROM (VALUES ")
			args := make([]any, 0, 2+len(batch)*2)
			args = append(args, RedisUsageInboxStatusProcessed, processedAt.UTC())
			for index, update := range batch {
				if index > 0 {
					builder.WriteString(", ")
				}
				builder.WriteString("(?::bigint, ?::text)")
				args = append(args, update.ID, update.EventKey)
			}
			builder.WriteString(") AS u(id, event_key) WHERE i.id = u.id")
			if err := db.Exec(builder.String(), args...).Error; err != nil {
				return fmt.Errorf("batch mark redis usage inbox processed: %w", err)
			}
		}
		return nil
	}

	return db.Transaction(func(tx *gorm.DB) error {
		for _, update := range updates {
			if err := MarkRedisUsageInboxProcessed(tx, update.ID, update.EventKey, processedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

func MarkRedisUsageInboxDecodeFailed(db *gorm.DB, id uint, decodeErr error) error {
	return markRedisUsageInboxFailed(db, id, RedisUsageInboxStatusDecodeFailed, decodeErr)
}

func MarkRedisUsageInboxProcessFailed(db *gorm.DB, id uint, processErr error) error {
	return db.Model(&models.RedisUsageInbox{}).Where("id = ?", id).Updates(map[string]any{
		"status": gorm.Expr(
			"CASE WHEN attempt_count + ? >= ? THEN ? ELSE ? END",
			1,
			redisUsageInboxMaxProcessAttempts,
			RedisUsageInboxStatusDiscarded,
			RedisUsageInboxStatusProcessFailed,
		),
		"attempt_count": gorm.Expr("attempt_count + ?", 1),
		"last_error":    boundedRedisUsageInboxError(processErr),
	}).Error
}

// ListProcessableRedisUsageInbox 返回待处理和可重试的数据，不返回已解码失败或已丢弃的数据。
func ListProcessableRedisUsageInbox(db *gorm.DB, limit int) ([]models.RedisUsageInbox, error) {
	query := db.Where("status = ? OR status = ?", RedisUsageInboxStatusPending, RedisUsageInboxStatusProcessFailed).Order("id asc")
	if limit > 0 {
		query = query.Limit(limit)
	}
	var rows []models.RedisUsageInbox
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func ListPendingRedisUsageInbox(db *gorm.DB, limit int) ([]models.RedisUsageInbox, error) {
	query := db.Where("status = ?", RedisUsageInboxStatusPending).Order("id asc")
	if limit > 0 {
		query = query.Limit(limit)
	}
	var rows []models.RedisUsageInbox
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// CleanupRedisUsageInbox 清理已完成和失败的 Redis inbox 原始消息，pending 数据永远不在这里删除。
// processed 保留到下一个本地日开始后才清理；decode_failed/process_failed/discarded 保留 7 天便于排查。
func CleanupRedisUsageInbox(db *gorm.DB, now time.Time) (RedisUsageInboxCleanupResult, error) {
	localNow := now.In(time.Local)
	localDayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.Local)
	processedCutoff := localDayStart.UTC()
	failedCutoff := now.UTC().AddDate(0, 0, -7)
	result := RedisUsageInboxCleanupResult{}

	processedDelete := db.Where("status = ? AND processed_at IS NOT NULL AND processed_at < ?", RedisUsageInboxStatusProcessed, processedCutoff).Delete(&models.RedisUsageInbox{})
	if processedDelete.Error != nil {
		return result, processedDelete.Error
	}
	result.ProcessedDeleted = processedDelete.RowsAffected

	failedDelete := db.Where("status IN ? AND updated_at < ?", []string{RedisUsageInboxStatusDecodeFailed, RedisUsageInboxStatusProcessFailed, RedisUsageInboxStatusDiscarded}, failedCutoff).Delete(&models.RedisUsageInbox{})
	if failedDelete.Error != nil {
		return result, failedDelete.Error
	}
	result.FailedDeleted = failedDelete.RowsAffected

	return result, nil
}

func markRedisUsageInboxFailed(db *gorm.DB, id uint, status string, err error) error {
	return db.Model(&models.RedisUsageInbox{}).Where("id = ?", id).Updates(map[string]any{
		"status":        status,
		"attempt_count": gorm.Expr("attempt_count + ?", 1),
		"last_error":    boundedRedisUsageInboxError(err),
	}).Error
}

func boundedRedisUsageInboxError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) <= redisUsageInboxMaxErrorLength {
		return message
	}
	message = message[:redisUsageInboxMaxErrorLength]
	for !utf8.ValidString(message) {
		message = message[:len(message)-1]
	}
	return message
}
