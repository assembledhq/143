package models

import (
	"time"

	"github.com/google/uuid"
)

// CodeReviewRetryCandidateFilter selects failed code review attempts for a
// bulk retry. Every field narrows the selection; the window bounds apply to the
// failed attempt's created_at and are required.
type CodeReviewRetryCandidateFilter struct {
	CreatedAfter   time.Time
	CreatedBefore  time.Time
	StatusCodes    []CodeReviewStatusCode
	ReasonContains string
	TriggerSource  *CodeReviewTriggerSource
	// AfterCreatedAt/AfterID resume a previous page. Both are set or neither.
	AfterCreatedAt *time.Time
	AfterID        *uuid.UUID
	Limit          int
}

// CodeReviewRetryCandidate is the latest failed attempt for one pull request
// inside the selection window, joined with pull request mirror facts and policy
// enablement at selection time. The retry refreshes the pull request and
// checks the current policy before creating a replacement.
type CodeReviewRetryCandidate struct {
	CodeReviewSessionMetadata
	GitHubRepo          string            `db:"github_repo"`
	GitHubPRNumber      int               `db:"github_pr_number"`
	PullRequestStatus   PullRequestStatus `db:"pull_request_status"`
	CurrentHeadSHA      *string           `db:"current_head_sha"`
	HasNewerAttempt     bool              `db:"has_newer_attempt"`
	PolicyDisabled      bool              `db:"policy_disabled"`
	PullRequestApproved bool              `db:"pull_request_approved"`
}
