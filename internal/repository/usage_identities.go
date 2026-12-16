package repository

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sort"
	"strings"
	"time"

	"cpa-usage-keeper/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// Overlap slightly behind the last watermark to catch concurrent PG commits with lower IDs without double-counting.
	usageIdentityIncrementalLookback uint = 256
	usageIdentityIncrementalBatch         = 2000
)

func ReplaceUsageIdentitiesForAuthType(ctx context.Context, db *gorm.DB, identities []models.UsageIdentity, authType models.UsageIdentityAuthType, now time.Time) error {
	if db == nil {
		return fmt.Errorf("database is nil")
	}

	normalized, incomingIdentities := normalizeUsageIdentities(identities, authType)

	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := upsertUsageIdentities(tx, normalized); err != nil {
			return err
		}

		query := tx.Model(&models.UsageIdentity{}).
			Where("auth_type = ?", authType).
			Where("is_deleted = ?", false)
		if len(incomingIdentities) > 0 {
			query = query.Where("identity NOT IN ?", incomingIdentities)
		}
		if err := query.Updates(map[string]any{
			"is_deleted": true,
			"deleted_at": now,
		}).Error; err != nil {
			return fmt.Errorf("mark stale usage identities deleted: %w", err)
		}

		return nil
	})
}

func ReplaceUsageIdentitiesForProviderTypes(ctx context.Context, db *gorm.DB, identities []models.UsageIdentity, providerTypes []string, now time.Time) error {
	if db == nil {
		return fmt.Errorf("database is nil")
	}

	normalized, incomingIdentities := normalizeUsageIdentities(identities, models.UsageIdentityAuthTypeAIProvider)
	types := normalizeProviderTypes(providerTypes)

	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := upsertUsageIdentities(tx, normalized); err != nil {
			return err
		}
		if len(types) == 0 {
			return nil
		}

		query := tx.Model(&models.UsageIdentity{}).
			Where("auth_type = ?", models.UsageIdentityAuthTypeAIProvider).
			Where("type IN ?", types).
			Where("is_deleted = ?", false)
		if len(incomingIdentities) > 0 {
			query = query.Where("identity NOT IN ?", incomingIdentities)
		}
		if err := query.Updates(map[string]any{
			"is_deleted": true,
			"deleted_at": now,
		}).Error; err != nil {
			return fmt.Errorf("mark stale provider usage identities deleted: %w", err)
		}

		return nil
	})
}

func ListUsageIdentities(ctx context.Context, db *gorm.DB) ([]models.UsageIdentity, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}

	var identities []models.UsageIdentity
	if err := db.WithContext(ctx).Order("auth_type asc, name asc, id asc").Find(&identities).Error; err != nil {
		return nil, fmt.Errorf("list usage identities: %w", err)
	}
	return identities, nil
}

func AggregateUsageIdentityStats(ctx context.Context, db *gorm.DB, now time.Time) error {
	_, _, err := AggregateUsageIdentityStatsIncremental(ctx, db, now, 0, nil)
	return err
}

func AggregateUsageIdentityStatsIncremental(
	ctx context.Context,
	db *gorm.DB,
	now time.Time,
	sinceEventID uint,
	knownIdentityIDs map[uint]struct{},
) (uint, map[uint]struct{}, error) {
	if db == nil {
		return sinceEventID, knownIdentityIDs, fmt.Errorf("database is nil")
	}

	var identities []models.UsageIdentity
	if err := db.WithContext(ctx).Find(&identities).Error; err != nil {
		return sinceEventID, knownIdentityIDs, fmt.Errorf("list usage identities for aggregation: %w", err)
	}

	nextKnown := make(map[uint]struct{}, len(identities))
	for _, identity := range identities {
		nextKnown[identity.ID] = struct{}{}
	}

	var maxEventID uint
	if err := db.WithContext(ctx).Model(&models.UsageEvent{}).Select("COALESCE(MAX(id), 0)").Scan(&maxEventID).Error; err != nil {
		return sinceEventID, knownIdentityIDs, fmt.Errorf("load max usage event id: %w", err)
	}
	if maxEventID == 0 || len(identities) == 0 {
		return maxEventID, nextKnown, nil
	}

	if sinceEventID == 0 || maxEventID < sinceEventID || knownIdentityIDs == nil {
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, identity := range identities {
				if identity.LastAggregatedUsageEventID >= maxEventID {
					continue
				}
				delta, err := aggregateUsageIdentityDelta(tx, identity)
				if err != nil {
					return err
				}
				if delta.TotalRequests == 0 {
					continue
				}
				if err := applyUsageIdentityDelta(tx, identity, delta, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return sinceEventID, knownIdentityIDs, err
		}
		return maxEventID, nextKnown, nil
	}

	oauthByIdentity := make(map[string]*models.UsageIdentity, len(identities))
	apikeyByIdentity := make(map[string]*models.UsageIdentity, len(identities))
	byID := make(map[uint]*models.UsageIdentity, len(identities))
	newIdentities := make([]*models.UsageIdentity, 0)
	for i := range identities {
		idPtr := &identities[i]
		byID[idPtr.ID] = idPtr
		switch idPtr.AuthType {
		case models.UsageIdentityAuthTypeAuthFile:
			oauthByIdentity[idPtr.Identity] = idPtr
		case models.UsageIdentityAuthTypeAIProvider:
			apikeyByIdentity[idPtr.Identity] = idPtr
		}
		if _, known := knownIdentityIDs[idPtr.ID]; !known {
			newIdentities = append(newIdentities, idPtr)
		}
	}

	if len(newIdentities) > 0 {
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, idPtr := range newIdentities {
				if idPtr.LastAggregatedUsageEventID >= maxEventID {
					continue
				}
				delta, err := aggregateUsageIdentityDelta(tx, *idPtr)
				if err != nil {
					return err
				}
				if delta.TotalRequests == 0 {
					continue
				}
				if err := applyUsageIdentityDelta(tx, *idPtr, delta, now); err != nil {
					return err
				}
				mergeUsageIdentityDeltaInMemory(idPtr, delta, now)
			}
			return nil
		})
		if err != nil {
			return sinceEventID, knownIdentityIDs, err
		}
	}

	scanAfterID := uint(0)
	if sinceEventID > usageIdentityIncrementalLookback {
		scanAfterID = sinceEventID - usageIdentityIncrementalLookback
	}

	deltas := make(map[uint]*usageIdentityStatsDelta)
	cursor := scanAfterID
	for cursor < maxEventID {
		var batch []models.UsageEvent
		if err := db.WithContext(ctx).
			Model(&models.UsageEvent{}).
			Select("id", "auth_type", "auth_index", "source", "timestamp", "failed", "input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "total_tokens").
			Where("id > ? AND id <= ?", cursor, maxEventID).
			Order("id asc").
			Limit(usageIdentityIncrementalBatch).
			Find(&batch).Error; err != nil {
			return sinceEventID, knownIdentityIDs, fmt.Errorf("scan incremental usage events: %w", err)
		}
		if len(batch) == 0 {
			break
		}
		for _, event := range batch {
			var identity *models.UsageIdentity
			switch event.AuthType {
			case "oauth":
				identity = oauthByIdentity[event.AuthIndex]
			case "apikey":
				identity = apikeyByIdentity[event.Source]
			}
			if identity == nil || event.ID <= identity.LastAggregatedUsageEventID {
				continue
			}
			delta := deltas[identity.ID]
			if delta == nil {
				delta = &usageIdentityStatsDelta{}
				deltas[identity.ID] = delta
			}
			delta.TotalRequests++
			if event.Failed {
				delta.FailureCount++
			} else {
				delta.SuccessCount++
			}
			delta.InputTokens += event.InputTokens
			delta.OutputTokens += event.OutputTokens
			delta.ReasoningTokens += event.ReasoningTokens
			delta.CachedTokens += event.CachedTokens
			delta.TotalTokens += event.TotalTokens
			if event.ID > delta.MaxUsageEventID {
				delta.MaxUsageEventID = event.ID
			}
			ts := event.Timestamp
			if delta.FirstUsedAt == nil || ts.Before(*delta.FirstUsedAt) {
				first := ts
				delta.FirstUsedAt = &first
			}
			if delta.LastUsedAt == nil || ts.After(*delta.LastUsedAt) {
				last := ts
				delta.LastUsedAt = &last
			}
		}
		cursor = batch[len(batch)-1].ID
		if len(batch) < usageIdentityIncrementalBatch {
			break
		}
	}

	if len(deltas) > 0 {
		ids := make([]uint, 0, len(deltas))
		for id := range deltas {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, id := range ids {
				if err := applyUsageIdentityDelta(tx, *byID[id], *deltas[id], now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return sinceEventID, knownIdentityIDs, err
		}
	}

	return maxEventID, nextKnown, nil
}

func applyUsageIdentityDelta(tx *gorm.DB, identity models.UsageIdentity, delta usageIdentityStatsDelta, now time.Time) error {
	firstUsedAt := identity.FirstUsedAt
	if delta.FirstUsedAt != nil && (firstUsedAt == nil || delta.FirstUsedAt.Before(*firstUsedAt)) {
		first := *delta.FirstUsedAt
		firstUsedAt = &first
	}

	lastUsedAt := identity.LastUsedAt
	if delta.LastUsedAt != nil && (lastUsedAt == nil || delta.LastUsedAt.After(*lastUsedAt)) {
		last := *delta.LastUsedAt
		lastUsedAt = &last
	}

	updates := map[string]any{
		"total_requests":                 identity.TotalRequests + delta.TotalRequests,
		"success_count":                  identity.SuccessCount + delta.SuccessCount,
		"failure_count":                  identity.FailureCount + delta.FailureCount,
		"input_tokens":                   identity.InputTokens + delta.InputTokens,
		"output_tokens":                  identity.OutputTokens + delta.OutputTokens,
		"reasoning_tokens":               identity.ReasoningTokens + delta.ReasoningTokens,
		"cached_tokens":                  identity.CachedTokens + delta.CachedTokens,
		"total_tokens":                   identity.TotalTokens + delta.TotalTokens,
		"first_used_at":                  firstUsedAt,
		"last_used_at":                   lastUsedAt,
		"stats_updated_at":               now,
		"last_aggregated_usage_event_id": delta.MaxUsageEventID,
	}
	if err := tx.Model(&models.UsageIdentity{}).Where("id = ?", identity.ID).Updates(updates).Error; err != nil {
		return fmt.Errorf("update usage identity stats for %q: %w", identity.Identity, err)
	}
	return nil
}

func mergeUsageIdentityDeltaInMemory(identity *models.UsageIdentity, delta usageIdentityStatsDelta, now time.Time) {
	identity.TotalRequests += delta.TotalRequests
	identity.SuccessCount += delta.SuccessCount
	identity.FailureCount += delta.FailureCount
	identity.InputTokens += delta.InputTokens
	identity.OutputTokens += delta.OutputTokens
	identity.ReasoningTokens += delta.ReasoningTokens
	identity.CachedTokens += delta.CachedTokens
	identity.TotalTokens += delta.TotalTokens
	if delta.FirstUsedAt != nil && (identity.FirstUsedAt == nil || delta.FirstUsedAt.Before(*identity.FirstUsedAt)) {
		first := *delta.FirstUsedAt
		identity.FirstUsedAt = &first
	}
	if delta.LastUsedAt != nil && (identity.LastUsedAt == nil || delta.LastUsedAt.After(*identity.LastUsedAt)) {
		last := *delta.LastUsedAt
		identity.LastUsedAt = &last
	}
	updatedAt := now
	identity.StatsUpdatedAt = &updatedAt
	identity.LastAggregatedUsageEventID = delta.MaxUsageEventID
}

type usageIdentityStatsDelta struct {
	TotalRequests   int64
	SuccessCount    int64
	FailureCount    int64
	InputTokens     int64
	OutputTokens    int64
	ReasoningTokens int64
	CachedTokens    int64
	TotalTokens     int64
	FirstUsedAt     *time.Time
	LastUsedAt      *time.Time
	MaxUsageEventID uint
}

type usageIdentityStatsDeltaRow struct {
	TotalRequests   int64
	SuccessCount    int64
	FailureCount    int64
	InputTokens     int64
	OutputTokens    int64
	ReasoningTokens int64
	CachedTokens    int64
	TotalTokens     int64
	FirstUsedAt     nullableTime
	LastUsedAt      nullableTime
	MaxUsageEventID uint
}

type nullableTime struct {
	Time  time.Time
	Valid bool
}

func (n nullableTime) Value() (driver.Value, error) {
	if !n.Valid {
		return nil, nil
	}
	return n.Time, nil
}

func (n *nullableTime) Scan(src any) error {
	if src == nil {
		n.Time = time.Time{}
		n.Valid = false
		return nil
	}
	switch v := src.(type) {
	case time.Time:
		n.Time = v
		n.Valid = true
		return nil
	case []byte:
		return n.parseString(string(v))
	case string:
		return n.parseString(v)
	default:
		return fmt.Errorf("unsupported timestamp scan type %T", src)
	}
}

func (n *nullableTime) parseString(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		n.Time = time.Time{}
		n.Valid = false
		return nil
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			n.Time = parsed
			n.Valid = true
			return nil
		}
	}
	return fmt.Errorf("parse timestamp %q", trimmed)
}

func aggregateUsageIdentityDelta(tx *gorm.DB, identity models.UsageIdentity) (usageIdentityStatsDelta, error) {
	var delta usageIdentityStatsDelta
	query, ok := usageIdentityEventsQuery(tx.Model(&models.UsageEvent{}), identity)
	if !ok {
		return delta, nil
	}

	var row usageIdentityStatsDeltaRow
	if err := query.
		Select(`
			COUNT(*) AS total_requests,
			COALESCE(SUM(CASE WHEN failed THEN 0 ELSE 1 END), 0) AS success_count,
			COALESCE(SUM(CASE WHEN failed THEN 1 ELSE 0 END), 0) AS failure_count,
			COALESCE(SUM(input_tokens), 0) AS input_tokens,
			COALESCE(SUM(output_tokens), 0) AS output_tokens,
			COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
			COALESCE(SUM(cached_tokens), 0) AS cached_tokens,
			COALESCE(SUM(total_tokens), 0) AS total_tokens,
			COALESCE(MAX(id), 0) AS max_usage_event_id,
			MIN(timestamp) AS first_used_at,
			MAX(timestamp) AS last_used_at`).
		Where("id > ?", identity.LastAggregatedUsageEventID).
		Scan(&row).Error; err != nil {
		return delta, fmt.Errorf("aggregate usage identity stats for %q: %w", identity.Identity, err)
	}
	delta = usageIdentityStatsDelta{
		TotalRequests:   row.TotalRequests,
		SuccessCount:    row.SuccessCount,
		FailureCount:    row.FailureCount,
		InputTokens:     row.InputTokens,
		OutputTokens:    row.OutputTokens,
		ReasoningTokens: row.ReasoningTokens,
		CachedTokens:    row.CachedTokens,
		TotalTokens:     row.TotalTokens,
		MaxUsageEventID: row.MaxUsageEventID,
	}
	if row.FirstUsedAt.Valid {
		firstUsedAt := row.FirstUsedAt.Time
		delta.FirstUsedAt = &firstUsedAt
	}
	if row.LastUsedAt.Valid {
		lastUsedAt := row.LastUsedAt.Time
		delta.LastUsedAt = &lastUsedAt
	}
	return delta, nil
}

func usageIdentityEventsQuery(query *gorm.DB, identity models.UsageIdentity) (*gorm.DB, bool) {
	switch identity.AuthType {
	case models.UsageIdentityAuthTypeAuthFile:
		return query.Where("auth_type = ? AND auth_index = ?", "oauth", identity.Identity), true
	case models.UsageIdentityAuthTypeAIProvider:
		return query.Where("auth_type = ? AND source = ?", "apikey", identity.Identity), true
	default:
		return query, false
	}
}

func normalizeUsageIdentities(identities []models.UsageIdentity, authType models.UsageIdentityAuthType) ([]models.UsageIdentity, []string) {
	normalized := make([]models.UsageIdentity, 0, len(identities))
	incomingIdentities := make([]string, 0, len(identities))
	seen := make(map[string]struct{}, len(identities))

	for _, identity := range identities {
		key := strings.TrimSpace(identity.Identity)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		incomingIdentities = append(incomingIdentities, key)

		identity.ID = 0
		identity.AuthType = authType
		identity.Identity = key
		identity.Name = strings.TrimSpace(identity.Name)
		identity.AuthTypeName = strings.TrimSpace(identity.AuthTypeName)
		identity.Type = strings.TrimSpace(identity.Type)
		identity.Provider = strings.TrimSpace(identity.Provider)
		identity.IsDeleted = false
		identity.DeletedAt = nil
		normalized = append(normalized, identity)
	}

	return normalized, incomingIdentities
}

func normalizeProviderTypes(providerTypes []string) []string {
	seen := make(map[string]struct{}, len(providerTypes))
	types := make([]string, 0, len(providerTypes))
	for _, providerType := range providerTypes {
		providerType = strings.TrimSpace(providerType)
		if providerType == "" {
			continue
		}
		if _, ok := seen[providerType]; ok {
			continue
		}
		seen[providerType] = struct{}{}
		types = append(types, providerType)
	}
	return types
}

func upsertUsageIdentities(tx *gorm.DB, identities []models.UsageIdentity) error {
	if len(identities) == 0 {
		return nil
	}

	if err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "auth_type"}, {Name: "identity"}},
		DoUpdates: clause.Assignments(map[string]any{
			"name":           gorm.Expr("excluded.name"),
			"auth_type_name": gorm.Expr("excluded.auth_type_name"),
			"type":           gorm.Expr("excluded.type"),
			"provider":       gorm.Expr("excluded.provider"),
			"is_deleted":     false,
			"deleted_at":     nil,
			"updated_at":     gorm.Expr("excluded.updated_at"),
		}),
	}).Create(&identities).Error; err != nil {
		return fmt.Errorf("upsert usage identities: %w", err)
	}
	return nil
}
