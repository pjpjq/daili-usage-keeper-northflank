package service

import (
	"context"
	"sync"
	"time"

	"cpa-usage-keeper/internal/cpa"
	"cpa-usage-keeper/internal/repository"
	"gorm.io/gorm"
)

type usageService struct {
	db                 *gorm.DB
	overviewAllCache   usageOverviewCache
	analysisAllCache   usageAnalysisCache
	filterOptionsCache usageEventFilterOptionsCache
	buildOverview      func(UsageFilter) (*UsageOverviewSnapshot, error)
	buildAnalysis      func(UsageFilter) (*UsageAnalysisSnapshot, error)
	loadFilterOptions  func(context.Context, UsageFilter) (*UsageEventFilterOptions, error)
	now                func() time.Time
}

// All-range aggregation is a full-history scan; keep it on a 5-minute SWR cycle instead of 60s.
const usageOverviewCacheTTL = 5 * time.Minute

type usageOverviewCache struct {
	mu          sync.Mutex
	value       *UsageOverviewSnapshot
	refreshedAt time.Time
	refreshing  bool
	ready       chan struct{}
}

type usageEventFilterOptionsCache struct {
	mu          sync.Mutex
	value       *UsageEventFilterOptions
	refreshedAt time.Time
	refreshing  bool
	ready       chan struct{}
}

type usageAnalysisCache struct {
	mu          sync.Mutex
	value       *UsageAnalysisSnapshot
	refreshedAt time.Time
	refreshing  bool
	ready       chan struct{}
}

func NewUsageService(db *gorm.DB) UsageProvider {
	service := &usageService{db: db, now: time.Now}
	service.buildOverview = service.buildUsageOverviewFromRepository
	service.buildAnalysis = service.buildUsageAnalysisFromRepository
	service.loadFilterOptions = service.loadUsageEventFilterOptionsFromRepository
	return service
}

func dbWithContext(db *gorm.DB, ctx context.Context) *gorm.DB {
	if db == nil || ctx == nil {
		return db
	}
	return db.WithContext(ctx)
}

func (s *usageService) GetUsageWithFilter(_ context.Context, filter UsageFilter) (*cpa.StatisticsSnapshot, error) {
	return repository.BuildUsageSnapshotWithFilter(s.db, repository.UsageQueryFilter{
		Range:     filter.Range,
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
	})
}

func (s *usageService) GetUsageOverview(_ context.Context, filter UsageFilter) (*UsageOverviewSnapshot, error) {
	if filter.Range != "all" || filter.StartTime != nil || filter.EndTime != nil {
		return s.buildOverview(filter)
	}

	cache := &s.overviewAllCache
	cache.mu.Lock()
	for {
		if cache.value != nil {
			value := cache.value
			if s.now().Before(cache.refreshedAt.Add(usageOverviewCacheTTL)) {
				cache.mu.Unlock()
				return value, nil
			}
			if !cache.refreshing {
				cache.refreshing = true
				cache.ready = make(chan struct{})
				go s.refreshUsageOverviewAll()
			}
			cache.mu.Unlock()
			return value, nil
		}

		if cache.refreshing {
			ready := cache.ready
			cache.mu.Unlock()
			<-ready
			cache.mu.Lock()
			continue
		}

		cache.refreshing = true
		cache.ready = make(chan struct{})
		cache.mu.Unlock()

		value, err := s.buildOverview(filter)
		cache.mu.Lock()
		if err == nil {
			cache.value = value
			cache.refreshedAt = s.now()
		}
		cache.refreshing = false
		close(cache.ready)
		cache.ready = nil
		cache.mu.Unlock()
		return value, err
	}
}

func (s *usageService) refreshUsageOverviewAll() {
	value, err := s.buildOverview(UsageFilter{Range: "all"})

	cache := &s.overviewAllCache
	cache.mu.Lock()
	if err == nil {
		cache.value = value
		cache.refreshedAt = s.now()
	}
	cache.refreshing = false
	close(cache.ready)
	cache.ready = nil
	cache.mu.Unlock()
}

func (s *usageService) buildUsageOverviewFromRepository(filter UsageFilter) (*UsageOverviewSnapshot, error) {
	overview, err := repository.BuildUsageOverviewWithFilter(s.db, repository.UsageQueryFilter{
		Range:     filter.Range,
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
	})
	if err != nil {
		return nil, err
	}
	return &UsageOverviewSnapshot{
		Usage: overview.Usage,
		Summary: UsageOverviewSummary{
			RequestCount:    overview.Summary.RequestCount,
			TokenCount:      overview.Summary.TokenCount,
			WindowMinutes:   overview.Summary.WindowMinutes,
			RPM:             overview.Summary.RPM,
			TPM:             overview.Summary.TPM,
			TotalCost:       overview.Summary.TotalCost,
			CostAvailable:   overview.Summary.CostAvailable,
			CachedTokens:    overview.Summary.CachedTokens,
			ReasoningTokens: overview.Summary.ReasoningTokens,
		},
		Series:       mapUsageOverviewSeries(overview.Series),
		HourlySeries: mapUsageOverviewSeries(overview.HourlySeries),
		DailySeries:  mapUsageOverviewSeries(overview.DailySeries),
		Health: UsageOverviewHealth{
			TotalSuccess:  overview.Health.TotalSuccess,
			TotalFailure:  overview.Health.TotalFailure,
			SuccessRate:   overview.Health.SuccessRate,
			Rows:          overview.Health.Rows,
			Columns:       overview.Health.Columns,
			BucketSeconds: overview.Health.BucketSeconds,
			WindowStart:   overview.Health.WindowStart,
			WindowEnd:     overview.Health.WindowEnd,
			BlockDetails: func() []UsageOverviewHealthBlock {
				blocks := make([]UsageOverviewHealthBlock, 0, len(overview.Health.BlockDetails))
				for _, block := range overview.Health.BlockDetails {
					blocks = append(blocks, UsageOverviewHealthBlock{
						StartTime: block.StartTime,
						EndTime:   block.EndTime,
						Success:   block.Success,
						Failure:   block.Failure,
						Rate:      block.Rate,
					})
				}
				return blocks
			}(),
		},
	}, nil
}

func mapUsageOverviewSeries(series repository.UsageOverviewSeriesRecord) UsageOverviewSeries {
	models := make(map[string]UsageOverviewSeries, len(series.Models))
	for model, modelSeries := range series.Models {
		models[model] = mapUsageOverviewSeries(modelSeries)
	}
	return UsageOverviewSeries{
		Requests:        series.Requests,
		Tokens:          series.Tokens,
		RPM:             series.RPM,
		TPM:             series.TPM,
		Cost:            series.Cost,
		InputTokens:     series.InputTokens,
		OutputTokens:    series.OutputTokens,
		CachedTokens:    series.CachedTokens,
		ReasoningTokens: series.ReasoningTokens,
		Models:          models,
	}
}

func (s *usageService) ListUsageEvents(ctx context.Context, filter UsageFilter) (*UsageEventsPage, error) {
	page, err := repository.ListUsageEventsWithFilter(dbWithContext(s.db, ctx), repository.UsageQueryFilter{
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
		Limit:     filter.Limit,
		Page:      filter.Page,
		PageSize:  filter.PageSize,
		Offset:    filter.Offset,
		Model:     filter.Model,
		Source:    filter.Source,
		Sources:   filter.Sources,
		AuthIndex: filter.AuthIndex,
		AuthType:  filter.AuthType,
		Provider:  filter.Provider,
		Result:    filter.Result,
	})
	if err != nil {
		return nil, err
	}
	result := make([]UsageEventRecord, 0, len(page.Events))
	for _, row := range page.Events {
		result = append(result, UsageEventRecord{
			ID:              row.ID,
			Timestamp:       row.Timestamp,
			APIGroupKey:     row.APIGroupKey,
			Model:           row.Model,
			AuthType:        row.AuthType,
			Provider:        row.Provider,
			Source:          row.Source,
			AuthIndex:       row.AuthIndex,
			Failed:          row.Failed,
			LatencyMS:       row.LatencyMS,
			InputTokens:     row.InputTokens,
			OutputTokens:    row.OutputTokens,
			ReasoningTokens: row.ReasoningTokens,
			CachedTokens:    row.CachedTokens,
			TotalTokens:     row.TotalTokens,
		})
	}
	return &UsageEventsPage{Events: result, Models: page.Models, Sources: page.Sources, TotalCount: page.TotalCount, Page: page.Page, PageSize: page.PageSize, TotalPages: page.TotalPages}, nil
}

func (s *usageService) ListUsageEventFilterOptions(ctx context.Context, filter UsageFilter) (*UsageEventFilterOptions, error) {
	loader := s.loadFilterOptions
	if loader == nil {
		loader = s.loadUsageEventFilterOptionsFromRepository
	}
	if filter.StartTime != nil || filter.EndTime != nil {
		return loader(ctx, filter)
	}

	cache := &s.filterOptionsCache
	cache.mu.Lock()
	for {
		if cache.value != nil && s.now().Before(cache.refreshedAt.Add(usageOverviewCacheTTL)) {
			value := cache.value
			cache.mu.Unlock()
			return value, nil
		}
		if cache.refreshing {
			ready := cache.ready
			cache.mu.Unlock()
			if ctx != nil {
				select {
				case <-ready:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				<-ready
			}
			cache.mu.Lock()
			continue
		}

		cache.refreshing = true
		cache.ready = make(chan struct{})
		cache.mu.Unlock()

		value, err := loader(ctx, filter)
		cache.mu.Lock()
		if err == nil {
			cache.value = value
			cache.refreshedAt = s.now()
		}
		cache.refreshing = false
		close(cache.ready)
		cache.ready = nil
		cache.mu.Unlock()
		return value, err
	}
}

func (s *usageService) loadUsageEventFilterOptionsFromRepository(ctx context.Context, filter UsageFilter) (*UsageEventFilterOptions, error) {
	options, err := repository.ListUsageEventModelOptionsWithFilter(dbWithContext(s.db, ctx), repository.UsageQueryFilter{
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
	})
	if err != nil {
		return nil, err
	}
	return &UsageEventFilterOptions{Models: options.Models, Sources: options.Sources}, nil
}

func (s *usageService) ListUsageCredentialStats(ctx context.Context, filter UsageFilter) ([]UsageCredentialStat, error) {
	rows, err := repository.ListUsageCredentialStatsWithFilter(dbWithContext(s.db, ctx), repository.UsageQueryFilter{
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
	})
	if err != nil {
		return nil, err
	}
	result := make([]UsageCredentialStat, 0, len(rows))
	for _, row := range rows {
		result = append(result, UsageCredentialStat{
			Source:       row.Source,
			AuthIndex:    row.AuthIndex,
			Failed:       row.Failed,
			RequestCount: row.RequestCount,
		})
	}
	return result, nil
}

func (s *usageService) GetUsageAnalysis(_ context.Context, filter UsageFilter) (*UsageAnalysisSnapshot, error) {
	if filter.Range != "all" || filter.StartTime != nil || filter.EndTime != nil {
		return s.buildAnalysisOrDefault(filter)
	}

	cache := &s.analysisAllCache
	cache.mu.Lock()
	for {
		if cache.value != nil {
			value := cache.value
			if s.now().Before(cache.refreshedAt.Add(usageOverviewCacheTTL)) {
				cache.mu.Unlock()
				return value, nil
			}
			if !cache.refreshing {
				cache.refreshing = true
				cache.ready = make(chan struct{})
				go s.refreshUsageAnalysisAll()
			}
			cache.mu.Unlock()
			return value, nil
		}

		if cache.refreshing {
			ready := cache.ready
			cache.mu.Unlock()
			<-ready
			cache.mu.Lock()
			continue
		}

		cache.refreshing = true
		cache.ready = make(chan struct{})
		cache.mu.Unlock()

		value, err := s.buildAnalysisOrDefault(filter)
		cache.mu.Lock()
		if err == nil {
			cache.value = value
			cache.refreshedAt = s.now()
		}
		cache.refreshing = false
		close(cache.ready)
		cache.ready = nil
		cache.mu.Unlock()
		return value, err
	}
}

func (s *usageService) refreshUsageAnalysisAll() {
	value, err := s.buildAnalysisOrDefault(UsageFilter{Range: "all"})

	cache := &s.analysisAllCache
	cache.mu.Lock()
	if err == nil {
		cache.value = value
		cache.refreshedAt = s.now()
	}
	cache.refreshing = false
	close(cache.ready)
	cache.ready = nil
	cache.mu.Unlock()
}

func (s *usageService) buildAnalysisOrDefault(filter UsageFilter) (*UsageAnalysisSnapshot, error) {
	if s.buildAnalysis != nil {
		return s.buildAnalysis(filter)
	}
	return s.buildUsageAnalysisFromRepository(filter)
}

func (s *usageService) buildUsageAnalysisFromRepository(filter UsageFilter) (*UsageAnalysisSnapshot, error) {
	apiRows, modelRows, err := repository.ListUsageAnalysisWithFilter(s.db, repository.UsageQueryFilter{
		Range:     filter.Range,
		StartTime: filter.StartTime,
		EndTime:   filter.EndTime,
	})
	if err != nil {
		return nil, err
	}

	apis := make([]UsageAnalysisAPIStat, 0, len(apiRows))
	for _, row := range apiRows {
		models := make([]UsageAnalysisModelStat, 0, len(row.Models))
		for _, model := range row.Models {
			models = append(models, UsageAnalysisModelStat{
				Model:              model.Model,
				TotalRequests:      model.TotalRequests,
				SuccessCount:       model.SuccessCount,
				FailureCount:       model.FailureCount,
				TotalTokens:        model.TotalTokens,
				InputTokens:        model.InputTokens,
				OutputTokens:       model.OutputTokens,
				ReasoningTokens:    model.ReasoningTokens,
				CachedTokens:       model.CachedTokens,
				TotalLatencyMS:     model.TotalLatencyMS,
				LatencySampleCount: model.LatencySampleCount,
			})
		}
		apis = append(apis, UsageAnalysisAPIStat{
			APIKey:          row.APIGroupKey,
			DisplayName:     row.DisplayName,
			TotalRequests:   row.TotalRequests,
			SuccessCount:    row.SuccessCount,
			FailureCount:    row.FailureCount,
			TotalTokens:     row.TotalTokens,
			InputTokens:     row.InputTokens,
			OutputTokens:    row.OutputTokens,
			ReasoningTokens: row.ReasoningTokens,
			CachedTokens:    row.CachedTokens,
			Models:          models,
		})
	}

	models := make([]UsageAnalysisModelStat, 0, len(modelRows))
	for _, row := range modelRows {
		models = append(models, UsageAnalysisModelStat{
			Model:              row.Model,
			TotalRequests:      row.TotalRequests,
			SuccessCount:       row.SuccessCount,
			FailureCount:       row.FailureCount,
			TotalTokens:        row.TotalTokens,
			InputTokens:        row.InputTokens,
			OutputTokens:       row.OutputTokens,
			ReasoningTokens:    row.ReasoningTokens,
			CachedTokens:       row.CachedTokens,
			TotalLatencyMS:     row.TotalLatencyMS,
			LatencySampleCount: row.LatencySampleCount,
		})
	}

	return &UsageAnalysisSnapshot{APIs: apis, Models: models}, nil
}
