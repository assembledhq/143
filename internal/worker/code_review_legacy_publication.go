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
	"github.com/google/uuid"

	"github.com/rs/zerolog"
)

var errLegacyPublicationRevalidate = errors.New("legacy publication retry needs current eligibility")
var errLegacySendUnstarted = errors.New("legacy review stopped before the provider call")
var errLegacyPublicationRestored = errors.New("unconfirmed legacy approval summary restored")
var errLegacyHistoricalPublicationRecorded = errors.New("historical legacy review receipt recorded")

const legacyApprovalWithdrawnReason = "live review withdrew the staged approval"

type legacyCodeReviewPublication struct {
	Request                        codereviewsvc.SubmitReviewRequest
	Completion                     db.CompleteCodeReviewParams
	NoWriteAttempted               bool `json:"no_write_attempted,omitempty"`
	FormalApprovalNotAttempted     bool `json:"formal_approval_not_attempted,omitempty"`
	SummaryRestored                bool `json:"summary_restored,omitempty"`
	SummaryRestoredForPolicyChange bool `json:"summary_restored_for_policy_change,omitempty"`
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
		if !staged.NoWriteAttempted {
			result, found, err := reconcileLegacyPublicationReceipt(ctx, reader, staged.Request)
			if err != nil {
				return result, false, err
			}
			if found {
				locked := db.NewCodeReviewStore(tx)
				if err := locked.LockLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
					return codereviewsvc.SubmitReviewResult{}, false, err
				}
				if result.Dismissed {
					return result, false, finishDismissedLegacyPublication(ctx, locked, job, result)
				}
				return result, true, nil
			}
		}
		downgraded := staged.Request.Decision == codereviewsvc.SubmitReviewDecisionApproved && request.Decision != staged.Request.Decision
		if downgraded && !staged.NoWriteAttempted {
			if !staged.FormalApprovalNotAttempted {
				return result, false, pendingLegacyCodeReviewReceipt("live review no longer authorizes the staged approval")
			}
			locked := db.NewCodeReviewStore(tx)
			if err := locked.CheckLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
				return result, false, err
			}
			repaired, found, err := repairLegacyApprovalSummary(withLegacyCodeReviewWriteLease(ctx, locked, job, jobID, token), services, staged.Request)
			if err == nil && found && repaired.Dismissed {
				if err := locked.LockLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
					return codereviewsvc.SubmitReviewResult{}, false, err
				}
				return repaired, false, finishDismissedLegacyPublication(ctx, locked, job, repaired)
			}
			if err != nil || found {
				return repaired, found, err
			}
			if repaired.SummaryRestored {
				if err := legacyCodeReviewCheckpointStore(stores).RecordLegacyCodeReviewSummaryRestored(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey, false); err != nil {
					return repaired, false, err
				}
				return repaired, false, fmt.Errorf("%w: %w", errLegacyPublicationRestored, codereviewsvc.ErrReviewIneligible)
			}
			return result, false, pendingLegacyCodeReviewReceipt("live review no longer authorizes the staged approval")
		}
		noWrite, noFormal := staged.NoWriteAttempted, staged.FormalApprovalNotAttempted
		var replacement *legacyCodeReviewPublication
		if downgraded {
			// The original approval is known to have never reached GitHub.
			// Keep its publication identity and restage only the revalidated outcome.
			next := staged.Request
			next.Decision, next.Body, next.Comments = request.Decision, request.Body, request.Comments
			replacement = &legacyCodeReviewPublication{Request: next, Completion: completion, NoWriteAttempted: true}
		}
		request = staged.Request
		if replacement != nil {
			request = replacement.Request
		}
		err = db.RunWithCodeReviewPublicationPolicyFence(ctx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
			if err := verifyCodeReviewPublicationPolicy(ctx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision); err != nil {
				return err
			}
			if replacement != nil {
				raw, err := json.Marshal(replacement)
				if err != nil {
					return err
				}
				if err := legacyCodeReviewCheckpointStore(stores).RestageUnsentLegacyApproval(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey, raw); err != nil {
					return err
				}
				// The caller uses this checkpoint to complete the original session.
				*staged = *replacement
			}
			return sendLegacyCodeReview(ctx, fence, stores, services, job, request, &result, jobID, token, noWrite, noFormal)
		})
		if noWrite || noFormal {
			err = recordLegacySendProof(ctx, stores, job, noWrite, noFormal, err)
		}
		return result, false, err
	}
	// A controller created before durable send intent may already have sent.
	// Detect its marker without interpreting or altering it using a new verdict.
	probe := request
	probe.Decision = codereviewsvc.SubmitReviewDecisionCommentOnly
	probe.HistoricalOutcome = true
	probed, found, err := reconcileLegacyPublicationReceipt(ctx, reader, probe)
	if errors.Is(err, codereviewsvc.ErrHistoricalRollingApprovalUnverified) {
		return result, false, pendingLegacyCodeReviewReceipt("waiting for the formal approval of a historical rolling review")
	}
	if err != nil {
		return result, false, err
	}
	if found {
		if historicalRollingReceiptNeedsFormalProof(probe, probed) {
			return result, false, pendingLegacyCodeReviewReceipt("waiting for the formal approval of a historical rolling review")
		}
		locked := db.NewCodeReviewStore(tx)
		if err := locked.LockLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return result, false, err
		}
		if err := locked.CompleteHistoricalCodeReview(ctx, job.OrgID, job.SessionID, job.OutputKey, probed.ID, probed.URL, probed.ProviderBody, verifiedHistoricalApprovalCommit(probe, probed)); err != nil {
			return result, false, err
		}
		return result, false, errLegacyHistoricalPublicationRecorded
	}
	request.RequirePublicationReceipt = true
	staged := legacyCodeReviewPublication{Request: request, Completion: completion, NoWriteAttempted: true}
	raw, err := json.Marshal(staged)
	if err != nil {
		return result, false, err
	}
	err = db.RunWithCodeReviewPublicationPolicyFence(ctx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
		if policyErr := verifyCodeReviewPublicationPolicy(ctx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision); policyErr != nil {
			return policyErr
		}
		if err := legacyCodeReviewCheckpointStore(stores).StageLegacyCodeReviewPublication(ctx, job.OrgID, jobID, token, job.SessionID, request.OutputKey, raw); err != nil {
			return err
		}
		return sendLegacyCodeReview(ctx, fence, stores, services, job, request, &result, jobID, token, true, false)
	})
	return result, false, recordLegacySendProof(ctx, stores, job, true, false, err)
}

func legacyCodeReviewCheckpointStore(stores *Stores) *db.CodeReviewStore {
	if stores.LegacyCodeReviewCheckpoints != nil {
		return stores.LegacyCodeReviewCheckpoints
	}
	return stores.CodeReviews
}

func withLegacyCodeReviewWriteLease(ctx context.Context, locked *db.CodeReviewStore, job runCodeReviewPayload, jobID, token uuid.UUID) context.Context {
	return codereviewsvc.WithReviewPublicationWriteCheck(ctx, func() error {
		return locked.CheckLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey)
	})
}

func sendLegacyCodeReview(ctx context.Context, tx db.DBTX, stores *Stores, services *Services, job runCodeReviewPayload, request codereviewsvc.SubmitReviewRequest, result *codereviewsvc.SubmitReviewResult, jobID, token uuid.UUID, noWrite, noFormal bool) error {
	if noWrite || noFormal {
		if err := legacyCodeReviewCheckpointStore(stores).BeginLegacyCodeReviewPublicationSend(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
	}
	locked := db.NewCodeReviewStore(tx)
	if err := locked.CheckLegacyCodeReviewPublicationJob(ctx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
		if !noWrite && !noFormal {
			return err
		}
		return fmt.Errorf("%w: %w", errLegacySendUnstarted, err)
	}
	var err error
	*result, err = services.CodeReviews.SubmitReview(withLegacyCodeReviewWriteLease(ctx, locked, job, jobID, token), request)
	return err
}

func recordLegacySendProof(ctx context.Context, stores *Stores, job runCodeReviewPayload, canProveNoWrite, canProveNoFormal bool, submitErr error) error {
	preWrite := errors.Is(submitErr, codereviewsvc.ErrReviewPublicationNotAttempted)
	preFormal := errors.Is(submitErr, codereviewsvc.ErrReviewFormalApprovalNotAttempted)
	unstarted := errors.Is(submitErr, errLegacySendUnstarted)
	if !preWrite && !preFormal && !unstarted {
		return submitErr
	}
	jobID, _ := jobctx.JobIDFromContext(ctx)
	token, _ := jobctx.LockTokenFromContext(ctx)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if unstarted || preWrite {
		// No provider write occurred. Under the PR lock, the exact attempt
		// token can restore prior proof even if the lease was lost.
		return errors.Join(submitErr, legacyCodeReviewCheckpointStore(stores).RestoreLegacyCodeReviewUnstartedSend(saveCtx, job.OrgID, jobID, token,
			job.SessionID, job.OutputKey, canProveNoWrite, canProveNoFormal))
	}
	return errors.Join(submitErr, legacyCodeReviewCheckpointStore(stores).RestoreLegacyCodeReviewUnstartedSend(saveCtx, job.OrgID, jobID, token,
		job.SessionID, job.OutputKey, false, preFormal))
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
	if staged.SummaryRestored && !codeReviewMetadataTerminal(metadata.Status) {
		if staged.SummaryRestoredForPolicyChange {
			policy, err := stores.CodeReviews.ResolveRepositoryReviewPolicy(ctx, job.OrgID, job.RepositoryID)
			if err != nil {
				return capturedIdentityHandoffRetry(err)
			}
			if policy.Config.Enabled {
				return replaceLegacyReviewForChangedPolicy(ctx, stores, services, job, metadata)
			}
			return retireIneligibleFullReview(ctx, stores, services, job, nil, fullAssessmentPolicyDisabledReason)
		}
		return retireIneligibleFullReview(ctx, stores, services, job, nil, legacyApprovalWithdrawnReason)
	}
	if metadata.Status == models.CodeReviewSessionStatusCompleted {
		reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
		enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
		return nil
	}
	// A superseded or exhausted controller may still own the only proof of
	// what GitHub published. Its original receipt can settle, but it cannot send.
	readOnly := codeReviewMetadataTerminal(metadata.Status) && request.ExistingReviewID > 0 &&
		request.Decision == codereviewsvc.SubmitReviewDecisionApproved && !staged.NoWriteAttempted && !staged.SummaryRestored
	if metadata.Status == models.CodeReviewSessionStatusStale && !readOnly {
		switch stringPtrValue(metadata.FailureReason) {
		case fullAssessmentPolicyDisabledReason, fullAssessmentIneligibleReason, legacyApprovalWithdrawnReason:
			return finishRetiredFullReview(ctx, stores, services, logger, job)
		}
	}
	if codeReviewMetadataTerminal(metadata.Status) && !readOnly {
		return nil
	}
	summaryRestored := false
	var pendingInline codereviewsvc.SubmitReviewResult
	err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
		locked := db.NewCodeReviewStore(tx)
		if err := locked.CheckLegacyCodeReviewPublicationJob(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}

		reader, ok := services.CodeReviews.(legacyCodeReviewReceiptReader)
		if !ok {
			return errors.New("legacy review receipt reconciliation unavailable")
		}
		var result codereviewsvc.SubmitReviewResult
		var found bool
		var err error
		if !staged.NoWriteAttempted || metadata.GitHubReviewID != nil {
			lookup := request
			lookup.ExpectedReviewID = int64PtrValue(metadata.GitHubReviewID)
			result, found, err = reconcileLegacyPublicationReceipt(lockCtx, reader, lookup)
			if err != nil {
				return err
			}
		}
		if !found {
			if metadata.GitHubReviewID != nil {
				return pendingLegacyCodeReviewReceipt("waiting to verify recorded GitHub review ownership")
			}
			err = db.RunWithCodeReviewPublicationPolicyFence(lockCtx, tx, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
				return verifyCodeReviewPublicationPolicy(lockCtx, fence, job.OrgID, job.RepositoryID, job.PolicyID, request.Decision)
			})
			if err == nil {
				if readOnly {
					return pendingLegacyCodeReviewReceipt("waiting to verify the original terminal GitHub publication")
				}
				return errLegacyPublicationRevalidate
			}
			if staged.FormalApprovalNotAttempted && errors.Is(err, errFullAssessmentInputsChanged) && request.Decision == codereviewsvc.SubmitReviewDecisionApproved {
				var repairErr error
				result, found, repairErr = repairLegacyApprovalSummary(withLegacyCodeReviewWriteLease(lockCtx, locked, job, jobID, token), services, request)
				if repairErr != nil {
					return repairErr
				}
				if found {
					err = nil
				}
				summaryRestored = result.SummaryRestored
				if summaryRestored {
					if saveErr := legacyCodeReviewCheckpointStore(stores).RecordLegacyCodeReviewSummaryRestored(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey, !errors.Is(err, codereviewsvc.ErrReviewIneligible) && !readOnly); saveErr != nil {
						return saveErr
					}
				}
			}
			if err != nil {
				return err
			}
		}
		if result.ID <= 0 {
			return pendingLegacyCodeReviewReceipt("legacy publication has no GitHub receipt identity")
		}
		if err := locked.LockLegacyCodeReviewPublicationJob(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
		if result.Dismissed {
			return locked.CompleteHistoricalCodeReview(lockCtx, job.OrgID, job.SessionID, job.OutputKey, result.ID, result.URL, result.ProviderBody, "")
		}
		setCodeReviewCompletionReceipt(&completion, codeReviewSubmission{GitHubReviewID: &result.ID, GitHubReviewURL: &result.URL, FinalReviewBody: result.Body})
		if _, err := locked.CompleteReview(lockCtx, job.OrgID, completion); err != nil {
			return err
		}
		if result.InlineCommentsPending {
			pendingInline = result
			return nil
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
			if summaryRestored || staged.NoWriteAttempted {
				if readOnly && summaryRestored {
					return finishRetiredFullReview(ctx, stores, services, logger, job)
				}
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
	if pendingInline.InlineCommentsPending {
		retryCodeReviewInlineLinks(ctx, services, request, &pendingInline)
		if len(pendingInline.Comments) > 0 {
			findings, err := stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, true)
			if err != nil {
				logger.Warn().Err(err).Msg("load selected findings for inline receipt recovery")
			} else {
				markPostedCodeReviewFindings(ctx, stores.CodeReviews, job.OrgID, findings, nil, pendingInline.Comments)
			}
		}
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

func reconcileLegacyPublicationReceipt(ctx context.Context, reader legacyCodeReviewReceiptReader, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	if historical, ok := reader.(interface {
		ReconcileLegacyPublicationReceipt(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	}); ok {
		return historical.ReconcileLegacyPublicationReceipt(ctx, request)
	}
	return reader.ReconcileAssessmentPublication(ctx, request)
}

func finishDismissedLegacyPublication(ctx context.Context, locked *db.CodeReviewStore, job runCodeReviewPayload, result codereviewsvc.SubmitReviewResult) error {
	if err := locked.CompleteHistoricalCodeReview(ctx, job.OrgID, job.SessionID, job.OutputKey, result.ID, result.URL, result.ProviderBody, ""); err != nil {
		return err
	}
	return errLegacyHistoricalPublicationRecorded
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

func checkOtherLegacyRollingApproval(ctx context.Context, tx db.DBTX, orgID, prID, sessionID uuid.UUID) error {
	held, err := db.NewCodeReviewStore(tx).HasUnresolvedLegacyRollingApproval(ctx, orgID, prID, nil, &sessionID)
	if err != nil {
		return err
	}
	if held {
		return pendingLegacyCodeReviewReceipt("a previous GitHub approval publication must be verified before publishing a replacement")
	}
	return nil
}

func pendingLegacyCodeReviewReceipt(reason string) error {
	delay, window := 15*time.Second, githubRateLimitMaxRetryDuration
	return &RetryableError{Err: errors.New(reason), RetryAfter: &delay, MaxRetryDuration: &window}
}

// recoverHistoricalCodeReviewReceipt completes an old attempt that had already
// persisted its provider receipt before durable verdict staging was available.
func recoverHistoricalCodeReviewReceipt(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata) error {
	jobID, hasJob := jobctx.JobIDFromContext(ctx)
	token, hasLease := jobctx.LockTokenFromContext(ctx)
	if !hasJob || !hasLease {
		return errors.New("historical legacy review requires an active controller lease")
	}
	if metadata.GitHubReviewID == nil || metadata.ID != job.MetadataID || metadata.RepositoryID != job.RepositoryID || metadata.PullRequestID != job.PullRequestID {
		return db.ErrCodeReviewAssessmentState
	}
	if services == nil {
		return pendingLegacyCodeReviewReceipt("historical GitHub review verification unavailable")
	}
	reader, ok := services.CodeReviews.(legacyCodeReviewReceiptReader)
	if !ok {
		return pendingLegacyCodeReviewReceipt("historical GitHub review verification unavailable")
	}
	repo, err := stores.Repositories.GetByID(ctx, job.OrgID, job.RepositoryID)
	if err != nil {
		return err
	}
	pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		return err
	}
	request := codereviewsvc.SubmitReviewRequest{
		InstallationID: repo.InstallationID, Repository: pr.GitHubRepo, PullNumber: pr.GitHubPRNumber,
		HeadSHA: job.HeadSHA, OutputKey: job.OutputKey, ExistingReviewID: int64PtrValue(job.ExistingGitHubReviewID),
		ExpectedReviewID: *metadata.GitHubReviewID, Decision: codereviewsvc.SubmitReviewDecisionCommentOnly, HistoricalOutcome: true,
	}
	if strings.TrimSpace(request.Repository) == "" {
		request.Repository = repo.FullName
	}
	err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
		locked := db.NewCodeReviewStore(tx)
		if err := locked.CheckLegacyCodeReviewPublicationJob(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
		receipt, found, err := reconcileLegacyPublicationReceipt(lockCtx, reader, request)
		if errors.Is(err, codereviewsvc.ErrHistoricalRollingApprovalUnverified) {
			return pendingLegacyCodeReviewReceipt("waiting for the formal approval of a historical rolling review")
		}
		if err != nil {
			return err
		}
		if !found || receipt.ID != request.ExpectedReviewID {
			return pendingLegacyCodeReviewReceipt("waiting to verify historical GitHub review ownership")
		}
		if historicalRollingReceiptNeedsFormalProof(request, receipt) {
			return pendingLegacyCodeReviewReceipt("waiting for the formal approval of a historical rolling review")
		}
		if err := locked.LockLegacyCodeReviewPublicationJob(lockCtx, job.OrgID, jobID, token, job.SessionID, job.OutputKey); err != nil {
			return err
		}
		return locked.CompleteHistoricalCodeReview(lockCtx, job.OrgID, job.SessionID, job.OutputKey, receipt.ID, receipt.URL, receipt.ProviderBody, verifiedHistoricalApprovalCommit(request, receipt))
	})
	if err != nil {
		return classifyGitHubJobError(err, job.SessionID.String())
	}
	finishHistoricalCodeReview(ctx, stores, services, logger, job)
	return nil
}

func historicalRollingReceiptNeedsFormalProof(request codereviewsvc.SubmitReviewRequest, receipt codereviewsvc.SubmitReviewResult) bool {
	return !receipt.Dismissed && request.ExistingReviewID != 0 && codereviewsvc.HistoricalRollingReviewRequiresFormalApproval(receipt.ProviderBody) &&
		verifiedHistoricalApprovalCommit(request, receipt) == ""
}

// Rolling review state and commit can belong to the original summary. Only a
// separate, verified formal receipt can prove approval on the requested head.
func verifiedHistoricalApprovalCommit(request codereviewsvc.SubmitReviewRequest, receipt codereviewsvc.SubmitReviewResult) string {
	if receipt.Dismissed || receipt.ID <= 0 || request.HeadSHA == "" || (request.ExpectedReviewID != 0 && receipt.ID != request.ExpectedReviewID) {
		return ""
	}
	if request.ExistingReviewID != 0 {
		if receipt.ID != request.ExistingReviewID || receipt.FormalApprovalID == nil || *receipt.FormalApprovalID <= 0 ||
			*receipt.FormalApprovalID == receipt.ID || !strings.EqualFold(receipt.FormalApprovalCommitSHA, request.HeadSHA) {
			return ""
		}
		return receipt.FormalApprovalCommitSHA
	}
	if !strings.EqualFold(receipt.ReviewState, "APPROVED") || !strings.EqualFold(receipt.SubmittedCommitSHA, request.HeadSHA) {
		return ""
	}
	return receipt.SubmittedCommitSHA
}

func finishHistoricalCodeReview(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) {
	reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
}
