package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/rs/zerolog"
)

var errLegacyPublicationRevalidate = errors.New("legacy publication retry needs current eligibility")
var errLegacyPublicationRestored = errors.New("unconfirmed legacy approval summary restored")

type legacyCodeReviewPublication struct {
	Request    codereviewsvc.SubmitReviewRequest
	Completion db.CompleteCodeReviewParams
}

type legacyCodeReviewReceiptReader interface {
	ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
}

func setCodeReviewCompletionReceipt(completion *db.CompleteCodeReviewParams, submission codeReviewSubmission) {
	completion.GitHubReviewID = submission.GitHubReviewID
	completion.GitHubReviewURL = submission.GitHubReviewURL
	if strings.TrimSpace(submission.FinalReviewBody) != "" {
		completion.FinalReviewBody = submission.FinalReviewBody
	}
}

func publishLegacyCodeReview(ctx context.Context, tx db.DBTX, stores *Stores, services *Services, job runCodeReviewPayload, request codereviewsvc.SubmitReviewRequest, completion db.CompleteCodeReviewParams) (result codereviewsvc.SubmitReviewResult, reconciled bool, err error) {
	jobID, hasJob := jobctx.JobIDFromContext(ctx)
	token, hasLease := jobctx.LockTokenFromContext(ctx)
	if !hasJob || !hasLease {
		return result, false, errors.New("legacy code review publication requires an active controller lease")
	}
	reader, ok := services.CodeReviews.(legacyCodeReviewReceiptReader)
	if !ok {
		return result, false, errors.New("legacy review receipt reconciliation unavailable")
	}
	if staged := job.LegacyPublication; staged != nil {
		if err := db.NewCodeReviewStore(tx).LockLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return result, false, err
		}
		result, found, err := reader.ReconcileAssessmentPublication(ctx, staged.Request)
		if err != nil || found {
			return result, found, err
		}
		if staged.Request.Decision == codereviewsvc.SubmitReviewDecisionApproved && request.Decision != staged.Request.Decision {
			repaired, found, err := repairLegacyApprovalSummary(ctx, services, staged.Request)
			if err != nil || found {
				return repaired, found, err
			}
			if repaired.SummaryRestored {
				return repaired, false, fmt.Errorf("%w: %w", errLegacyPublicationRestored, codereviewsvc.ErrReviewIneligible)
			}
			return result, false, pendingLegacyCodeReviewReceipt("live review no longer authorizes the staged approval")
		}
		request = staged.Request
		err = db.RunWithCodeReviewPublicationPolicyFence(ctx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
			if err := verifyCodeReviewPublicationPolicy(ctx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision); err != nil {
				return err
			}
			var submitErr error
			result, submitErr = services.CodeReviews.SubmitReview(ctx, request)
			return submitErr
		})
		return result, false, err
	}
	// A controller created before durable send intent may already have sent.
	// Detect its marker without interpreting or altering it using a new verdict.
	probe := request
	probe.Decision = codereviewsvc.SubmitReviewDecisionCommentOnly
	_, found, err := reader.ReconcileAssessmentPublication(ctx, probe)
	if err != nil {
		return result, false, err
	}
	if found {
		return result, false, pendingLegacyCodeReviewReceipt("legacy publication marker exists without its original staged outcome")
	}
	request.RequirePublicationReceipt = true
	staged := legacyCodeReviewPublication{Request: request, Completion: completion}
	raw, err := json.Marshal(staged)
	if err != nil {
		return result, false, err
	}
	err = db.RunWithCodeReviewPublicationPolicyFence(ctx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
		if policyErr := verifyCodeReviewPublicationPolicy(ctx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision); policyErr != nil {
			return policyErr
		}
		if err := stores.CodeReviews.StageLegacyCodeReviewPublication(ctx, job.OrgID, jobID, token, job.SessionID, request.OutputKey, raw); err != nil {
			return err
		}
		if err := db.NewCodeReviewStore(fence).LockLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
		var submitErr error
		result, submitErr = services.CodeReviews.SubmitReview(ctx, request)
		return submitErr
	})
	return result, false, err
}

func resumeLegacyCodeReviewPublication(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) error {
	if services == nil || services.CodeReviews == nil {
		return pendingLegacyCodeReviewReceipt("legacy publication provider unavailable")
	}
	staged := job.LegacyPublication
	request := staged.Request
	completion := staged.Completion
	if request.OutputKey != job.OutputKey || request.HeadSHA != job.HeadSHA || completion.SessionID != job.SessionID ||
		codeReviewSubmitDecision(completion.Decision) != request.Decision || completion.FinalReviewBody != request.Body {
		return db.ErrCodeReviewAssessmentState
	}
	jobID, hasJob := jobctx.JobIDFromContext(ctx)
	token, hasLease := jobctx.LockTokenFromContext(ctx)
	if !hasJob || !hasLease {
		return errors.New("legacy code review recovery requires an active controller lease")
	}
	metadata, err := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return err
	}
	if metadata.ID != job.MetadataID || metadata.PolicyID != job.PolicyID || metadata.RepositoryID != job.RepositoryID ||
		metadata.PullRequestID != job.PullRequestID || metadata.ReviewOutputKey != job.OutputKey {
		return db.ErrCodeReviewAssessmentState
	}
	if metadata.Status == models.CodeReviewSessionStatusCompleted {
		reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
		enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
		return nil
	}
	if codeReviewMetadataTerminal(metadata.Status) {
		return nil
	}
	summaryRestored := false
	err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
		locked := db.NewCodeReviewStore(tx)
		if err := locked.LockLegacyCodeReviewPublicationJob(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
		if metadata.GitHubReviewID != nil {
			setCodeReviewCompletionReceipt(&completion, codeReviewSubmission{GitHubReviewID: metadata.GitHubReviewID, GitHubReviewURL: metadata.GitHubReviewURL, FinalReviewBody: stringPtrValue(metadata.FinalReviewBody)})
			_, err := locked.CompleteReview(lockCtx, job.OrgID, completion)
			return err
		}
		reader, ok := services.CodeReviews.(legacyCodeReviewReceiptReader)
		if !ok {
			return errors.New("legacy review receipt reconciliation unavailable")
		}
		result, found, err := reader.ReconcileAssessmentPublication(lockCtx, request)
		if err != nil {
			return err
		}
		if !found {
			err = db.RunWithCodeReviewPublicationPolicyFence(lockCtx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
				return verifyCodeReviewPublicationPolicy(lockCtx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision)
			})
			if err == nil {
				return errLegacyPublicationRevalidate
			}
			if errors.Is(err, errFullAssessmentInputsChanged) && request.Decision == codereviewsvc.SubmitReviewDecisionApproved {
				var repairErr error
				result, found, repairErr = repairLegacyApprovalSummary(lockCtx, services, request)
				if repairErr != nil {
					return repairErr
				}
				if found {
					err = nil
				}
				summaryRestored = result.SummaryRestored
			}
			if err != nil {
				return err
			}
		}
		if result.ID <= 0 {
			return pendingLegacyCodeReviewReceipt("legacy publication has no GitHub receipt identity")
		}
		setCodeReviewCompletionReceipt(&completion, codeReviewSubmission{GitHubReviewID: &result.ID, GitHubReviewURL: &result.URL, FinalReviewBody: result.Body})
		if _, err := locked.CompleteReview(lockCtx, job.OrgID, completion); err != nil {
			return err
		}
		if len(result.Comments) > 0 {
			findings, err := locked.ListFindings(lockCtx, job.OrgID, job.SessionID, true)
			if err != nil {
				return err
			}
			// The provider resolves the original inline anchors' dedupe markers.
			markPostedCodeReviewFindings(lockCtx, locked, job.OrgID, findings, nil, result.Comments)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errFullAssessmentInputsChanged) {
			if summaryRestored {
				if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
					return retireIneligibleFullReview(ctx, stores, services, job, nil, fullAssessmentRetirementReason(err, ""))
				}
				return replaceLegacyReviewForChangedPolicy(ctx, stores, services, job, metadata)
			}
			// An unconfirmed send with revoked permission remains read-only.
			return pendingLegacyCodeReviewReceipt("waiting for legacy review receipt after policy changed")
		}
		return classifyGitHubJobError(fmt.Errorf("recover legacy code review publication: %w", err), job.SessionID.String())
	}
	pr, prErr := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if prErr == nil {
		removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
	} else {
		logger.Warn().Err(prErr).Msg("load pull request for recovered review cleanup")
	}
	logCodeReviewFirstReviewerStart(ctx, stores, logger, job, metadata.CreatedAt)
	reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	return nil
}

func repairLegacyApprovalSummary(ctx context.Context, services *Services, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	reconciler, ok := services.CodeReviews.(interface {
		ReconcileLegacyPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	})
	if !ok {
		return codereviewsvc.SubmitReviewResult{}, false, errors.New("legacy review summary repair unavailable")
	}
	return reconciler.ReconcileLegacyPublication(ctx, request)
}

func pendingLegacyCodeReviewReceipt(reason string) error {
	delay, window := 15*time.Second, githubRateLimitMaxRetryDuration
	return &RetryableError{Err: errors.New(reason), RetryAfter: &delay, MaxRetryDuration: &window}
}
