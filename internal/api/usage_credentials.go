package api

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"cpa-usage-keeper/internal/models"
	"cpa-usage-keeper/internal/service"
	"github.com/gin-gonic/gin"
)

type usageCredentialsResponse struct {
	Credentials []usageCredentialPayload `json:"credentials"`
}

type usageCredentialPayload struct {
	Source       string `json:"source"`
	SourceType   string `json:"source_type,omitempty"`
	SourceKey    string `json:"source_key,omitempty"`
	SuccessCount int64  `json:"success_count"`
	FailureCount int64  `json:"failure_count"`
	TotalCount   int64  `json:"total_count"`
}

func registerUsageCredentialsRoute(
	router gin.IRoutes,
	usageProvider service.UsageProvider,
	usageIdentityProvider service.UsageIdentityProvider,
) {
	router.GET("/usage/credentials", func(c *gin.Context) {
		if usageProvider == nil {
			c.JSON(http.StatusOK, usageCredentialsResponse{Credentials: []usageCredentialPayload{}})
			return
		}

		filter, err := parseUsageFilterQuery(c.Request, time.Now().UTC())
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		identities, err := loadUsageResolutionData(c, usageIdentityProvider)
		if err != nil {
			writeInternalError(c, "load usage resolution data failed", err)
			return
		}

		// Serve range=all from pre-aggregated usage_identities to avoid scanning millions of usage_events rows.
		if filter.StartTime == nil && filter.EndTime == nil && hasAggregatedUsageIdentityStats(identities) {
			c.JSON(http.StatusOK, usageCredentialsResponse{Credentials: buildUsageCredentialsPayloadFromIdentities(identities)})
			return
		}

		rows, err := usageProvider.ListUsageCredentialStats(c.Request.Context(), filter)
		if err != nil {
			writeInternalError(c, "list usage credential stats failed", err)
			return
		}
		resolver := newUsageSourceResolver(identities)
		c.JSON(http.StatusOK, usageCredentialsResponse{Credentials: buildUsageCredentialsPayload(rows, resolver)})
	})
}

func buildUsageCredentialsPayload(rows []service.UsageCredentialStat, resolver usageSourceResolver) []usageCredentialPayload {
	if len(rows) == 0 {
		return []usageCredentialPayload{}
	}

	buckets := make(map[string]*usageCredentialPayload, len(rows))
	orderedKeys := make([]string, 0, len(rows))
	for _, row := range rows {
		resolved := resolver.resolve(row.Source, row.AuthIndex)
		bucketKey := resolved.SourceKey
		if bucketKey == "" {
			bucketKey = resolved.DisplayName
		}
		payload, ok := buckets[bucketKey]
		if !ok {
			payload = &usageCredentialPayload{
				Source:     resolved.DisplayName,
				SourceType: resolved.SourceType,
				SourceKey:  resolved.SourceKey,
			}
			buckets[bucketKey] = payload
			orderedKeys = append(orderedKeys, bucketKey)
		}
		if row.Failed {
			payload.FailureCount += row.RequestCount
		} else {
			payload.SuccessCount += row.RequestCount
		}
		payload.TotalCount = payload.SuccessCount + payload.FailureCount
	}

	result := make([]usageCredentialPayload, 0, len(orderedKeys))
	for _, key := range orderedKeys {
		result = append(result, *buckets[key])
	}
	sortUsageCredentialsPayload(result)
	return result
}

func hasAggregatedUsageIdentityStats(identities []models.UsageIdentity) bool {
	for _, item := range identities {
		if item.TotalRequests > 0 || item.SuccessCount > 0 || item.FailureCount > 0 {
			return true
		}
	}
	return false
}

func buildUsageCredentialsPayloadFromIdentities(identities []models.UsageIdentity) []usageCredentialPayload {
	if len(identities) == 0 {
		return []usageCredentialPayload{}
	}

	result := make([]usageCredentialPayload, 0, len(identities))
	for _, item := range identities {
		total := item.TotalRequests
		if total <= 0 {
			total = item.SuccessCount + item.FailureCount
		}
		if total <= 0 {
			continue
		}

		var resolved usageSourceResolution
		if item.AuthType == models.UsageIdentityAuthTypeAIProvider {
			resolved = usageSourceResolutionFromIdentity(item, item.Identity)
		} else {
			identityKey := strings.TrimSpace(item.Identity)
			sourceKey := "identity:" + uintToString(item.ID)
			if identityKey != "" {
				sourceKey = "auth:" + identityKey
			}
			resolved = usageSourceResolution{
				DisplayName: firstNonEmptyString(item.Name, identityKey, "-"),
				SourceType:  firstNonEmptyString(item.Type, item.Provider, item.AuthTypeName),
				SourceKey:   sourceKey,
			}
		}

		result = append(result, usageCredentialPayload{
			Source:       resolved.DisplayName,
			SourceType:   resolved.SourceType,
			SourceKey:    resolved.SourceKey,
			SuccessCount: item.SuccessCount,
			FailureCount: item.FailureCount,
			TotalCount:   total,
		})
	}
	sortUsageCredentialsPayload(result)
	return result
}

func sortUsageCredentialsPayload(rows []usageCredentialPayload) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].TotalCount != rows[j].TotalCount {
			return rows[i].TotalCount > rows[j].TotalCount
		}
		if rows[i].Source != rows[j].Source {
			return rows[i].Source < rows[j].Source
		}
		return rows[i].SourceKey < rows[j].SourceKey
	})
}
