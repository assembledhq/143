package codereview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
)

// RetryCandidateStore selects failed attempts for a bulk retry. Every query is
// scoped to one organization.
type RetryCandidateStore interface {
	ListRetryCandidates(ctx context.Context, orgID uuid.UUID, filter models.CodeReviewRetryCandidateFilter) ([]models.CodeReviewRetryCandidate, error)
}

// SetRetryCandidateStore enables BulkRetryReviews.
func (s *Service) SetRetryCandidateStore(store RetryCandidateStore) {
	s.retryCandidates = store
}

// BulkRetryOutcome is the per-attempt result of a bulk retry page.
type BulkRetryOutcome string

const (
	// BulkRetryOutcomeEligible is a dry-run prediction that the retry service
	// would accept the attempt.
	BulkRetryOutcomeEligible BulkRetryOutcome = "eligible"
	// BulkRetryOutcomeSkipped means the retry service would reject the
	// attempt; no retry was attempted. SkipReason carries the conflict code.
	// Execution skips only on the review's own state (superseded, not
	// retryable, newer attempt, approval); pull request state is checked live.
	BulkRetryOutcomeSkipped BulkRetryOutcome = "skipped"
	// BulkRetryOutcomeStarted means a replacement attempt was queued.
	BulkRetryOutcomeStarted BulkRetryOutcome = "started"
	// BulkRetryOutcomeConflict means the retry service refused the attempt.
	BulkRetryOutcomeConflict BulkRetryOutcome = "conflict"
	// BulkRetryOutcomeError means the retry failed unexpectedly.
	BulkRetryOutcomeError BulkRetryOutcome = "error"
	// BulkRetryOutcomeNotAttempted means the page stopped before reaching the
	// attempt. The returned cursor resumes at or before it.
	BulkRetryOutcomeNotAttempted BulkRetryOutcome = "not_attempted"
)

// BulkRetryStopReason explains why an execute page ended before its last
// eligible attempt.
type BulkRetryStopReason string

const (
	BulkRetryStopTimeBudget  BulkRetryStopReason = "time_budget"
	BulkRetryStopCapacity    BulkRetryStopReason = "capacity_unavailable"
	BulkRetryStopRateLimited BulkRetryStopReason = "rate_limited"
	BulkRetryStopCancelled   BulkRetryStopReason = "cancelled"
)

// RetryReviewConflictIneligible is reported when the scheduled retry path
// finds the live pull request ineligible for review (for example, closed on
// GitHub before the mirror caught up).
const RetryReviewConflictIneligible RetryReviewConflictCode = "ineligible"

// BulkRetryInput selects one page of failed attempts and optionally retries the
// eligible ones. Execute=false is a dry run that never writes.
type BulkRetryInput struct {
	OrgID   uuid.UUID
	Filter  models.CodeReviewRetryCandidateFilter
	Execute bool
	// Deadline stops new retries from starting once passed. Retries already in
	// flight finish. A zero deadline imposes no budget.
	Deadline time.Time
	// Delay is the pause between consecutive retries in one page.
	Delay time.Duration
}

// BulkRetryCursor is the position after the last attempt a page settled.
type BulkRetryCursor struct {
	CreatedAt  time.Time
	MetadataID uuid.UUID
}

type BulkRetryItem struct {
	MetadataID     uuid.UUID                      `json:"metadata_id"`
	SessionID      uuid.UUID                      `json:"session_id"`
	PullRequestID  uuid.UUID                      `json:"pull_request_id"`
	GitHubRepo     string                         `json:"github_repo"`
	GitHubPRNumber int                            `json:"github_pr_number"`
	HeadSHA        string                         `json:"head_sha"`
	TriggerSource  models.CodeReviewTriggerSource `json:"trigger_source"`
	StatusCode     *models.CodeReviewStatusCode   `json:"status_code,omitempty"`
	StatusMessage  *string                        `json:"status_message,omitempty"`
	FailureReason  *string                        `json:"failure_reason,omitempty"`
	FailedAt       time.Time                      `json:"failed_at"`
	Outcome        BulkRetryOutcome               `json:"outcome"`
	SkipReason     RetryReviewConflictCode        `json:"skip_reason,omitempty"`
	ConflictCode   RetryReviewConflictCode        `json:"conflict_code,omitempty"`
	Error          string                         `json:"error,omitempty"`
	// Retry identifies the replacement attempt. It is also set on an error
	// when the service created a replacement before dispatch failed, so the
	// caller can audit it the same way as the single retry endpoint.
	Retry *RetryReviewResult `json:"retry,omitempty"`
}

type BulkRetryResult struct {
	Items []BulkRetryItem
	// Done is true when the selection is exhausted and nothing was left
	// unattempted. Otherwise Next resumes the selection; a nil Next with
	// Done=false means restart from the beginning of the window.
	Done       bool
	Next       *BulkRetryCursor
	StopReason BulkRetryStopReason
	RetryAfter *time.Duration
}

type bulkRetryFunc func(context.Context, RetryReviewInput) (RetryReviewResult, error)

// BulkRetryReviews lists one page of failed attempts and, when Execute is set,
// retries the predicted-eligible ones sequentially through RetryReview, so
// every retry passes the same guards as the single retry endpoint.
func (s *Service) BulkRetryReviews(ctx context.Context, input BulkRetryInput) (BulkRetryResult, error) {
	if s.retryCandidates == nil {
		return BulkRetryResult{}, fmt.Errorf("code review bulk retry dependencies are unavailable")
	}
	return runBulkRetry(ctx, s.retryCandidates, s.RetryReview, input, time.Now)
}

func runBulkRetry(ctx context.Context, store RetryCandidateStore, retry bulkRetryFunc, input BulkRetryInput, now func() time.Time) (BulkRetryResult, error) {
	if input.OrgID == uuid.Nil {
		return BulkRetryResult{}, fmt.Errorf("org_id is required")
	}
	if input.Filter.Limit <= 0 {
		return BulkRetryResult{}, fmt.Errorf("limit must be positive")
	}
	pageSize := input.Filter.Limit
	filter := input.Filter
	filter.Limit = pageSize + 1
	candidates, err := store.ListRetryCandidates(ctx, input.OrgID, filter)
	if err != nil {
		return BulkRetryResult{}, err
	}
	hasMore := len(candidates) > pageSize
	if hasMore {
		candidates = candidates[:pageSize]
	}

	var start *BulkRetryCursor
	if input.Filter.AfterCreatedAt != nil && input.Filter.AfterID != nil {
		start = &BulkRetryCursor{CreatedAt: *input.Filter.AfterCreatedAt, MetadataID: *input.Filter.AfterID}
	}
	result := BulkRetryResult{Items: make([]BulkRetryItem, 0, len(candidates))}
	// settled is the last index whose outcome is final for this selection; the
	// next page resumes after it. Attempts after a stop are left unsettled.
	settled := -1
	attempted := false
	for i, candidate := range candidates {
		item := newBulkRetryItem(candidate)
		item.SkipReason = predictRetrySkip(candidate)
		if input.Execute && mirrorOnlyRetrySkip(item.SkipReason) {
			// The mirror can lag a reopen or push. Execution lets RetryReview
			// refresh the pull request and decide these from live state.
			item.SkipReason = ""
		}
		switch {
		case item.SkipReason != "":
			item.Outcome = BulkRetryOutcomeSkipped
		case !input.Execute:
			item.Outcome = BulkRetryOutcomeEligible
		case result.StopReason != "":
			item.Outcome = BulkRetryOutcomeNotAttempted
		default:
			stop := executeBulkRetryItem(ctx, retry, input, now, attempted, &item)
			attempted = attempted || item.Outcome != BulkRetryOutcomeNotAttempted
			if stop != nil {
				result.StopReason = stop.reason
				result.RetryAfter = stop.retryAfter
			}
		}
		if result.StopReason == "" {
			settled = i
		}
		result.Items = append(result.Items, item)
	}

	switch {
	case settled >= 0:
		last := candidates[settled]
		result.Next = &BulkRetryCursor{CreatedAt: last.CreatedAt, MetadataID: last.ID}
	default:
		result.Next = start
	}
	result.Done = result.StopReason == "" && !hasMore
	if result.Done {
		result.Next = nil
	}
	return result, nil
}

type bulkRetryStop struct {
	reason     BulkRetryStopReason
	retryAfter *time.Duration
}

// executeBulkRetryItem retries one eligible attempt and records its outcome. A
// non-nil stop ends the page; the stopping item itself stays unsettled so the
// next page retries it.
func executeBulkRetryItem(ctx context.Context, retry bulkRetryFunc, input BulkRetryInput, now func() time.Time, attempted bool, item *BulkRetryItem) *bulkRetryStop {
	if attempted && input.Delay > 0 {
		if err := sleepContext(ctx, input.Delay); err != nil {
			item.Outcome = BulkRetryOutcomeNotAttempted
			return &bulkRetryStop{reason: BulkRetryStopCancelled}
		}
	}
	if ctx.Err() != nil {
		item.Outcome = BulkRetryOutcomeNotAttempted
		return &bulkRetryStop{reason: BulkRetryStopCancelled}
	}
	if !input.Deadline.IsZero() && !now().Before(input.Deadline) {
		item.Outcome = BulkRetryOutcomeNotAttempted
		return &bulkRetryStop{reason: BulkRetryStopTimeBudget}
	}

	retried, err := retry(ctx, RetryReviewInput{OrgID: input.OrgID, SessionID: item.SessionID})
	if retried.SessionID != uuid.Nil {
		item.Retry = &retried
	}
	if err == nil {
		item.Outcome = BulkRetryOutcomeStarted
		return nil
	}

	var conflict *RetryReviewConflictError
	switch {
	case errors.As(err, &conflict):
		item.Outcome = BulkRetryOutcomeConflict
		item.ConflictCode = conflict.Code
		if conflict.Code == RetryReviewConflictCapacity {
			return &bulkRetryStop{reason: BulkRetryStopCapacity}
		}
		return nil
	case errors.Is(err, ErrReviewIneligible):
		item.Outcome = BulkRetryOutcomeConflict
		item.ConflictCode = RetryReviewConflictIneligible
		return nil
	}
	item.Outcome = BulkRetryOutcomeError
	item.Error = err.Error()
	if classification := ghservice.ClassifyRetry(err, now()); classification.RateLimited {
		return &bulkRetryStop{reason: BulkRetryStopRateLimited, retryAfter: classification.RetryAfter}
	}
	if ctx.Err() != nil {
		return &bulkRetryStop{reason: BulkRetryStopCancelled}
	}
	return nil
}

// predictRetrySkip mirrors RetryReview's guards using the mirror facts joined
// by ListRetryCandidates. It shares validateRetrySource with the service, so
// source-state rules cannot drift; the pull request checks use the mirror,
// which the live retry refreshes before deciding.
func predictRetrySkip(candidate models.CodeReviewRetryCandidate) RetryReviewConflictCode {
	if err := validateRetrySource(candidate.CodeReviewSessionMetadata); err != nil {
		var conflict *RetryReviewConflictError
		if errors.As(err, &conflict) {
			return conflict.Code
		}
		return RetryReviewConflictNotRetryable
	}
	if candidate.PullRequestApproved {
		return RetryReviewConflictCompleted
	}
	if candidate.HasNewerAttempt {
		return RetryReviewConflictNewerAttempt
	}
	if candidate.PullRequestStatus != models.PullRequestStatusOpen {
		return RetryReviewConflictPRClosed
	}
	currentHead := ""
	if candidate.CurrentHeadSHA != nil {
		currentHead = strings.TrimSpace(*candidate.CurrentHeadSHA)
	}
	if currentHead == "" || currentHead != strings.TrimSpace(candidate.HeadSHA) {
		return RetryReviewConflictHeadChanged
	}
	return ""
}

// mirrorOnlyRetrySkip reports skip reasons predicted from the pull request
// mirror rather than from the review's own durable state.
func mirrorOnlyRetrySkip(code RetryReviewConflictCode) bool {
	return code == RetryReviewConflictPRClosed || code == RetryReviewConflictHeadChanged
}

func newBulkRetryItem(candidate models.CodeReviewRetryCandidate) BulkRetryItem {
	return BulkRetryItem{
		MetadataID:     candidate.ID,
		SessionID:      candidate.SessionID,
		PullRequestID:  candidate.PullRequestID,
		GitHubRepo:     candidate.GitHubRepo,
		GitHubPRNumber: candidate.GitHubPRNumber,
		HeadSHA:        candidate.HeadSHA,
		TriggerSource:  candidate.TriggerSource,
		StatusCode:     candidate.StatusCode,
		StatusMessage:  candidate.StatusMessage,
		FailureReason:  candidate.FailureReason,
		FailedAt:       candidate.CreatedAt,
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
