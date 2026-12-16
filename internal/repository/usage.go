package repository

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/models"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func BuildUsageSnapshot(db *gorm.DB) (*cpa.StatisticsSnapshot, error) {
	return BuildUsageSnapshotWithFilter(db, UsageQueryFilter{})
}

func ListUsageEventsWithFilter(db *gorm.DB, filter UsageQueryFilter) (*UsageEventsPageRecord, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}

	baseQuery := db.Model(&models.UsageEvent{})
	baseQuery = applyUsageEventsListFilter(baseQuery, filter)

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, fmt.Errorf("count usage events: %w", err)
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = filter.Limit
	}
	if pageSize <= 0 {
		pageSize = DefaultUsageEventsLimit
	}
	offset := filter.Offset
	if offset <= 0 {
		offset = (page - 1) * pageSize
	}
	if offset < 0 {
		offset = 0
	}

	query := applyUsageEventsListFilter(db.Model(&models.UsageEvent{}), filter)
	query = query.Order("timestamp DESC, id DESC").Limit(pageSize).Offset(offset)

	var events []models.UsageEvent
	if err := query.Find(&events).Error; err != nil {
		return nil, fmt.Errorf("load usage events: %w", err)
	}

	rows := make([]UsageEventRecord, 0, len(events))
	for _, event := range events {
		rows = append(rows, UsageEventRecord{
			ID:              event.ID,
			Timestamp:       event.Timestamp.UTC(),
			APIGroupKey:     strings.TrimSpace(event.APIGroupKey),
			Model:           strings.TrimSpace(event.Model),
			AuthType:        strings.TrimSpace(event.AuthType),
			Provider:        strings.TrimSpace(event.Provider),
			Source:          strings.TrimSpace(event.Source),
			AuthIndex:       strings.TrimSpace(event.AuthIndex),
			Failed:          event.Failed,
			LatencyMS:       event.LatencyMS,
			InputTokens:     event.InputTokens,
			OutputTokens:    event.OutputTokens,
			ReasoningTokens: event.ReasoningTokens,
			CachedTokens:    event.CachedTokens,
			TotalTokens:     event.TotalTokens,
		})
	}
	totalPages := 0
	if totalCount > 0 {
		totalPages = int((totalCount + int64(pageSize) - 1) / int64(pageSize))
	}
	return &UsageEventsPageRecord{Events: rows, Models: []string{}, Sources: []string{}, TotalCount: totalCount, Page: page, PageSize: pageSize, TotalPages: totalPages}, nil
}

func ListUsageEventFilterOptionsWithFilter(db *gorm.DB, filter UsageQueryFilter) (*UsageEventFilterOptionsRecord, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}
	models, err := listUsageEventFacetValues(db, filter, "model")
	if err != nil {
		return nil, err
	}
	sources, err := listUsageEventFacetValues(db, filter, "source")
	if err != nil {
		return nil, err
	}
	return &UsageEventFilterOptionsRecord{Models: models, Sources: sources}, nil
}

// ListUsageEventModelOptionsWithFilter 只取 model facet；source 选项由 usage_identities 构建，避免无用的全表 distinct 扫描。
func ListUsageEventModelOptionsWithFilter(db *gorm.DB, filter UsageQueryFilter) (*UsageEventFilterOptionsRecord, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}
	models, err := listUsageEventFacetValues(db, filter, "model")
	if err != nil {
		return nil, err
	}
	return &UsageEventFilterOptionsRecord{Models: models, Sources: []string{}}, nil
}

func listUsageEventFacetValues(db *gorm.DB, filter UsageQueryFilter, column string) ([]string, error) {
	if column != "model" && column != "source" {
		return nil, fmt.Errorf("unsupported usage event facet column: %s", column)
	}
	var values []string
	if filter.StartTime == nil && filter.EndTime == nil && db.Dialector != nil && db.Dialector.Name() == "postgres" {
		// Use a recursive loose index scan on idx_usage_events_<column> instead of scanning the full table.
		rawSQL := fmt.Sprintf(`WITH RECURSIVE t AS (
			(SELECT %s AS val FROM usage_events WHERE %s > '' ORDER BY %s ASC LIMIT 1)
			UNION ALL
			SELECT (SELECT %s FROM usage_events WHERE %s > t.val ORDER BY %s ASC LIMIT 1)
			FROM t WHERE t.val IS NOT NULL
		)
		SELECT val FROM t WHERE val IS NOT NULL`, column, column, column, column, column, column)
		if err := db.Raw(rawSQL).Scan(&values).Error; err != nil {
			return nil, fmt.Errorf("load usage event %s facets: %w", column, err)
		}
		return normalizeFacetValues(values), nil
	}
	query := applyUsageEventTimeFilter(db.Model(&models.UsageEvent{}), filter)
	if err := query.Distinct(column).Where(column+" <> ''").Order(column+" ASC").Pluck(column, &values).Error; err != nil {
		return nil, fmt.Errorf("load usage event %s facets: %w", column, err)
	}
	return normalizeFacetValues(values), nil
}

func normalizeFacetValues(raw []string) []string {
	cleaned := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		cleaned = append(cleaned, trimmed)
	}
	sort.Strings(cleaned)
	return cleaned
}

func applyUsageEventTimeFilter(query *gorm.DB, filter UsageQueryFilter) *gorm.DB {
	if filter.StartTime != nil {
		query = query.Where("timestamp >= ?", filter.StartTime.UTC())
	}
	if filter.EndTime != nil {
		query = query.Where("timestamp <= ?", filter.EndTime.UTC())
	}
	return query
}

func applyUsageEventsListFilter(query *gorm.DB, filter UsageQueryFilter) *gorm.DB {
	query = applyUsageEventTimeFilter(query, filter)
	if model := strings.TrimSpace(filter.Model); model != "" {
		query = query.Where("model = ?", model)
	}
	if authType := strings.TrimSpace(filter.AuthType); authType != "" {
		query = query.Where("TRIM(auth_type) = ?", authType)
	}
	if provider := strings.TrimSpace(filter.Provider); provider != "" {
		query = query.Where("TRIM(provider) = ?", provider)
	}
	if len(filter.Sources) > 0 {
		query = query.Where("source IN ?", filter.Sources)
	} else if source := strings.TrimSpace(filter.Source); source != "" {
		if authIndex := strings.TrimSpace(filter.AuthIndex); authIndex != "" && strings.TrimSpace(filter.AuthType) == "oauth" {
			query = query.Where("(auth_index = ? OR source = ?)", authIndex, source)
		} else {
			query = query.Where("source = ?", source)
		}
	} else if authIndex := strings.TrimSpace(filter.AuthIndex); authIndex != "" {
		query = query.Where("auth_index = ?", authIndex)
	}
	switch strings.TrimSpace(filter.Result) {
	case "success":
		query = query.Where("failed = ?", false)
	case "failed":
		query = query.Where("failed = ?", true)
	}
	return query
}

func ListUsageCredentialStatsWithFilter(db *gorm.DB, filter UsageQueryFilter) ([]UsageCredentialStatRecord, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}

	query := applyUsageEventsListFilter(db.Model(&models.UsageEvent{}), filter)
	query = query.Select("TRIM(source) AS source, TRIM(auth_index) AS auth_index, failed, COUNT(*) AS request_count")
	query = query.Group("TRIM(source), TRIM(auth_index), failed")
	query = query.Order("request_count DESC, source ASC, auth_index ASC, failed ASC")

	var rows []UsageCredentialStatRecord
	if err := query.Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load usage credential stats: %w", err)
	}
	return rows, nil
}

func ListUsageAnalysisWithFilter(db *gorm.DB, filter UsageQueryFilter) ([]UsageAnalysisAPIStatRecord, []UsageAnalysisModelStatRecord, error) {
	if db == nil {
		return nil, nil, fmt.Errorf("database is nil")
	}

	// 单次 api+model 聚合替代原先三次全表扫描；API/Model 维度在 Go 内归并。
	queryDB := db
	ownTransaction := false
	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		if _, alreadyInTransaction := db.Statement.ConnPool.(*sql.Tx); !alreadyInTransaction {
			queryDB = db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			if queryDB.Error != nil {
				return nil, nil, fmt.Errorf("begin usage analysis transaction: %w", queryDB.Error)
			}
			ownTransaction = true
			defer func() { _ = queryDB.Rollback() }()
		}
		if err := queryDB.Exec("SET LOCAL jit = off").Error; err != nil {
			return nil, nil, fmt.Errorf("disable jit for usage analysis: %w", err)
		}
		if err := queryDB.Exec("SET LOCAL enable_sort = off").Error; err != nil {
			return nil, nil, fmt.Errorf("disable sort for usage analysis: %w", err)
		}
	}
	query := applyUsageEventsListFilter(queryDB.Model(&models.UsageEvent{}), filter)
	query = query.Select(strings.Join([]string{
		"TRIM(api_group_key) AS api_group_key",
		"TRIM(model) AS model",
		"COUNT(*) AS total_requests",
		"SUM(CASE WHEN failed THEN 0 ELSE 1 END) AS success_count",
		"SUM(CASE WHEN failed THEN 1 ELSE 0 END) AS failure_count",
		"SUM(input_tokens) AS input_tokens",
		"SUM(output_tokens) AS output_tokens",
		"SUM(reasoning_tokens) AS reasoning_tokens",
		"SUM(cached_tokens) AS cached_tokens",
		"SUM(total_tokens) AS total_tokens",
		"SUM(latency_ms) AS total_latency_ms",
		"SUM(CASE WHEN latency_ms > 0 THEN 1 ELSE 0 END) AS latency_sample_count",
	}, ", "))
	query = query.Group("TRIM(api_group_key), TRIM(model)")

	var apiModelRows []struct {
		APIGroupKey        string
		Model              string
		TotalRequests      int64
		SuccessCount       int64
		FailureCount       int64
		InputTokens        int64
		OutputTokens       int64
		ReasoningTokens    int64
		CachedTokens       int64
		TotalTokens        int64
		TotalLatencyMS     int64
		LatencySampleCount int64
	}
	unbounded := filter.Range == "all" && filter.StartTime == nil && filter.EndTime == nil
	if unbounded {
		var minID, maxID uint
		if err := queryDB.Model(&models.UsageEvent{}).Select("COALESCE(MIN(id), 0)").Scan(&minID).Error; err != nil {
			return nil, nil, fmt.Errorf("load min usage event id: %w", err)
		}
		if err := queryDB.Model(&models.UsageEvent{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; err != nil {
			return nil, nil, fmt.Errorf("load max usage event id: %w", err)
		}
		const idChunk uint = 500000
		cursor := uint(0)
		if minID > 0 {
			cursor = minID - 1
		}
		for cursor < maxID {
			end := cursor + idChunk
			if end > maxID {
				end = maxID
			}
			var chunkRows []struct {
				APIGroupKey        string
				Model              string
				TotalRequests      int64
				SuccessCount       int64
				FailureCount       int64
				InputTokens        int64
				OutputTokens       int64
				ReasoningTokens    int64
				CachedTokens       int64
				TotalTokens        int64
				TotalLatencyMS     int64
				LatencySampleCount int64
			}
			chunkQuery := applyUsageEventsListFilter(queryDB.Model(&models.UsageEvent{}), filter).
				Where("id > ? AND id <= ?", cursor, end).
				Select(strings.Join([]string{
					"TRIM(api_group_key) AS api_group_key",
					"TRIM(model) AS model",
					"COUNT(*) AS total_requests",
					"SUM(CASE WHEN failed THEN 0 ELSE 1 END) AS success_count",
					"SUM(CASE WHEN failed THEN 1 ELSE 0 END) AS failure_count",
					"SUM(input_tokens) AS input_tokens",
					"SUM(output_tokens) AS output_tokens",
					"SUM(reasoning_tokens) AS reasoning_tokens",
					"SUM(cached_tokens) AS cached_tokens",
					"SUM(total_tokens) AS total_tokens",
					"SUM(latency_ms) AS total_latency_ms",
					"SUM(CASE WHEN latency_ms > 0 THEN 1 ELSE 0 END) AS latency_sample_count",
				}, ", ")).
				Group("TRIM(api_group_key), TRIM(model)")
			if err := chunkQuery.Scan(&chunkRows).Error; err != nil {
				return nil, nil, fmt.Errorf("load usage analysis api model chunk: %w", err)
			}
			for _, row := range chunkRows {
				apiModelRows = append(apiModelRows, struct {
					APIGroupKey        string
					Model              string
					TotalRequests      int64
					SuccessCount       int64
					FailureCount       int64
					InputTokens        int64
					OutputTokens       int64
					ReasoningTokens    int64
					CachedTokens       int64
					TotalTokens        int64
					TotalLatencyMS     int64
					LatencySampleCount int64
				}(row))
			}
			cursor = end
		}
	} else if err := query.Scan(&apiModelRows).Error; err != nil {
		return nil, nil, fmt.Errorf("load usage analysis api model stats: %w", err)
	}

	normalize := func(value string) string {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return "unknown"
		}
		return trimmed
	}

	modelsByAPI := make(map[string][]UsageAnalysisModelStatRecord)
	apiByKey := make(map[string]*UsageAnalysisAPIStatRecord)
	modelByKey := make(map[string]*UsageAnalysisModelStatRecord)
	for _, row := range apiModelRows {
		apiKey := normalize(row.APIGroupKey)
		modelName := normalize(row.Model)

		modelStat := UsageAnalysisModelStatRecord{
			Model:              modelName,
			TotalRequests:      row.TotalRequests,
			SuccessCount:       row.SuccessCount,
			FailureCount:       row.FailureCount,
			InputTokens:        row.InputTokens,
			OutputTokens:       row.OutputTokens,
			ReasoningTokens:    row.ReasoningTokens,
			CachedTokens:       row.CachedTokens,
			TotalTokens:        row.TotalTokens,
			TotalLatencyMS:     row.TotalLatencyMS,
			LatencySampleCount: row.LatencySampleCount,
		}
		modelsByAPI[apiKey] = append(modelsByAPI[apiKey], modelStat)

		apiStat := apiByKey[apiKey]
		if apiStat == nil {
			apiStat = &UsageAnalysisAPIStatRecord{APIGroupKey: apiKey, DisplayName: apiKey}
			apiByKey[apiKey] = apiStat
		}
		apiStat.TotalRequests += row.TotalRequests
		apiStat.SuccessCount += row.SuccessCount
		apiStat.FailureCount += row.FailureCount
		apiStat.InputTokens += row.InputTokens
		apiStat.OutputTokens += row.OutputTokens
		apiStat.ReasoningTokens += row.ReasoningTokens
		apiStat.CachedTokens += row.CachedTokens
		apiStat.TotalTokens += row.TotalTokens

		modelTotals := modelByKey[modelName]
		if modelTotals == nil {
			modelTotals = &UsageAnalysisModelStatRecord{Model: modelName}
			modelByKey[modelName] = modelTotals
		}
		modelTotals.TotalRequests += row.TotalRequests
		modelTotals.SuccessCount += row.SuccessCount
		modelTotals.FailureCount += row.FailureCount
		modelTotals.InputTokens += row.InputTokens
		modelTotals.OutputTokens += row.OutputTokens
		modelTotals.ReasoningTokens += row.ReasoningTokens
		modelTotals.CachedTokens += row.CachedTokens
		modelTotals.TotalTokens += row.TotalTokens
		modelTotals.TotalLatencyMS += row.TotalLatencyMS
		modelTotals.LatencySampleCount += row.LatencySampleCount
	}

	resultAPIs := make([]UsageAnalysisAPIStatRecord, 0, len(apiByKey))
	for _, apiStat := range apiByKey {
		apiModels := modelsByAPI[apiStat.APIGroupKey]
		sort.Slice(apiModels, func(i, j int) bool {
			if apiModels[i].TotalRequests != apiModels[j].TotalRequests {
				return apiModels[i].TotalRequests > apiModels[j].TotalRequests
			}
			return apiModels[i].Model < apiModels[j].Model
		})
		apiStat.Models = apiModels
		resultAPIs = append(resultAPIs, *apiStat)
	}
	sort.Slice(resultAPIs, func(i, j int) bool {
		if resultAPIs[i].TotalRequests != resultAPIs[j].TotalRequests {
			return resultAPIs[i].TotalRequests > resultAPIs[j].TotalRequests
		}
		return resultAPIs[i].APIGroupKey < resultAPIs[j].APIGroupKey
	})

	modelRows := make([]UsageAnalysisModelStatRecord, 0, len(modelByKey))
	for _, modelStat := range modelByKey {
		modelRows = append(modelRows, *modelStat)
	}
	sort.Slice(modelRows, func(i, j int) bool {
		if modelRows[i].TotalRequests != modelRows[j].TotalRequests {
			return modelRows[i].TotalRequests > modelRows[j].TotalRequests
		}
		return modelRows[i].Model < modelRows[j].Model
	})
	if ownTransaction {
		if err := queryDB.Commit().Error; err != nil {
			return nil, nil, fmt.Errorf("commit usage analysis transaction: %w", err)
		}
	}

	return resultAPIs, modelRows, nil
}

func BuildUsageSnapshotWithFilter(db *gorm.DB, filter UsageQueryFilter) (*cpa.StatisticsSnapshot, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}

	snapshot := &cpa.StatisticsSnapshot{
		APIs:           map[string]cpa.APISnapshot{},
		RequestsByDay:  map[string]int64{},
		RequestsByHour: map[string]int64{},
		TokensByDay:    map[string]int64{},
		TokensByHour:   map[string]int64{},
	}
	err := streamUsageOverviewEventsWithFilter(db, filter, func(event models.UsageEvent) error {
		applyUsageEventToSnapshot(snapshot, event, true)
		return nil
	})
	if err != nil {
		return nil, err
	}
	finalizeUsageSnapshot(snapshot, true)
	return snapshot, nil
}

func BuildUsageOverviewWithFilter(db *gorm.DB, filter UsageQueryFilter) (*UsageOverviewRecord, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}

	pricingByModel, err := loadPriceSettingsByModel(db)
	if err != nil {
		return nil, err
	}

	latestHourlyStart, err := latestHourlySeriesStartFromDB(db, filter)
	if err != nil {
		return nil, err
	}

	windowMinutes := computeWindowMinutes(filter)
	bucketByDay := shouldBucketUsageOverviewByDay(filter, windowMinutes)

	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		aggregated, err := buildUsageOverviewPostgresAggregate(db, filter, pricingByModel, latestHourlyStart, windowMinutes, bucketByDay)
		if err == nil {
			return aggregated, nil
		}
		logrus.WithError(err).Warn("fallback to streaming usage overview aggregation")
	}

	overview := newUsageOverviewRecord(windowMinutes, filter)

	hasEvents := false
	err = streamUsageOverviewEventsWithFilter(db, filter, func(event models.UsageEvent) error {
		hasEvents = true
		applyUsageEventToSnapshot(overview.Usage, event, false)
		applyUsageEventToOverview(overview, event, bucketByDay, latestHourlyStart, pricingByModel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasEvents {
		return overview, nil
	}

	finalizeUsageOverview(overview, false)
	return overview, nil
}

type usageOverviewAggregateRow struct {
	APIGroupKey     sql.NullString
	Model           sql.NullString
	LocalDay        sql.NullTime
	HourUTC         sql.NullTime
	TotalRequests   int64
	SuccessCount    int64
	FailureCount    int64
	InputTokens     int64
	OutputTokens    int64
	ReasoningTokens int64
	CachedTokens    int64
	TotalTokens     int64
	BillableInput   int64
	BillableOutput  int64
	BillableCached  int64
	HasBillable     int
}

func buildUsageOverviewPostgresAggregate(
	db *gorm.DB,
	filter UsageQueryFilter,
	pricingByModel map[string]models.ModelPriceSetting,
	latestHourlyStart *time.Time,
	windowMinutes int64,
	bucketByDay bool,
) (*UsageOverviewRecord, error) {
	tx := db
	ownTransaction := false
	if _, alreadyInTransaction := db.Statement.ConnPool.(*sql.Tx); !alreadyInTransaction {
		tx = db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if tx.Error != nil {
			return nil, fmt.Errorf("begin usage overview aggregate transaction: %w", tx.Error)
		}
		ownTransaction = true
		defer func() { _ = tx.Rollback() }()
	}
	if err := tx.Exec("SET LOCAL jit = off").Error; err != nil {
		return nil, fmt.Errorf("disable jit for usage overview aggregate: %w", err)
	}
	if err := tx.Exec("SET LOCAL work_mem = '32MB'").Error; err != nil {
		return nil, fmt.Errorf("raise work_mem for usage overview aggregate: %w", err)
	}
	// These scans only need hash aggregation; disabling sort keeps each chunk in bounded memory.
	if err := tx.Exec("SET LOCAL enable_sort = off").Error; err != nil {
		return nil, fmt.Errorf("disable sort for usage overview aggregate: %w", err)
	}

	zone := strings.TrimSpace(time.Local.String())
	_, offsetSeconds := time.Now().In(time.Local).Zone()
	wholeHourOffset := offsetSeconds%3600 == 0
	localDayExpr := "(timestamp AT TIME ZONE ?)::date"
	zoneArg := any(zone)
	if zone == "" || zone == "Local" {
		// "Local" is Go's placeholder, not a valid Postgres time zone name; fall back to the current fixed offset.
		localDayExpr = "(timestamp AT TIME ZONE (? * interval '1 second'))::date"
		zoneArg = offsetSeconds
	}

	// One hash aggregate over (api, model, hour) keeps the scan single-pass; adding local_day is only needed
	// for half-hour offsets where a UTC hour can span two local dates.
	subSelect := `api_group_key, model, failed, input_tokens, output_tokens, reasoning_tokens, cached_tokens, total_tokens,
			date_trunc('hour', timestamp AT TIME ZONE 'UTC') AS hour_utc`
	groupColumns := "api_group_key, model, hour_utc"
	var subArgs []any
	if !wholeHourOffset {
		subSelect = `api_group_key, model, failed, input_tokens, output_tokens, reasoning_tokens, cached_tokens, total_tokens,
			` + localDayExpr + ` AS local_day,
			date_trunc('hour', timestamp AT TIME ZONE 'UTC') AS hour_utc`
		groupColumns += ", local_day"
		subArgs = append(subArgs, zoneArg)
	}

	sub := applyUsageEventsListFilter(tx.Model(&models.UsageEvent{}), filter).Select(subSelect, subArgs...)

	selectClause := strings.Join([]string{
		"api_group_key",
		"model",
		"hour_utc",
		"COUNT(*) AS total_requests",
		"SUM(CASE WHEN failed THEN 0 ELSE 1 END) AS success_count",
		"SUM(CASE WHEN failed THEN 1 ELSE 0 END) AS failure_count",
		"COALESCE(SUM(input_tokens), 0) AS input_tokens",
		"COALESCE(SUM(output_tokens), 0) AS output_tokens",
		"COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens",
		"COALESCE(SUM(cached_tokens), 0) AS cached_tokens",
		"COALESCE(SUM(total_tokens), 0) AS total_tokens",
		"COALESCE(SUM(GREATEST(GREATEST(input_tokens, 0) - GREATEST(cached_tokens, 0), 0)), 0) AS billable_input",
		"COALESCE(SUM(GREATEST(output_tokens, 0)), 0) AS billable_output",
		"COALESCE(SUM(GREATEST(cached_tokens, 0)), 0) AS billable_cached",
		"MAX(CASE WHEN input_tokens > 0 OR output_tokens > 0 OR cached_tokens > 0 THEN 1 ELSE 0 END) AS has_billable",
	}, ", ")
	if !wholeHourOffset {
		selectClause += ", local_day"
	}

	var rows []usageOverviewAggregateRow
	unbounded := filter.Range == "all" && filter.StartTime == nil && filter.EndTime == nil
	if unbounded {
		var minID, maxID uint
		if err := tx.Model(&models.UsageEvent{}).Select("COALESCE(MIN(id), 0)").Scan(&minID).Error; err != nil {
			return nil, fmt.Errorf("load min usage event id: %w", err)
		}
		if err := tx.Model(&models.UsageEvent{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; err != nil {
			return nil, fmt.Errorf("load max usage event id: %w", err)
		}
		// Chunk by primary key so no single statement scans all 4M+ rows and risks the shared instance.
		const idChunk uint = 500000
		cursor := uint(0)
		if minID > 0 {
			cursor = minID - 1
		}
		for cursor < maxID {
			end := cursor + idChunk
			if end > maxID {
				end = maxID
			}
			var chunkRows []usageOverviewAggregateRow
			chunkSub := applyUsageEventsListFilter(tx.Model(&models.UsageEvent{}), filter).
				Where("id > ? AND id <= ?", cursor, end).
				Select(subSelect, subArgs...)
			if err := tx.Table("(?) as s", chunkSub).
				Select(selectClause).
				Group(groupColumns).
				Scan(&chunkRows).Error; err != nil {
				return nil, fmt.Errorf("aggregate usage overview chunk: %w", err)
			}
			rows = append(rows, chunkRows...)
			cursor = end
		}
	} else if err := tx.Table("(?) as s", sub).
		Select(selectClause).
		Group(groupColumns).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("aggregate usage overview: %w", err)
	}

	overview := newUsageOverviewRecord(windowMinutes, filter)
	for _, row := range rows {
		apiKey := normalizeUsageOverviewDimension(row.APIGroupKey.String)
		modelName := normalizeUsageOverviewDimension(row.Model.String)

		apiSnapshot := overview.Usage.APIs[apiKey]
		if apiSnapshot.Models == nil {
			apiSnapshot.Models = map[string]cpa.ModelSnapshot{}
		}
		modelSnapshot := apiSnapshot.Models[modelName]
		modelSnapshot.TotalRequests += row.TotalRequests
		modelSnapshot.TotalTokens += row.TotalTokens
		modelSnapshot.SuccessCount += row.SuccessCount
		modelSnapshot.FailureCount += row.FailureCount
		apiSnapshot.Models[modelName] = modelSnapshot
		apiSnapshot.TotalRequests += row.TotalRequests
		apiSnapshot.TotalTokens += row.TotalTokens
		apiSnapshot.SuccessCount += row.SuccessCount
		apiSnapshot.FailureCount += row.FailureCount
		overview.Usage.APIs[apiKey] = apiSnapshot
		overview.Usage.TotalRequests += row.TotalRequests
		overview.Usage.TotalTokens += row.TotalTokens
		overview.Usage.SuccessCount += row.SuccessCount
		overview.Usage.FailureCount += row.FailureCount
		overview.Summary.CachedTokens += row.CachedTokens
		overview.Summary.ReasoningTokens += row.ReasoningTokens

		pricing, ok := pricingByModel[strings.TrimSpace(row.Model.String)]
		if !ok && row.HasBillable == 1 {
			overview.Summary.CostAvailable = false
		}
		cost := calculateUsageOverviewAggregateCost(row, pricing)
		overview.Summary.TotalCost += cost

		dayKey := row.HourUTC.Time.In(time.Local).Format("2006-01-02")
		if row.LocalDay.Valid {
			dayKey = row.LocalDay.Time.Format("2006-01-02")
		}
		overview.Usage.RequestsByDay[dayKey] += row.TotalRequests
		overview.Usage.TokensByDay[dayKey] += row.TotalTokens
		addUsageOverviewAggregateSeries(&overview.DailySeries, row, modelName, dayKey, 24*60, cost)
		if bucketByDay {
			addUsageOverviewAggregateSeries(&overview.Series, row, modelName, dayKey, 24*60, cost)
		}

		hourKey := row.HourUTC.Time.UTC().Format("2006-01-02T15:00:00Z")
		overview.Usage.RequestsByHour[hourKey] += row.TotalRequests
		overview.Usage.TokensByHour[hourKey] += row.TotalTokens
		if !bucketByDay {
			addUsageOverviewAggregateSeries(&overview.Series, row, modelName, hourKey, 60, cost)
		}
		if latestHourlyStart == nil || !row.HourUTC.Time.UTC().Before(*latestHourlyStart) {
			addUsageOverviewAggregateSeries(&overview.HourlySeries, row, modelName, hourKey, 60, cost)
		}
	}

	if len(overview.Health.BlockDetails) > 0 {
		healthStart := overview.Health.WindowStart
		healthEnd := overview.Health.WindowEnd
		span := overview.Health.BlockDetails[0].EndTime.Sub(healthStart)
		if span > 0 && healthEnd.After(healthStart) {
			type healthAggregateRow struct {
				BucketStart time.Time
				Success     int64
				Failure     int64
			}
			var healthRows []healthAggregateRow
			healthQuery := applyUsageEventsListFilter(tx.Model(&models.UsageEvent{}), filter).
				Where("timestamp >= ? AND timestamp < ?", healthStart, healthEnd).
				Select(
					"date_bin(make_interval(secs => ?), timestamp, ?::timestamptz) AS bucket_start, COUNT(*) FILTER (WHERE NOT failed) AS success, COUNT(*) FILTER (WHERE failed) AS failure",
					span.Seconds(), healthStart,
				).
				Group("bucket_start")
			if err := healthQuery.Scan(&healthRows).Error; err != nil {
				return nil, fmt.Errorf("aggregate usage overview health: %w", err)
			}
			for _, row := range healthRows {
				offset := row.BucketStart.Sub(healthStart)
				if offset < 0 {
					continue
				}
				index := int(offset / span)
				if index >= len(overview.Health.BlockDetails) {
					continue
				}
				block := &overview.Health.BlockDetails[index]
				block.Success = row.Success
				block.Failure = row.Failure
				if total := block.Success + block.Failure; total > 0 {
					block.Rate = float64(block.Success) / float64(total)
				}
			}
		}
	}

	overview.Health.TotalSuccess = overview.Usage.SuccessCount
	overview.Health.TotalFailure = overview.Usage.FailureCount
	finalizeUsageOverview(overview, false)
	if ownTransaction {
		if err := tx.Commit().Error; err != nil {
			return nil, fmt.Errorf("commit usage overview aggregate transaction: %w", err)
		}
	}
	return overview, nil
}

func calculateUsageOverviewAggregateCost(row usageOverviewAggregateRow, pricing models.ModelPriceSetting) float64 {
	return (float64(row.BillableInput)/1_000_000.0)*pricing.PromptPricePer1M +
		(float64(row.BillableOutput)/1_000_000.0)*pricing.CompletionPricePer1M +
		(float64(row.BillableCached)/1_000_000.0)*pricing.CachePricePer1M
}

func addUsageOverviewAggregateSeries(series *UsageOverviewSeriesRecord, row usageOverviewAggregateRow, modelName string, bucketKey string, bucketMinutes int64, cost float64) {
	addUsageOverviewAggregateSeriesValues(series, modelName, bucketKey, bucketMinutes, row.TotalRequests, row.InputTokens, row.OutputTokens, row.ReasoningTokens, row.CachedTokens, row.TotalTokens, cost)
}

func addUsageOverviewAggregateSeriesValues(series *UsageOverviewSeriesRecord, modelName string, bucketKey string, bucketMinutes int64, requests, inputTokens, outputTokens, reasoningTokens, cachedTokens, totalTokens int64, cost float64) {
	series.Requests[bucketKey] += requests
	series.Tokens[bucketKey] += totalTokens
	series.Cost[bucketKey] += cost
	series.InputTokens[bucketKey] += inputTokens
	series.OutputTokens[bucketKey] += outputTokens
	series.CachedTokens[bucketKey] += cachedTokens
	series.ReasoningTokens[bucketKey] += reasoningTokens
	series.RPM[bucketKey] = float64(series.Requests[bucketKey]) / float64(bucketMinutes)
	series.TPM[bucketKey] = float64(series.Tokens[bucketKey]) / float64(bucketMinutes)

	modelSeries := series.Models[modelName]
	if modelSeries.Requests == nil {
		modelSeries = newUsageOverviewSeriesRecord()
	}
	modelSeries.Requests[bucketKey] += requests
	modelSeries.Tokens[bucketKey] += totalTokens
	modelSeries.Cost[bucketKey] += cost
	modelSeries.InputTokens[bucketKey] += inputTokens
	modelSeries.OutputTokens[bucketKey] += outputTokens
	modelSeries.CachedTokens[bucketKey] += cachedTokens
	modelSeries.ReasoningTokens[bucketKey] += reasoningTokens
	modelSeries.RPM[bucketKey] = float64(modelSeries.Requests[bucketKey]) / float64(bucketMinutes)
	modelSeries.TPM[bucketKey] = float64(modelSeries.Tokens[bucketKey]) / float64(bucketMinutes)
	series.Models[modelName] = modelSeries
}

func newUsageOverviewRecord(windowMinutes int64, filter UsageQueryFilter) *UsageOverviewRecord {
	return &UsageOverviewRecord{
		Usage: &cpa.StatisticsSnapshot{
			APIs:           map[string]cpa.APISnapshot{},
			RequestsByDay:  map[string]int64{},
			RequestsByHour: map[string]int64{},
			TokensByDay:    map[string]int64{},
			TokensByHour:   map[string]int64{},
		},
		Summary: UsageOverviewSummaryRecord{
			WindowMinutes: windowMinutes,
			CostAvailable: true,
		},
		Series:       newUsageOverviewSeriesRecord(),
		HourlySeries: newUsageOverviewSeriesRecord(),
		DailySeries:  newUsageOverviewSeriesRecord(),
		Health:       buildUsageOverviewHealth(filter),
	}
}

func buildUsageOverviewFromEvents(events []models.UsageEvent, filter UsageQueryFilter, pricingByModel map[string]models.ModelPriceSetting) *UsageOverviewRecord {
	windowMinutes := computeWindowMinutes(filter)
	bucketByDay := shouldBucketUsageOverviewByDay(filter, windowMinutes)
	latestHourlyStart := latestHourlySeriesStart(filter, events)
	overview := newUsageOverviewRecord(windowMinutes, filter)
	if len(events) == 0 {
		return overview
	}

	for _, event := range events {
		applyUsageEventToSnapshot(overview.Usage, event, false)
		applyUsageEventToOverview(overview, event, bucketByDay, latestHourlyStart, pricingByModel)
	}
	finalizeUsageOverview(overview, false)
	return overview
}

func loadUsageEventsWithFilter(db *gorm.DB, filter UsageQueryFilter) ([]models.UsageEvent, error) {
	var events []models.UsageEvent
	err := streamUsageOverviewEventsWithFilter(db, filter, func(event models.UsageEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

func streamUsageOverviewEventsWithFilter(db *gorm.DB, filter UsageQueryFilter, fn func(event models.UsageEvent) error) error {
	query := applyUsageEventsListFilter(db.Model(&models.UsageEvent{}), filter).
		Select("api_group_key", "model", "timestamp", "failed", "input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "total_tokens").
		Order("timestamp asc")

	rows, err := query.Rows()
	if err != nil {
		return fmt.Errorf("load usage overview events: %w", err)
	}
	defer rows.Close()

	var event models.UsageEvent
	for rows.Next() {
		event = models.UsageEvent{}
		if err := db.ScanRows(rows, &event); err != nil {
			return fmt.Errorf("scan usage overview event: %w", err)
		}
		if err := fn(event); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate usage overview events: %w", err)
	}
	return nil
}

func loadUsageOverviewEventsWithFilter(db *gorm.DB, filter UsageQueryFilter) ([]models.UsageEvent, error) {
	var events []models.UsageEvent
	err := streamUsageOverviewEventsWithFilter(db, filter, func(event models.UsageEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

func latestHourlySeriesStartFromDB(db *gorm.DB, filter UsageQueryFilter) (*time.Time, error) {
	if filter.EndTime != nil {
		end := filter.EndTime.UTC()
		currentHour := end.Truncate(time.Hour)
		start := currentHour.Add(-23 * time.Hour)
		return &start, nil
	}
	var latest models.UsageEvent
	err := applyUsageEventsListFilter(db.Model(&models.UsageEvent{}), filter).
		Select("timestamp").
		Order("timestamp desc").
		Limit(1).
		Take(&latest).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest event timestamp: %w", err)
	}
	currentHour := latest.Timestamp.UTC().Truncate(time.Hour)
	start := currentHour.Add(-23 * time.Hour)
	return &start, nil
}

func buildUsageSnapshotFromEvents(events []models.UsageEvent) *cpa.StatisticsSnapshot {
	snapshot := &cpa.StatisticsSnapshot{
		APIs:           map[string]cpa.APISnapshot{},
		RequestsByDay:  map[string]int64{},
		RequestsByHour: map[string]int64{},
		TokensByDay:    map[string]int64{},
		TokensByHour:   map[string]int64{},
	}
	if len(events) == 0 {
		return snapshot
	}

	for _, event := range events {
		applyUsageEventToSnapshot(snapshot, event, true)
	}
	finalizeUsageSnapshot(snapshot, true)
	return snapshot
}

func applyUsageEventToSnapshot(snapshot *cpa.StatisticsSnapshot, event models.UsageEvent, includeDetails bool) {
	apiKey := normalizeUsageOverviewDimension(event.APIGroupKey)
	modelName := normalizeUsageOverviewDimension(event.Model)

	apiSnapshot := snapshot.APIs[apiKey]
	if apiSnapshot.Models == nil {
		apiSnapshot.Models = map[string]cpa.ModelSnapshot{}
	}

	modelSnapshot := apiSnapshot.Models[modelName]
	if includeDetails {
		detail := cpa.RequestDetail{
			Timestamp: event.Timestamp.UTC(),
			LatencyMS: event.LatencyMS,
			Source:    strings.TrimSpace(event.Source),
			AuthIndex: strings.TrimSpace(event.AuthIndex),
			Failed:    event.Failed,
			Tokens: cpa.TokenStats{
				InputTokens:     event.InputTokens,
				OutputTokens:    event.OutputTokens,
				ReasoningTokens: event.ReasoningTokens,
				CachedTokens:    event.CachedTokens,
				TotalTokens:     event.TotalTokens,
			},
		}
		modelSnapshot.Details = append(modelSnapshot.Details, detail)
	}
	modelSnapshot.TotalRequests++
	modelSnapshot.TotalTokens += event.TotalTokens
	apiSnapshot.TotalRequests++
	apiSnapshot.TotalTokens += event.TotalTokens
	snapshot.TotalRequests++
	snapshot.TotalTokens += event.TotalTokens
	if event.Failed {
		modelSnapshot.FailureCount++
		apiSnapshot.FailureCount++
		snapshot.FailureCount++
	} else {
		modelSnapshot.SuccessCount++
		apiSnapshot.SuccessCount++
		snapshot.SuccessCount++
	}

	dayKey := event.Timestamp.In(time.Local).Format("2006-01-02")
	hourKey := event.Timestamp.UTC().Format("2006-01-02T15:00:00Z")
	snapshot.RequestsByDay[dayKey]++
	snapshot.RequestsByHour[hourKey]++
	snapshot.TokensByDay[dayKey] += event.TotalTokens
	snapshot.TokensByHour[hourKey] += event.TotalTokens

	apiSnapshot.Models[modelName] = modelSnapshot
	snapshot.APIs[apiKey] = apiSnapshot
}

func finalizeUsageSnapshot(snapshot *cpa.StatisticsSnapshot, includeDetails bool) {
	if !includeDetails {
		return
	}
	for apiKey, apiSnapshot := range snapshot.APIs {
		for modelName, modelSnapshot := range apiSnapshot.Models {
			sort.Slice(modelSnapshot.Details, func(i, j int) bool {
				return modelSnapshot.Details[i].Timestamp.Before(modelSnapshot.Details[j].Timestamp)
			})
			apiSnapshot.Models[modelName] = modelSnapshot
		}
		snapshot.APIs[apiKey] = apiSnapshot
	}
}

func newUsageOverviewSeriesRecord() UsageOverviewSeriesRecord {
	return UsageOverviewSeriesRecord{
		Requests:        map[string]int64{},
		Tokens:          map[string]int64{},
		RPM:             map[string]float64{},
		TPM:             map[string]float64{},
		Cost:            map[string]float64{},
		InputTokens:     map[string]int64{},
		OutputTokens:    map[string]int64{},
		CachedTokens:    map[string]int64{},
		ReasoningTokens: map[string]int64{},
		Models:          map[string]UsageOverviewSeriesRecord{},
	}
}

func applyUsageEventToOverviewSeries(series *UsageOverviewSeriesRecord, event models.UsageEvent, cost float64, bucketKey string, bucketMinutes int64) {
	series.Requests[bucketKey]++
	series.Tokens[bucketKey] += event.TotalTokens
	series.Cost[bucketKey] += cost
	series.InputTokens[bucketKey] += event.InputTokens
	series.OutputTokens[bucketKey] += event.OutputTokens
	series.CachedTokens[bucketKey] += event.CachedTokens
	series.ReasoningTokens[bucketKey] += event.ReasoningTokens
	series.RPM[bucketKey] = float64(series.Requests[bucketKey]) / float64(bucketMinutes)
	series.TPM[bucketKey] = float64(series.Tokens[bucketKey]) / float64(bucketMinutes)

	modelName := normalizeUsageOverviewDimension(event.Model)
	modelSeries := series.Models[modelName]
	if modelSeries.Requests == nil {
		modelSeries = newUsageOverviewSeriesRecord()
	}
	modelSeries.Requests[bucketKey]++
	modelSeries.Tokens[bucketKey] += event.TotalTokens
	modelSeries.Cost[bucketKey] += cost
	modelSeries.InputTokens[bucketKey] += event.InputTokens
	modelSeries.OutputTokens[bucketKey] += event.OutputTokens
	modelSeries.CachedTokens[bucketKey] += event.CachedTokens
	modelSeries.ReasoningTokens[bucketKey] += event.ReasoningTokens
	modelSeries.RPM[bucketKey] = float64(modelSeries.Requests[bucketKey]) / float64(bucketMinutes)
	modelSeries.TPM[bucketKey] = float64(modelSeries.Tokens[bucketKey]) / float64(bucketMinutes)
	series.Models[modelName] = modelSeries
}

func usageEventRequiresPricing(event models.UsageEvent) bool {
	return event.InputTokens > 0 || event.OutputTokens > 0 || event.CachedTokens > 0
}

func applyUsageEventToOverview(overview *UsageOverviewRecord, event models.UsageEvent, bucketByDay bool, latestHourlyStart *time.Time, pricingByModel map[string]models.ModelPriceSetting) {
	overview.Summary.CachedTokens += event.CachedTokens
	overview.Summary.ReasoningTokens += event.ReasoningTokens
	if event.Failed {
		overview.Health.TotalFailure++
	} else {
		overview.Health.TotalSuccess++
	}
	pricing, ok := pricingByModel[strings.TrimSpace(event.Model)]
	if !ok && usageEventRequiresPricing(event) {
		overview.Summary.CostAvailable = false
	}
	cost := calculateUsageEventCost(event, pricing)
	overview.Summary.TotalCost += cost

	bucketKey, bucketMinutes := usageOverviewBucket(event.Timestamp.UTC(), bucketByDay)
	applyUsageEventToOverviewSeries(&overview.Series, event, cost, bucketKey, bucketMinutes)

	hourKey, hourMinutes := usageOverviewBucket(event.Timestamp.UTC(), false)
	if latestHourlyStart == nil || !event.Timestamp.UTC().Before(*latestHourlyStart) {
		applyUsageEventToOverviewSeries(&overview.HourlySeries, event, cost, hourKey, hourMinutes)
	}

	dayKey, dayMinutes := usageOverviewBucket(event.Timestamp.UTC(), true)
	applyUsageEventToOverviewSeries(&overview.DailySeries, event, cost, dayKey, dayMinutes)
	updateUsageOverviewHealthBlock(overview.Health.BlockDetails, event)
}

func finalizeUsageOverview(overview *UsageOverviewRecord, includeDetails bool) {
	finalizeUsageSnapshot(overview.Usage, includeDetails)
	overview.Summary.RequestCount = overview.Usage.TotalRequests
	overview.Summary.TokenCount = overview.Usage.TotalTokens
	if overview.Summary.WindowMinutes > 0 {
		overview.Summary.RPM = float64(overview.Summary.RequestCount) / float64(overview.Summary.WindowMinutes)
		overview.Summary.TPM = float64(overview.Summary.TokenCount) / float64(overview.Summary.WindowMinutes)
	}
	if total := overview.Health.TotalSuccess + overview.Health.TotalFailure; total > 0 {
		overview.Health.SuccessRate = (float64(overview.Health.TotalSuccess) / float64(total)) * 100
	}
}

func normalizeUsageOverviewDimension(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "unknown"
	}
	return trimmed
}

func loadPriceSettingsByModel(db *gorm.DB) (map[string]models.ModelPriceSetting, error) {
	settings, err := ListModelPriceSettings(db)
	if err != nil {
		return nil, err
	}
	result := make(map[string]models.ModelPriceSetting, len(settings))
	for _, setting := range settings {
		result[strings.TrimSpace(setting.Model)] = setting
	}
	return result, nil
}

func calculateUsageEventCost(event models.UsageEvent, pricing models.ModelPriceSetting) float64 {
	inputTokens := event.InputTokens
	if inputTokens < 0 {
		inputTokens = 0
	}
	completionTokens := event.OutputTokens
	if completionTokens < 0 {
		completionTokens = 0
	}
	cachedTokens := event.CachedTokens
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	promptTokens := inputTokens - cachedTokens
	if promptTokens < 0 {
		promptTokens = 0
	}
	return (float64(promptTokens)/1_000_000.0)*pricing.PromptPricePer1M +
		(float64(completionTokens)/1_000_000.0)*pricing.CompletionPricePer1M +
		(float64(cachedTokens)/1_000_000.0)*pricing.CachePricePer1M
}

const usageOverviewDailyBucketThresholdMinutes int64 = 7 * 24 * 60

func computeWindowMinutes(filter UsageQueryFilter) int64 {
	if filter.StartTime == nil || filter.EndTime == nil {
		return 0
	}
	start := filter.StartTime.UTC()
	end := filter.EndTime.UTC()
	if end.Before(start) {
		return 0
	}
	minutes := int64(end.Sub(start) / time.Minute)
	if end.Sub(start)%time.Minute != 0 {
		minutes++
	}
	if minutes < 1 {
		return 1
	}
	return minutes
}

func shouldBucketUsageOverviewByDay(filter UsageQueryFilter, windowMinutes int64) bool {
	if filter.Range == "all" || filter.Range == "7d" {
		return true
	}
	return windowMinutes >= usageOverviewDailyBucketThresholdMinutes
}

func usageOverviewBucket(timestamp time.Time, byDay bool) (string, int64) {
	if byDay {
		return timestamp.In(time.Local).Format("2006-01-02"), 24 * 60
	}
	return timestamp.UTC().Format("2006-01-02T15:00:00Z"), 60
}

func latestHourlySeriesStart(filter UsageQueryFilter, events []models.UsageEvent) *time.Time {
	var end time.Time
	if filter.EndTime != nil {
		end = filter.EndTime.UTC()
	} else if len(events) > 0 {
		end = events[len(events)-1].Timestamp.UTC()
	} else {
		return nil
	}
	currentHour := end.Truncate(time.Hour)
	start := currentHour.Add(-23 * time.Hour)
	return &start
}

const (
	usageOverviewHealthRows           = 7
	usageOverviewHealthDefaultColumns = 96
	usageOverviewHealthDefaultSpan    = 15 * time.Minute
	usageOverviewHealthPresetWindow   = 24 * time.Hour
	usageOverviewHealthPresetSpan     = (usageOverviewHealthPresetWindow + time.Duration(usageOverviewHealthRows*usageOverviewHealthDefaultColumns) - 1) / time.Duration(usageOverviewHealthRows*usageOverviewHealthDefaultColumns)
)

func buildUsageOverviewHealth(filter UsageQueryFilter) UsageOverviewHealthRecord {
	rows := usageOverviewHealthRows
	columns, span := usageOverviewHealthGrid(filter)
	totalBlocks := rows * columns
	windowStart, windowEnd := usageOverviewHealthWindow(filter, totalBlocks, span)
	blocks := make([]UsageOverviewHealthBlockRecord, totalBlocks)
	for index := range blocks {
		startTime := windowStart.Add(time.Duration(index) * span)
		blocks[index] = UsageOverviewHealthBlockRecord{
			StartTime: startTime,
			EndTime:   startTime.Add(span),
			Rate:      -1,
		}
	}
	return UsageOverviewHealthRecord{
		Rows:          rows,
		Columns:       columns,
		BucketSeconds: int64((span + time.Second - 1) / time.Second),
		WindowStart:   windowStart,
		WindowEnd:     windowEnd,
		BlockDetails:  blocks,
	}
}

func usageOverviewHealthGrid(filter UsageQueryFilter) (int, time.Duration) {
	if isUsageOverviewShortHealthRange(filter.Range) {
		return usageOverviewHealthDefaultColumns, usageOverviewHealthPresetSpan
	}
	return usageOverviewHealthDefaultColumns, usageOverviewHealthDefaultSpan
}

func isUsageOverviewShortHealthRange(value string) bool {
	switch value {
	case "4h", "8h", "12h", "24h", "today", "yesterday":
		return true
	default:
		return false
	}
}

func usageOverviewHealthWindow(filter UsageQueryFilter, totalBlocks int, span time.Duration) (time.Time, time.Time) {
	end := time.Now().UTC()
	if filter.EndTime != nil {
		end = filter.EndTime.UTC()
	}
	if isUsageOverviewShortHealthRange(filter.Range) {
		return end.Add(-usageOverviewHealthPresetWindow), end
	}
	currentBucketStart := end.Truncate(span)
	windowEnd := currentBucketStart.Add(span)
	return windowEnd.Add(-time.Duration(totalBlocks) * span), windowEnd
}

func updateUsageOverviewHealthBlock(blocks []UsageOverviewHealthBlockRecord, event models.UsageEvent) {
	if len(blocks) == 0 {
		return
	}
	timestamp := event.Timestamp.UTC()
	windowStart := blocks[0].StartTime
	windowEnd := blocks[len(blocks)-1].EndTime
	if timestamp.Before(windowStart) || !timestamp.Before(windowEnd) {
		return
	}
	span := blocks[0].EndTime.Sub(windowStart)
	if span <= 0 {
		return
	}
	index := int(timestamp.Sub(windowStart) / span)
	if index < 0 || index >= len(blocks) {
		return
	}
	block := &blocks[index]
	if event.Failed {
		block.Failure++
	} else {
		block.Success++
	}
	total := block.Success + block.Failure
	if total > 0 {
		block.Rate = float64(block.Success) / float64(total)
	}
}
