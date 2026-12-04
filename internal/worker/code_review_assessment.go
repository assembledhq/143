package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

var errFullAssessmentInputsChanged = errors.New("full assessment inputs changed before publication")

const fullAssessmentIneligibleReason = models.CodeReviewFullIneligibleReason
const fullAssessmentPolicyDisabledReason = models.CodeReviewFullPolicyDisabledReason
const fullAssessmentPolicyDisabledDetail = models.CodeReviewFullRetiredPrefix + fullAssessmentPolicyDisabledReason

func fullAssessmentRetirementReason(cause error, detail string) string {
	switch {
	case errors.Is(cause, codereviewsvc.ErrAssessmentPolicyDisabled):
		return fullAssessmentPolicyDisabledReason
	case errors.Is(cause, codereviewsvc.ErrReviewIneligible):
		return fullAssessmentIneligibleReason
	default:
		return models.FullReviewRetirementReason(detail)
	}
}

var errFullAssessmentFreshnessInconclusive = errors.New("visual evidence temporarily unavailable during publication verification")

type fullAssessmentQueuedIdentityChanged struct {
	Fields []string
}

func (e *fullAssessmentQueuedIdentityChanged) Error() string {
	return "full review captured source differs from queued review identity: " + strings.Join(e.Fields, ", ")
}

func fullAssessmentQueuedIdentityChanges(job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata, captured codereviewsvc.AssessmentInputCaptureResult) []string {
	var fields []string
	if captured.Policy.ID != job.PolicyID {
		fields = append(fields, "policy_id")
	}
	if captured.Policy.Version != job.PolicyVersion {
		fields = append(fields, "policy_version")
	}
	if captured.Snapshot.HeadSHA != job.HeadSHA {
		fields = append(fields, "head_sha")
	}
	if captured.Snapshot.BaseSHA != metadata.BaseSHA {
		fields = append(fields, "base_sha")
	}
	return fields
}

const fullAssessmentFreshnessRetryDuration = 5 * time.Minute

// Full reviews may finish after CI changes. Their panel still covers the same
// analysis inputs; live publication safety is checked separately below.
func captureFreshFullAssessment(ctx context.Context, services *Services, job runCodeReviewPayload, assessment models.CodeReviewAssessment) (codereviewsvc.AssessmentInputCaptureResult, error) {
	return captureFreshFullAssessmentForPublication(ctx, services, job, assessment, false)
}

func captureFreshFullAssessmentForPublication(ctx context.Context, services *Services, job runCodeReviewPayload, assessment models.CodeReviewAssessment, finalRepair bool) (codereviewsvc.AssessmentInputCaptureResult, error) {
	if services == nil || services.CodeReviewInputCapture == nil {
		return codereviewsvc.AssessmentInputCaptureResult{}, fmt.Errorf("assessment freshness capture unavailable")
	}
	var baseline codereviewsvc.ReviewInputManifest
	if json.Unmarshal(assessment.InputManifest, &baseline) != nil || baseline.InputDigest != assessment.InputDigest {
		if finalRepair {
			return codereviewsvc.AssessmentInputCaptureResult{}, pendingFinalApprovalRepair()
		}
		return codereviewsvc.AssessmentInputCaptureResult{}, errFullAssessmentInputsChanged
	}
	fresh, err := services.CodeReviewInputCapture.CaptureAssessmentInputs(ctx, codereviewsvc.AssessmentInputCaptureRequest{
		OrgID: job.OrgID, RepositoryID: job.RepositoryID, PullRequestID: job.PullRequestID, SessionID: job.SessionID, AssessmentID: assessment.ID,
		RequestContext: job.RequestContext, Fresh: true, CapturedContract: &baseline.Contract,
	})
	if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
		return fresh, fmt.Errorf("%w: %w", errFullAssessmentInputsChanged, err)
	}
	if err != nil {
		return fresh, classifyGitHubJobError(err, job.SessionID.String())
	}
	if finalRepair && (!comparableFinalRepairManifest(baseline) || !verifiedFinalRepairEvidence(fresh)) {
		return fresh, pendingFinalApprovalRepair()
	}
	if !fullAssessmentNonVisualAnalysisUnchanged(baseline, fresh.Manifest) || fresh.Manifest.Code.HeadSHA != assessment.HeadSHA || fresh.Manifest.Code.BaseSHA != assessment.BaseSHA || fresh.Manifest.Code.BaseRef != assessment.BaseRef || fresh.Policy.ID != assessment.PolicyID {
		return fresh, errFullAssessmentInputsChanged
	}
	if baseline.VisualDigest == "" || baseline.VisualDigest != fresh.Manifest.VisualDigest {
		if !fullAssessmentVisualSourcesUnchanged(baseline.Visual, fresh.Manifest.Visual) {
			return fresh, fmt.Errorf("%w: visual sources", errFullAssessmentInputsChanged)
		}
		for i, image := range baseline.Visual.Images {
			if image.ContentDigest == fresh.Manifest.Visual.Images[i].ContentDigest {
				continue
			}
			for _, current := range fresh.VisualEvidence.Evidence {
				if current.Source.SourceID == image.SourceID && current.Status == models.CodeReviewVisualEvidenceFetchStatusAvailable {
					return fresh, fmt.Errorf("%w: available visual content", errFullAssessmentInputsChanged)
				}
			}
		}
		// The manifest deliberately identifies unavailable captures by their
		// failure as well as successful bytes. Consult the exact immutable
		// checkpoint only when a same-source mismatch needs classification.
		if services.CodeReviewVisualEvidence == nil {
			return fresh, fullAssessmentFreshnessRetry("visual checkpoint unavailable")
		}
		checkpoint, err := services.CodeReviewVisualEvidence.Capture(ctx, codereviewsvc.CaptureVisualEvidenceInput{OrgID: job.OrgID, RepositoryID: job.RepositoryID, SessionID: job.SessionID, AssessmentID: &assessment.ID, PullRequestNumber: fresh.PullRequest.GitHubPRNumber, HeadSHA: assessment.HeadSHA})
		if err != nil || checkpoint.AssessmentID == nil || *checkpoint.AssessmentID != assessment.ID || checkpoint.HeadSHA != assessment.HeadSHA || !reflect.DeepEqual(codereviewsvc.AssessmentVisualInput(checkpoint), baseline.Visual) {
			return fresh, fullAssessmentFreshnessRetry("visual checkpoint could not verify captured input")
		}
		if transitions, inconclusive := fullAssessmentAvailabilityLoss(baseline.Visual, fresh.Manifest.Visual, checkpoint, fresh.VisualEvidence); inconclusive {
			return fresh, fullAssessmentFreshnessRetry("visual (" + strings.Join(transitions, ", ") + ")")
		}
		return fresh, fmt.Errorf("%w: visual content", errFullAssessmentInputsChanged)
	}
	return fresh, nil
}

func fullAssessmentFreshnessRetry(detail string) error {
	delay, window := 15*time.Second, fullAssessmentFreshnessRetryDuration
	return &RetryableError{Err: fmt.Errorf("%w: %s", errFullAssessmentFreshnessInconclusive, detail), ConsumeAttempt: true, RetryAfter: &delay, MaxRetryDuration: &window}
}

func verifyFullAssessmentFreshness(ctx context.Context, services *Services, job runCodeReviewPayload, assessment models.CodeReviewAssessment) error {
	_, err := captureFreshFullAssessment(ctx, services, job, assessment)
	return err
}

// Published reviews always use the locked capture in submitFullReviewWithAssessment.
// Without a publisher, there is no locked callback, so preserve the final check
// before a local-only assessment can complete as not_required.
func verifyFullAssessmentWithoutPublisher(ctx context.Context, services *Services, job runCodeReviewPayload, assessment models.CodeReviewAssessment) error {
	if services != nil && services.CodeReviews != nil {
		return nil
	}
	return verifyFullAssessmentFreshness(ctx, services, job, assessment)
}

func fullAssessmentNonVisualAnalysisUnchanged(before, after codereviewsvc.ReviewInputManifest) bool {
	if before.InputVersion != codereviewsvc.ReviewInputManifestVersion || before.InputVersion != after.InputVersion || before.ReuseEligible != after.ReuseEligible ||
		before.CodeDigest == "" || before.CodeDigest != after.CodeDigest || before.ContractDigest == "" || before.ContractDigest != after.ContractDigest ||
		before.IntentDigest == "" || before.IntentDigest != after.IntentDigest ||
		before.RequestDigest == "" || before.RequestDigest != after.RequestDigest {
		return false
	}
	withoutChecks := func(input codereviewsvc.ReviewTextInput) codereviewsvc.ReviewTextInput {
		items := make([]codereviewsvc.ReviewTextEvidence, 0, len(input.Items))
		for _, item := range input.Items {
			if item.Surface != "check_status" {
				items = append(items, item)
			}
		}
		input.Items = items
		return input
	}
	return reflect.DeepEqual(withoutChecks(before.TextEvidence), withoutChecks(after.TextEvidence))
}

func fullAssessmentVisualSourcesUnchanged(before, after codereviewsvc.ReviewVisualInput) bool {
	if !before.CaptureComplete || !after.CaptureComplete || !before.SourceProvenanceComplete || !after.SourceProvenanceComplete || len(before.Images) != len(after.Images) {
		return false
	}
	for i, image := range before.Images {
		fresh := after.Images[i]
		fresh.ContentDigest = image.ContentDigest
		if image != fresh {
			return false
		}
	}
	return true
}

func fullAssessmentAvailabilityLoss(before, after codereviewsvc.ReviewVisualInput, checkpoint, fresh models.CodeReviewVisualEvidenceSnapshot) ([]string, bool) {
	if !checkpoint.Complete || !fresh.Complete || checkpoint.Overflow || fresh.Overflow || checkpoint.OmittedSourceCount != 0 || fresh.OmittedSourceCount != 0 || len(checkpoint.Evidence) != len(before.Images) || len(fresh.Evidence) != len(after.Images) {
		return nil, false
	}
	statuses := func(snapshot models.CodeReviewVisualEvidenceSnapshot) map[string]models.CodeReviewVisualEvidenceFetchStatus {
		result := make(map[string]models.CodeReviewVisualEvidenceFetchStatus, len(snapshot.Evidence))
		for _, image := range snapshot.Evidence {
			result[image.Source.SourceID] = image.Status
		}
		return result
	}
	oldStatuses, newStatuses := statuses(checkpoint), statuses(fresh)
	transitions := make([]string, 0)
	for i, image := range before.Images {
		if image.ContentDigest == after.Images[i].ContentDigest {
			continue
		}
		old, oldOK := oldStatuses[image.SourceID]
		current, currentOK := newStatuses[image.SourceID]
		// Every changed content identity must be explained by loss of bytes.
		// Newly available or different available bytes require new analysis.
		if !oldOK || !currentOK || old.Validate() != nil || current != models.CodeReviewVisualEvidenceFetchStatusUnavailable {
			return nil, false
		}
		if len(transitions) < 8 {
			// Source IDs are stable hashes. Never include attachment URLs or
			// failure text, which can contain credentials from remote services.
			transitions = append(transitions, fmt.Sprintf("%.80s:%s->%s", image.SourceID, old, current))
		}
	}
	return transitions, len(transitions) > 0
}

// A staged approval must still pass the backend decision rules at the moment
// of publication, even when CI, merge eligibility, or team membership changed.
func verifyFullAssessmentApproval(ctx context.Context, reviews *db.CodeReviewStore, stores *Stores, services *Services, job runCodeReviewPayload, fresh codereviewsvc.AssessmentInputCaptureResult) error {
	if fresh.Health == nil {
		return errors.New("fresh full assessment health unavailable")
	}
	results, err := reviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return err
	}
	findings, err := reviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
	if err != nil {
		return err
	}
	job.PullRequestAuthorTeams, err = resolveCodeReviewAuthorTeams(ctx, stores, services, fresh.Policy.Config(), job, fresh.PullRequest)
	if err != nil {
		return err
	}
	decision, _ := evaluateLiveCodeReviewOutcome(liveCodeReviewOutcomeInput{
		Policy: fresh.Policy.Config(), Job: job, PullRequest: fresh.PullRequest, Health: fresh.Health,
		AgentResults: results, Findings: findings, ChangedFiles: fresh.Files, ChangedFilesAvailable: true,
		OrchestratorSynthesis: codeReviewOrchestratorSynthesisFromResults(results), VisualEvidence: fresh.VisualEvidence, AssessedAt: time.Now().UTC(),
	})
	if decision.Decision != models.CodeReviewDecisionApproved {
		return errFullAssessmentInputsChanged
	}
	return nil
}

// Check against the effective row selected under the publication policy fence.
func verifyCodeReviewPublicationPolicy(ctx context.Context, tx db.DBTX, orgID, repoID, policyID uuid.UUID, decision codereviewsvc.SubmitReviewDecision) error {
	active, err := db.NewCodeReviewStore(tx).ResolveRepositoryReviewPolicy(ctx, orgID, repoID)
	if err != nil {
		return err
	}
	if !active.Config.Enabled {
		return fmt.Errorf("%w: %w", errFullAssessmentInputsChanged, codereviewsvc.ErrAssessmentPolicyDisabled)
	}
	if active.Policy == nil || active.Policy.ID != policyID ||
		decision == codereviewsvc.SubmitReviewDecisionApproved && active.Config.ApprovalMode != models.CodeReviewApprovalModeApproveAcceptable {
		return errFullAssessmentInputsChanged
	}
	return nil
}

func submitFullReviewWithAssessment(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata, assessment *models.CodeReviewAssessment, decision models.CodeReviewDecision, body string, changedFiles []codereviewsvc.PullRequestFile, completion *db.CompleteCodeReviewParams) (codeReviewSubmission, bool, error) {
	if assessment != nil {
		job.OutputKey = assessment.PublicationKey
	}
	if assessment != nil && assessment.PublicationState == models.CodeReviewPublicationConfirmed && assessment.GitHubReviewID != nil {
		return codeReviewSubmission{GitHubReviewID: assessment.GitHubReviewID, GitHubReviewURL: assessment.GitHubReviewURL, FinalReviewBody: stringPtrValue(metadata.FinalReviewBody)}, false, nil
	}
	if assessment != nil && assessment.PreviousPublishedAssessmentID != nil {
		previous, err := stores.CodeReviewAssessments.GetByID(ctx, assessment.OrgID, *assessment.PreviousPublishedAssessmentID)
		if err != nil {
			return codeReviewSubmission{}, false, err
		}
		if previous.PublicationState != models.CodeReviewPublicationConfirmed || previous.GitHubReviewID == nil {
			return codeReviewSubmission{}, false, db.ErrCodeReviewAssessmentState
		}
		job.PreviousOutputKey = previous.PublicationKey
		job.ExistingGitHubReviewID = previous.GitHubReviewID
		job.ExistingGitHubReviewURL = previous.GitHubReviewURL
		job.PreviousReviewBody = previous.RenderedBody
		job.PreviousReviewDecision = previous.Decision
		job.PreviousReviewDecidedAt = previous.CompletedAt
	}
	var publish func(context.Context, db.DBTX, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	if assessment == nil {
		if metadata.GitHubReviewID != nil && job.LegacyPublication == nil {
			if err := recoverHistoricalCodeReviewReceipt(ctx, stores, services, *zerolog.Ctx(ctx), job, metadata); err != nil {
				return codeReviewSubmission{}, false, err
			}
			return codeReviewSubmission{}, false, errCodeReviewPublicationSuperseded
		}
		if completion == nil {
			return codeReviewSubmission{}, false, errors.New("legacy review publication requires its completion data")
		}
		publish = func(lockCtx context.Context, lockDB db.DBTX, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
			return publishLegacyCodeReview(lockCtx, lockDB, stores, services, job, request, *completion)
		}
	} else {
		publish = func(lockCtx context.Context, lockDB db.DBTX, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
			jobID, hasJob := jobctx.JobIDFromContext(ctx)
			token, hasToken := jobctx.LockTokenFromContext(ctx)
			if !hasJob || !hasToken {
				return codereviewsvc.SubmitReviewResult{}, false, errors.New("full assessment publication requires an active job lease")
			}
			lockedReviews := db.NewCodeReviewStore(lockDB)
			if err := lockedReviews.LockAssessmentPublicationJob(lockCtx, assessment.OrgID, jobID, token); err != nil {
				return codereviewsvc.SubmitReviewResult{}, false, err
			}
			current, err := db.NewCodeReviewAssessmentStore(lockDB).GetByID(lockCtx, assessment.OrgID, assessment.ID)
			if err != nil {
				return codereviewsvc.SubmitReviewResult{}, false, err
			}
			unsent := current.Status == models.CodeReviewAssessmentRunning && current.PublicationState == models.CodeReviewPublicationNotStarted
			publishing := current.Status == models.CodeReviewAssessmentPublishing && (current.PublicationState == models.CodeReviewPublicationReserved || current.PublicationState == models.CodeReviewPublicationUncertain)
			if !unsent && !publishing || current.Generation != assessment.Generation || current.InputDigest != assessment.InputDigest || current.ResultOrigin == nil || unsent && current.HeadSHA != job.HeadSHA {
				return codereviewsvc.SubmitReviewResult{}, false, db.ErrCodeReviewAssessmentState
			}
			if current.PublicationState == models.CodeReviewPublicationUncertain && metadata.GitHubReviewID != nil {
				// Persist a bounded repair attempt before networking. The current job
				// may retry transient failures, but the sweeper must not recreate it
				// forever when the known legacy receipt cannot be verified.
				if !hasAssessmentFormalApprovalNotAttempted(current) {
					if err := stores.CodeReviewAssessments.NoteUncertainPublication(lockCtx, current.OrgID, current.ID, current.Generation, current.InputDigest, db.CodeReviewPublicationLegacyReceiptAttempted); err != nil {
						return codereviewsvc.SubmitReviewResult{}, false, err
					}
				}
				reconciler, ok := services.CodeReviews.(interface {
					ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
				})
				if !ok {
					return codereviewsvc.SubmitReviewResult{}, false, errCodeReviewPublicationPaused
				}
				request.ExpectedReviewID = *metadata.GitHubReviewID
				result, found, err := reconciler.ReconcileAssessmentPublication(lockCtx, request)
				if err != nil {
					return codereviewsvc.SubmitReviewResult{}, false, err
				}
				if !found || result.ID != *metadata.GitHubReviewID ||
					(request.ExistingReviewID == 0 && result.SubmittedCommitSHA != current.HeadSHA) ||
					(request.Decision == codereviewsvc.SubmitReviewDecisionApproved && result.FormalApprovalID == nil) {
					return codereviewsvc.SubmitReviewResult{}, false, errCodeReviewPublicationPaused
				}
				return result, true, nil
			}
			finalRepair := isFinalApprovalRepair(current)
			var freshnessErr error
			if hasAssessmentFormalApprovalNotAttempted(current) {
				// Revoked policy is sufficient for guarded rollback. Do not
				// let another evidence fetch consume the final recovery attempt.
				freshnessErr = db.RunWithCodeReviewPublicationPolicyFence(lockCtx, lockDB, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
					return verifyCodeReviewPublicationPolicy(lockCtx, fence, job.OrgID, job.RepositoryID, current.PolicyID, request.Decision)
				})
			}
			if freshnessErr == nil {
				var fresh codereviewsvc.AssessmentInputCaptureResult
				fresh, freshnessErr = captureFreshFullAssessmentForPublication(lockCtx, services, job, current, finalRepair)
				if freshnessErr == nil && decision == models.CodeReviewDecisionApproved {
					freshnessErr = verifyFullAssessmentApproval(lockCtx, lockedReviews, stores, services, job, fresh)
				}
			}
			if freshnessErr == nil && !finalRepair {
				var result codereviewsvc.SubmitReviewResult
				attemptStartedReserved := false
				err := db.RunWithCodeReviewPublicationPolicyFence(lockCtx, lockDB, job.OrgID, job.RepositoryID, func(fence db.DBTX) error {
					freshnessErr = verifyCodeReviewPublicationPolicy(lockCtx, fence, job.OrgID, job.RepositoryID, current.PolicyID, request.Decision)
					if freshnessErr != nil {
						return nil
					}
					if current.PublicationState == models.CodeReviewPublicationNotStarted {
						// Reserve only after the locked capture succeeds. A provider wait
						// must retain the original running/not_started state so cancellation,
						// replacement and terminal retry cleanup keep their existing meaning.
						if err := reserveFullAssessmentPublication(lockCtx, stores.ThreadSendTx, current, job.HeadSHA); err != nil {
							return err
						}
						current.Status = models.CodeReviewAssessmentPublishing
						current.PublicationState = models.CodeReviewPublicationReserved
						assessment.Status = current.Status
						assessment.PublicationState = current.PublicationState
					}
					if current.PublicationState == models.CodeReviewPublicationReserved {
						// Use the pool-backed store so this state commits before the
						// external send, independently of the publication lock txn.
						if err := stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(lockCtx, current.OrgID, current.ID, current.Generation, current.InputDigest); err != nil {
							return err
						}
						attemptStartedReserved = true
					}
					var submitErr error
					result, submitErr = submitAssessmentPublication(lockCtx, stores, services, current, request, attemptStartedReserved)
					return submitErr
				})
				if err != nil {
					return result, false, err
				}
				if freshnessErr == nil {
					return result, false, nil
				}
			}
			err = freshnessErr
			if !finalRepair && err != nil && !errors.Is(err, errFullAssessmentInputsChanged) && !errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable) && !errors.Is(err, errFullAssessmentFreshnessInconclusive) {
				return codereviewsvc.SubmitReviewResult{}, false, err
			}
			if current.PublicationState == models.CodeReviewPublicationNotStarted || current.PublicationState == models.CodeReviewPublicationReserved {
				return codereviewsvc.SubmitReviewResult{}, false, err
			}
			allowRepair := errors.Is(err, errFullAssessmentInputsChanged) || !finalRepair && errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable)
			result, found, restored, reconcileErr := reconcileAssessmentPublication(lockCtx, lockDB, stores, services, current, request, allowRepair)
			if reconcileErr != nil {
				return codereviewsvc.SubmitReviewResult{}, false, reconcileErr
			}
			if restored {
				return codereviewsvc.SubmitReviewResult{}, false, err
			}
			if !found {
				if !hasAssessmentFormalApprovalNotAttempted(current) {
					if noteErr := stores.CodeReviewAssessments.NoteUncertainPublication(lockCtx, current.OrgID, current.ID, current.Generation, current.InputDigest, "review marker not found; pending reconciliation"); noteErr != nil {
						return codereviewsvc.SubmitReviewResult{}, false, noteErr
					}
				}
				if finalRepair {
					return codereviewsvc.SubmitReviewResult{}, false, errCodeReviewPublicationPaused
				}
				return codereviewsvc.SubmitReviewResult{}, false, errors.New("full assessment publication uncertain: review marker not found; pending reconciliation")
			}
			return result, true, nil
		}
	}
	if assessment != nil && assessment.PublicationState == models.CodeReviewPublicationUncertain && metadata.GitHubReviewID != nil {
		// Receipt lookup does not need to reconstruct comments or fetch a diff.
		changedFiles = []codereviewsvc.PullRequestFile{}
	}
	submission, submitted, err := submitCodeReviewToGitHubWithOptions(ctx, stores, services, job, metadata, decision, body, changedFiles, publish, assessment != nil)
	if err != nil {
		if errors.Is(err, errLegacyHistoricalPublicationRecorded) {
			finishHistoricalCodeReview(ctx, stores, services, *zerolog.Ctx(ctx), job)
			return submission, submitted, errCodeReviewPublicationSuperseded
		}
		if errors.Is(err, errLegacyPublicationRestored) {
			if settleErr := retireIneligibleFullReview(ctx, stores, services, job, nil, legacyApprovalWithdrawnReason); settleErr != nil {
				return submission, submitted, settleErr
			}
			return submission, submitted, errCodeReviewPublicationSuperseded
		}
		if assessment == nil && errors.Is(err, errFullAssessmentInputsChanged) {
			if job.LegacyPublication != nil && !job.LegacyPublication.NoWriteAttempted {
				return submission, submitted, pendingLegacyCodeReviewReceipt("waiting for legacy review receipt after policy changed")
			}
			if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
				if settleErr := retireIneligibleFullReview(ctx, stores, services, job, nil, fullAssessmentRetirementReason(err, "")); settleErr != nil {
					return submission, submitted, settleErr
				}
				return submission, submitted, errCodeReviewPublicationSuperseded
			}
			if handoffErr := replaceLegacyReviewForChangedPolicy(ctx, stores, services, job, metadata); handoffErr != nil {
				return submission, submitted, handoffErr
			}
			return submission, submitted, errCodeReviewPublicationSuperseded
		}
		if assessment != nil && (errors.Is(err, errFullAssessmentInputsChanged) || errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable)) {
			if supersedeErr := supersedeUnsentFullPublication(ctx, stores, services, job, *assessment, err); supersedeErr != nil {
				return submission, submitted, supersedeErr
			}
			return submission, submitted, errCodeReviewPublicationSuperseded
		}
		return submission, submitted, err
	}
	if assessment != nil && submission.GitHubReviewID != nil && assessment.PublicationState != models.CodeReviewPublicationConfirmed {
		receipt, err := fullAssessmentPublicationReceipt(assessment.ID, assessment.InputDigest, job.HeadSHA, submission.GitHubReviewID, submission.GitHubReviewURL, submission.FormalApprovalID, submission.FormalApprovalURL)
		if err != nil {
			return submission, submitted, err
		}
		if err := recordFullAssessmentPublication(ctx, stores.ThreadSendTx, *assessment, receipt, submission.GitHubReviewID, submission.GitHubReviewURL); err != nil {
			return submission, submitted, err
		}
		assessment.PublicationState = models.CodeReviewPublicationConfirmed
	}
	return submission, submitted, nil
}

func replaceLegacyReviewForChangedPolicy(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata) error {
	pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		return capturedIdentityHandoffRetry(fmt.Errorf("load pull request for replacement: %w", err))
	}
	head, base := codeReviewCurrentRevision(pr, nil)
	return supersedeCodeReviewAfterReplacement(ctx, stores, services, *zerolog.Ctx(ctx), job, metadata, pr, codereviewsvc.ReviewChangedInput{
		GitHubRepo: pr.GitHubRepo, GitHubPRNumber: pr.GitHubPRNumber, GitHubPRURL: pr.GitHubPRURL,
		PullRequestTitle: pr.Title, PullRequestAuthor: codeReviewAuthor(job, pr), BaseSHA: base, HeadSHA: head,
		FromFork: job.FromFork,
	}, []string{"policy_id"}, "repository review policy changed before publication")
}

func supersedeUnsentFullPublication(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, assessment models.CodeReviewAssessment, cause error) error {
	const reason = "inputs changed before publication"
	detail := "full_review:" + reason
	retirementReason := fullAssessmentRetirementReason(cause, stringPtrValue(assessment.FailureDetail))
	if retirementReason != "" {
		return retireIneligibleFullReview(ctx, stores, services, job, &assessment.ID, retirementReason)
	}
	current, err := stores.CodeReviewAssessments.GetByID(ctx, assessment.OrgID, assessment.ID)
	if err != nil {
		return err
	}
	if current.Status == models.CodeReviewAssessmentPublishing && current.PublicationState == models.CodeReviewPublicationReserved {
		if err := stores.CodeReviewAssessments.SupersedeUnsentPublication(ctx, current.OrgID, current.ID, current.Generation, current.InputDigest, detail); err != nil {
			return err
		}
	} else if (current.Status == models.CodeReviewAssessmentRunning || current.Status == models.CodeReviewAssessmentReserved) && current.PublicationState == models.CodeReviewPublicationNotStarted {
		if err := stores.CodeReviewAssessments.Supersede(ctx, current.OrgID, current.ID, current.Generation, current.InputDigest, detail); err != nil {
			return err
		}
	} else if current.Status != models.CodeReviewAssessmentSuperseded || current.FailureDetail == nil || *current.FailureDetail != detail {
		return db.ErrCodeReviewAssessmentState
	}
	if _, err := stores.CodeReviews.MarkStale(ctx, current.OrgID, current.SessionID, reason); err != nil {
		return err
	}
	if err := settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, current); err != nil {
		return err
	}
	if services == nil || services.CodeReviewLifecycle == nil {
		return errors.New("full assessment replacement scheduler unavailable")
	}
	fallback, ok := services.CodeReviewLifecycle.(codeReviewAssessmentFallback)
	if !ok {
		return errors.New("full assessment replacement scheduler unavailable")
	}
	return fallback.FallbackAssessmentToFull(ctx, current.OrgID, current.ID, reason)
}

func retireIneligibleFullReview(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, assessmentID *uuid.UUID, reason string) error {
	if stores.ThreadSendTx == nil {
		return errors.New("ineligible full review settlement requires transaction support")
	}
	if err := db.NewCodeReviewScheduleStore(stores.ThreadSendTx).SettleIneligibleFullReview(ctx, job.OrgID, job.RepositoryID, job.PullRequestID, job.SessionID, assessmentID, reason); err != nil {
		return err
	}
	return finishRetiredFullReview(ctx, stores, services, *zerolog.Ctx(ctx), job)
}

func finishRetiredFullReview(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) error {
	if err := cancelActiveCodeReviewThreads(ctx, stores, services, logger, job); err != nil {
		return err
	}
	reconcileCodeReviewSessionStale(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	return nil
}

func fullAssessmentCoverage(policy models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult, manifest codereviewsvc.ReviewInputManifest) bool {
	if !manifest.ReuseEligible || policy.AgentRoster.EffectiveReviewerCount() < 1 {
		return false
	}
	allowedReviewers := make(map[string]struct{}, len(policy.AgentRoster.Reviewers))
	for index, provider := range policy.AgentRoster.Reviewers {
		allowedReviewers[codeReviewReviewerKey(index, provider)] = struct{}{}
	}
	completedKeys := make(map[string]struct{}, policy.AgentRoster.EffectiveReviewerCount())
	completedReviewers := 0
	selectedOrchestrator := false
	safeSelectedOrchestrator := false
	for _, result := range results {
		switch result.Role {
		case models.CodeReviewAgentRoleReviewer:
			state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
			if ok && state.Unavailable {
				continue
			}
			if result.Status == models.CodeReviewAgentResultStatusFailed {
				// Ranked rosters can fall through to another reviewer. A failed
				// candidate does not count as coverage, but any write violation
				// still makes the source conversation unsafe to reuse.
				if ok && (state.ReadOnlyViolation || state.Reverted) {
					return false
				}
				continue
			}
			if result.Status != models.CodeReviewAgentResultStatusCompleted || !ok || !state.ReadOnly || state.ReadOnlyViolation || state.Reverted || state.Error != "" || !codeReviewReviewerResultHasUsableOutput(result) {
				return false
			}
			if _, allowed := allowedReviewers[state.ReviewerKey]; !allowed {
				return false
			}
			if _, duplicate := completedKeys[state.ReviewerKey]; duplicate {
				return false
			}
			completedKeys[state.ReviewerKey] = struct{}{}
			completedReviewers++
		case models.CodeReviewAgentRoleOrchestrator:
			state, ok := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
			if result.Status == models.CodeReviewAgentResultStatusCompleted && ok && state.SynthesisValidated && codeReviewOrchestratorSynthesisUsable(state.Synthesis) && !selectedOrchestrator {
				// The full decision renderer chooses the first validated
				// synthesis. A later valid result cannot silently become the
				// recheck source for a different set of requirements.
				selectedOrchestrator = true
				_, threadErr := uuid.Parse(state.ThreadID)
				safeSelectedOrchestrator = threadErr == nil && state.ReadOnly && !state.ReadOnlyViolation && !state.Reverted && state.Error == ""
			}
		}
	}
	return safeSelectedOrchestrator && completedReviewers >= policy.AgentRoster.EffectiveReviewerCount() && completedReviewers >= policy.AgentRoster.RequireReviewerQuorum
}

type fullAssessmentStructuredOutcome struct {
	DescriptionAssessments   []codeReviewDescriptionAssessment `json:"description_assessments"`
	RiskReasons              []models.CodeReviewRiskReason     `json:"risk_reasons"`
	CoverageComplete         bool                              `json:"coverage_complete"`
	SizeLimitOverrideApplied bool                              `json:"size_limit_override_applied,omitempty"`
}

func fullAssessmentOutcome(results []models.CodeReviewAgentResult, decision models.CodeReviewDecisionEvaluation, coverage bool) (json.RawMessage, error) {
	synthesis := codeReviewOrchestratorSynthesisFromResults(results)
	return json.Marshal(fullAssessmentStructuredOutcome{
		DescriptionAssessments:   append([]codeReviewDescriptionAssessment{}, synthesis.DescriptionAssessments...),
		RiskReasons:              decision.RiskReasonDetails,
		CoverageComplete:         coverage,
		SizeLimitOverrideApplied: len(decision.OverriddenSizeLimits) > 0,
	})
}

func failFullAssessmentForSession(ctx context.Context, stores *Stores, job runCodeReviewPayload, detail string) error {
	if stores == nil || stores.CodeReviewAssessments == nil {
		return nil
	}
	assessment, err := stores.CodeReviewAssessments.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if assessment.Status == models.CodeReviewAssessmentFailed || assessment.Status == models.CodeReviewAssessmentCompleted || assessment.Status == models.CodeReviewAssessmentSuperseded || assessment.Status == models.CodeReviewAssessmentCancelled {
		return settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, assessment)
	}
	if err := stores.CodeReviewAssessments.Fail(ctx, job.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, detail); err != nil {
		return err
	}
	return settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, assessment)
}

func supersedeFullAssessmentForSession(ctx context.Context, stores *Stores, job runCodeReviewPayload, detail string) error {
	if stores == nil || stores.CodeReviewAssessments == nil {
		return nil
	}
	assessment, err := stores.CodeReviewAssessments.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if assessment.Status == models.CodeReviewAssessmentSuperseded || assessment.Status == models.CodeReviewAssessmentCompleted {
		return settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, assessment)
	}
	if err := stores.CodeReviewAssessments.Supersede(ctx, job.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, detail); err != nil {
		return err
	}
	return settleFullAssessmentScheduler(ctx, stores.ThreadSendTx, assessment)
}

func settleFullAssessmentScheduler(ctx context.Context, txStarter db.TxStarter, assessment models.CodeReviewAssessment) error {
	if txStarter == nil {
		return fmt.Errorf("assessment settlement requires transaction support")
	}
	return db.NewCodeReviewScheduleStore(txStarter).SettleAssessment(ctx, assessment.OrgID, assessment.ID)
}

// reconcileCompletedFullAssessment repairs a crash after legacy completion.
// The immutable staged result is authoritative; a later poll must not rerun
// synthesis or substitute current PR evidence into this assessment.
func reconcileCompletedFullAssessment(ctx context.Context, stores *Stores, metadata models.CodeReviewSessionMetadata) error {
	if stores == nil || stores.CodeReviewAssessments == nil {
		return nil
	}
	assessment, err := stores.CodeReviewAssessments.GetBySessionID(ctx, metadata.OrgID, metadata.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if assessment.Status == models.CodeReviewAssessmentCompleted {
		return nil
	}
	if assessment.ResultOrigin == nil || assessment.Decision == nil || assessment.Acceptable == nil || assessment.RenderedBody == nil || len(assessment.StructuredOutcome) == 0 {
		return db.ErrCodeReviewAssessmentState
	}
	if assessment.PublicationState == models.CodeReviewPublicationNotStarted {
		if metadata.GitHubReviewID == nil {
			if err := stores.CodeReviewAssessments.MarkPublicationNotRequired(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest); err != nil {
				return err
			}
			assessment.PublicationState = models.CodeReviewPublicationNotRequired
		} else {
			if err := stores.CodeReviewAssessments.ReservePublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, assessment.HeadSHA); err != nil {
				return err
			}
			assessment.Status = models.CodeReviewAssessmentPublishing
			assessment.PublicationState = models.CodeReviewPublicationReserved
		}
	}
	if assessment.PublicationState == models.CodeReviewPublicationReserved || assessment.PublicationState == models.CodeReviewPublicationUncertain {
		if metadata.GitHubReviewID == nil {
			return db.ErrCodeReviewAssessmentState
		}
		receipt, err := fullAssessmentPublicationReceipt(assessment.ID, assessment.InputDigest, assessment.HeadSHA, metadata.GitHubReviewID, metadata.GitHubReviewURL, nil, nil)
		if err != nil {
			return err
		}
		if err := stores.CodeReviewAssessments.RecordPublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewPublicationConfirmed, receipt, metadata.GitHubReviewID, metadata.GitHubReviewURL); err != nil {
			return err
		}
		assessment.PublicationState = models.CodeReviewPublicationConfirmed
	}
	if assessment.PublicationState != models.CodeReviewPublicationConfirmed && assessment.PublicationState != models.CodeReviewPublicationNotRequired {
		return db.ErrCodeReviewAssessmentState
	}
	if stores.ThreadSendTx == nil {
		return fmt.Errorf("assessment reconciliation requires transaction")
	}
	tx, err := stores.ThreadSendTx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	store := db.NewCodeReviewAssessmentStore(tx)
	if err := db.NewCodeReviewRecheckStore(tx).LockFullAssessmentCompletion(ctx, tx, assessment.OrgID, assessment.PullRequestID); err != nil {
		return err
	}
	if err := store.LinkFullReviewEvidence(ctx, assessment.OrgID, assessment.ID, assessment.SessionID); err != nil {
		return err
	}
	if assessment.CoverageComplete {
		claimed, err := db.NewCodeReviewRecheckStore(tx).ClaimFullAssessmentOwner(ctx, tx, assessment.OrgID, assessment.SessionID, assessment.PullRequestID)
		if err != nil {
			return err
		}
		if !claimed {
			return fmt.Errorf("full assessment conversation is not yet drained: %w", db.ErrCodeReviewAssessmentState)
		}
	}
	if err := store.Complete(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewAssessmentCompletion{ResultOrigin: *assessment.ResultOrigin, CoverageComplete: assessment.CoverageComplete, Decision: *assessment.Decision, Acceptable: *assessment.Acceptable, RiskReasonDetails: assessment.RiskReasonDetails, StructuredOutcome: assessment.StructuredOutcome, RenderedBody: *assessment.RenderedBody}); err != nil {
		return err
	}
	if err := db.NewCodeReviewScheduleStore(tx).SettleAssessmentInTx(ctx, assessment.OrgID, tx, assessment.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// resumeStagedFullAssessment consumes the already committed decision after a
// worker crash. It never re-renders a body with a new timestamp or asks the
// model for another synthesis to repair publication state.
func resumeStagedFullAssessment(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata, assessment models.CodeReviewAssessment, changedFiles []codereviewsvc.PullRequestFile) error {
	if assessment.Status == models.CodeReviewAssessmentSuperseded && assessment.FailureDetail != nil {
		if strings.HasPrefix(*assessment.FailureDetail, "full_review_queued:") {
			return errCodeReviewPublicationSuperseded
		}
		if strings.HasPrefix(*assessment.FailureDetail, "full_review:") {
			if err := supersedeUnsentFullPublication(ctx, stores, services, job, assessment, nil); err != nil {
				return err
			}
			return errCodeReviewPublicationSuperseded
		}
	}
	if assessment.ResultOrigin == nil || assessment.Decision == nil || assessment.Acceptable == nil || assessment.RenderedBody == nil || len(assessment.StructuredOutcome) == 0 {
		return db.ErrCodeReviewAssessmentState
	}
	var outcome struct {
		SizeLimitOverrideApplied bool `json:"size_limit_override_applied"`
	}
	if err := json.Unmarshal(assessment.StructuredOutcome, &outcome); err != nil {
		return fmt.Errorf("decode staged full assessment outcome: %w", err)
	}
	logger := *zerolog.Ctx(ctx)
	var pr models.PullRequest
	if stores.PullRequests != nil {
		var err error
		pr, err = stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
		if err != nil {
			return fmt.Errorf("load staged review pull request: %w", err)
		}
	}
	// Cancellation may arrive while freshness is being retried. It can stop an
	// unsent review, while uncertain or confirmed sends still need receipts.
	unsent := metadata.GitHubReviewID == nil && assessment.PublicationReceipt == nil && assessment.GitHubReviewID == nil &&
		(assessment.PublicationState == models.CodeReviewPublicationNotStarted || assessment.PublicationState == models.CodeReviewPublicationReserved)
	if unsent {
		if err := stopUnsentStagedReviewIfParentCancelled(ctx, stores, services, logger, job, pr, assessment); err != nil {
			return err
		}
	}
	if assessment.PublicationState == models.CodeReviewPublicationNotStarted {
		if err := verifyFullAssessmentWithoutPublisher(ctx, services, job, assessment); err != nil {
			if errors.Is(err, errFullAssessmentInputsChanged) || errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable) {
				if recoveryErr := supersedeUnsentFullPublication(ctx, stores, services, job, assessment, err); recoveryErr != nil {
					return recoveryErr
				}
				return errCodeReviewPublicationSuperseded
			}
			return err
		}
	}
	filesAvailable := changedFiles != nil
	if changedFiles == nil && unsent && stores.PullRequests != nil {
		var err error
		changedFiles, filesAvailable, err = loadCodeReviewChangedFiles(ctx, stores, services, job, pr)
		if err != nil {
			return fmt.Errorf("restore staged review change metrics: %w", err)
		}
	}
	if unsent {
		findings, err := stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
		if err != nil {
			return fmt.Errorf("restore staged inline findings: %w", err)
		}
		if len(findings) > 0 {
			policy, err := stores.CodeReviews.GetPolicyByID(ctx, job.OrgID, job.PolicyID)
			if err != nil {
				return fmt.Errorf("load staged inline finding policy: %w", err)
			}
			if err := ensureCodeReviewInlineSelection(ctx, stores.CodeReviews, job, findings, changedFiles, policy.Config().InlineCommentLimit); err != nil {
				return fmt.Errorf("restore staged inline selection: %w", err)
			}
		}
		if err := stopUnsentStagedReviewIfParentCancelled(ctx, stores, services, logger, job, pr, assessment); err != nil {
			return err
		}
	}
	if metadata.Status == models.CodeReviewSessionStatusRunning || metadata.Status == models.CodeReviewSessionStatusQueued {
		if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhasePublishing); err != nil {
			return fmt.Errorf("restore staged review publishing phase: %w", err)
		}
	}
	submission, _, err := submitFullReviewWithAssessment(ctx, stores, services, job, metadata, &assessment, *assessment.Decision, *assessment.RenderedBody, changedFiles, nil)
	if err != nil {
		return err
	}
	finalBody := *assessment.RenderedBody
	if submission.FinalReviewBody != "" {
		finalBody = submission.FinalReviewBody
	}
	var reasons []models.CodeReviewRiskReason
	if len(assessment.RiskReasonDetails) > 0 {
		if err := json.Unmarshal(assessment.RiskReasonDetails, &reasons); err != nil {
			return fmt.Errorf("decode staged risk reasons: %w", err)
		}
	}
	legacy := db.CompleteCodeReviewParams{
		SessionID:                job.SessionID,
		Decision:                 *assessment.Decision,
		Acceptable:               *assessment.Acceptable,
		GitHubReviewID:           submission.GitHubReviewID,
		GitHubReviewURL:          submission.GitHubReviewURL,
		FinalReviewBody:          finalBody,
		RiskReasonDetails:        reasons,
		SizeLimitOverrideApplied: outcome.SizeLimitOverrideApplied,
	}
	if filesAvailable {
		additions, deletions := codeReviewLineChanges(changedFiles)
		legacy.Additions, legacy.Deletions = &additions, &deletions
	}
	removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
	if err := completeFullAssessment(ctx, stores.ThreadSendTx, assessment, legacy, assessment.StructuredOutcome, assessment.CoverageComplete, *assessment.RenderedBody); err != nil {
		return err
	}
	logCodeReviewFirstReviewerStart(ctx, stores, logger, job, metadata.CreatedAt)
	return nil
}

// prepareFullAssessment captures source inputs before any reviewer fanout. A
// stable ID lets a worker retry restore the same visual snapshot after a crash.
// Legacy jobs and disabled deployments continue without an assessment.
func prepareFullAssessment(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata) (*models.CodeReviewAssessment, *codereviewsvc.AssessmentInputCaptureResult, error) {
	if job.LegacyPublication != nil || stores == nil || services == nil || stores.CodeReviewAssessments == nil || !services.CodeReviewAssessmentsEnabled || services.CodeReviewInputCapture == nil {
		return nil, nil, nil
	}
	assessmentID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("code-review-full:"+job.SessionID.String()))
	existing, err := stores.CodeReviewAssessments.GetBySessionID(ctx, job.OrgID, job.SessionID)
	if err == nil {
		return &existing, nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	// Once non-reusable reviewers have started, a later successful capture
	// cannot retroactively describe their inputs (including REVIEW.md).
	if services.CodeReviewRepositoryGuidance != nil {
		results, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
		if err != nil {
			return nil, nil, err
		}
		if len(results) > 0 {
			return nil, nil, nil
		}
	}
	captured, err := services.CodeReviewInputCapture.CaptureAssessmentInputs(ctx, codereviewsvc.AssessmentInputCaptureRequest{OrgID: job.OrgID, RepositoryID: job.RepositoryID, PullRequestID: job.PullRequestID, SessionID: job.SessionID, AssessmentID: assessmentID, RequestContext: job.RequestContext})
	if err != nil {
		if errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable) {
			// A complete reusable fingerprint is unavailable, but the normal
			// full-review controller can still assess and publish this PR.
			return nil, nil, nil
		}
		return nil, nil, classifyGitHubJobError(err, job.SessionID.String())
	}
	if fields := fullAssessmentQueuedIdentityChanges(job, metadata, captured); len(fields) > 0 {
		return nil, &captured, &fullAssessmentQueuedIdentityChanged{Fields: fields}
	}
	generation := int64(1)
	var previousID, previousPublishedID *uuid.UUID
	previous, err := stores.CodeReviewAssessments.GetLatestForPR(ctx, job.OrgID, job.PullRequestID)
	if err == nil {
		generation = previous.Generation + 1
		previousID = &previous.ID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	previousPublished, err := stores.CodeReviewAssessments.GetLatestPublishedForPR(ctx, job.OrgID, job.PullRequestID)
	if err == nil {
		previousPublishedID = &previousPublished.ID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	capture, err := codereviewsvc.AssessmentCaptureFromManifest(models.CodeReviewAssessmentCapture{ID: assessmentID, OrgID: job.OrgID, RepositoryID: job.RepositoryID, PullRequestID: job.PullRequestID, PolicyID: job.PolicyID, SessionID: job.SessionID, Generation: generation, PreviousAssessmentID: previousID, PreviousPublishedAssessmentID: previousPublishedID, ReviewScope: models.CodeReviewScopeFull, RouteReason: models.CodeReviewRouteInitialFull, PublicationKey: job.OutputKey}, captured.Manifest)
	if err != nil {
		return nil, nil, err
	}
	created, _, err := stores.CodeReviewAssessments.Create(ctx, capture)
	if err != nil {
		return nil, nil, err
	}
	if created.Status == models.CodeReviewAssessmentReserved {
		if err := stores.CodeReviewAssessments.MarkRunning(ctx, created.OrgID, created.ID, created.Generation, created.InputDigest); err != nil {
			return nil, nil, err
		}
		created.Status = models.CodeReviewAssessmentRunning
	}
	return &created, &captured, nil
}

// completeFullAssessment commits the legacy full-review record, evidence
// attribution, and immutable assessment outcome in one transaction. The caller
// has already reconciled any external GitHub write against this assessment's
// publication key; absence of a GitHub publisher is explicitly not_required.
func completeFullAssessment(ctx context.Context, txStarter db.TxStarter, assessment models.CodeReviewAssessment, legacy db.CompleteCodeReviewParams, outcome json.RawMessage, coverageComplete bool, assessmentBody string) error {
	if txStarter == nil {
		return fmt.Errorf("assessment completion requires a transaction")
	}
	if assessment.ReviewScope != models.CodeReviewScopeFull || assessment.SessionID != legacy.SessionID || assessment.Status != models.CodeReviewAssessmentRunning && assessment.Status != models.CodeReviewAssessmentPublishing {
		return db.ErrCodeReviewAssessmentState
	}
	tx, err := txStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	assessments := db.NewCodeReviewAssessmentStore(tx)
	if err := db.NewCodeReviewRecheckStore(tx).LockFullAssessmentCompletion(ctx, tx, assessment.OrgID, assessment.PullRequestID); err != nil {
		return err
	}
	if err := assessments.LinkFullReviewEvidence(ctx, assessment.OrgID, assessment.ID, assessment.SessionID); err != nil {
		return err
	}
	if assessment.PublicationState == models.CodeReviewPublicationNotStarted {
		if err := assessments.MarkPublicationNotRequired(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest); err != nil {
			return err
		}
	}
	if _, err := db.NewCodeReviewStore(tx).CompleteReview(ctx, assessment.OrgID, legacy); err != nil {
		return err
	}
	if coverageComplete {
		claimed, err := db.NewCodeReviewRecheckStore(tx).ClaimFullAssessmentOwner(ctx, tx, assessment.OrgID, assessment.SessionID, assessment.PullRequestID)
		if err != nil {
			return err
		}
		if !claimed {
			return fmt.Errorf("full assessment conversation is not yet drained: %w", db.ErrCodeReviewAssessmentState)
		}
	}
	reasons, err := json.Marshal(legacy.RiskReasonDetails)
	if err != nil {
		return fmt.Errorf("encode assessment risk reasons: %w", err)
	}
	if err := assessments.Complete(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewAssessmentCompletion{
		ResultOrigin:      models.CodeReviewResultExecuted,
		CoverageComplete:  coverageComplete,
		Decision:          legacy.Decision,
		Acceptable:        legacy.Acceptable,
		RiskReasonDetails: reasons,
		StructuredOutcome: outcome,
		RenderedBody:      assessmentBody,
	}); err != nil {
		return err
	}
	if assessment.PreviousAssessmentID != nil {
		previous, err := assessments.GetByID(ctx, assessment.OrgID, *assessment.PreviousAssessmentID)
		if err != nil {
			return err
		}
		if previous.SessionID != assessment.SessionID {
			if _, err := db.NewCodeReviewRecheckStore(tx).RetireOwnerForCompletedReplacement(ctx, tx, assessment.OrgID, previous.SessionID, assessment.PullRequestID, assessment.ID); err != nil {
				return err
			}
		}
	}
	if err := db.NewCodeReviewScheduleStore(tx).SettleAssessmentInTx(ctx, assessment.OrgID, tx, assessment.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// reserveFullAssessmentPublication fences the exact input and commit before a
// GitHub submission. The caller must reconcile a prior reserved/uncertain
// marker rather than allocating a new publication key after a retry.
func reserveFullAssessmentPublication(ctx context.Context, tx db.DBTX, assessment models.CodeReviewAssessment, commitSHA string) error {
	if assessment.Status != models.CodeReviewAssessmentRunning {
		return db.ErrCodeReviewAssessmentState
	}
	return db.NewCodeReviewAssessmentStore(tx).ReservePublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, commitSHA)
}

func recordFullAssessmentPublication(ctx context.Context, tx db.DBTX, assessment models.CodeReviewAssessment, receipt json.RawMessage, reviewID *int64, reviewURL *string) error {
	return db.NewCodeReviewAssessmentStore(tx).RecordPublication(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewPublicationConfirmed, receipt, reviewID, reviewURL)
}

func fullAssessmentPublicationReceipt(assessmentID uuid.UUID, inputDigest, commitSHA string, reviewID *int64, reviewURL *string, formalApprovalID *int64, formalApprovalURL *string) (json.RawMessage, error) {
	return json.Marshal(struct {
		AssessmentID       uuid.UUID `json:"assessment_id"`
		InputDigest        string    `json:"input_digest"`
		SubmittedCommitSHA string    `json:"submitted_commit_sha"`
		GitHubReviewID     *int64    `json:"github_review_id,omitempty"`
		GitHubReviewURL    *string   `json:"github_review_url,omitempty"`
		FormalApprovalID   *int64    `json:"formal_approval_id,omitempty"`
		FormalApprovalURL  *string   `json:"formal_approval_url,omitempty"`
	}{assessmentID, inputDigest, commitSHA, reviewID, reviewURL, formalApprovalID, formalApprovalURL})
}
