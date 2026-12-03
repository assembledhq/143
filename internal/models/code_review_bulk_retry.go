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
// inside the selection window, joined with the mirror facts the retry service
// checks. The mirror can lag GitHub, so eligibility derived from it is a
// prediction; the retry itself refreshes the pull request first.
type CodeReviewRetryCandidate struct {
	CodeReviewSessionMetadata
	GitHubRepo          string            `db:"github_repo"`
	GitHubPRNumber      int               `db:"github_pr_number"`
	PullRequestStatus   PullRequestStatus `db:"pull_request_status"`
	CurrentHeadSHA      *string           `db:"current_head_sha"`
	HasNewerAttempt     bool              `db:"has_newer_attempt"`
	PullRequestApproved bool              `db:"pull_request_approved"`
}
