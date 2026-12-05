package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

var errUncapturedPROverridePublicationChanged = errors.New("pull request size limit override changed before publication")

// A full review without a captured assessment still needs to check its PR
// grant under the same GitHub publication lock used by restore.
func validateUncapturedPROverridePublication(ctx context.Context, lockDB db.DBTX, job runCodeReviewPayload) (codereviewsvc.SubmitReviewResult, bool, error) {
	var result codereviewsvc.SubmitReviewResult
	reviews := db.NewCodeReviewStore(lockDB)
	current, err := reviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return result, false, err
	}
	if current.PullRequestID != job.PullRequestID || current.RepositoryID != job.RepositoryID {
		return result, false, errors.New("review session does not match publication target")
	}
	if current.GitHubReviewID != nil {
		return codereviewsvc.SubmitReviewResult{
			ID: *current.GitHubReviewID, URL: stringPtrValue(current.GitHubReviewURL),
			Body: stringPtrValue(current.FinalReviewBody),
		}, true, nil
	}
	if current.Status != models.CodeReviewSessionStatusRunning {
		return result, false, errCodeReviewPublicationSuperseded
	}
	tx, ok := lockDB.(pgx.Tx)
	if !ok {
		return result, false, errors.New("review publication lock did not provide a transaction")
	}
	schedule, err := db.NewCodeReviewScheduleStore(tx).Get(ctx, job.OrgID, job.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !schedule.SizeLimitsOverridden {
		return result, false, errUncapturedPROverridePublicationChanged
	}
	if err != nil {
		return result, false, err
	}
	policy, err := reviews.ResolvePolicy(ctx, job.OrgID)
	if err != nil {
		return result, false, err
	}
	if !policy.Config.RiskPolicy.AllowSizeLimitOverride {
		return result, false, errUncapturedPROverridePublicationChanged
	}
	return result, false, nil
}

// Use the existing durable current-input recovery after releasing the
// publication lock. A transient handoff error leaves the original job
// responsible for retrying instead of acknowledging an active review.
func replaceUncapturedPROverrideReview(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata) error {
	pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		return capturedIdentityHandoffRetry(fmt.Errorf("load pull request for size limit override replacement: %w", err))
	}
	captured := codereviewsvc.AssessmentInputCaptureResult{
		PullRequest: pr,
		Snapshot: ghservice.CodeReviewPullRequestSnapshot{
			Number: pr.GitHubPRNumber, HTMLURL: pr.GitHubPRURL, Title: pr.Title, AuthorLogin: job.PullRequestAuthor,
			HeadSHA: job.HeadSHA, BaseSHA: metadata.BaseSHA, FromFork: job.FromFork,
		},
	}
	if err := supersedeCodeReviewForCapturedIdentity(ctx, stores, services, *zerolog.Ctx(ctx), job, metadata, captured, &fullAssessmentQueuedIdentityChanged{Fields: []string{"pr_size_limit_override"}}); err != nil {
		return err
	}
	return errCodeReviewPublicationSuperseded
}
