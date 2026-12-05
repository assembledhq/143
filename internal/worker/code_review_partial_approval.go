package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// submitAssessmentPublication runs while the PR and worker lease are locked.
// Receipt uncertainty must be marked by the caller before invoking it.
func submitAssessmentPublication(ctx context.Context, stores *Stores, services *Services, assessment models.CodeReviewAssessment, request codereviewsvc.SubmitReviewRequest, attemptStartedReserved bool) (codereviewsvc.SubmitReviewResult, error) {
	store := stores.CodeReviewAssessments
	if isFinalApprovalRepair(assessment) {
		return codereviewsvc.SubmitReviewResult{}, errCodeReviewPublicationPaused
	}
	hadProof := hasAssessmentFormalApprovalNotAttempted(assessment)
	if hadProof {
		// Invalidate the earlier proof before a new attempt can reach the
		// provider. A later pre-POST error can establish it again.
		if err := store.NoteUncertainPublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, "retrying rolling summary publication"); err != nil {
			return codereviewsvc.SubmitReviewResult{}, err
		}
	}
	result, err := services.CodeReviews.SubmitReview(ctx, request)
	if (attemptStartedReserved || hadProof) && request.ExistingReviewID != 0 && request.Decision == codereviewsvc.SubmitReviewDecisionApproved &&
		(errors.Is(err, codereviewsvc.ErrReviewFormalApprovalNotAttempted) || hadProof && errors.Is(err, codereviewsvc.ErrReviewPublicationNotAttempted)) {
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if noteErr := store.NoteUncertainPublication(recoveryCtx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, db.CodeReviewPublicationFormalApprovalNotAttempted); noteErr != nil {
			err = errors.Join(err, fmt.Errorf("record rolling approval send boundary: %w", noteErr))
		}
	}
	return result, reconcileRejectedCodeReviewPublication(ctx, stores, assessment, attemptStartedReserved, err)
}

func hasAssessmentFormalApprovalNotAttempted(assessment models.CodeReviewAssessment) bool {
	detail := stringPtrValue(assessment.FailureDetail)
	return assessment.PublicationState == models.CodeReviewPublicationUncertain &&
		(detail == db.CodeReviewPublicationFormalApprovalNotAttempted || isFinalApprovalRepair(assessment))
}

func isFinalApprovalRepair(assessment models.CodeReviewAssessment) bool {
	detail := stringPtrValue(assessment.FailureDetail)
	return detail == db.CodeReviewPublicationFormalApprovalFinalRepair ||
		strings.HasPrefix(detail, db.CodeReviewPublicationFormalApprovalRepairPendingPrefix)
}

// Reconcile exact receipts after publication eligibility changes. Restoring the
// summary may only clear uncertainty when no formal approval POST was attempted.
func reconcileAssessmentPublication(ctx context.Context, tx db.DBTX, stores *Stores, services *Services, assessment models.CodeReviewAssessment, request codereviewsvc.SubmitReviewRequest, allowRepair bool) (result codereviewsvc.SubmitReviewResult, found, restored bool, err error) {
	reconciler, ok := services.CodeReviews.(interface {
		ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	})
	if !ok {
		return result, false, false, errors.New("assessment publication reconciliation unavailable")
	}
	finalRepair := isFinalApprovalRepair(assessment)
	jobID, _ := jobctx.JobIDFromContext(ctx)
	token, _ := jobctx.LockTokenFromContext(ctx)
	if finalRepair {
		if err := db.NewCodeReviewAssessmentStore(tx).CheckFinalApprovalRepairLease(ctx, assessment.OrgID, jobID, token); err != nil {
			return result, false, false, err
		}
		// Receipt verification is read-only. Transient provider/ownership
		// lookup failures must not consume the only chance to restore a body.
		result, found, err = reconciler.ReconcileAssessmentPublication(ctx, request)
		if err != nil || found {
			return result, found, false, err
		}
	}
	if allowRepair && hasAssessmentFormalApprovalNotAttempted(assessment) && request.ExistingReviewID > 0 &&
		request.Decision == codereviewsvc.SubmitReviewDecisionApproved {
		repairer, ok := services.CodeReviews.(interface {
			RepairIncompleteApprovalPublication(context.Context, codereviewsvc.SubmitReviewRequest, func() error) (codereviewsvc.SubmitReviewResult, bool, error)
		})
		if ok {
			body, authoritative, err := priorRollingPublicationBody(ctx, stores, assessment, request)
			if err != nil {
				return result, false, false, err
			}
			if authoritative {
				request.PreviousPublishedBody = body
				var beforeWrite func() error
				if finalRepair {
					if result.ID != request.ExistingReviewID {
						// A failed corrective response may have left the old
						// marker in place. Check that same owned review before
						// spending the final repair, never assume ownership
						// from its locally recorded ID.
						prior := request
						prior.OutputKey = request.PreviousOutputKey
						prior.Decision = codereviewsvc.SubmitReviewDecisionCommentOnly
						prior.Comments = nil
						owned, found, err := reconciler.ReconcileAssessmentPublication(ctx, prior)
						if err != nil {
							return result, false, false, err
						}
						if !found || owned.ID != request.ExistingReviewID {
							return result, false, false, pendingFinalApprovalRepair()
						}
					}
					beforeWrite = func() error {
						if err := db.NewCodeReviewAssessmentStore(tx).CheckFinalApprovalRepairLease(ctx, assessment.OrgID, jobID, token); err != nil {
							return err
						}
						claimed, err := stores.CodeReviewAssessments.ClaimFinalApprovalRepair(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest)
						if err != nil {
							return err
						}
						if !claimed {
							return errCodeReviewPublicationPaused
						}
						if err := ctx.Err(); err != nil {
							releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
							defer cancel()
							releaseErr := stores.CodeReviewAssessments.ReleaseUnstartedFinalApprovalRepair(releaseCtx, assessment.OrgID, assessment.ID,
								assessment.Generation, assessment.InputDigest, stringPtrValue(assessment.FailureDetail))
							return errors.Join(err, releaseErr)
						}
						return nil
					}
				}
				result, found, err = repairer.RepairIncompleteApprovalPublication(ctx, request, beforeWrite)
				if err != nil || found || !result.SummaryRestored {
					return result, found, false, err
				}
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				err = stores.CodeReviewAssessments.RestoreRepairedApprovalPublication(saveCtx, assessment.OrgID, assessment.ID, assessment.Generation,
					assessment.InputDigest, request.PreviousOutputKey, request.ExistingReviewID, body)
				return result, false, err == nil, err
			}
		}
	}
	if finalRepair {
		// No authorized corrective provider operation occurred. Keep this
		// assessment's durable preflight deadline across supervisor retries.
		return result, false, false, pendingFinalApprovalRepair()
	}
	result, found, err = reconciler.ReconcileAssessmentPublication(ctx, request)
	return result, found, false, err
}

func verifiedFinalRepairEvidence(fresh codereviewsvc.AssessmentInputCaptureResult) bool {
	gates := fresh.Manifest.Gates
	policy := fresh.Policy.Config()
	checksRequired := policy.RiskPolicy.RequirePassingChecks || len(policy.RiskPolicy.RequiredChecks) > 0
	return fresh.Policy.ID != uuid.Nil && fresh.Health != nil && comparableFinalRepairManifest(fresh.Manifest) &&
		fresh.Health.HeadSHA == fresh.Manifest.Code.HeadSHA && fresh.Health.BaseSHA == fresh.Manifest.Code.BaseSHA &&
		gates.Complete && (!checksRequired || gates.ChecksVerified && fresh.Health.ChecksConfirmed)
}

func comparableFinalRepairManifest(manifest codereviewsvc.ReviewInputManifest) bool {
	return manifest.InputVersion == codereviewsvc.ReviewInputManifestVersion && manifest.InputDigest != "" &&
		manifest.Code.HeadSHA != "" && manifest.Code.BaseSHA != "" && manifest.Code.BaseRef != "" &&
		manifest.CodeDigest != "" && manifest.ContractDigest != "" && manifest.IntentDigest != "" && manifest.RequestDigest != ""
}

func pendingFinalApprovalRepair() error {
	delay := 15 * time.Second
	return &RetryableError{Err: errors.New("waiting for final rolling approval repair prerequisites"), RetryAfter: &delay}
}

func priorRollingPublicationBody(ctx context.Context, stores *Stores, assessment models.CodeReviewAssessment, req codereviewsvc.SubmitReviewRequest) (string, bool, error) {
	if assessment.PreviousPublishedAssessmentID != nil {
		body, err := previousAssessmentPublicationBody(ctx, stores, assessment, req)
		return body, err == nil, err
	}
	// A first full assessment can inherit a rolling summary from a completed
	// legacy controller. Its job carries that controller's exact output key,
	// review ID and body from admission. Compare with the durable source before
	// allowing a provider mutation or releasing the assessment reservation.
	if assessment.ReviewScope != models.CodeReviewScopeFull || req.PreviousOutputKey == "" || strings.TrimSpace(req.PreviousBody) == "" {
		return "", false, nil
	}
	prior, err := stores.CodeReviews.GetByOutputKey(ctx, assessment.OrgID, req.PreviousOutputKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if prior.RepositoryID != assessment.RepositoryID || prior.PullRequestID != assessment.PullRequestID ||
		prior.SessionID == assessment.SessionID || prior.Status != models.CodeReviewSessionStatusCompleted ||
		int64PtrValue(prior.GitHubReviewID) != req.ExistingReviewID || stringPtrValue(prior.FinalReviewBody) != req.PreviousBody {
		return "", false, nil
	}
	return req.PreviousBody, true, nil
}

// Full reviews save the published text with their GitHub receipt. Evidence-only
// assessments save the staged text. Rebuild their visible history using the same
// immutable predecessor that the publisher used when it rendered that summary.
func previousAssessmentPublicationBody(ctx context.Context, stores *Stores, current models.CodeReviewAssessment, req codereviewsvc.SubmitReviewRequest) (string, error) {
	previous, err := stores.CodeReviewAssessments.GetByID(ctx, current.OrgID, *current.PreviousPublishedAssessmentID)
	if err != nil {
		return "", err
	}
	if previous.PublicationState != models.CodeReviewPublicationConfirmed || int64PtrValue(previous.GitHubReviewID) != req.ExistingReviewID || previous.PublicationKey != req.PreviousOutputKey {
		return "", db.ErrCodeReviewAssessmentState
	}
	if previous.ReviewScope == models.CodeReviewScopeFull {
		metadata, err := stores.CodeReviews.GetBySessionID(ctx, previous.OrgID, previous.SessionID)
		if err != nil {
			return "", err
		}
		if metadata.ID == previous.MetadataID && metadata.ReviewOutputKey == previous.PublicationKey && int64PtrValue(metadata.GitHubReviewID) == req.ExistingReviewID && stringPtrValue(metadata.FinalReviewBody) != "" {
			return *metadata.FinalReviewBody, nil
		}
	}
	if previous.PreviousPublishedAssessmentID == nil {
		return stringPtrValue(previous.RenderedBody), nil
	}
	base, err := stores.CodeReviewAssessments.GetByID(ctx, previous.OrgID, *previous.PreviousPublishedAssessmentID)
	if err != nil {
		return "", err
	}
	render := codereviewsvc.SubmitReviewRequest{Body: stringPtrValue(previous.RenderedBody), ExistingReviewID: int64PtrValue(base.GitHubReviewID),
		PreviousBody: stringPtrValue(base.RenderedBody), PreviousDecision: codeReviewSubmitDecisionPtr(base.Decision), PreviousDecidedAt: timePtrValue(base.CompletedAt)}
	return render.VisibleBody(), nil
}
