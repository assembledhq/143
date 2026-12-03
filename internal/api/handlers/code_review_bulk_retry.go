package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
)

const (
	codeReviewBulkRetryDefaultLimit   = 25
	codeReviewBulkRetryMaxLimit       = 50
	codeReviewBulkRetryMaxWindow      = 31 * 24 * time.Hour
	codeReviewBulkRetryMaxReasonChars = 200
	codeReviewBulkRetryMaxBodyBytes   = 16 << 10
	// The API server's WriteTimeout is 15s. Stop starting new retries well
	// before it so the page, including the last in-flight retry, still answers.
	codeReviewBulkRetryTimeBudget = 8 * time.Second
	codeReviewBulkRetryDelay      = 250 * time.Millisecond
)

type codeReviewBulkRetryService interface {
	BulkRetryReviews(ctx context.Context, input codereviewsvc.BulkRetryInput) (codereviewsvc.BulkRetryResult, error)
}

func (h *CodeReviewHandler) SetBulkRetryService(service codeReviewBulkRetryService) {
	h.bulkRetryService = service
}

type codeReviewBulkRetryRequest struct {
	CreatedAfter   *time.Time `json:"created_after"`
	CreatedBefore  *time.Time `json:"created_before"`
	StatusCodes    []string   `json:"status_codes"`
	ReasonContains string     `json:"reason_contains"`
	TriggerSource  string     `json:"trigger_source"`
	Limit          int        `json:"limit"`
	Cursor         string     `json:"cursor"`
	Execute        bool       `json:"execute"`
}

type codeReviewBulkRetrySummary struct {
	Eligible     int `json:"eligible"`
	Skipped      int `json:"skipped"`
	Started      int `json:"started"`
	Conflict     int `json:"conflict"`
	Error        int `json:"error"`
	NotAttempted int `json:"not_attempted"`
}

type codeReviewBulkRetryResponse struct {
	Execute    bool                              `json:"execute"`
	Items      []codereviewsvc.BulkRetryItem     `json:"items"`
	Summary    codeReviewBulkRetrySummary        `json:"summary"`
	Done       bool                              `json:"done"`
	NextCursor *string                           `json:"next_cursor"`
	StopReason codereviewsvc.BulkRetryStopReason `json:"stop_reason,omitempty"`
}

// BulkRetry lists, and optionally retries, the latest retryable failed code
// review per pull request in a time window. It is a dry run unless execute is
// true. Each call handles one bounded page so it finishes inside the server
// write timeout; callers repeat with next_cursor until done is true.
func (h *CodeReviewHandler) BulkRetry(w http.ResponseWriter, r *http.Request) {
	if h.bulkRetryService == nil {
		writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_RETRY_UNAVAILABLE", "code review bulk retry is unavailable")
		return
	}
	var req codeReviewBulkRetryRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, codeReviewBulkRetryMaxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid bulk retry body", err)
		return
	}
	filter, err := parseCodeReviewBulkRetryFilter(req)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BULK_RETRY_FILTER", err.Error())
		return
	}

	result, err := h.bulkRetryService.BulkRetryReviews(r.Context(), codereviewsvc.BulkRetryInput{
		OrgID:    middleware.OrgIDFromContext(r.Context()),
		Filter:   filter,
		Execute:  req.Execute,
		Deadline: time.Now().Add(codeReviewBulkRetryTimeBudget),
		Delay:    codeReviewBulkRetryDelay,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_BULK_RETRY_FAILED", "failed to select code reviews for retry", err)
		return
	}

	response := codeReviewBulkRetryResponse{
		Execute:    req.Execute,
		Items:      result.Items,
		Done:       result.Done,
		StopReason: result.StopReason,
	}
	if response.Items == nil {
		response.Items = []codereviewsvc.BulkRetryItem{}
	}
	if result.Next != nil {
		cursor := encodeCursor(result.Next.CreatedAt, result.Next.MetadataID.String())
		response.NextCursor = &cursor
	}
	logger := zerolog.Ctx(r.Context())
	for _, item := range result.Items {
		switch item.Outcome {
		case codereviewsvc.BulkRetryOutcomeEligible:
			response.Summary.Eligible++
		case codereviewsvc.BulkRetryOutcomeSkipped:
			response.Summary.Skipped++
		case codereviewsvc.BulkRetryOutcomeStarted:
			response.Summary.Started++
		case codereviewsvc.BulkRetryOutcomeConflict:
			response.Summary.Conflict++
		case codereviewsvc.BulkRetryOutcomeError:
			response.Summary.Error++
			logger.Warn().Str("session_id", item.SessionID.String()).Str("error", item.Error).Msg("code review bulk retry item failed")
		case codereviewsvc.BulkRetryOutcomeNotAttempted:
			response.Summary.NotAttempted++
		}
		if item.Retry == nil {
			continue
		}
		dispatchStatus := "queued"
		if item.Outcome != codereviewsvc.BulkRetryOutcomeStarted {
			dispatchStatus = "dispatch_failed"
		}
		h.emitRetryAuditWithDetails(r, *item.Retry, dispatchStatus, map[string]any{"bulk": true})
	}
	if result.RetryAfter != nil {
		seconds := int64((*result.RetryAfter + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[codeReviewBulkRetryResponse]{Data: response})
}

func parseCodeReviewBulkRetryFilter(req codeReviewBulkRetryRequest) (models.CodeReviewRetryCandidateFilter, error) {
	if req.CreatedAfter == nil || req.CreatedBefore == nil {
		return models.CodeReviewRetryCandidateFilter{}, errors.New("created_after and created_before are required")
	}
	if !req.CreatedBefore.After(*req.CreatedAfter) {
		return models.CodeReviewRetryCandidateFilter{}, errors.New("created_before must be after created_after")
	}
	if req.CreatedBefore.Sub(*req.CreatedAfter) > codeReviewBulkRetryMaxWindow {
		return models.CodeReviewRetryCandidateFilter{}, errors.New("the selection window must be 31 days or shorter")
	}
	filter := models.CodeReviewRetryCandidateFilter{
		CreatedAfter:   req.CreatedAfter.UTC(),
		CreatedBefore:  req.CreatedBefore.UTC(),
		ReasonContains: strings.TrimSpace(req.ReasonContains),
		Limit:          req.Limit,
	}
	if len(filter.ReasonContains) > codeReviewBulkRetryMaxReasonChars {
		return models.CodeReviewRetryCandidateFilter{}, errors.New("reason_contains must be 200 characters or fewer")
	}
	switch {
	case filter.Limit == 0:
		filter.Limit = codeReviewBulkRetryDefaultLimit
	case filter.Limit < 0 || filter.Limit > codeReviewBulkRetryMaxLimit:
		return models.CodeReviewRetryCandidateFilter{}, errors.New("limit must be between 1 and 50")
	}
	for _, raw := range req.StatusCodes {
		code := models.CodeReviewStatusCode(strings.TrimSpace(raw))
		if err := code.Validate(); err != nil {
			return models.CodeReviewRetryCandidateFilter{}, errors.New("status_codes contains an unknown status code")
		}
		filter.StatusCodes = append(filter.StatusCodes, code)
	}
	if source := strings.TrimSpace(req.TriggerSource); source != "" {
		triggerSource := models.CodeReviewTriggerSource(source)
		if err := triggerSource.Validate(); err != nil {
			return models.CodeReviewRetryCandidateFilter{}, errors.New("trigger_source is not a known trigger source")
		}
		filter.TriggerSource = &triggerSource
	}
	if req.Cursor != "" {
		createdAt, rawID, err := decodeCursor(req.Cursor)
		if err != nil {
			return models.CodeReviewRetryCandidateFilter{}, errors.New("cursor is invalid")
		}
		id, err := uuid.Parse(rawID)
		if err != nil {
			return models.CodeReviewRetryCandidateFilter{}, errors.New("cursor is invalid")
		}
		filter.AfterCreatedAt = &createdAt
		filter.AfterID = &id
	}
	return filter, nil
}
