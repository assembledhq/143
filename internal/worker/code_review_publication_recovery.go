package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

var errCodeReviewPublicationPaused = errors.New("publication requires operator reconciliation")
var errCodeReviewParentCancelled = errors.New("parent code review session was cancelled before publication")

func stopUnsentStagedReviewIfParentCancelled(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest, assessment models.CodeReviewAssessment) error {
	cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr)
	if err != nil || !cancelled {
		return err
	}
	if stores.ThreadSendTx == nil {
		return fmt.Errorf("cancelled staged review settlement requires transaction support")
	}
	if err := db.NewCodeReviewScheduleStore(stores.ThreadSendTx).ReconcileTerminalReviews(ctx, job.OrgID, job.RepositoryID, job.PullRequestID); err != nil {
		return err
	}
	if err := settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, assessment); err != nil {
		return err
	}
	return errCodeReviewParentCancelled
}

func pauseExpiredCodeReviewPublication(ctx context.Context, stores *Stores, assessment models.CodeReviewAssessment) (bool, error) {
	if assessment.Status != models.CodeReviewAssessmentPublishing || assessment.PublicationState != models.CodeReviewPublicationUncertain {
		return false, nil
	}
	if assessment.FailureDetail != nil && strings.HasPrefix(*assessment.FailureDetail, "operator_reconciliation_required:") {
		return true, nil
	}
	if time.Since(assessment.CreatedAt) < db.CodeReviewPublicationReconciliationWindow {
		return false, nil
	}
	if hasAssessmentFormalApprovalNotAttempted(assessment) {
		pending, err := stores.CodeReviewAssessments.PrepareFinalApprovalRepair(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest)
		return !pending, err
	}
	return stores.CodeReviewAssessments.PauseExpiredPublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest)
}

// Recover before terminal metadata and changed-head exits. A confirmed review
// is a historical fact even when the PR moved or the controller exhausted its
// retries while waiting for runtime drain. Reuse its exact staged outcome.
func recoverStagedFullAssessment(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload) (bool, error) {
	if stores.CodeReviewAssessments == nil {
		return false, nil
	}
	a, err := stores.CodeReviewAssessments.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	retirementReason := fullAssessmentRetirementReason(nil, stringPtrValue(a.FailureDetail))
	ineligible := a.Status == models.CodeReviewAssessmentSuperseded && retirementReason != ""
	if !ineligible && (a.ResultOrigin == nil || (a.Status != models.CodeReviewAssessmentRunning && a.Status != models.CodeReviewAssessmentPublishing)) {
		return false, nil
	}
	if a.RepositoryID != job.RepositoryID || a.PullRequestID != job.PullRequestID || a.PolicyID != job.PolicyID || a.HeadSHA != job.HeadSHA || a.PublicationKey != job.OutputKey {
		return true, fmt.Errorf("staged assessment differs from original controller identity: %w", db.ErrCodeReviewAssessmentState)
	}
	metadata, err := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return true, err
	}
	if metadata.ID != job.MetadataID || metadata.ID != a.MetadataID || metadata.RepositoryID != a.RepositoryID || metadata.PullRequestID != a.PullRequestID || metadata.PolicyID != a.PolicyID || metadata.HeadSHA != a.HeadSHA || metadata.ReviewOutputKey != a.PublicationKey {
		return true, fmt.Errorf("staged metadata differs from original controller identity: %w", db.ErrCodeReviewAssessmentState)
	}
	if ineligible {
		if err := retireIneligibleFullReview(ctx, stores, services, job, &a.ID, retirementReason); err != nil {
			return true, err
		}
		return true, errCodeReviewPublicationSuperseded
	}
	// Terminal metadata's orphan repair normally runs after this early recovery
	// exit. A confirmed, reusable outcome must run that existing guarded path
	// first, then still prove complete runtime drain inside owner claiming.
	if a.CoverageComplete && a.PublicationState == models.CodeReviewPublicationConfirmed &&
		(metadata.Status == models.CodeReviewSessionStatusFailed || metadata.Status == models.CodeReviewSessionStatusStale || metadata.Status == models.CodeReviewSessionStatusCancelled) {
		if !confirmedFullAssessmentReceiptMatches(a, metadata) {
			return true, fmt.Errorf("confirmed assessment receipt differs from staged identity: %w", db.ErrCodeReviewAssessmentState)
		}
		if stores.ThreadSendTx == nil {
			return true, fmt.Errorf("confirmed assessment drain recovery requires a transaction")
		}
		if err := db.NewCodeReviewScheduleStore(stores.ThreadSendTx).ReconcileTerminalReviews(ctx, job.OrgID, job.RepositoryID, job.PullRequestID); err != nil {
			return true, err
		}
	}
	// A legacy receipt is a reason to look up the exact publication, not proof
	// of success. The publication callback performs only that read-only lookup.
	if metadata.GitHubReviewID == nil || hasAssessmentFormalApprovalNotAttempted(a) ||
		stringPtrValue(a.FailureDetail) == db.CodeReviewPublicationFormalApprovalRepairExpired {
		if paused, err := pauseExpiredCodeReviewPublication(ctx, stores, a); paused || err != nil {
			if paused && err == nil {
				return true, errCodeReviewPublicationPaused
			}
			return true, err
		}
	}
	return true, resumeStagedFullAssessment(ctx, stores, services, job, metadata, a, nil)
}

// The new terminal-thread recovery authority requires the exact saved receipt.
// Legacy and uncertain publication keep their existing reconciliation path.
func confirmedFullAssessmentReceiptMatches(a models.CodeReviewAssessment, metadata models.CodeReviewSessionMetadata) bool {
	if a.ReviewScope != models.CodeReviewScopeFull || a.Status != models.CodeReviewAssessmentPublishing ||
		a.ResultOrigin == nil || a.Decision == nil || a.Acceptable == nil || a.RenderedBody == nil || len(a.StructuredOutcome) == 0 ||
		a.GitHubReviewID == nil || a.SubmittedCommitSHA == nil || *a.SubmittedCommitSHA != a.HeadSHA {
		return false
	}
	var receipt struct {
		AssessmentID       string `json:"assessment_id"`
		InputDigest        string `json:"input_digest"`
		SubmittedCommitSHA string `json:"submitted_commit_sha"`
		GitHubReviewID     *int64 `json:"github_review_id"`
	}
	if err := json.Unmarshal(a.PublicationReceipt, &receipt); err != nil {
		return false
	}
	return receipt.AssessmentID == a.ID.String() && receipt.InputDigest == a.InputDigest &&
		receipt.SubmittedCommitSHA == a.HeadSHA && receipt.GitHubReviewID != nil && *receipt.GitHubReviewID == *a.GitHubReviewID &&
		(metadata.GitHubReviewID == nil || *metadata.GitHubReviewID == *a.GitHubReviewID)
}

// Called while holding the publication lock and job lease. The lock transaction
// rolls back on error, so persist an unsent outcome independently.
func reconcileRejectedCodeReviewPublication(ctx context.Context, stores *Stores, assessment models.CodeReviewAssessment, attemptStartedReserved bool, submitErr error) error {
	unsent := errors.Is(submitErr, codereviewsvc.ErrReviewPublicationRejected) || errors.Is(submitErr, codereviewsvc.ErrReviewPublicationNotAttempted)
	if !attemptStartedReserved || !unsent {
		return submitErr
	}
	// Preserve the result even if shutdown or the publication deadline cancels
	// the caller. Bound the write while the callback still owns the lease.
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := stores.CodeReviewAssessments.RestoreRejectedPublication(recoveryCtx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, submitErr.Error()); err != nil {
		return errors.Join(submitErr, fmt.Errorf("record unsent review publication: %w", err))
	}
	return submitErr
}
