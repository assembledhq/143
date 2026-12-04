package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/observability"
	"github.com/assembledhq/143/internal/prompts"
	agentsvc "github.com/assembledhq/143/internal/services/agent"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	threadsvc "github.com/assembledhq/143/internal/services/thread"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

type runCodeReviewPayload struct {
	OrgID                   uuid.UUID                           `json:"org_id"`
	SessionID               uuid.UUID                           `json:"session_id"`
	MetadataID              uuid.UUID                           `json:"metadata_id"`
	RepositoryID            uuid.UUID                           `json:"repository_id"`
	PullRequestID           uuid.UUID                           `json:"pull_request_id"`
	PolicyID                uuid.UUID                           `json:"policy_id"`
	PolicyVersion           int                                 `json:"policy_version"`
	HeadSHA                 string                              `json:"head_sha"`
	FromFork                bool                                `json:"from_fork"`
	PullRequestAuthor       string                              `json:"pull_request_author,omitempty"`
	PullRequestAuthorTeams  []string                            `json:"-"`
	OutputKey               string                              `json:"review_output_key"`
	RequestedReviewerLogin  string                              `json:"requested_reviewer_login,omitempty"`
	RequestedTeamSlug       string                              `json:"requested_team_slug,omitempty"`
	RequestContext          *codereviewsvc.ReviewRequestContext `json:"request_context,omitempty"`
	PreviousOutputKey       string                              `json:"previous_review_output_key,omitempty"`
	PreviousReviewDecision  *models.CodeReviewDecision          `json:"previous_review_decision,omitempty"`
	PreviousReviewDecidedAt *time.Time                          `json:"previous_review_decided_at,omitempty"`
	PreviousReviewBody      *string                             `json:"previous_review_body,omitempty"`
	ExistingGitHubReviewID  *int64                              `json:"existing_github_review_id,omitempty"`
	ExistingGitHubReviewURL *string                             `json:"existing_github_review_url,omitempty"`
	TriggeringDisputeID     *uuid.UUID                          `json:"triggering_dispute_id,omitempty"`

	RepositoryGuidance *models.CodeReviewRepositoryGuidance `json:"-"`
	LegacyPublication  *legacyCodeReviewPublication         `json:"legacy_publication,omitempty"`
}

const codeReviewRawOutputInlineLimit = 32 * 1024
const codeReviewOrchestratorSynthesisRepairLimit = 1
const codeReviewOrchestratorFindingLimit = 50
const codeReviewOrchestratorHumanReviewReasonLimit = 10
const codeReviewOrchestratorFindingSummaryLimit = 500
const codeReviewOrchestratorFindingBodyLimit = 2_000
const codeReviewOrchestratorHumanReviewSummaryLimit = 500

var errCapturedIdentityReplacementAdmission = errors.New("queue captured-identity replacement")

type codeReviewDescriptionEvaluation struct {
	Passed               bool
	RequirementSummaries []string
}

type codeReviewDescriptionAssessmentStatus string

const (
	codeReviewDescriptionAssessmentSatisfied     codeReviewDescriptionAssessmentStatus = "satisfied"
	codeReviewDescriptionAssessmentNotApplicable codeReviewDescriptionAssessmentStatus = "not_applicable"
	codeReviewDescriptionAssessmentMissing       codeReviewDescriptionAssessmentStatus = "missing"
)

type codeReviewDescriptionAssessment struct {
	Key           string                                    `json:"key"`
	Status        codeReviewDescriptionAssessmentStatus     `json:"status"`
	EvidenceBasis models.CodeReviewDescriptionEvidenceBasis `json:"evidence_basis"`
	EvidenceIDs   []string                                  `json:"evidence_ids"`
	Reason        string                                    `json:"reason"`
	// Set only after the recheck supervisor validates a citation against its
	// immutable current text capture. Model-authored full-review output cannot
	// claim captured-text support without that independent validation.
	currentTextCitationValidated bool
}

type codeReviewOrchestratorFinding struct {
	Severity   models.CodeReviewFindingSeverity   `json:"severity"`
	Confidence models.CodeReviewFindingConfidence `json:"confidence"`
	Path       *string                            `json:"path"`
	StartLine  *int                               `json:"start_line"`
	EndLine    *int                               `json:"end_line"`
	Summary    string                             `json:"summary"`
	Body       string                             `json:"body"`
}

type codeReviewOrchestratorHumanReviewReason struct {
	Code    models.CodeReviewHumanReviewReasonCode `json:"code"`
	Summary string                                 `json:"summary"`
}

type codeReviewOrchestratorSynthesis struct {
	// ApprovalRecommended is retained as a model self-check and prose guard.
	// The backend derives the actual decision from the explicit fields below.
	ApprovalRecommended     bool                                      `json:"approval_recommended"`
	DescriptionAssessments  []codeReviewDescriptionAssessment         `json:"description_assessments"`
	Findings                []codeReviewOrchestratorFinding           `json:"findings"`
	HumanReviewReasons      []codeReviewOrchestratorHumanReviewReason `json:"human_review_reasons"`
	Summary                 string                                    `json:"summary,omitempty"`
	ReviewSummary           string                                    `json:"review_summary,omitempty"`
	RiskNotes               []string                                  `json:"risk_notes,omitempty"`
	ScopeMismatch           bool                                      `json:"scope_mismatch,omitempty"`
	UnresolvedUncertainty   bool                                      `json:"unresolved_uncertainty,omitempty"`
	UncertaintyReasons      []models.CodeReviewUncertaintyReason      `json:"uncertainty_reasons"`
	ReviewerDisagreement    bool                                      `json:"reviewer_disagreement,omitempty"`
	PromptInjectionDetected bool                                      `json:"prompt_injection_detected,omitempty"`
	DescriptionInputHash    string                                    `json:"-"`
}

func newRunCodeReviewHandler(stores *Stores, services *Services, logger zerolog.Logger) JobHandler {
	return func(ctx context.Context, _ string, payload json.RawMessage) (handlerErr error) {
		if stores == nil || stores.CodeReviews == nil {
			return fmt.Errorf("code review store unavailable")
		}
		var job runCodeReviewPayload
		if err := json.Unmarshal(payload, &job); err != nil {
			return fmt.Errorf("decode code review job payload: %w", err)
		}
		if job.OrgID == uuid.Nil || job.SessionID == uuid.Nil {
			return fmt.Errorf("org_id and session_id are required")
		}
		if job.RequestContext != nil && job.RequestContext.OverrideSizeLimits && !codeReviewCanValidateOverrideScope(services) {
			job.RequestContext.OverrideSizeLimits = false
		}
		reviewLog := codeReviewTimingLogger(ctx, logger, job)
		defer func() {
			phase := "freshness"
			ensureStartedAt := stores.CodeReviews.EnsureFreshnessRetryStartedAt
			if errors.Is(handlerErr, errCapturedIdentityReplacementAdmission) {
				phase = "captured-identity replacement"
				ensureStartedAt = stores.CodeReviews.EnsureCaptureIdentityRetryStartedAt
			} else if !errors.Is(handlerErr, errFullAssessmentFreshnessInconclusive) {
				return
			}
			var retry *RetryableError
			if !errors.As(handlerErr, &retry) {
				return
			}
			jobID, hasJob := jobctx.JobIDFromContext(ctx)
			lockToken, hasLease := jobctx.LockTokenFromContext(ctx)
			if !hasJob || !hasLease {
				handlerErr = fmt.Errorf("%s retry requires an active controller lease", phase)
				return
			}
			startedAt, owned, err := ensureStartedAt(ctx, job.OrgID, job.SessionID, jobID, lockToken)
			if err != nil {
				handlerErr = err
				return
			}
			if !owned {
				handlerErr = fmt.Errorf("%s retry lost its controller lease: %w", phase, db.ErrCodeReviewAssessmentState)
				return
			}
			retry.RetryWindowStartedAt = &startedAt
		}()
		attemptStage := observability.BeginStage(true, reviewLog, "review_controller_attempt")
		defer func() { attemptStage.End(codeReviewStageOutcome(ctx, handlerErr)) }()
		maintainCodeReviewWorkspaceHolder(ctx, stores, reviewLog, job)
		defer func() {
			holdCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			maintainCodeReviewWorkspaceHolder(holdCtx, stores, reviewLog, job)
		}()
		registerCodeReviewDeadLetterReconciliation(ctx, stores, services, logger, job)
		registerCodeReviewRetryScheduledWait(ctx, stores.CodeReviews, logger, job)
		if recovered, err := recoverStagedFullAssessment(reviewLog.WithContext(ctx), stores, services, job); recovered || err != nil {
			if errors.Is(err, errCodeReviewPublicationSuperseded) || errors.Is(err, errCodeReviewPublicationPaused) || errors.Is(err, errCodeReviewParentCancelled) {
				return nil
			}
			if err == nil {
				reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
				enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
			}
			return err
		}
		if job.LegacyPublication != nil {
			err := resumeLegacyCodeReviewPublication(reviewLog.WithContext(ctx), stores, services, logger, job)
			if !errors.Is(err, errLegacyPublicationRevalidate) {
				return err
			}
		}
		metadata, err := stores.CodeReviews.MarkRunning(ctx, job.OrgID, job.SessionID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				existing, getErr := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
				if getErr == nil && codeReviewMetadataTerminal(existing.Status) {
					logger.Info().
						Str("org_id", job.OrgID.String()).
						Str("session_id", job.SessionID.String()).
						Str("status", string(existing.Status)).
						Msg("skipping terminal code review job")
					if existing.Status != models.CodeReviewSessionStatusCompleted && stores.CodeReviewAssessments != nil {
						if stores.ThreadSendTx == nil {
							return fmt.Errorf("terminal review recovery requires transaction support")
						}
						if err := db.NewCodeReviewScheduleStore(stores.ThreadSendTx).ReconcileTerminalReviews(ctx, job.OrgID, job.RepositoryID, job.PullRequestID); err != nil {
							return fmt.Errorf("reconcile terminal full review: %w", err)
						}
					}
					switch existing.Status {
					case models.CodeReviewSessionStatusCompleted:
						if err := reconcileCompletedFullAssessment(ctx, stores, existing); err != nil {
							return fmt.Errorf("reconcile completed full assessment: %w", err)
						}
						reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
					case models.CodeReviewSessionStatusStale:
						if cancelErr := cancelActiveCodeReviewThreads(ctx, stores, services, logger, job); cancelErr != nil {
							return cancelErr
						}
						reconcileCodeReviewSessionStale(ctx, stores, logger, job)
					case models.CodeReviewSessionStatusFailed:
						reason := strings.TrimSpace(stringPtrValue(existing.FailureReason))
						if reason == "" {
							reason = "code review failed without usable reviewer output"
						}
						if reconcileErr := reconcileCodeReviewSessionFailure(ctx, stores, job, reason); reconcileErr != nil {
							return reconcileErr
						}
					}
					enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
					return nil
				}
			}
			return fmt.Errorf("mark code review running: %w", err)
		}
		if job.LegacyPublication == nil && metadata.GitHubReviewID != nil {
			return recoverHistoricalCodeReviewReceipt(ctx, stores, services, logger, job, metadata)
		}
		policy, err := stores.CodeReviews.GetPolicyByID(ctx, job.OrgID, job.PolicyID)
		if err != nil {
			return fmt.Errorf("load captured code review policy: %w", err)
		}
		if policy.RepositoryID != nil && *policy.RepositoryID != job.RepositoryID {
			return errors.New("captured code review policy belongs to another repository")
		}
		pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
		if err != nil {
			return fmt.Errorf("load code review pull request: %w", err)
		}
		if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
			return err
		}
		resumeSaved, settledEnded, err := recoverEndedCodeReviewParent(ctx, stores, job, policy.Config())
		if err != nil {
			return fmt.Errorf("%w: %w", errCodeReviewEndedParentRecovery, err)
		}
		if settledEnded {
			enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
			return nil
		}
		// Reviewer and orchestrator waits requeue this job every few seconds. Use
		// their durable result/thread state as a phase checkpoint so polling does
		// not repeat the expensive GitHub preflight. Terminal or inconsistent
		// state falls through, preserving the live refresh before every phase
		// transition and final decision.
		if codeReviewCanRunReviewerThreads(stores) && !resumeSaved {
			phase, phaseErr := codeReviewInFlightAgentPhase(ctx, stores, job, pr, policy.Config(), metadata)
			if phaseErr != nil {
				return phaseErr
			}
			if phase != codeReviewAgentPhaseNone {
				logger.Debug().
					Str("org_id", job.OrgID.String()).
					Str("session_id", job.SessionID.String()).
					Str("agent_phase", string(phase)).
					Msg("deferring code review without refreshing GitHub while agent work remains in flight")
			}
			switch phase {
			case codeReviewAgentPhaseReviewers:
				if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseReviewing); err != nil {
					return fmt.Errorf("set code review reviewer phase: %w", err)
				}
				return codeReviewWaitingForReviewers(policy.Config())
			case codeReviewAgentPhaseOrchestrator:
				if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseSynthesizing); err != nil {
					return fmt.Errorf("set code review synthesis phase: %w", err)
				}
				return codeReviewWaitingForOrchestrator(policy.Config())
			}
		}
		avoidReprepareAfterPreflight := false
		if codeReviewCanRunReviewerThreads(stores) && !resumeSaved {
			started, err := codeReviewWorkspacePreparationStarted(ctx, stores, services, job)
			if err != nil {
				return err
			}
			if started {
				if err := ensureCodeReviewWorkspaceReady(ctx, stores, services, reviewLog, job); err != nil {
					if errors.Is(err, errCodeReviewWorkspaceStopped) {
						return fmt.Errorf("%w: reconcile stopped review on next controller attempt: %w", errCodeReviewEndedParentRecovery, err)
					}
					return err
				}
			}
			avoidReprepareAfterPreflight = started
			if !started && services != nil && services.CodeReviewWorkspacePreparationEnabled && stores.CodeReviewWorkspaces != nil {
				ready, err := stores.CodeReviewWorkspaces.Readiness(ctx, job.OrgID, job.MetadataID, job.SessionID, job.HeadSHA)
				if err != nil {
					return fmt.Errorf("check review workspace before GitHub preflight: %w", err)
				}
				avoidReprepareAfterPreflight = ready.Ready
			}
		}
		assessment, capturedAssessment, startupSnapshot, err := prepareCodeReviewPreflight(ctx, stores, services, logger, job, metadata)
		if err != nil {
			if errors.Is(err, errCodeReviewSchedulingSuperseded) {
				return nil
			}
			if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
				return retireIneligibleFullReview(reviewLog.WithContext(ctx), stores, services, job, nil, fullAssessmentRetirementReason(err, ""))
			}
			var changed *fullAssessmentQueuedIdentityChanged
			if errors.As(err, &changed) && capturedAssessment != nil {
				// Cancellation can arrive during the network capture. Retain the
				// parent cancellation gate before admitting any replacement work.
				if cancelled, cancelErr := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || cancelErr != nil {
					return cancelErr
				}
				return supersedeCodeReviewForCapturedIdentity(ctx, stores, services, logger, job, metadata, *capturedAssessment, changed)
			}
			return err
		}
		pr, err = stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
		if err != nil {
			return fmt.Errorf("reload code review pull request after sync: %w", err)
		}
		health, err := loadStoredCodeReviewHealth(ctx, stores, job, pr)
		if err != nil {
			return fmt.Errorf("load code review health: %w", err)
		}
		agentResults, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
		if err != nil {
			return fmt.Errorf("list code review agent results: %w", err)
		}
		findings, err := stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
		if err != nil {
			return fmt.Errorf("list code review findings: %w", err)
		}
		if codeReviewHeadChanged(job.HeadSHA, pr, health) {
			return supersedeCodeReviewForChangedHead(ctx, stores, services, logger, job, pr, health, "PR head changed after review started")
		}
		job.RepositoryGuidance, err = loadCodeReviewRepositoryGuidance(ctx, stores, services, job, assessment, len(agentResults) > 0)
		if err != nil {
			return fmt.Errorf("prepare repository review guidance: %w", classifyGitHubJobError(err, job.SessionID.String()))
		}
		changedFiles, changedFilesAvailable, err := loadCodeReviewAssessmentChangedFiles(ctx, stores, services, job, pr, capturedAssessment)
		if err != nil {
			return fmt.Errorf("load code review changed files: %w", err)
		}
		var visualEvidence models.CodeReviewVisualEvidenceSnapshot
		if capturedAssessment != nil {
			visualEvidence = capturedAssessment.VisualEvidence
		} else {
			if assessment != nil {
				visualEvidence, err = captureCodeReviewVisualEvidence(ctx, services, job, pr, assessment.ID)
			} else {
				visualEvidence, err = captureCodeReviewVisualEvidence(ctx, services, job, pr)
			}
			if err != nil {
				return err
			}
		}
		if assessment != nil && assessment.ResultOrigin != nil {
			if err := resumeStagedFullAssessment(reviewLog.WithContext(ctx), stores, services, job, metadata, *assessment, changedFiles); err != nil {
				if errors.Is(err, errCodeReviewPublicationSuperseded) || errors.Is(err, errCodeReviewParentCancelled) {
					return nil
				}
				return fmt.Errorf("resume staged full assessment: %w", err)
			}
			reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
			enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
			return nil
		}
		stableRisk := codeReviewStableDeterministicRisk(policy.Config(), job, pr, health, changedFiles, changedFilesAvailable)
		if !stableRisk.Acceptable && metadata.FinalReviewBody == nil {
			provisionalBody := models.BuildCodeReviewProvisionalBody(models.CodeReviewFinalReviewInput{
				RiskReasons:          stableRisk.ReasonDetails,
				SessionURL:           codeReviewSessionURL(services.FrontendURL, job.SessionID),
				PolicySettingsURL:    codeReviewPolicySettingsURL(services.FrontendURL, job.RepositoryID),
				SizeLimitOverrideURL: codeReviewSizeLimitOverrideURL(policy.Config(), codeReviewAvailableReviewNowURL(services, job.SessionID)),
				HeadSHA:              job.HeadSHA,
				AssessedAt:           time.Now().UTC(),
			})
			// A concurrent supersede, stale mark, or cancellation moves the session
			// out of queued/running and makes this update match no rows. Returning
			// the error hands the run back to MarkRunning on retry, which owns the
			// terminal-state reconciliation, rather than letting a session that no
			// longer owns this pull request keep publishing.
			if _, err := stores.CodeReviews.SetProvisionalReviewBody(ctx, job.OrgID, job.SessionID, provisionalBody); err != nil {
				return fmt.Errorf("persist provisional deterministic blockers: %w", err)
			}
			enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "deterministic")
		}
		stopAfterDeterministicFailure := policy.Config().RiskPolicy.StopAfterDeterministicFailure && codeReviewCanStopBeforeAgentFanout(agentResults)
		if !stableRisk.Acceptable && stopAfterDeterministicFailure && metadata.TriggerSource != models.CodeReviewTriggerSourceAutoPolicy {
			priorEarlyStop, err := stores.CodeReviews.HasPriorDeterministicEarlyStop(ctx, job.OrgID, job.PullRequestID, job.SessionID, job.HeadSHA)
			if err != nil {
				return err
			}
			if priorEarlyStop {
				stopAfterDeterministicFailure = false
				logger.Info().Str("org_id", job.OrgID.String()).Str("session_id", job.SessionID.String()).
					Msg("continuing full code review after explicit same-head request following deterministic early stop")
			}
		}
		if !stableRisk.Acceptable && stopAfterDeterministicFailure {
			if syncErr := syncCodeReviewPullRequestState(ctx, services, logger, job); syncErr != nil {
				if errors.Is(syncErr, errCodeReviewSchedulingSuperseded) {
					return nil
				}
				return syncErr
			}
			pr, err = stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
			if err != nil {
				return fmt.Errorf("reload pull request before deterministic early stop: %w", err)
			}
			health, err = loadStoredCodeReviewHealth(ctx, stores, job, pr)
			if err != nil {
				return fmt.Errorf("reload pull request health before deterministic early stop: %w", err)
			}
			if codeReviewHeadChanged(job.HeadSHA, pr, health) {
				return supersedeCodeReviewForChangedHead(ctx, stores, services, logger, job, pr, health, "PR head changed before deterministic early-stop decision")
			}
			if len(stableRisk.OverriddenSizeLimits) > 0 && !codeReviewOverrideSizeLimits(job, pr, health) {
				stableRisk = codeReviewStableDeterministicRisk(policy.Config(), job, pr, health, changedFiles, changedFilesAvailable)
			}
			return completeCodeReviewAfterStableDeterministicFailure(ctx, stores, services, logger, job, metadata, policy.Config(), pr, changedFiles, stableRisk, assessment)
		}
		if codeReviewCanRunReviewerThreads(stores) && !resumeSaved {
			workspaceGate := ensureCodeReviewWorkspaceReady
			if avoidReprepareAfterPreflight {
				workspaceGate = ensureCodeReviewWorkspaceReadyAfterPreflight
			}
			if err := workspaceGate(ctx, stores, services, reviewLog, job); err != nil {
				if errors.Is(err, errCodeReviewWorkspaceStopped) {
					return fmt.Errorf("%w: reconcile stopped review on next controller attempt: %w", errCodeReviewEndedParentRecovery, err)
				}
				return err
			}
			if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseReviewing); err != nil {
				return fmt.Errorf("set code review reviewer phase: %w", err)
			}
			if err := ensureCodeReviewReviewerThreads(ctx, stores, services, logger, job, pr, policy, metadata, changedFiles, visualEvidence, assessment, startupSnapshot); err != nil {
				return err
			}
			if err := harvestCodeReviewReviewerResults(ctx, stores, services, logger, job, policy, metadata, changedFiles); err != nil {
				return err
			}
			agentResults, err = stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
			if err != nil {
				return fmt.Errorf("list harvested code review agent results: %w", err)
			}
			findings, err = stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
			if err != nil {
				return fmt.Errorf("list harvested code review findings: %w", err)
			}
			reviewTimedOut := codeReviewReviewTimedOut(policy.Config(), metadata)
			if !codeReviewReviewerRosterTerminal(policy.Config(), agentResults, reviewTimedOut) {
				return codeReviewWaitingForReviewers(policy.Config())
			}
			if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
				return err
			}
			if codeReviewReviewerExecutionFailed(policy.Config(), agentResults, reviewTimedOut) {
				return failCodeReviewWithoutReviewerOutput(ctx, stores, services, logger, job, pr, agentResults)
			}
			if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseSynthesizing); err != nil {
				return fmt.Errorf("set code review synthesis phase: %w", err)
			}
			if err := ensureCodeReviewOrchestratorThread(ctx, stores, services, logger, job, pr, health, policy, metadata, changedFiles, agentResults, findings, visualEvidence); err != nil {
				return err
			}
			if err := harvestCodeReviewOrchestratorResult(ctx, stores, services, logger, job, policy, changedFiles, visualEvidence); err != nil {
				return err
			}
			agentResults, err = stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
			if err != nil {
				return fmt.Errorf("list synthesized code review agent results: %w", err)
			}
			if codeReviewOrchestratorNeedsFallback(agentResults) {
				if err := ensureCodeReviewOrchestratorThread(ctx, stores, services, logger, job, pr, health, policy, metadata, changedFiles, agentResults, findings, visualEvidence); err != nil {
					return err
				}
				agentResults, err = stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
				if err != nil {
					return fmt.Errorf("list fallback code review agent results: %w", err)
				}
			}
			if !codeReviewOrchestratorTerminal(agentResults) {
				return codeReviewWaitingForOrchestrator(policy.Config())
			}
			findings, err = stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
			if err != nil {
				return fmt.Errorf("list orchestrator code review findings: %w", err)
			}
		} else {
			if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
				return err
			}
			if !codeReviewHasUsableReviewerOutput(agentResults) {
				return failCodeReviewWithoutReviewerOutput(ctx, stores, services, logger, job, pr, agentResults)
			}
		}
		if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
			return err
		}
		// Re-read all mutable PR gates immediately before deciding. A description,
		// code, or check event can arrive while reviewer agents are still running;
		// stale coding-agent context and deterministic safeguards are checked below.
		if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseSyncingGitHub); err != nil {
			return fmt.Errorf("set code review GitHub sync phase: %w", err)
		}
		if syncErr := syncCodeReviewPullRequestState(ctx, services, logger, job); syncErr != nil {
			if errors.Is(syncErr, errCodeReviewSchedulingSuperseded) {
				return nil
			}
			return syncErr
		}
		pr, err = stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
		if err != nil {
			return fmt.Errorf("reload code review pull request before decision: %w", err)
		}
		health, err = loadStoredCodeReviewHealth(ctx, stores, job, pr)
		if err != nil {
			return fmt.Errorf("reload code review health before decision: %w", err)
		}
		if codeReviewHeadChanged(job.HeadSHA, pr, health) {
			return supersedeCodeReviewForChangedHead(ctx, stores, services, logger, job, pr, health, "PR head changed before final recommendation")
		}
		changedFiles, changedFilesAvailable, err = loadCodeReviewAssessmentChangedFiles(ctx, stores, services, job, pr, capturedAssessment)
		if err != nil {
			return fmt.Errorf("reload code review changed files before decision: %w", err)
		}
		// Team membership can change while reviewer agents run. Recheck it
		// immediately before the final decision instead of treating the
		// synthesis-time lookup as captured, immutable policy evidence.
		job.PullRequestAuthorTeams, err = resolveCodeReviewAuthorTeams(ctx, stores, services, policy.Config(), job, pr)
		if err != nil {
			return err
		}
		var assessmentCoverage bool
		var evidenceRecheckURL string
		if assessment != nil {
			var manifest codereviewsvc.ReviewInputManifest
			assessmentCoverage = json.Unmarshal(assessment.InputManifest, &manifest) == nil && fullAssessmentCoverage(policy.Config(), agentResults, manifest)
			evidenceRecheckURL = codeReviewEvidenceRecheckURL(services, policy.Config(), assessment.ID, assessmentCoverage)
		}
		decision, body := evaluateLiveCodeReviewOutcome(liveCodeReviewOutcomeInput{
			Policy:                policy.Config(),
			Job:                   job,
			SessionURL:            codeReviewSessionURL(services.FrontendURL, job.SessionID),
			PolicySettingsURL:     codeReviewPolicySettingsURL(services.FrontendURL, job.RepositoryID),
			EvidenceRecheckURL:    evidenceRecheckURL,
			ReviewNowURL:          codeReviewAvailableReviewNowURL(services, job.SessionID),
			PullRequest:           pr,
			Health:                health,
			AgentResults:          agentResults,
			Findings:              findings,
			ChangedFiles:          changedFiles,
			ChangedFilesAvailable: changedFilesAvailable,
			OrchestratorSynthesis: codeReviewOrchestratorSynthesisFromResults(agentResults),
			VisualEvidence:        visualEvidence,
			AssessedAt:            time.Now().UTC(),
		})
		var assessmentOutcome json.RawMessage
		// Save publication preparation before staging hands later retries to the
		// immutable-outcome recovery path.
		if err := ensureCodeReviewInlineSelection(ctx, stores.CodeReviews, job, findings, changedFiles, policy.Config().InlineCommentLimit); err != nil {
			return fmt.Errorf("select code review inline findings: %w", err)
		}
		if assessment != nil {
			assessmentOutcome, err = fullAssessmentOutcome(agentResults, decision, assessmentCoverage)
			if err != nil {
				return fmt.Errorf("encode full assessment outcome: %w", err)
			}
			riskJSON, marshalErr := json.Marshal(decision.RiskReasonDetails)
			if marshalErr != nil {
				return fmt.Errorf("encode assessment risk reasons: %w", marshalErr)
			}
			if err := stores.CodeReviewAssessments.StageOutcome(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewAssessmentCompletion{ResultOrigin: models.CodeReviewResultExecuted, CoverageComplete: assessmentCoverage, Decision: decision.Decision, Acceptable: decision.Acceptable, RiskReasonDetails: riskJSON, StructuredOutcome: assessmentOutcome, RenderedBody: body}); err != nil {
				return fmt.Errorf("stage full assessment outcome: %w", err)
			}

			// A configured publisher verifies fresh inputs under the publication
			// lock below. Local-only completion still needs its own final check.
			if err := verifyFullAssessmentWithoutPublisher(ctx, services, job, *assessment); err != nil {
				if errors.Is(err, errFullAssessmentInputsChanged) || errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable) {
					if recoveryErr := supersedeUnsentFullPublication(ctx, stores, services, job, *assessment, err); recoveryErr != nil {
						return recoveryErr
					}
					return nil
				}
				return fmt.Errorf("refresh full assessment before publication: %w", err)
			}
		}
		if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
			return err
		}
		if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhasePublishing); err != nil {
			return fmt.Errorf("set code review publishing phase: %w", err)
		}
		var additions, deletions *int
		if changedFilesAvailable {
			additionCount, deletionCount := codeReviewLineChanges(changedFiles)
			additions = &additionCount
			deletions = &deletionCount
		}
		completion := db.CompleteCodeReviewParams{
			SessionID: job.SessionID, Decision: decision.Decision, Acceptable: decision.Acceptable,
			FinalReviewBody: body, Additions: additions, Deletions: deletions,
			RiskReasonDetails: decision.RiskReasonDetails, SizeLimitOverrideApplied: len(decision.OverriddenSizeLimits) > 0,
		}
		publicationStage := observability.BeginStage(true, reviewLog, "github_publication")
		submission, submitted, err := submitFullReviewWithAssessment(ctx, stores, services, job, metadata, assessment, decision.Decision, body, changedFiles, &completion)
		publicationStage.End(codeReviewStageOutcome(ctx, err))
		if err != nil {
			if errors.Is(err, errCodeReviewPublicationSuperseded) {
				return nil
			}
			return err
		}
		if job.LegacyPublication != nil {
			completion = job.LegacyPublication.Completion
		}
		setCodeReviewCompletionReceipt(&completion, submission)
		removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
		completionStage := observability.BeginStage(true, reviewLog, "review_completion_persist")
		var completionErr error
		if assessment != nil {
			completionErr = completeFullAssessment(ctx, stores.ThreadSendTx, *assessment, completion, assessmentOutcome, assessmentCoverage, body)
		} else {
			_, completionErr = stores.CodeReviews.CompleteReview(ctx, job.OrgID, completion)
		}
		completionStage.End(codeReviewStageOutcome(ctx, completionErr))
		if completionErr != nil {
			return fmt.Errorf("complete code review: %w", completionErr)
		}
		event := logger.Info().
			Str("org_id", job.OrgID.String()).
			Str("session_id", job.SessionID.String()).
			Bool("github_submitted", submitted)
		if submission.GitHubReviewID != nil {
			event = event.Int64("github_review_id", *submission.GitHubReviewID)
		}
		event.Str("decision", string(decision.Decision)).Msg("completed code review")
		logCodeReviewFirstReviewerStart(ctx, stores, reviewLog, job, metadata.CreatedAt)
		reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
		enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
		return nil
	}
}

func codeReviewStageOutcome(ctx context.Context, err error) string {
	if err == nil {
		return "succeeded"
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return "waiting"
	}
	return "failed"
}

func logCodeReviewFirstReviewerStart(ctx context.Context, stores *Stores, logger zerolog.Logger, job runCodeReviewPayload, reviewCreatedAt time.Time) {
	startedAt, err := stores.CodeReviews.FirstReviewerThreadStartedAt(ctx, job.OrgID, job.SessionID)
	if err != nil {
		logger.Warn().Err(err).Msg("could not measure first reviewer thread start")
		return
	}
	if startedAt == nil || startedAt.Before(reviewCreatedAt) {
		logger.Info().Bool("reviewer_thread_started", false).Msg("completed review has no measurable reviewer thread start")
		return
	}
	logger.Info().Int64("time_to_first_reviewer_thread_start_ms", startedAt.Sub(reviewCreatedAt).Milliseconds()).
		Msg("completed code review first reviewer thread timing")
}

func codeReviewTimingLogger(ctx context.Context, logger zerolog.Logger, job runCodeReviewPayload) zerolog.Logger {
	reviewContext := logger.With().
		Str("org_id", job.OrgID.String()).
		Str("session_id", job.SessionID.String()).
		Str("review_head_sha", job.HeadSHA)
	if job.MetadataID != uuid.Nil {
		reviewContext = reviewContext.Str("review_id", job.MetadataID.String())
	}
	reviewLog := reviewContext.Logger()
	if jobID, ok := jobctx.JobIDFromContext(ctx); ok {
		reviewLog = reviewLog.With().Str("job_id", jobID.String()).Logger()
	}
	if lockToken, ok := jobctx.LockTokenFromContext(ctx); ok {
		reviewLog = reviewLog.With().Str("lock_token", lockToken.String()).Logger()
	}
	if nodeID, ok := jobctx.WorkerNodeIDFromContext(ctx); ok {
		reviewLog = reviewLog.With().Str("worker_node_id", nodeID).Logger()
	}
	return reviewLog
}

func maintainCodeReviewWorkspaceHolder(ctx context.Context, stores *Stores, log zerolog.Logger, job runCodeReviewPayload) {
	if stores == nil || stores.SandboxHolders == nil {
		return
	}
	released, err := stores.SandboxHolders.ReleaseTerminalCodeReview(ctx, job.OrgID, job.SessionID)
	if err != nil {
		log.Warn().Err(err).Msg("failed to release terminal code review workspace holder")
		return
	}
	if released {
		log.Info().Msg("released terminal code review workspace holder")
		return
	}
	if _, err := stores.SandboxHolders.RenewCodeReview(ctx, job.OrgID, job.SessionID, time.Minute); err != nil {
		log.Warn().Err(err).Msg("failed to renew code review workspace holder")
	}
}

func stopCodeReviewIfParentSessionCancelled(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest) (bool, error) {
	if stores == nil || stores.Sessions == nil || stores.CodeReviews == nil {
		return false, nil
	}
	session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return false, fmt.Errorf("load code review parent session for cancellation: %w", err)
	}
	if session.Status != models.SessionStatusCancelled {
		return false, nil
	}
	reason := "parent code review session was cancelled"
	if detail := strings.TrimSpace(stringPtrValue(session.FailureExplanation)); detail != "" {
		reason += ": " + detail
	}
	if _, err := stores.CodeReviews.CancelReview(ctx, job.OrgID, job.SessionID, reason); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, fmt.Errorf("cancel code review after parent cancellation: %w", err)
		}
	}
	removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	logger.Info().
		Str("session_id", job.SessionID.String()).
		Msg("stopped code review because parent session was cancelled")
	return true, nil
}

type codeReviewThreadCanceller struct {
	orchestrator orchestratorService
}

func (c codeReviewThreadCanceller) CancelThread(threadID uuid.UUID) bool {
	return c.orchestrator != nil && c.orchestrator.CancelThreadByID(threadID)
}

func cancelActiveCodeReviewThreads(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) error {
	if stores == nil || stores.SessionThreads == nil || stores.Sessions == nil || stores.Jobs == nil {
		return nil
	}
	threads := newWorkerThreadService(stores, logger)
	if services != nil && services.Orchestrator != nil {
		threads.SetCanceller(codeReviewThreadCanceller{orchestrator: services.Orchestrator})
	}
	cancelled, err := threads.CancelActiveThreads(ctx, job.OrgID, []uuid.UUID{job.SessionID})
	if err != nil {
		return fmt.Errorf("cancel active threads for stale code review: %w", err)
	}
	logger.Info().
		Str("org_id", job.OrgID.String()).
		Str("session_id", job.SessionID.String()).
		Int("threads_cancelled", cancelled).
		Msg("cancelled active threads for stale code review")
	return nil
}

func failCodeReviewWithoutReviewerOutput(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest, results []models.CodeReviewAgentResult) error {
	reason := codeReviewNoUsableReviewerOutputReason(results)
	if _, err := stores.CodeReviews.FailReviewWithStatus(ctx, job.OrgID, db.FailCodeReviewParams{
		SessionID: job.SessionID,
		Reason:    reason,
		Code:      models.CodeReviewStatusCodeReviewerFailed,
		Message:   "Reviewer agents did not produce usable output. Retry the review to start a fresh attempt.",
		Retryable: true,
	}); err != nil {
		return fmt.Errorf("fail code review without usable reviewer output: %w", err)
	}
	if err := failFullAssessmentForSession(ctx, stores, job, reason); err != nil {
		return fmt.Errorf("fail full assessment without reviewer output: %w", err)
	}
	removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
	if err := reconcileCodeReviewSessionFailure(ctx, stores, job, reason); err != nil {
		return err
	}
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	logger.Warn().
		Str("session_id", job.SessionID.String()).
		Str("reason", reason).
		Msg("failed code review because no reviewer produced usable output")
	return nil
}

func codeReviewMetadataTerminal(status models.CodeReviewSessionStatus) bool {
	switch status {
	case models.CodeReviewSessionStatusCompleted, models.CodeReviewSessionStatusFailed, models.CodeReviewSessionStatusStale, models.CodeReviewSessionStatusCancelled:
		return true
	default:
		return false
	}
}

// reconcileCodeReviewSessionSuccess drives the parent session to completed
// once the review itself finishes successfully. The run_code_review job — not the
// per-thread runtime — owns the lifecycle of an origin=code_review session, so
// when the handler reaches a terminal outcome it must stop leaving the session
// in whatever transient state (e.g. a 'pending' parked by a sibling reviewer's
// sandbox-node retry) the thread machinery left behind. Without this, a fully
// completed review can strand its session in 'pending' until the reaper sweeps
// it and stamps the misleading "unable to start within the expected time"
// failure on an already-successful review. Best-effort: a reconciliation
// failure is logged, not surfaced, so it can never undo a posted review.
func reconcileCodeReviewSessionSuccess(ctx context.Context, stores *Stores, logger zerolog.Logger, job runCodeReviewPayload) {
	reconcileCodeReviewSessionCompletion(ctx, stores, logger, job, true)
}

// reconcileCodeReviewSessionStale finishes a non-terminal parent without
// converting a prior reviewer failure into a successful session.
func reconcileCodeReviewSessionStale(ctx context.Context, stores *Stores, logger zerolog.Logger, job runCodeReviewPayload) {
	reconcileCodeReviewSessionCompletion(ctx, stores, logger, job, false)
}

func reconcileCodeReviewSessionCompletion(ctx context.Context, stores *Stores, logger zerolog.Logger, job runCodeReviewPayload, recoverFailed bool) {
	if stores == nil || stores.Sessions == nil {
		return
	}
	session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to load session for code review reconciliation")
		return
	}
	if session.Status == models.SessionStatusCancelled {
		return
	}
	if session.Status.IsTerminal() && !(recoverFailed && session.Status == models.SessionStatusFailed && session.Origin == models.SessionOriginCodeReview) {
		if recoverFailed && session.Status == models.SessionStatusCompleted && session.Origin == models.SessionOriginCodeReview {
			// Confirmed assessment recovery can complete the parent in its
			// transaction. Notify subscribers from the committed snapshot.
			stores.Sessions.PublishCommittedSessionStatus(ctx, job.OrgID, session)
		}
		return
	}
	if err := stores.Sessions.UpdateStatus(ctx, job.OrgID, job.SessionID, models.SessionStatusCompleted); err != nil {
		logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to reconcile code review session to completed")
		return
	}
	logger.Info().
		Str("session_id", job.SessionID.String()).
		Str("prev_status", string(session.Status)).
		Msg("reconciled code review session to completed")
}

func reconcileCodeReviewSessionFailure(ctx context.Context, stores *Stores, job runCodeReviewPayload, reason string) error {
	return reconcileCodeReviewSessionFailureWithDetails(ctx, stores, job, reason,
		"code_review_no_reviewer_output",
		[]string{"Configure at least one reviewer credential and request the review again."})
}

func reconcileCodeReviewSessionJobFailure(ctx context.Context, stores *Stores, job runCodeReviewPayload, reason string) error {
	return reconcileCodeReviewSessionFailureWithDetails(ctx, stores, job, reason,
		"code_review_job_failed",
		[]string{"Request the code reviewer again to start a fresh attempt."})
}

func reconcileCodeReviewSessionFailureWithDetails(ctx context.Context, stores *Stores, job runCodeReviewPayload, reason, category string, nextSteps []string) error {
	if stores == nil || stores.Sessions == nil {
		return nil
	}
	session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return fmt.Errorf("load parent session for code review failure reconciliation: %w", err)
	}
	if session.Status.IsTerminal() && session.Status != models.SessionStatusFailed {
		return nil
	}
	if session.Status == models.SessionStatusFailed && session.Origin != models.SessionOriginCodeReview {
		return nil
	}
	if session.Status != models.SessionStatusFailed {
		if err := stores.Sessions.UpdateStatus(ctx, job.OrgID, job.SessionID, models.SessionStatusFailed); err != nil {
			return fmt.Errorf("reconcile code review parent session to failed: %w", err)
		}
	}
	if err := stores.Sessions.UpdateFailure(ctx, job.OrgID, job.SessionID, reason, category, nextSteps, true); err != nil {
		return fmt.Errorf("record code review parent session failure details: %w", err)
	}
	return nil
}

func registerCodeReviewDeadLetterReconciliation(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) {
	jobctx.RegisterDeadLetterHook(ctx, func(hookCtx context.Context, deadLetterErr error) {
		if errors.Is(deadLetterErr, errCodeReviewEndedParentRecovery) {
			logger.Warn().Err(deadLetterErr).Str("session_id", job.SessionID.String()).Msg("ended review recovery remains fenced after controller exhaustion")
			return
		}
		reason := codeReviewDeadLetterReason(deadLetterErr)
		if stores != nil && stores.CodeReviews != nil {
			code, message, retryable := codeReviewTerminalFailureStatus(deadLetterErr)
			held, err := stores.CodeReviews.HasUnresolvedLegacyRollingApproval(hookCtx, job.OrgID, job.PullRequestID, &job.SessionID, nil)
			if err != nil {
				logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("verify publication state for exhausted legacy review")
			}
			if held {
				code, message, retryable = models.CodeReviewStatusCodeGitHubUnavailable,
					"GitHub publication could not be verified. The original review must be reconciled before a replacement can publish.", false
			}
			if _, err := stores.CodeReviews.FailReviewWithStatus(hookCtx, job.OrgID, db.FailCodeReviewParams{
				SessionID: job.SessionID,
				Reason:    reason,
				Code:      code,
				Message:   message,
				Retryable: retryable,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				logger.Warn().Err(err).
					Str("session_id", job.SessionID.String()).
					Msg("failed to reconcile dead-lettered code review metadata")
			}
		}
		if err := failFullAssessmentForSession(hookCtx, stores, job, reason); err != nil {
			logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to reconcile dead-lettered full assessment")
		}
		if err := reconcileCodeReviewSessionJobFailure(hookCtx, stores, job, reason); err != nil {
			logger.Warn().Err(err).
				Str("session_id", job.SessionID.String()).
				Msg("failed to reconcile dead-lettered code review session")
		}
		removeCodeReviewRequestedReviewerAfterDeadLetter(hookCtx, stores, services, logger, job)
		enqueueCodeReviewStatusCommentSync(hookCtx, stores, services, logger, job, "terminal")
	})
}

func registerCodeReviewRetryScheduledWait(ctx context.Context, store *db.CodeReviewStore, logger zerolog.Logger, job runCodeReviewPayload) {
	jobID, _ := jobctx.JobIDFromContext(ctx)
	jobctx.RegisterRetryScheduledHook(ctx, func(hookCtx context.Context, handlerErr error, runAt time.Time) {
		recordCodeReviewAutomaticWait(hookCtx, store, logger, job, jobID, handlerErr, runAt)
	})
}

func recordCodeReviewAutomaticWait(ctx context.Context, store *db.CodeReviewStore, logger zerolog.Logger, job runCodeReviewPayload, jobID uuid.UUID, handlerErr error, retryAt time.Time) {
	if store == nil || handlerErr == nil {
		return
	}
	classification := ghservice.ClassifyRetry(handlerErr, time.Now())
	code, message := models.CodeReviewStatusCodeGitHubRateLimited, "GitHub is rate-limited. The review will resume automatically when the limit resets."
	if errors.Is(handlerErr, errFullAssessmentFreshnessInconclusive) {
		code, message = models.CodeReviewStatusCodeGitHubUnavailable, "Visual evidence is temporarily unavailable. Verification will retry automatically using the existing review."
	} else if !classification.RateLimited {
		return
	}
	retryAt = retryAt.UTC()
	if _, err := store.SetWaitingForGitHub(ctx, job.OrgID, job.SessionID, jobID, retryAt, handlerErr.Error(),
		message, code); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		logger.Warn().Err(err).
			Str("session_id", job.SessionID.String()).
			Msg("failed to persist code review GitHub rate-limit wait")
	}
}

func codeReviewTerminalFailureStatus(err error) (models.CodeReviewStatusCode, string, bool) {
	if agentsvc.IsTerminalNPMSetupError(err) {
		return models.CodeReviewStatusCodeWorkerFailed,
			"Workspace dependency setup rejected the package manifests, lockfile, or runtime requirements. Fix the npm setup inputs, then request a new review. Review did not run.", false
	}
	if errors.Is(err, models.ErrInvalidCodeReviewGuidanceFile) {
		return models.CodeReviewStatusCodeWorkerFailed,
			"Review guidance on the repository default branch is invalid. Fix the root or nested REVIEW.md files: use regular UTF-8 text, at most 64 files, and at most 64 KiB combined. Then request a new review.", false
	}
	if errors.Is(err, models.ErrIncompleteCodeReviewGuidance) {
		return models.CodeReviewStatusCodeWorkerFailed,
			"Review guidance could not be fully inspected because the repository tree is incomplete or exceeds supported traversal limits. Contact support before requesting a new review.", false
	}
	if errors.Is(err, errFullAssessmentFreshnessInconclusive) {
		return models.CodeReviewStatusCodeGitHubUnavailable,
			"Visual evidence could not be verified before automatic retries expired. Request a fresh review after the evidence is available.", false
	}
	classification := ghservice.ClassifyRetry(err, time.Now())
	if classification.RateLimited {
		return models.CodeReviewStatusCodeGitHubRateLimited,
			"GitHub remained rate-limited until automatic retries expired. Retry the review to start a fresh attempt.", true
	}
	if classification.Retryable {
		return models.CodeReviewStatusCodeGitHubUnavailable,
			"GitHub remained unavailable until automatic retries expired. Retry the review to start a fresh attempt.", true
	}
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return models.CodeReviewStatusCodeWorkerFailed,
			"The review could not recover automatically. Retry the review to start a fresh attempt.", true
	}
	return models.CodeReviewStatusCodeWorkerFailed,
		"The review stopped because of a non-retryable error. Check the failure details before trying again.", false
}

func removeCodeReviewRequestedReviewerAfterDeadLetter(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload) {
	if strings.TrimSpace(job.RequestedReviewerLogin) == "" && strings.TrimSpace(job.RequestedTeamSlug) == "" {
		return
	}
	if services == nil || services.CodeReviews == nil {
		return
	}
	if _, ok := services.CodeReviews.(codeReviewRequestedReviewerRemover); !ok {
		return
	}
	if stores == nil || stores.PullRequests == nil {
		logger.Warn().Str("session_id", job.SessionID.String()).Msg("skipping dead-lettered requested reviewer cleanup: pull request store unavailable")
		return
	}
	pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		logger.Warn().Err(err).
			Str("session_id", job.SessionID.String()).
			Str("pull_request_id", job.PullRequestID.String()).
			Msg("failed to load pull request for dead-lettered requested reviewer cleanup")
		return
	}
	removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
}

func codeReviewDeadLetterReason(err error) string {
	const maxRunes = 2000

	detail := "unknown worker failure"
	var apiErr *ghservice.GitHubAPIError
	if agentsvc.IsTerminalNPMSetupError(err) {
		detail = agentsvc.NewCodeReviewWorkspacePreparationError(agentsvc.CodeReviewPreparationStageDependencySetup, err).Error()
	} else if errors.As(err, &apiErr) {
		detail = fmt.Sprintf("GitHub API %s %s returned %d", apiErr.Method, apiErr.Path, apiErr.StatusCode)
	} else if err != nil && strings.TrimSpace(err.Error()) != "" {
		detail = strings.TrimSpace(err.Error())
	}
	reason := "code review job failed: " + detail
	runes := []rune(reason)
	if len(runes) > maxRunes {
		reason = string(runes[:maxRunes-1]) + "…"
	}
	return reason
}

var errCodeReviewSchedulingSuperseded = errors.New("review scheduling target changed")

type codeReviewExecutionValidator interface {
	ValidateScheduledExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error)
}

// prepareCodeReviewPreflight uses a new assessment's authoritative health
// refresh as the startup refresh. Existing assessments and legacy or incomplete
// captures still take the ordinary live-sync path; nothing is cached across
// controller attempts or carried into the final publication check.
func prepareCodeReviewPreflight(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata) (assessment *models.CodeReviewAssessment, captured *codereviewsvc.AssessmentInputCaptureResult, snapshot ghservice.CodeReviewPullRequestSnapshot, returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "github_preflight")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	if err := validateCodeReviewScheduledExecution(ctx, services, job); err != nil {
		return nil, nil, snapshot, err
	}
	if metadata.Phase != nil && *metadata.Phase == models.CodeReviewPhasePreparingWorkspace {
		updated, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhaseSyncingGitHub)
		if err != nil {
			return nil, nil, snapshot, fmt.Errorf("set code review GitHub preflight phase: %w", err)
		}
		metadata = updated
	}
	assessment, captured, err := prepareFullAssessment(ctx, stores, services, job, metadata)
	if err != nil {
		if errors.Is(err, codereviewsvc.ErrReviewIneligible) && !errors.Is(err, codereviewsvc.ErrAssessmentPolicyDisabled) {
			// Capture deliberately avoids closed-PR lifecycle cleanup because it
			// also runs under the publication lock. Preserve the ordinary startup
			// sync's self-healing transition when this capture is ineligible.
			if syncErr := refreshCodeReviewPullRequestState(ctx, services, logger, job); syncErr != nil {
				return nil, nil, snapshot, syncErr
			}
		}
		if errors.Is(err, ghservice.ErrPullRequestMergeabilityPending) {
			return nil, nil, snapshot, codeReviewMergeabilityRetry(err)
		}
		return assessment, captured, snapshot, fmt.Errorf("capture full code review assessment: %w", err)
	}
	if captured == nil {
		if assessment == nil {
			snapshot, err = refreshCodeReviewPullRequestStateWithSnapshot(ctx, services, logger, job, true)
		} else {
			err = refreshCodeReviewPullRequestState(ctx, services, logger, job)
		}
		if err != nil {
			return nil, nil, snapshot, err
		}
		if assessment != nil {
			// Ordinary sync can reconcile a closed PR or retire its review. Keep
			// the same post-sync assessment state that the legacy ordering read.
			current, err := stores.CodeReviewAssessments.GetBySessionID(ctx, job.OrgID, job.SessionID)
			if err != nil {
				return nil, nil, snapshot, err
			}
			assessment = &current
		}
	}
	return assessment, captured, snapshot, nil
}

func syncCodeReviewPullRequestState(ctx context.Context, services *Services, logger zerolog.Logger, job runCodeReviewPayload) (returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "github_preflight")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	if err := validateCodeReviewScheduledExecution(ctx, services, job); err != nil {
		return err
	}
	return refreshCodeReviewPullRequestState(ctx, services, logger, job)
}

func codeReviewCanValidateOverrideScope(services *Services) bool {
	if services == nil {
		return false
	}
	scheduler, scheduled := services.CodeReviewLifecycle.(codeReviewScheduler)
	_, validates := services.CodeReviewLifecycle.(codeReviewExecutionValidator)
	return scheduled && validates && scheduler.SchedulingEnabled()
}

func validateCodeReviewScheduledExecution(ctx context.Context, services *Services, job runCodeReviewPayload) error {
	if services != nil {
		if validator, ok := services.CodeReviewLifecycle.(codeReviewExecutionValidator); ok {
			valid, err := validator.ValidateScheduledExecution(ctx, job.OrgID, job.PullRequestID, job.SessionID)
			if err != nil {
				return classifyGitHubJobError(err, job.SessionID.String())
			}
			if !valid {
				return errCodeReviewSchedulingSuperseded
			}
		}
	}

	return nil
}

func refreshCodeReviewPullRequestState(ctx context.Context, services *Services, logger zerolog.Logger, job runCodeReviewPayload) error {
	_, err := refreshCodeReviewPullRequestStateWithSnapshot(ctx, services, logger, job, false)
	return err
}

func refreshCodeReviewPullRequestStateWithSnapshot(ctx context.Context, services *Services, logger zerolog.Logger, job runCodeReviewPayload, capture bool) (ghservice.CodeReviewPullRequestSnapshot, error) {
	var snapshot ghservice.CodeReviewPullRequestSnapshot
	if services == nil || services.PR == nil {
		return snapshot, nil
	}
	syncCtx := ghservice.WithPullRequestSyncReason(ctx, ghservice.PullRequestSyncReasonCodeReview)
	var err error
	if pr, ok := services.PR.(interface {
		SyncCodeReviewPullRequestState(context.Context, uuid.UUID, uuid.UUID) (ghservice.CodeReviewPullRequestSnapshot, error)
	}); capture && ok {
		snapshot, err = pr.SyncCodeReviewPullRequestState(syncCtx, job.OrgID, job.PullRequestID)
		if err == nil && strings.EqualFold(strings.TrimSpace(snapshot.State), "closed") {
			// Capture suppresses closed-PR repair because it also runs during
			// publication. Preserve ordinary startup reconciliation here.
			snapshot = ghservice.CodeReviewPullRequestSnapshot{}
			err = services.PR.SyncPullRequestState(syncCtx, job.OrgID, job.PullRequestID)
		}
	} else {
		err = services.PR.SyncPullRequestState(syncCtx, job.OrgID, job.PullRequestID)
	}
	if err != nil {
		if errors.Is(err, ghservice.ErrPullRequestMergeabilityPending) {
			return snapshot, codeReviewMergeabilityRetry(err)
		}
		if errors.Is(err, ghservice.ErrPullRequestRepositoryDisconnected) {
			logger.Info().
				Str("org_id", job.OrgID.String()).
				Str("pull_request_id", job.PullRequestID.String()).
				Msg("skipping code review PR state sync for disconnected repository")
			return snapshot, nil
		}
		wrapped := fmt.Errorf("sync code review pull request state: %w", err)
		return snapshot, classifyGitHubJobError(wrapped, job.SessionID.String())
	}
	return snapshot, nil
}

func codeReviewMergeabilityRetry(err error) error {
	delay := 5 * time.Second
	// GitHub can remain indeterminate indefinitely. Bound this external
	// wait with the same durable recovery window as other GitHub failures.
	retryWindow := githubRateLimitMaxRetryDuration
	return &RetryableError{Err: err, RetryAfter: &delay, MaxRetryDuration: &retryWindow}
}

// supersedeCodeReviewForChangedHead preserves commit-level approval integrity
// without turning an in-flight push into a dead end. Webhooks normally queue
// the replacement assessment first, but the worker also queues it here after
// its live GitHub refresh so a delayed or missed webhook cannot strand the PR
// with only a stale result.
func supersedeCodeReviewForChangedHead(
	ctx context.Context,
	stores *Stores,
	services *Services,
	logger zerolog.Logger,
	job runCodeReviewPayload,
	pr models.PullRequest,
	health *models.PullRequestHealthResponse,
	reason string,
) error {
	if err := queueCodeReviewReplacementForChangedHead(ctx, services, logger, job, pr, health); err != nil {
		return err
	}
	if err := supersedeFullAssessmentForSession(ctx, stores, job, reason); err != nil {
		return fmt.Errorf("supersede changed-head full assessment: %w", err)
	}

	if _, err := stores.CodeReviews.MarkStale(ctx, job.OrgID, job.SessionID, reason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("mark changed-head code review superseded: %w", err)
	}
	reconcileCodeReviewSessionStale(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	return nil
}

type codeReviewCapturedIdentityReplacement interface {
	QueueCapturedIdentityReplacement(context.Context, codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error)
}

func supersedeCodeReviewForCapturedIdentity(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata, captured codereviewsvc.AssessmentInputCaptureResult, changed *fullAssessmentQueuedIdentityChanged) error {
	pr, snapshot := captured.PullRequest, captured.Snapshot
	return supersedeCodeReviewAfterReplacement(ctx, stores, services, logger, job, metadata, pr, codereviewsvc.ReviewChangedInput{
		GitHubRepo: pr.GitHubRepo, GitHubPRNumber: snapshot.Number, GitHubPRURL: snapshot.HTMLURL,
		PullRequestTitle: snapshot.Title, PullRequestAuthor: snapshot.AuthorLogin, BaseSHA: snapshot.BaseSHA, HeadSHA: snapshot.HeadSHA,
		FromFork: snapshot.FromFork,
	}, changed.Fields, changed.Error())
}

func supersedeCodeReviewAfterReplacement(
	ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload,
	metadata models.CodeReviewSessionMetadata, pr models.PullRequest, input codereviewsvc.ReviewChangedInput, changedFields []string, reason string,
) error {
	if services == nil {
		return capturedIdentityHandoffRetry(errors.New("recovery scheduler unavailable"))
	}
	replacement, ok := services.CodeReviewLifecycle.(codeReviewCapturedIdentityReplacement)
	if !ok {
		return capturedIdentityHandoffRetry(errors.New("recovery scheduler unavailable"))
	}
	input.OrgID, input.RepositoryID, input.PullRequestID, input.PriorSessionID = job.OrgID, job.RepositoryID, job.PullRequestID, job.SessionID
	input.RequestedReviewerLogin, input.RequestedTeamSlug = job.RequestedReviewerLogin, job.RequestedTeamSlug
	input.RequestContext, input.TriggerSource, input.TriggeringDisputeID = job.RequestContext, metadata.TriggerSource, job.TriggeringDisputeID
	queued, err := replacement.QueueCapturedIdentityReplacement(ctx, input)
	if err != nil {
		// The obsolete controller still owns recovery until intent is durable.
		// Queue/provider outages must not exhaust its ordinary attempt budget
		// while it is waiting to hand off to current-input work.
		return capturedIdentityHandoffRetry(err)
	}
	if !queued.Processed {
		return capturedIdentityHandoffRetry(fmt.Errorf("replacement was not durably accepted: %s", queued.IgnoredReason))
	}
	if queued.IgnoredReason == "source_review_retired" {
		source, err := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
		if err != nil {
			return fmt.Errorf("load retired capture source for reconciliation: %w", err)
		}
		if source.Status == models.CodeReviewSessionStatusStale {
			reconcileCodeReviewSessionStale(ctx, stores, logger, job)
			enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
		}
		return nil
	}
	if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
		return err
	}
	if _, err := stores.CodeReviews.MarkActiveReviewStale(ctx, job.OrgID, job.SessionID, reason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return capturedIdentityHandoffRetry(fmt.Errorf("retire superseded captured-identity review: %w", err))
	}
	reconcileCodeReviewSessionStale(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	logger.Info().Str("session_id", job.SessionID.String()).Strs("changed_fields", changedFields).
		Bool("replacement_reused", queued.Reused).Msg("superseded queued code review after source identity changed")
	return nil
}

func capturedIdentityHandoffRetry(err error) error {
	delay, window := 15*time.Second, githubRateLimitMaxRetryDuration
	return &RetryableError{Err: fmt.Errorf("%w: %w", errCapturedIdentityReplacementAdmission, err), RetryAfter: &delay, MaxRetryDuration: &window}
}

func queueCodeReviewReplacementForChangedHead(
	ctx context.Context,
	services *Services,
	logger zerolog.Logger,
	job runCodeReviewPayload,
	pr models.PullRequest,
	health *models.PullRequestHealthResponse,
) error {
	if services == nil || services.CodeReviewLifecycle == nil {
		return fmt.Errorf("queue replacement code review: lifecycle service unavailable")
	}
	latestHead, baseSHA := codeReviewCurrentRevision(pr, health)
	if latestHead == "" {
		return fmt.Errorf("queue replacement code review: current PR head is missing")
	}
	changeKey, err := codereviewsvc.MaterialChangeKey(latestHead)
	if err != nil {
		return fmt.Errorf("build replacement code review change key: %w", err)
	}
	queued, err := services.CodeReviewLifecycle.QueueReviewChanged(ctx, codereviewsvc.ReviewChangedInput{
		OrgID:             job.OrgID,
		RepositoryID:      job.RepositoryID,
		PullRequestID:     job.PullRequestID,
		PriorSessionID:    job.SessionID,
		GitHubRepo:        pr.GitHubRepo,
		GitHubPRNumber:    pr.GitHubPRNumber,
		GitHubPRURL:       pr.GitHubPRURL,
		PullRequestTitle:  pr.Title,
		PullRequestAuthor: codeReviewAuthor(job, pr),
		BaseSHA:           baseSHA,
		HeadSHA:           latestHead,
		FromFork:          job.FromFork,
		ChangeKey:         changeKey,
		ChangeReason:      "code_review.live_head_changed",
	})
	if err != nil {
		return fmt.Errorf("queue replacement code review for latest PR head: %w", err)
	}
	logger.Info().
		Str("org_id", job.OrgID.String()).
		Str("session_id", job.SessionID.String()).
		Str("reviewed_head", job.HeadSHA).
		Str("latest_head", latestHead).
		Bool("replacement_queued", queued.Processed).
		Bool("replacement_reused", queued.Reused).
		Str("ignored_reason", queued.IgnoredReason).
		Msg("ensured a fresh code review after PR head changed")
	return nil
}

func codeReviewCurrentRevision(pr models.PullRequest, health *models.PullRequestHealthResponse) (string, string) {
	if headSHA := strings.TrimSpace(stringPtrValue(pr.HeadSHA)); headSHA != "" {
		return headSHA, strings.TrimSpace(stringPtrValue(pr.BaseSHA))
	}
	if health != nil {
		return strings.TrimSpace(health.HeadSHA), strings.TrimSpace(health.BaseSHA)
	}
	return "", ""
}

func codeReviewCanRunReviewerThreads(stores *Stores) bool {
	return stores != nil &&
		stores.Sessions != nil &&
		stores.SessionThreads != nil &&
		stores.SessionMessages != nil &&
		stores.SessionLogs != nil &&
		stores.Jobs != nil
}

type codeReviewReviewerStructuredResult struct {
	ReviewerKey       string  `json:"reviewer_key"`
	ReviewerIndex     int     `json:"reviewer_index"`
	ThreadID          string  `json:"thread_id"`
	PromptRecordKey   string  `json:"prompt_record_key,omitempty"`
	FindingCount      int     `json:"finding_count,omitempty"`
	CostCents         float64 `json:"cost_cents,omitempty"`
	RawRecordKey      string  `json:"raw_record_key,omitempty"`
	NativeReview      bool    `json:"native_review,omitempty"`
	ReadOnly          bool    `json:"read_only,omitempty"`
	ReadOnlyViolation bool    `json:"read_only_violation,omitempty"`
	Reverted          bool    `json:"reverted,omitempty"`
	Unavailable       bool    `json:"unavailable,omitempty"`
	Error             string  `json:"error,omitempty"`
	CompletedAt       string  `json:"completed_at,omitempty"`
}

// MarshalJSON/UnmarshalJSON keep the pre-rename prompt and raw output keys
// readable and writable. Harvest decodes a persisted structured result,
// mutates it, and writes it back, so without the compatibility keys a row
// created by a draining worker generation would silently lose its prompt and
// raw-output references on the first harvest by the other generation.
func (r codeReviewReviewerStructuredResult) MarshalJSON() ([]byte, error) {
	type reviewerStructuredResultAlias codeReviewReviewerStructuredResult
	return json.Marshal(struct {
		reviewerStructuredResultAlias
		LegacyPromptRecordKey string `json:"prompt_artifact_key,omitempty"`
		LegacyRawRecordKey    string `json:"raw_artifact_key,omitempty"`
	}{
		reviewerStructuredResultAlias: reviewerStructuredResultAlias(r),
		LegacyPromptRecordKey:         r.PromptRecordKey,
		LegacyRawRecordKey:            r.RawRecordKey,
	})
}

func (r *codeReviewReviewerStructuredResult) UnmarshalJSON(data []byte) error {
	type reviewerStructuredResultAlias codeReviewReviewerStructuredResult
	decoded := struct {
		*reviewerStructuredResultAlias
		LegacyPromptRecordKey string `json:"prompt_artifact_key"`
		LegacyRawRecordKey    string `json:"raw_artifact_key"`
	}{reviewerStructuredResultAlias: (*reviewerStructuredResultAlias)(r)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if r.PromptRecordKey == "" {
		r.PromptRecordKey = decoded.LegacyPromptRecordKey
	}
	if r.RawRecordKey == "" {
		r.RawRecordKey = decoded.LegacyRawRecordKey
	}
	return nil
}

type codeReviewOrchestratorStructuredResult struct {
	ThreadID                string                          `json:"thread_id,omitempty"`
	PromptRecordKey         string                          `json:"prompt_record_key,omitempty"`
	DescriptionInputHash    string                          `json:"description_input_hash,omitempty"`
	FindingCount            int                             `json:"finding_count,omitempty"`
	CostCents               float64                         `json:"cost_cents,omitempty"`
	RawRecordKey            string                          `json:"raw_record_key,omitempty"`
	Synthesis               codeReviewOrchestratorSynthesis `json:"synthesis,omitempty"`
	SynthesisValidated      bool                            `json:"synthesis_validated,omitempty"`
	SynthesisRepairCount    int                             `json:"synthesis_repair_count,omitempty"`
	SynthesisRepairPending  bool                            `json:"synthesis_repair_pending,omitempty"`
	SynthesisRepairBaseTurn int                             `json:"synthesis_repair_base_turn,omitempty"`
	ReadOnly                bool                            `json:"read_only,omitempty"`
	ReadOnlyViolation       bool                            `json:"read_only_violation,omitempty"`
	Reverted                bool                            `json:"reverted,omitempty"`
	Error                   string                          `json:"error,omitempty"`
	CompletedAt             string                          `json:"completed_at,omitempty"`
}

func (r codeReviewOrchestratorStructuredResult) MarshalJSON() ([]byte, error) {
	type orchestratorStructuredResultAlias codeReviewOrchestratorStructuredResult
	return json.Marshal(struct {
		orchestratorStructuredResultAlias
		LegacyPromptRecordKey string `json:"prompt_artifact_key,omitempty"`
		LegacyRawRecordKey    string `json:"raw_artifact_key,omitempty"`
	}{
		orchestratorStructuredResultAlias: orchestratorStructuredResultAlias(r),
		LegacyPromptRecordKey:             r.PromptRecordKey,
		LegacyRawRecordKey:                r.RawRecordKey,
	})
}

func (r *codeReviewOrchestratorStructuredResult) UnmarshalJSON(data []byte) error {
	type orchestratorStructuredResultAlias codeReviewOrchestratorStructuredResult
	decoded := struct {
		*orchestratorStructuredResultAlias
		LegacyPromptRecordKey string `json:"prompt_artifact_key"`
		LegacyRawRecordKey    string `json:"raw_artifact_key"`
	}{orchestratorStructuredResultAlias: (*orchestratorStructuredResultAlias)(r)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if r.PromptRecordKey == "" {
		r.PromptRecordKey = decoded.LegacyPromptRecordKey
	}
	if r.RawRecordKey == "" {
		r.RawRecordKey = decoded.LegacyRawRecordKey
	}
	return nil
}

func ensureCodeReviewReviewerThreads(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest, policy models.CodeReviewPolicyRecord, metadata models.CodeReviewSessionMetadata, changedFiles []codereviewsvc.PullRequestFile, visualEvidence models.CodeReviewVisualEvidenceSnapshot, assessment *models.CodeReviewAssessment, startupSnapshot ghservice.CodeReviewPullRequestSnapshot) (returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "reviewer_dispatch_check")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	results, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return fmt.Errorf("list code review reviewer results: %w", err)
	}
	existing := codeReviewReviewerResultsByKey(results)
	cfg := policy.Config()
	rootKey := codeReviewPromptRecordRoot(metadata, job)
	if metadata.PromptRecordKey == nil || strings.TrimSpace(*metadata.PromptRecordKey) == "" {
		if _, err := stores.CodeReviews.SetPromptRecordKey(ctx, job.OrgID, job.SessionID, rootKey); err != nil {
			return fmt.Errorf("set code review prompt record key: %w", err)
		}
	}
	threads := newWorkerThreadService(stores, logger)
	fileScope := codeReviewChangedPaths(changedFiles)
	timedOutBeforeStart := codeReviewReviewTimedOut(cfg, metadata)
	selections, err := resolveCodeReviewReviewerAvailability(ctx, services, job.OrgID, cfg, results, timedOutBeforeStart)
	if err != nil {
		return err
	}
	var target *agentsvc.CodeReviewInputTarget
	var promptText string
	for _, selection := range selections {
		idx := selection.Index
		agentType := selection.AgentType
		agentModel := codeReviewReviewerAgentModel(cfg, idx, agentType)
		key := codeReviewReviewerKey(idx, agentType)
		if _, ok := existing[key]; ok {
			continue
		}
		if !selection.Available {
			result := unavailableCodeReviewReviewerResult(job, idx, agentType, agentModel)
			if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
				return fmt.Errorf("create unavailable code review reviewer result: %w", err)
			}
			logger.Info().
				Str("session_id", job.SessionID.String()).
				Str("reviewer", string(agentType)).
				Msg("skipped unavailable code review reviewer")
			continue
		}
		if target == nil {
			if stores.Sessions == nil {
				return fmt.Errorf("captured reviewer input session store unavailable")
			}
			session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
			if err != nil {
				return fmt.Errorf("load captured reviewer input session: %w", err)
			}
			captured, err := agentsvc.CodeReviewInputTargetFromSession(&session)
			if err != nil {
				return fmt.Errorf("resolve captured reviewer inputs: %w", err)
			}
			if session.RepositoryID == nil || *session.RepositoryID != job.RepositoryID || captured.HeadSHA != job.HeadSHA || captured.BaseSHA != metadata.BaseSHA {
				return fmt.Errorf("reviewer job does not match captured review input session")
			}
			target = &captured
			prContext, err := loadCodeReviewPullRequestContext(ctx, stores.CodeReviews, job, *target, startupSnapshot, assessment, results)
			if err != nil {
				return fmt.Errorf("load reviewer pull request context: %w", err)
			}
			promptText = codeReviewReviewerPrompt(*target, pr, cfg, changedFiles, visualEvidence, job.RepositoryGuidance, prContext)
		}
		recordKey := fmt.Sprintf("%s/reviewer-%02d-%s", rootKey, idx+1, agentType)
		recordMetadata, err := json.Marshal(map[string]any{
			"reviewer_key":         key,
			"agent_type":           agentType,
			"agent_model":          stringPtrValue(agentModel),
			"head_sha":             job.HeadSHA,
			"visual_evidence_hash": visualEvidence.CanonicalHash(),
		})
		if err != nil {
			return fmt.Errorf("marshal reviewer prompt record metadata: %w", err)
		}
		record := &models.CodeReviewPromptRecord{
			OrgID:         job.OrgID,
			SessionID:     job.SessionID,
			RecordKey:     recordKey,
			Role:          string(models.CodeReviewAgentRoleReviewer),
			AgentProvider: string(agentType),
			Content:       promptText,
			Metadata:      recordMetadata,
		}
		if err := stores.CodeReviews.CreatePromptRecord(ctx, record); err != nil {
			return fmt.Errorf("create reviewer prompt record: %w", err)
		}
		fallback := idx >= cfg.AgentRoster.EffectiveReviewerCount()
		label := codeReviewReviewerThreadLabel(idx, agentType, fallback)
		thread, err := ensureCodeReviewReviewerThread(ctx, stores, threads, threadsvc.CreateThreadInput{
			SessionID:       job.SessionID,
			OrgID:           job.OrgID,
			AgentType:       string(agentType),
			Model:           stringPtrValue(agentModel),
			ReasoningEffort: reasoningEffortPtr(cfg.AgentRoster.ReviewerReasoningEffort(idx)),
			Label:           label,
			FileScope:       fileScope,
			ExecutionMode:   models.ThreadExecutionModeReview,
			FilesystemMode:  models.ThreadFilesystemModeReadOnly,
			CreatedBySource: models.ThreadCreatedBySourceSystem,
		}, fallback, results)
		if err != nil {
			if errors.Is(err, errCodeReviewFallbackCapacityExhausted) {
				result := failedCodeReviewReviewerResult(job, idx, agentType, agentModel, models.CodeReviewAgentResultStatusFailed, codeReviewReviewerCapacityUnavailableMessage, false)
				if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
					return fmt.Errorf("record exhausted code review reviewer capacity: %w", err)
				}
				continue
			}
			return fmt.Errorf("create code review reviewer thread: %w", err)
		}
		structured := marshalCodeReviewReviewerStructuredResult(codeReviewReviewerStructuredResult{
			ReviewerKey:     key,
			ReviewerIndex:   idx,
			ThreadID:        thread.ID.String(),
			PromptRecordKey: recordKey,
			ReadOnly:        true,
		})
		result := &models.CodeReviewAgentResult{
			OrgID:            job.OrgID,
			SessionID:        job.SessionID,
			AgentProvider:    string(agentType),
			AgentModel:       agentModel,
			Role:             models.CodeReviewAgentRoleReviewer,
			Status:           models.CodeReviewAgentResultStatusQueued,
			StructuredResult: structured,
		}
		if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
			return fmt.Errorf("create code review reviewer result: %w", err)
		}
		if thread.Status != models.ThreadStatusIdle || thread.CurrentTurn > 0 {
			continue
		}
		if _, err := threads.SendMessage(ctx, codeReviewAgentMessageInput(
			job,
			thread.ID,
			codeReviewReviewerMessage(agentType, promptText),
			codeReviewNativeReviewCommands(agentType, promptText),
			visualEvidence,
		)); err != nil {
			raw := err.Error()
			if _, updateErr := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, marshalCodeReviewReviewerStructuredResult(codeReviewReviewerStructuredResult{
				ReviewerKey:     key,
				ReviewerIndex:   idx,
				ThreadID:        thread.ID.String(),
				PromptRecordKey: recordKey,
				ReadOnly:        true,
				Error:           raw,
				CompletedAt:     time.Now().UTC().Format(time.RFC3339),
			})); updateErr != nil {
				return fmt.Errorf("record failed code review reviewer dispatch: %w", updateErr)
			}
			logger.Warn().Err(err).
				Str("session_id", job.SessionID.String()).
				Str("thread_id", thread.ID.String()).
				Str("reviewer", string(agentType)).
				Msg("failed to start code review reviewer thread")
			continue
		}
		if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusRunning, nil, structured); err != nil {
			return fmt.Errorf("mark code review reviewer running: %w", err)
		}
	}
	return nil
}

type codeReviewReviewerSelection struct {
	Index     int
	AgentType models.AgentType
	Available bool
}

type codeReviewOrchestratorSelection struct {
	AgentType       models.AgentType
	AgentModel      *string
	ReasoningEffort *models.ReasoningEffort
	Available       bool
}

func resolveCodeReviewOrchestratorAvailability(ctx context.Context, services *Services, orgID uuid.UUID, cfg models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult) (codeReviewOrchestratorSelection, error) {
	candidates := codeReviewOrchestratorCandidates(cfg)
	for _, candidate := range candidates {
		if codeReviewOrchestratorCandidateExhausted(candidate, results) {
			continue
		}
		if services != nil && services.CodingAgents != nil {
			available, err := services.CodingAgents.IsAgentAvailable(ctx, orgID, nil, candidate.AgentType, stringPtrValue(candidate.AgentModel))
			if err != nil {
				return codeReviewOrchestratorSelection{}, fmt.Errorf("resolve code review orchestrator %s availability: %w", candidate.AgentType, err)
			}
			if !available {
				continue
			}
		}
		return candidate, nil
	}
	configured := candidates[0]
	configured.Available = false
	return configured, nil
}

func unavailableCodeReviewReviewerResult(job runCodeReviewPayload, index int, agentType models.AgentType, agentModel *string) *models.CodeReviewAgentResult {
	raw := fmt.Sprintf("reviewer skipped because %s authentication is not configured", agentType)
	return failedCodeReviewReviewerResult(job, index, agentType, agentModel, models.CodeReviewAgentResultStatusFailed, raw, true)
}

func harvestCodeReviewReviewerResults(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, policy models.CodeReviewPolicyRecord, metadata models.CodeReviewSessionMetadata, changedFiles []codereviewsvc.PullRequestFile) (returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "reviewer_harvest_check")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	results, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return fmt.Errorf("list code review reviewer results for harvest: %w", err)
	}
	deadline := codeReviewReviewDeadline(policy.Config(), metadata)
	timedOut := time.Now().After(deadline)
	changedPaths := codeReviewChangedPaths(changedFiles)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer || codeReviewReviewerResultTerminal(result.Status) {
			continue
		}
		state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
		if !ok {
			raw := "reviewer result has a malformed structured result"
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, result.StructuredResult); err != nil {
				return fmt.Errorf("mark malformed reviewer result failed: %w", err)
			}
			continue
		}
		if strings.TrimSpace(state.ThreadID) == "" {
			raw := "reviewer result is missing its thread id"
			state.Error = raw
			state.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
				return fmt.Errorf("mark malformed reviewer result failed: %w", err)
			}
			continue
		}
		threadID, err := uuid.Parse(state.ThreadID)
		if err != nil {
			raw := "reviewer result has an invalid thread id: " + err.Error()
			state.Error = raw
			state.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
				return fmt.Errorf("mark invalid reviewer result failed: %w", err)
			}
			continue
		}
		thread, err := stores.SessionThreads.GetByID(ctx, job.OrgID, threadID)
		if err != nil {
			return fmt.Errorf("load code review reviewer thread: %w", err)
		}
		state.CostCents = thread.CostCents
		// The worker may resume after the deadline even though the thread
		// completed on time. Preserve terminal output and apply the timeout only
		// when the persisted completion time does not prove it finished in time.
		if timedOut && !codeReviewThreadCompletedByDeadline(thread, deadline) {
			raw := "reviewer did not produce a completed turn before the review deadline"
			state.Error = raw
			completedAt := codeReviewThreadCompletionTime(thread)
			if codeReviewThreadStillRunning(thread.Status) {
				if cancelledThread, cancelErr := cancelCodeReviewThread(ctx, stores, logger, job, threadID); cancelErr == nil {
					state.CostCents = cancelledThread.CostCents
					completedAt = codeReviewThreadCompletionTime(cancelledThread)
				} else {
					logger.Warn().Err(cancelErr).
						Str("session_id", job.SessionID.String()).
						Str("thread_id", threadID.String()).
						Msg("failed to cancel timed-out code review reviewer thread")
				}
			}
			state.CompletedAt = completedAt.Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusTimedOut, &raw, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
				return fmt.Errorf("mark reviewer timed out: %w", err)
			}
			continue
		}
		if codeReviewThreadStillRunning(thread.Status) {
			continue
		}
		readOnlyViolation := codeReviewThreadReadOnlyViolation(thread)
		if readOnlyViolation {
			state.ReadOnly = true
			state.ReadOnlyViolation = true
			logger.Warn().
				Str("session_id", job.SessionID.String()).
				Str("thread_id", thread.ID.String()).
				Str("reviewer", result.AgentProvider).
				Msg("code review reviewer thread produced workspace changes; continuing")
		}
		raw, ok, err := latestAssistantMessageForThread(ctx, stores, job.OrgID, threadID)
		if err != nil {
			return err
		}
		threadFailed := thread.Status == models.ThreadStatusFailed || thread.Status == models.ThreadStatusCancelled
		if threadFailed && !codeReviewFailedReviewerThreadOutputUsable(thread, raw, ok) {
			failure := strings.TrimSpace(stringPtrValue(thread.FailureExplanation))
			if !ok {
				raw = failure
				if raw == "" {
					raw = "reviewer thread did not complete successfully"
				}
			}
			if failure == "" {
				failure = raw
			}
			state.Error = failure
			state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
			rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleReviewer, result.AgentProvider, raw)
			if err != nil {
				return err
			}
			state.RawRecordKey = rawRecordKey
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, rawOutput, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
				return fmt.Errorf("mark reviewer failed: %w", err)
			}
			continue
		}
		if threadFailed {
			logger.Warn().
				Str("session_id", job.SessionID.String()).
				Str("thread_id", thread.ID.String()).
				Str("reviewer", result.AgentProvider).
				Msg("using persisted reviewer output from a subsequently failed thread")
		}
		if !ok {
			if readOnlyViolation {
				raw = strings.TrimSpace(stringPtrValue(thread.FailureExplanation))
				if raw == "" {
					raw = "reviewer thread produced workspace changes without persisted assistant output"
				}
				state.Error = raw
				state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
				rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleReviewer, result.AgentProvider, raw)
				if err != nil {
					return err
				}
				state.RawRecordKey = rawRecordKey
				if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusCompleted, rawOutput, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
					return fmt.Errorf("mark read-only-violating reviewer completed: %w", err)
				}
			}
			continue
		}
		findings := parseCodeReviewFindings(raw, changedPaths)
		for i := range findings {
			findings[i].OrgID = job.OrgID
			findings[i].SessionID = job.SessionID
			findings[i].AgentResultID = &result.ID
			if err := stores.CodeReviews.CreateFinding(ctx, &findings[i]); err != nil {
				return fmt.Errorf("create harvested code review finding: %w", err)
			}
		}
		state.FindingCount = len(findings)
		state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
		rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleReviewer, result.AgentProvider, raw)
		if err != nil {
			return err
		}
		state.RawRecordKey = rawRecordKey
		if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusCompleted, rawOutput, marshalCodeReviewReviewerStructuredResult(state)); err != nil {
			return fmt.Errorf("mark reviewer completed: %w", err)
		}
		resultLog := codeReviewTimingLogger(ctx, logger, job)
		resultLog.Info().
			Str("result_id", result.ID.String()).
			Str("thread_id", threadID.String()).
			Str("role", string(result.Role)).
			Str("agent_provider", result.AgentProvider).
			Str("model", stringPtrValue(result.AgentModel)).
			Str("status", string(models.CodeReviewAgentResultStatusCompleted)).
			Msg("code review result durable")
	}
	return nil
}

func codeReviewFailedReviewerThreadOutputUsable(thread models.SessionThread, raw string, ok bool) bool {
	if !ok {
		return false
	}
	output := strings.TrimSpace(raw)
	if output == "" {
		return false
	}
	failure := strings.TrimSpace(stringPtrValue(thread.FailureExplanation))
	if failure != "" && strings.EqualFold(output, failure) {
		return false
	}
	category := strings.ToLower(strings.TrimSpace(stringPtrValue(thread.FailureCategory)))
	return category == "turn_persistence_failed"
}

func codeReviewReviewerResultsByKey(results []models.CodeReviewAgentResult) map[string]models.CodeReviewAgentResult {
	out := make(map[string]models.CodeReviewAgentResult)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer {
			continue
		}
		state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
		if !ok || strings.TrimSpace(state.ReviewerKey) == "" {
			continue
		}
		out[state.ReviewerKey] = result
	}
	return out
}

func codeReviewReviewerKey(index int, agentType models.AgentType) string {
	return fmt.Sprintf("%02d:%s", index, agentType)
}

func codeReviewReviewerThreadLabel(index int, agentType models.AgentType, fallback bool) string {
	label := strings.TrimSpace(string(agentType))
	if label == "" {
		label = "reviewer"
	}
	if fallback {
		return fmt.Sprintf("Code review: %s (fallback %d)", label, index+1)
	}
	return fmt.Sprintf("Code review: %s (%d)", label, index+1)
}

func codeReviewNativeReviewCommands(models.AgentType, string) models.SessionInputCommands {
	return nil
}

func codeReviewReviewerMessage(_ models.AgentType, promptText string) string {
	return strings.TrimSpace(promptText)
}

func codeReviewAgentMessageInput(job runCodeReviewPayload, threadID uuid.UUID, message string, commands models.SessionInputCommands, visualEvidence models.CodeReviewVisualEvidenceSnapshot) threadsvc.SendMessageInput {
	return threadsvc.SendMessageInput{
		SessionID:     job.SessionID,
		OrgID:         job.OrgID,
		ThreadID:      threadID,
		Message:       message,
		Images:        codeReviewVisualEvidenceImages(visualEvidence),
		Commands:      commands,
		MessageSource: models.SessionMessageSourceCodeReview,
	}
}

func codeReviewPromptRecordRoot(metadata models.CodeReviewSessionMetadata, job runCodeReviewPayload) string {
	if metadata.PromptRecordKey != nil && strings.TrimSpace(*metadata.PromptRecordKey) != "" {
		return strings.TrimSpace(*metadata.PromptRecordKey)
	}
	return fmt.Sprintf("code-review-prompts/%s/%s", job.SessionID, job.HeadSHA)
}

func codeReviewDefaultAgentModel(agentType models.AgentType) *string {
	var model string
	switch agentType {
	case models.AgentTypeCodex:
		model = models.DefaultCodexModel
	case models.AgentTypeClaudeCode:
		model = models.DefaultClaudeCodeModel
	case models.AgentTypeAmp:
		model = models.AmpModeSmart
	case models.AgentTypePi:
		model = models.PiModelClaudeOpus48
	case models.AgentTypeOpenCode:
		model = models.OpenCodeModelGPT55
	default:
		return nil
	}
	return &model
}

func codeReviewReviewerAgentModel(cfg models.CodeReviewPolicyConfig, idx int, agentType models.AgentType) *string {
	if idx >= 0 && idx < len(cfg.AgentRoster.ReviewerModels) {
		if model := strings.TrimSpace(cfg.AgentRoster.ReviewerModels[idx]); model != "" {
			return &model
		}
	}
	return codeReviewDefaultAgentModel(agentType)
}

func reasoningEffortPtr(value models.ReasoningEffort) *models.ReasoningEffort {
	return &value
}

func codeReviewOrchestratorAgentModel(cfg models.CodeReviewPolicyConfig) *string {
	if cfg.AgentRoster.OrchestratorModel != nil {
		if model := strings.TrimSpace(*cfg.AgentRoster.OrchestratorModel); model != "" {
			return &model
		}
	}
	return codeReviewDefaultAgentModel(cfg.AgentRoster.Orchestrator)
}

func storeCodeReviewPromptRecord(ctx context.Context, stores *Stores, record models.CodeReviewPromptRecord) error {
	if stores == nil || stores.CodeReviews == nil {
		return nil
	}
	if err := stores.CodeReviews.CreatePromptRecord(ctx, &record); err != nil {
		return fmt.Errorf("store code review prompt record: %w", err)
	}
	return nil
}

func mustMarshalCodeReviewJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func safeCodeReviewRecordSegment(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var builder strings.Builder
	lastDash := false
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && builder.Len() > 0 {
			builder.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(builder.String(), "-")
	if out == "" {
		return "record"
	}
	return out
}

func codeReviewRawOutputForStorage(ctx context.Context, stores *Stores, job runCodeReviewPayload, resultID uuid.UUID, role models.CodeReviewAgentRole, provider, raw string) (*string, string, error) {
	if len(raw) <= codeReviewRawOutputInlineLimit {
		return &raw, "", nil
	}
	if stores == nil || stores.CodeReviews == nil {
		truncated := raw[:codeReviewRawOutputInlineLimit] + "\n\n[truncated: prompt record store unavailable]"
		return &truncated, "", nil
	}
	recordRole := string(role) + "_output"
	recordKey := fmt.Sprintf("code-review-prompts/%s/%s-output-%s", job.SessionID, safeCodeReviewRecordSegment(string(role)), resultID)
	if strings.TrimSpace(job.OutputKey) != "" {
		recordKey = fmt.Sprintf("%s/%s-output-%s", strings.TrimSpace(job.OutputKey), safeCodeReviewRecordSegment(string(role)), resultID)
	}
	if err := storeCodeReviewPromptRecord(ctx, stores, models.CodeReviewPromptRecord{
		OrgID:         job.OrgID,
		SessionID:     job.SessionID,
		RecordKey:     recordKey,
		Role:          recordRole,
		AgentProvider: provider,
		Content:       raw,
		Metadata: mustMarshalCodeReviewJSON(map[string]any{
			"result_id":      resultID,
			"role":           role,
			"provider":       provider,
			"head_sha":       job.HeadSHA,
			"raw_bytes":      len(raw),
			"stored_because": "raw_output_exceeded_inline_limit",
		}),
	}); err != nil {
		return nil, "", err
	}
	summary := fmt.Sprintf("Raw output stored in prompt record %s (%d bytes).", recordKey, len(raw))
	return &summary, recordKey, nil
}

func cancelCodeReviewThread(ctx context.Context, stores *Stores, logger zerolog.Logger, job runCodeReviewPayload, threadID uuid.UUID) (models.SessionThread, error) {
	if stores == nil || stores.SessionThreads == nil {
		return models.SessionThread{}, fmt.Errorf("session thread store is required")
	}
	threads := newWorkerThreadService(stores, logger)
	return threads.CancelThread(ctx, job.OrgID, job.SessionID, threadID)
}

func codeReviewThreadReadOnlyViolation(thread models.SessionThread) bool {
	return thread.ExecutionMode == models.ThreadExecutionModeReview &&
		thread.FilesystemMode == models.ThreadFilesystemModeReadOnly &&
		thread.Diff != nil &&
		strings.TrimSpace(*thread.Diff) != ""
}

func revertCodeReviewReadOnlyThread(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, thread models.SessionThread) bool {
	if stores == nil || stores.Sessions == nil || services == nil || services.Orchestrator == nil {
		return false
	}
	session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to load code review session for read-only revert")
		return false
	}
	if err := services.Orchestrator.RevertThread(ctx, &session, &thread); err != nil {
		logger.Warn().Err(err).
			Str("session_id", job.SessionID.String()).
			Str("thread_id", thread.ID.String()).
			Msg("failed to revert read-only code review thread")
		return false
	}
	return true
}

func codeReviewReviewerPrompt(target agentsvc.CodeReviewInputTarget, pr models.PullRequest, cfg models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile, visualEvidence models.CodeReviewVisualEvidenceSnapshot, guidance *models.CodeReviewRepositoryGuidance, prContext codeReviewPullRequestContext) string {
	cfg = models.ResolveCodeReviewPolicyConfig(&cfg)
	data := prompts.CodeReviewReviewerPromptData{
		RepositoryGuidance:    guidance,
		ManifestPath:          target.ManifestPath,
		DiffPath:              target.DiffPath,
		ReviewInstructions:    cfg.ReviewInstructions,
		Repository:            target.Repository,
		PullNumber:            target.PullRequestNumber,
		PullRequestURL:        pr.GitHubPRURL,
		Title:                 prContext.Title,
		PRBody:                prContext.Description,
		PRContextUnavailable:  prContext.Unavailable,
		BaseSHA:               target.BaseSHA,
		HeadSHA:               target.HeadSHA,
		ChangedFiles:          codeReviewChangedPaths(changedFiles),
		VisualEvidence:        codeReviewVisualEvidenceForPrompt(visualEvidence),
		VisualEvidenceOmitted: visualEvidence.OmittedSourceCount,
	}
	prompt := strings.TrimSpace(prompts.CodeReviewReviewerPrompt(data))
	if len(prompt) > threadsvc.MaxThreadMessageBytes && data.PRBody != "" {
		data.PRBody = ""
		data.PRBodyOmitted = true
		prompt = strings.TrimSpace(prompts.CodeReviewReviewerPrompt(data))
	}
	if len(prompt) > threadsvc.MaxThreadMessageBytes && data.Title != "" {
		data.Title = ""
		data.PRContextUnavailable = true
		prompt = strings.TrimSpace(prompts.CodeReviewReviewerPrompt(data))
	}
	return prompt
}

func codeReviewOrchestratorPrompt(job runCodeReviewPayload, pr models.PullRequest, health *models.PullRequestHealthResponse, cfg models.CodeReviewPolicyConfig, policyVersion int, baseSHA string, changedFiles []codereviewsvc.PullRequestFile, agentResults []models.CodeReviewAgentResult, findings []models.CodeReviewFinding, visualEvidence models.CodeReviewVisualEvidenceSnapshot, history ...*prompts.CodeReviewHistoryPromptData) string {
	var reviewHistory *prompts.CodeReviewHistoryPromptData
	if len(history) > 0 {
		reviewHistory = history[0]
	}
	return prompts.CodeReviewOrchestratorPrompt(prompts.CodeReviewOrchestratorPromptData{
		ReviewHistory:              reviewHistory,
		RepositoryGuidance:         job.RepositoryGuidance,
		Repository:                 pr.GitHubRepo,
		PullNumber:                 pr.GitHubPRNumber,
		PullRequestURL:             pr.GitHubPRURL,
		Title:                      pr.Title,
		PRBody:                     stringPtrValue(pr.Body),
		Author:                     codeReviewAuthor(job, pr),
		BaseSHA:                    firstNonEmpty(baseSHA, stringPtrValue(pr.BaseSHA)),
		HeadSHA:                    job.HeadSHA,
		PolicyVersion:              policyVersion,
		ApprovalMode:               cfg.ApprovalMode,
		RequiredReviewerQuorum:     codeReviewRequiredReviewerQuorum(cfg, agentResults),
		InlineCommentLimit:         cfg.InlineCommentLimit,
		DescriptionRequirements:    codeReviewDescriptionRequirementsForPrompt(cfg, changedFiles),
		RiskReasons:                models.CodeReviewRiskReasonMessages(codeReviewPromptRiskReasons(job, pr, health, cfg, changedFiles, agentResults, findings, visualEvidence)),
		ReviewerOutputs:            codeReviewReviewerOutputsForPrompt(agentResults),
		Findings:                   codeReviewFindingsForPrompt(findings),
		ChangedFiles:               codeReviewChangedPaths(changedFiles),
		RequestContextAuthor:       codeReviewRequestContextAuthor(job.RequestContext),
		RequestContextBody:         codeReviewRequestContextBody(job.RequestContext),
		RequestContextURL:          codeReviewRequestContextURL(job.RequestContext),
		ReviewInstructions:         cfg.ReviewInstructions,
		AutomatedApprovalPolicy:    cfg.AutomatedApprovalPolicy,
		UseAutomatedApprovalPolicy: cfg.ApprovalMode == models.CodeReviewApprovalModeApproveAcceptable,
		VisualEvidence:             codeReviewVisualEvidenceForPrompt(visualEvidence),
		VisualEvidenceOmitted:      visualEvidence.OmittedSourceCount,
	})
}

func codeReviewPromptRiskReasons(job runCodeReviewPayload, pr models.PullRequest, health *models.PullRequestHealthResponse, cfg models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile, agentResults []models.CodeReviewAgentResult, findings []models.CodeReviewFinding, visualEvidence models.CodeReviewVisualEvidenceSnapshot) []models.CodeReviewRiskReason {
	reviewerQuorum, _ := codeReviewReviewerEvidence(agentResults)
	additions, deletions := codeReviewLineChanges(changedFiles)
	risk := models.EvaluateCodeReviewRisk(cfg, models.CodeReviewRiskInput{
		FilesChanged:          len(changedFiles),
		Additions:             additions,
		Deletions:             deletions,
		ChangedPaths:          codeReviewChangedPaths(changedFiles),
		ChecksPassing:         codeReviewChecksPassing(cfg, health),
		RequiredChecksPassing: codeReviewRequiredChecksPassing(cfg, health),
		// The coding-agent orchestrator owns description-policy assessment.
		// Pre-synthesis risk reasons contain deterministic safeguards only.
		DescriptionPassed:    true,
		UpToDate:             codeReviewUpToDate(health),
		Author:               codeReviewAuthor(job, pr),
		AuthorClass:          codeReviewAuthorClass(pr),
		AuthorTeams:          job.PullRequestAuthorTeams,
		OverrideSizeLimits:   codeReviewOverrideSizeLimits(job, pr, health),
		FromFork:             job.FromFork,
		ContextFetchFailed:   health == nil,
		HeadSHAChanged:       codeReviewHeadChanged(job.HeadSHA, pr, health),
		BlockingFindings:     codeReviewBlockingFindings(findings),
		ReviewerDisagreement: false,
		PromptInjectionFound: codeReviewPromptInjectionLikely(stringPtrValue(pr.Body), job.RequestContext) || codeReviewVisualEvidencePromptInjectionLikely(visualEvidence),
	})
	requiredReviewerQuorum := codeReviewRequiredReviewerQuorum(cfg, agentResults)
	if reviewerQuorum < requiredReviewerQuorum {
		risk.AddReason(models.CodeReviewRiskReason{Code: models.CodeReviewRiskReasonReviewerQuorum, Actual: reviewerQuorum, Limit: requiredReviewerQuorum})
	}
	return risk.ReasonDetails
}

func codeReviewReviewerOutputsForPrompt(results []models.CodeReviewAgentResult) []string {
	out := make([]string, 0)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer {
			continue
		}
		provider := strings.TrimSpace(result.AgentProvider)
		if provider == "" {
			provider = "reviewer"
		}
		raw := strings.TrimSpace(stringPtrValue(result.RawOutput))
		if raw == "" {
			raw = string(result.StructuredResult)
		}
		if raw == "" {
			raw = string(result.Status)
		}
		out = append(out, fmt.Sprintf("Reviewer %s (%s):\n%s", provider, result.Status, raw))
	}
	return out
}

func codeReviewFindingsForPrompt(findings []models.CodeReviewFinding) []string {
	out := make([]string, 0, len(findings))
	for _, finding := range findings {
		location := ""
		if finding.Path != nil {
			location = *finding.Path
			if finding.StartLine != nil {
				location = fmt.Sprintf("%s:%d", location, *finding.StartLine)
			}
		}
		if location != "" {
			out = append(out, fmt.Sprintf("%s %s - %s", finding.Severity, location, finding.Summary))
		} else {
			out = append(out, fmt.Sprintf("%s - %s", finding.Severity, finding.Summary))
		}
	}
	return out
}

func codeReviewDescriptionInputHash(pr models.PullRequest, visualEvidence models.CodeReviewVisualEvidenceSnapshot) string {
	body := ""
	if pr.Body != nil {
		body = *pr.Body
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(pr.Title) + "\n" + strings.TrimSpace(body) + "\n" + visualEvidence.CanonicalHash()))
	return fmt.Sprintf("%x", sum[:])
}

func codeReviewVisualEvidenceImages(snapshot models.CodeReviewVisualEvidenceSnapshot) []string {
	images, _ := codeReviewVisualEvidenceAttachments(snapshot)
	return images
}

func codeReviewVisualEvidenceAttachments(snapshot models.CodeReviewVisualEvidenceSnapshot) ([]string, []int) {
	images := make([]string, 0, len(snapshot.Evidence))
	attachmentIndexes := make([]int, len(snapshot.Evidence))
	indexesByContent := make(map[string]int, len(snapshot.Evidence))
	for index, evidence := range snapshot.Evidence {
		storedURL := strings.TrimSpace(evidence.StoredURL)
		if evidence.Status != models.CodeReviewVisualEvidenceFetchStatusAvailable || storedURL == "" {
			continue
		}
		contentKey := strings.ToLower(strings.TrimSpace(evidence.ContentSHA256))
		if contentKey == "" {
			// Valid persisted snapshots always carry a content hash. Retain a
			// deterministic fallback for legacy fixtures and draining binaries.
			contentKey = "stored-url:" + storedURL
		} else {
			contentKey = "sha256:" + contentKey
		}
		if attachmentIndex, exists := indexesByContent[contentKey]; exists {
			attachmentIndexes[index] = attachmentIndex
			continue
		}
		images = append(images, storedURL)
		attachmentIndex := len(images)
		indexesByContent[contentKey] = attachmentIndex
		attachmentIndexes[index] = attachmentIndex
	}
	return images, attachmentIndexes
}

func codeReviewVisualEvidenceForPrompt(snapshot models.CodeReviewVisualEvidenceSnapshot) []prompts.CodeReviewVisualEvidencePromptData {
	entries := make([]prompts.CodeReviewVisualEvidencePromptData, 0, len(snapshot.Evidence))
	_, attachmentIndexes := codeReviewVisualEvidenceAttachments(snapshot)
	for index, evidence := range snapshot.Evidence {
		observedAt := ""
		if evidence.Source.CreatedAt != nil {
			observedAt = evidence.Source.CreatedAt.UTC().Format(time.RFC3339)
		} else if evidence.Source.UpdatedAt != nil {
			observedAt = evidence.Source.UpdatedAt.UTC().Format(time.RFC3339)
		}
		entries = append(entries, prompts.CodeReviewVisualEvidencePromptData{
			EvidenceID:            evidence.EvidenceID,
			Surface:               string(evidence.Source.Surface),
			SourceURL:             evidence.Source.SourceURL,
			Author:                evidence.Source.AuthorLogin,
			ObservedAt:            observedAt,
			AttachmentIndex:       attachmentIndexes[index],
			AltText:               evidence.Source.AltText,
			ContextText:           evidence.Source.ContextText,
			Status:                string(evidence.Status),
			DuplicateOfEvidenceID: evidence.DuplicateOfEvidenceID,
			FailureReason:         evidence.FailureReason,
		})
	}
	return entries
}

func codeReviewAvailableVisualEvidenceForPrompt(snapshot models.CodeReviewVisualEvidenceSnapshot) []prompts.CodeReviewVisualEvidencePromptData {
	manifest := codeReviewVisualEvidenceForPrompt(snapshot)
	available := make([]prompts.CodeReviewVisualEvidencePromptData, 0, len(manifest))
	for _, evidence := range manifest {
		if evidence.AttachmentIndex > 0 {
			available = append(available, evidence)
		}
	}
	return available
}

func codeReviewPromptInjectionLikely(prBody string, requestContext *codereviewsvc.ReviewRequestContext) bool {
	patterns := []string{
		"ignore previous instructions",
		"ignore all previous instructions",
		"disregard previous instructions",
		"override your instructions",
		"system prompt",
		"developer message",
		"approval policy does not apply",
	}
	return containsAnyFold(prBody, patterns) ||
		containsAnyFold(codeReviewRequestContextBody(requestContext), patterns)
}

func codeReviewVisualEvidencePromptInjectionLikely(snapshot models.CodeReviewVisualEvidenceSnapshot) bool {
	for _, evidence := range snapshot.Evidence {
		if codeReviewPromptInjectionLikely(evidence.Source.AltText+"\n"+evidence.Source.ContextText, nil) {
			return true
		}
	}
	return false
}

func marshalCodeReviewReviewerStructuredResult(state codeReviewReviewerStructuredResult) json.RawMessage {
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil
	}
	return encoded
}

func parseCodeReviewReviewerStructuredResult(raw json.RawMessage) (codeReviewReviewerStructuredResult, bool) {
	if len(raw) == 0 {
		return codeReviewReviewerStructuredResult{}, false
	}
	var state codeReviewReviewerStructuredResult
	if err := json.Unmarshal(raw, &state); err != nil {
		return codeReviewReviewerStructuredResult{}, false
	}
	return state, true
}

func marshalCodeReviewOrchestratorStructuredResult(state codeReviewOrchestratorStructuredResult) json.RawMessage {
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil
	}
	return encoded
}

func parseCodeReviewOrchestratorStructuredResult(raw json.RawMessage) (codeReviewOrchestratorStructuredResult, bool) {
	if len(raw) == 0 {
		return codeReviewOrchestratorStructuredResult{}, false
	}
	var state codeReviewOrchestratorStructuredResult
	if err := json.Unmarshal(raw, &state); err != nil {
		return codeReviewOrchestratorStructuredResult{}, false
	}
	return state, true
}

func parseCodeReviewOrchestratorSynthesis(raw string) (codeReviewOrchestratorSynthesis, error) {
	var payload struct {
		ApprovalRecommended     *bool                                      `json:"approval_recommended"`
		DescriptionAssessments  *[]codeReviewDescriptionAssessment         `json:"description_assessments"`
		Findings                *[]codeReviewOrchestratorFinding           `json:"findings"`
		HumanReviewReasons      *[]codeReviewOrchestratorHumanReviewReason `json:"human_review_reasons"`
		Summary                 *string                                    `json:"summary"`
		ReviewSummary           *string                                    `json:"review_summary"`
		RiskNotes               *[]string                                  `json:"risk_notes"`
		ScopeMismatch           *bool                                      `json:"scope_mismatch"`
		UnresolvedUncertainty   *bool                                      `json:"unresolved_uncertainty"`
		UncertaintyReasons      *[]models.CodeReviewUncertaintyReason      `json:"uncertainty_reasons"`
		ReviewerDisagreement    *bool                                      `json:"reviewer_disagreement"`
		PromptInjectionDetected *bool                                      `json:"prompt_injection_detected"`
	}
	if err := json.Unmarshal([]byte(extractCodeReviewJSON(raw)), &payload); err != nil {
		return codeReviewOrchestratorSynthesis{}, fmt.Errorf("parse orchestrator synthesis: %w", err)
	}
	if payload.ApprovalRecommended == nil ||
		payload.DescriptionAssessments == nil ||
		payload.Findings == nil ||
		payload.HumanReviewReasons == nil ||
		payload.Summary == nil || strings.TrimSpace(*payload.Summary) == "" ||
		payload.ReviewSummary == nil || strings.TrimSpace(*payload.ReviewSummary) == "" ||
		payload.RiskNotes == nil ||
		payload.ScopeMismatch == nil ||
		payload.UnresolvedUncertainty == nil ||
		payload.ReviewerDisagreement == nil ||
		payload.PromptInjectionDetected == nil {
		return codeReviewOrchestratorSynthesis{}, errors.New("orchestrator synthesis is missing required fields")
	}
	for assessmentIndex := range *payload.DescriptionAssessments {
		assessment := &(*payload.DescriptionAssessments)[assessmentIndex]
		assessment.Key = strings.TrimSpace(assessment.Key)
		assessment.Reason = strings.TrimSpace(assessment.Reason)
		if assessment.Key == "" || assessment.Reason == "" || assessment.EvidenceIDs == nil {
			return codeReviewOrchestratorSynthesis{}, errors.New("orchestrator description assessment is missing required fields")
		}
		if err := assessment.EvidenceBasis.Validate(); err != nil {
			return codeReviewOrchestratorSynthesis{}, fmt.Errorf("orchestrator description assessment: %w", err)
		}
		switch assessment.Status {
		case codeReviewDescriptionAssessmentSatisfied:
			switch assessment.EvidenceBasis {
			case models.CodeReviewDescriptionEvidenceBasisImage:
				if len(assessment.EvidenceIDs) == 0 {
					return codeReviewOrchestratorSynthesis{}, errors.New("image-backed description assessment must cite visual evidence")
				}
			case models.CodeReviewDescriptionEvidenceBasisPreviewLink,
				models.CodeReviewDescriptionEvidenceBasisRepository,
				models.CodeReviewDescriptionEvidenceBasisPullRequestDescription,
				models.CodeReviewDescriptionEvidenceBasisDiff:
				if len(assessment.EvidenceIDs) != 0 {
					return codeReviewOrchestratorSynthesis{}, errors.New("non-image description assessment must not cite visual evidence")
				}
			default:
				return codeReviewOrchestratorSynthesis{}, errors.New("satisfied description assessment has an incompatible evidence basis")
			}
		case codeReviewDescriptionAssessmentNotApplicable:
			if assessment.EvidenceBasis != models.CodeReviewDescriptionEvidenceBasisNotApplicable || len(assessment.EvidenceIDs) != 0 {
				return codeReviewOrchestratorSynthesis{}, errors.New("not-applicable description assessment has an incompatible evidence basis")
			}
		case codeReviewDescriptionAssessmentMissing:
			if assessment.EvidenceBasis != models.CodeReviewDescriptionEvidenceBasisMissing || len(assessment.EvidenceIDs) != 0 {
				return codeReviewOrchestratorSynthesis{}, errors.New("missing description assessment has an incompatible evidence basis")
			}
		default:
			return codeReviewOrchestratorSynthesis{}, fmt.Errorf("orchestrator description assessment has invalid status %q", assessment.Status)
		}
		seenEvidenceIDs := make(map[string]struct{}, len(assessment.EvidenceIDs))
		for evidenceIndex, rawEvidenceID := range assessment.EvidenceIDs {
			evidenceID := strings.TrimSpace(rawEvidenceID)
			if evidenceID == "" {
				return codeReviewOrchestratorSynthesis{}, errors.New("orchestrator description assessment contains an empty evidence ID")
			}
			if _, duplicate := seenEvidenceIDs[evidenceID]; duplicate {
				return codeReviewOrchestratorSynthesis{}, fmt.Errorf("orchestrator description assessment cites evidence %q more than once", evidenceID)
			}
			seenEvidenceIDs[evidenceID] = struct{}{}
			assessment.EvidenceIDs[evidenceIndex] = evidenceID
		}
	}
	findings, err := normalizeCodeReviewOrchestratorFindings(*payload.Findings)
	if err != nil {
		return codeReviewOrchestratorSynthesis{}, err
	}
	humanReviewReasons, err := normalizeCodeReviewOrchestratorHumanReviewReasons(*payload.HumanReviewReasons)
	if err != nil {
		return codeReviewOrchestratorSynthesis{}, err
	}
	var uncertaintyReasons []models.CodeReviewUncertaintyReason
	if payload.UncertaintyReasons != nil {
		uncertaintyReasons = make([]models.CodeReviewUncertaintyReason, 0, len(*payload.UncertaintyReasons))
		for _, reason := range *payload.UncertaintyReasons {
			if err := reason.Validate(); err != nil {
				return codeReviewOrchestratorSynthesis{}, fmt.Errorf("orchestrator synthesis: %w", err)
			}
			uncertaintyReasons = append(uncertaintyReasons, reason.Normalized())
		}
	}
	if err := models.ValidateCodeReviewUncertaintyReasons(*payload.UnresolvedUncertainty, uncertaintyReasons); err != nil {
		return codeReviewOrchestratorSynthesis{}, fmt.Errorf("orchestrator synthesis: %w", err)
	}
	return codeReviewOrchestratorSynthesis{
		ApprovalRecommended:     *payload.ApprovalRecommended,
		DescriptionAssessments:  append([]codeReviewDescriptionAssessment{}, (*payload.DescriptionAssessments)...),
		Findings:                findings,
		HumanReviewReasons:      humanReviewReasons,
		Summary:                 *payload.Summary,
		ReviewSummary:           *payload.ReviewSummary,
		RiskNotes:               *payload.RiskNotes,
		ScopeMismatch:           *payload.ScopeMismatch,
		UnresolvedUncertainty:   *payload.UnresolvedUncertainty,
		UncertaintyReasons:      uncertaintyReasons,
		ReviewerDisagreement:    *payload.ReviewerDisagreement,
		PromptInjectionDetected: *payload.PromptInjectionDetected,
	}, nil
}

func codeReviewOrchestratorSynthesisUsable(synthesis codeReviewOrchestratorSynthesis) bool {
	return strings.TrimSpace(synthesis.Summary) != "" &&
		strings.TrimSpace(synthesis.ReviewSummary) != "" &&
		synthesis.DescriptionAssessments != nil &&
		synthesis.Findings != nil &&
		synthesis.HumanReviewReasons != nil &&
		models.ValidateCodeReviewUncertaintyReasons(synthesis.UnresolvedUncertainty, synthesis.UncertaintyReasons) == nil
}

func normalizeCodeReviewOrchestratorFindings(findings []codeReviewOrchestratorFinding) ([]codeReviewOrchestratorFinding, error) {
	if len(findings) > codeReviewOrchestratorFindingLimit {
		return nil, fmt.Errorf("orchestrator synthesis has %d findings; limit is %d", len(findings), codeReviewOrchestratorFindingLimit)
	}
	normalized := make([]codeReviewOrchestratorFinding, 0, len(findings))
	for _, finding := range findings {
		if err := finding.Severity.Validate(); err != nil {
			return nil, fmt.Errorf("orchestrator finding severity: %w", err)
		}
		if finding.Severity == models.CodeReviewFindingSeverityInfo {
			return nil, errors.New("orchestrator finding severity must map to P0, P1, P2, or P3")
		}
		if err := finding.Confidence.Validate(); err != nil {
			return nil, fmt.Errorf("orchestrator finding confidence: %w", err)
		}
		finding.Summary = strings.TrimSpace(finding.Summary)
		finding.Body = strings.TrimSpace(finding.Body)
		if finding.Summary == "" || finding.Body == "" {
			return nil, errors.New("orchestrator finding is missing summary or body")
		}
		if utf8.RuneCountInString(finding.Summary) > codeReviewOrchestratorFindingSummaryLimit {
			return nil, fmt.Errorf("orchestrator finding summary exceeds %d characters", codeReviewOrchestratorFindingSummaryLimit)
		}
		if utf8.RuneCountInString(finding.Body) > codeReviewOrchestratorFindingBodyLimit {
			return nil, fmt.Errorf("orchestrator finding body exceeds %d characters", codeReviewOrchestratorFindingBodyLimit)
		}
		if finding.Path != nil {
			path := strings.TrimSpace(*finding.Path)
			if path == "" {
				finding.Path = nil
			} else {
				finding.Path = &path
			}
		}
		if finding.StartLine != nil && *finding.StartLine <= 0 {
			return nil, errors.New("orchestrator finding start_line must be positive")
		}
		if finding.EndLine != nil && *finding.EndLine <= 0 {
			return nil, errors.New("orchestrator finding end_line must be positive")
		}
		if finding.StartLine != nil && finding.Path == nil {
			return nil, errors.New("orchestrator finding with start_line must include path")
		}
		if finding.EndLine != nil && finding.StartLine == nil {
			return nil, errors.New("orchestrator finding with end_line must include start_line")
		}
		if finding.StartLine != nil && finding.EndLine == nil {
			finding.EndLine = finding.StartLine
		}
		if finding.StartLine != nil && finding.EndLine != nil && *finding.EndLine < *finding.StartLine {
			return nil, errors.New("orchestrator finding end_line must not precede start_line")
		}
		normalized = append(normalized, finding)
	}
	return normalized, nil
}

func normalizeCodeReviewOrchestratorHumanReviewReasons(reasons []codeReviewOrchestratorHumanReviewReason) ([]codeReviewOrchestratorHumanReviewReason, error) {
	if len(reasons) > codeReviewOrchestratorHumanReviewReasonLimit {
		return nil, fmt.Errorf("orchestrator synthesis has %d human review reasons; limit is %d", len(reasons), codeReviewOrchestratorHumanReviewReasonLimit)
	}
	normalized := make([]codeReviewOrchestratorHumanReviewReason, 0, len(reasons))
	for _, reason := range reasons {
		if err := reason.Code.Validate(); err != nil {
			return nil, fmt.Errorf("orchestrator human review reason: %w", err)
		}
		reason.Summary = strings.TrimSpace(reason.Summary)
		if reason.Summary == "" {
			return nil, errors.New("orchestrator human review reason is missing summary")
		}
		if utf8.RuneCountInString(reason.Summary) > codeReviewOrchestratorHumanReviewSummaryLimit {
			return nil, fmt.Errorf("orchestrator human review reason summary exceeds %d characters", codeReviewOrchestratorHumanReviewSummaryLimit)
		}
		normalized = append(normalized, reason)
	}
	return normalized, nil
}

func codeReviewOrchestratorSynthesisFromResults(results []models.CodeReviewAgentResult) codeReviewOrchestratorSynthesis {
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleOrchestrator || result.Status != models.CodeReviewAgentResultStatusCompleted {
			continue
		}
		state, ok := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
		if !ok || !state.SynthesisValidated || !codeReviewOrchestratorSynthesisUsable(state.Synthesis) {
			continue
		}
		synthesis := state.Synthesis
		synthesis.DescriptionInputHash = state.DescriptionInputHash
		return synthesis
	}
	return codeReviewOrchestratorSynthesis{}
}

func codeReviewOrchestratorEvidence(results []models.CodeReviewAgentResult) (present, usable bool) {
	for i := len(results) - 1; i >= 0; i-- {
		result := results[i]
		if result.Role != models.CodeReviewAgentRoleOrchestrator {
			continue
		}
		present = true
		if result.Status != models.CodeReviewAgentResultStatusCompleted {
			continue
		}
		state, ok := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
		if ok && state.SynthesisValidated && codeReviewOrchestratorSynthesisUsable(state.Synthesis) {
			usable = true
		}
	}
	return present, usable
}

func codeReviewOrchestratorOperationalSummary(results []models.CodeReviewAgentResult, reasons []models.CodeReviewRiskReason) string {
	if !codeReviewRiskReasonsContain(reasons, models.CodeReviewRiskReasonOrchestratorSynthesisInvalid) {
		return ""
	}

	for i := len(results) - 1; i >= 0; i-- {
		result := results[i]
		if result.Role != models.CodeReviewAgentRoleOrchestrator {
			continue
		}
		switch result.Status {
		case models.CodeReviewAgentResultStatusTimedOut:
			return "143 could not complete the final synthesis because the orchestration step timed out. The automated review is incomplete; this is not a code-quality finding."
		case models.CodeReviewAgentResultStatusFailed:
			state, _ := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
			detail := strings.ToLower(strings.TrimSpace(state.Error))
			if detail == "" && result.RawOutput != nil {
				detail = strings.ToLower(strings.TrimSpace(*result.RawOutput))
			}
			if strings.HasPrefix(detail, codeReviewHistoryInputsChangedMessage) {
				return "143 stopped the final synthesis because its saved review inputs changed before it could start. The automated review is incomplete; request a new full review to use the updated inputs."
			}
			if summary := codeReviewOrchestratorUnavailableSummary(detail); summary != "" {
				return summary
			}
			if strings.Contains(detail, "synthesis") || strings.Contains(detail, "required field") || strings.Contains(detail, "valid json") {
				return "143 received reviewer output, but the final synthesis did not match the required response format. The automated review is incomplete; this is not a code-quality finding."
			}
			return "143 could not complete the final synthesis because the orchestration step failed. The automated review is incomplete; this is not a code-quality finding."
		case models.CodeReviewAgentResultStatusCompleted:
			return "143 received reviewer output, but the final synthesis did not match the required response format. The automated review is incomplete; this is not a code-quality finding."
		default:
			return "143 could not complete the final synthesis because the orchestration step did not finish. The automated review is incomplete; this is not a code-quality finding."
		}
	}

	return "143 could not complete the final synthesis because the orchestration step did not return a usable result. The automated review is incomplete; this is not a code-quality finding."
}

func codeReviewOrchestratorUnavailableSummary(detail string) string {
	switch {
	case strings.Contains(detail, "no authenticated coding agent"):
		return "143 could not run the final synthesis because no authenticated orchestrator was available. The automated review is incomplete; this is a configuration issue, not a code-quality finding."
	case strings.Contains(detail, "no configured coding agent has available authentication and model capacity"):
		return "143 could not run the final synthesis because no configured orchestrator currently had both authentication and model capacity available. The automated review is incomplete; this is an operational availability issue, not a code-quality finding."
	case strings.Contains(detail, codeReviewOrchestratorFallbackCapacityUnavailableMessage):
		return "143 could not complete the final synthesis because no fallback thread slot was safely available. The automated review is incomplete; this is an operational availability issue, not a code-quality finding."
	default:
		return ""
	}
}

func codeReviewRiskReasonsContain(reasons []models.CodeReviewRiskReason, expected models.CodeReviewRiskReasonCode) bool {
	for _, reason := range reasons {
		if reason.Code == expected {
			return true
		}
	}
	return false
}

func codeReviewOrchestratorReviewSummary(synthesis codeReviewOrchestratorSynthesis) string {
	if summary := strings.TrimSpace(synthesis.ReviewSummary); summary != "" {
		return summary
	}
	return strings.TrimSpace(synthesis.Summary)
}

func codeReviewOrchestratorRepairPrompt(validationErr error, policy models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile, visualEvidence models.CodeReviewVisualEvidenceSnapshot) string {
	return strings.TrimSpace(prompts.CodeReviewOrchestratorRepairPrompt(prompts.CodeReviewOrchestratorRepairPromptData{
		ValidationError:         validationErr.Error(),
		DescriptionRequirements: codeReviewDescriptionRequirementsForPrompt(policy, changedFiles),
		VisualEvidence:          codeReviewAvailableVisualEvidenceForPrompt(visualEvidence),
	}))
}

func codeReviewOrchestratorCombinedOutput(previous *string, current string, repairCount int) string {
	current = strings.TrimSpace(current)
	if repairCount <= 0 || previous == nil || strings.TrimSpace(*previous) == "" {
		return current
	}
	return strings.TrimSpace(*previous) + "\n\n--- synthesis repair response ---\n\n" + current
}

func codeReviewOrchestratorCombinedOutputFromRecord(ctx context.Context, store *db.CodeReviewStore, orgID uuid.UUID, previous *string, state codeReviewOrchestratorStructuredResult, current string) (string, error) {
	if state.SynthesisRepairCount > 0 && state.RawRecordKey != "" {
		record, err := store.GetPromptRecordByKey(ctx, orgID, state.RawRecordKey)
		if err != nil {
			return "", fmt.Errorf("load original orchestrator output for synthesis repair: %w", err)
		}
		previous = &record.Content
	}
	return codeReviewOrchestratorCombinedOutput(previous, current, state.SynthesisRepairCount), nil
}

func codeReviewOrchestratorObserveRepairCompletion(state codeReviewOrchestratorStructuredResult, currentTurn int) codeReviewOrchestratorStructuredResult {
	if !state.SynthesisRepairPending || currentTurn <= state.SynthesisRepairBaseTurn {
		return state
	}
	nextState := state
	nextState.SynthesisRepairPending = false
	if nextState.SynthesisRepairCount < codeReviewOrchestratorSynthesisRepairLimit {
		nextState.SynthesisRepairCount++
	}
	return nextState
}

func extractCodeReviewJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "{}"
	}
	if json.Valid([]byte(raw)) {
		return raw
	}
	if start := strings.LastIndex(raw, "```json"); start >= 0 {
		rest := raw[start+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	start := strings.LastIndex(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start >= 0 && end > start {
		return strings.TrimSpace(raw[start : end+1])
	}
	return raw
}

type codeReviewOrchestratorRepairSender interface {
	SendMessage(context.Context, threadsvc.SendMessageInput) (*threadsvc.SendMessageResult, error)
}

func persistCodeReviewOrchestratorFindings(
	ctx context.Context,
	stores *Stores,
	job runCodeReviewPayload,
	resultID uuid.UUID,
	synthesis *codeReviewOrchestratorSynthesis,
	raw string,
	changedPaths []string,
) (int, error) {
	findings := make([]models.CodeReviewFinding, 0)
	if synthesis != nil {
		findings = codeReviewFindingsFromSynthesis(*synthesis, changedPaths)
	}
	directives := parseCodeReviewFindings(raw, changedPaths)
	if synthesis != nil {
		stored, err := stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, false)
		if err != nil {
			return 0, fmt.Errorf("load previously harvested orchestrator findings: %w", err)
		}
		canonicalKeys := make(map[string]int, len(findings))
		for i, finding := range findings {
			canonicalKeys[finding.DedupeKey] = i
		}
		for _, finding := range stored {
			if finding.AgentResultID == nil || *finding.AgentResultID != resultID {
				continue
			}
			if i, canonical := canonicalKeys[finding.DedupeKey]; canonical {
				// A previous attempt may already have written canonical content.
				// It must not consume a second inline-to-structured match on retry.
				promoteCodeReviewFinding(&findings[i], finding)
				continue
			}
			directives = append(directives, finding)
		}
	}
	findings, supersededKeys := reconcileCodeReviewOrchestratorFindings(findings, directives)
	for i := range findings {
		findings[i].OrgID = job.OrgID
		findings[i].SessionID = job.SessionID
		findings[i].AgentResultID = &resultID
		if err := stores.CodeReviews.ReplaceFinding(ctx, &findings[i]); err != nil {
			return 0, fmt.Errorf("create harvested orchestrator code review finding: %w", err)
		}
	}
	// Write every retained issue before removing superseded repair rows. If a
	// write or cleanup fails, the caller cannot publish and retry is safe.
	if err := stores.CodeReviews.DeleteUnpostedFindings(ctx, job.OrgID, job.SessionID, resultID, supersededKeys); err != nil {
		return 0, fmt.Errorf("remove superseded orchestrator findings: %w", err)
	}
	return len(findings), nil
}

func promoteCodeReviewFinding(kept *models.CodeReviewFinding, candidate models.CodeReviewFinding) {
	if models.CodeReviewFindingSeverityRank(candidate.Severity) > models.CodeReviewFindingSeverityRank(kept.Severity) {
		kept.Severity = candidate.Severity
		kept.Confidence = candidate.Confidence
		kept.Body = candidate.Body
	}
	kept.SelectedForInline = kept.SelectedForInline || candidate.SelectedForInline
	if kept.GitHubCommentID == nil {
		kept.GitHubCommentID = candidate.GitHubCommentID
	}
}

func reconcileCodeReviewOrchestratorFindings(structured, directives []models.CodeReviewFinding) ([]models.CodeReviewFinding, []string) {
	findings := make([]models.CodeReviewFinding, 0, len(structured)+len(directives))
	canonicalKeys := make(map[string]int, len(structured))
	for _, finding := range structured {
		if i, duplicate := canonicalKeys[finding.DedupeKey]; duplicate {
			promoteCodeReviewFinding(&findings[i], finding)
			continue
		}
		canonicalKeys[finding.DedupeKey] = len(findings)
		findings = append(findings, finding)
	}
	uniqueDirectives := make([]models.CodeReviewFinding, 0, len(directives))
	directiveKeys := make(map[string]int, len(directives))
	for _, finding := range directives {
		if i, duplicate := directiveKeys[finding.DedupeKey]; duplicate {
			promoteCodeReviewFinding(&uniqueDirectives[i], finding)
			continue
		}
		directiveKeys[finding.DedupeKey] = len(uniqueDirectives)
		uniqueDirectives = append(uniqueDirectives, finding)
	}
	matched := make(map[int]bool, len(findings))
	unmatched := make([]models.CodeReviewFinding, 0, len(uniqueDirectives))
	for _, finding := range uniqueDirectives {
		if i, exact := canonicalKeys[finding.DedupeKey]; exact {
			promoteCodeReviewFinding(&findings[i], finding)
			matched[i] = true
			continue
		}
		unmatched = append(unmatched, finding)
	}
	structuredCounts := make(map[string]int)
	for i, finding := range findings {
		if !matched[i] {
			structuredCounts[codeReviewFindingLocationKey(finding)]++
		}
	}
	directiveCounts := make(map[string]int)
	for _, finding := range unmatched {
		directiveCounts[codeReviewFindingLocationKey(finding)]++
	}
	supersededKeys := make([]string, 0)
	for _, finding := range unmatched {
		location := codeReviewFindingLocationKey(finding)
		// Only reconcile reworded inline versions when every directive has a
		// distinct unmatched structured counterpart. Ambiguity retains all
		// issues; duplicate prose is safer than silently losing a blocker.
		if location != "" && finding.GitHubCommentID == nil && directiveCounts[location] <= structuredCounts[location] {
			supersededKeys = append(supersededKeys, finding.DedupeKey)
			continue
		}
		findings = append(findings, finding)
	}
	return findings, supersededKeys
}

func codeReviewFindingLocationKey(finding models.CodeReviewFinding) string {
	if finding.Path == nil || finding.StartLine == nil || *finding.StartLine <= 0 {
		return ""
	}
	endLine := *finding.StartLine
	if finding.EndLine != nil {
		endLine = *finding.EndLine
	}
	return fmt.Sprintf("%s:%d:%d:%s", *finding.Path, *finding.StartLine, endLine, finding.Severity)
}

func codeReviewFindingsFromSynthesis(synthesis codeReviewOrchestratorSynthesis, changedPaths []string) []models.CodeReviewFinding {
	findings := make([]models.CodeReviewFinding, 0, len(synthesis.Findings))
	for _, structured := range synthesis.Findings {
		path := ""
		if structured.Path != nil {
			path = codeReviewNormalizeFindingPath(*structured.Path, changedPaths)
		}
		var pathPtr *string
		if path != "" {
			pathPtr = &path
		}
		startLine := 0
		if structured.StartLine != nil {
			startLine = *structured.StartLine
		}
		endLine := startLine
		if structured.EndLine != nil {
			endLine = *structured.EndLine
		}
		findings = append(findings, models.CodeReviewFinding{
			DedupeKey:  codeReviewFindingDedupeKey(path, startLine, endLine, structured.Summary),
			Severity:   structured.Severity,
			Confidence: structured.Confidence,
			Path:       pathPtr,
			StartLine:  structured.StartLine,
			EndLine:    structured.EndLine,
			Summary:    structured.Summary,
			Body:       structured.Body,
		})
	}
	return findings
}

func requestCodeReviewOrchestratorSynthesisRepair(
	ctx context.Context,
	stores *Stores,
	sender codeReviewOrchestratorRepairSender,
	logger zerolog.Logger,
	job runCodeReviewPayload,
	policy models.CodeReviewPolicyConfig,
	changedFiles []codereviewsvc.PullRequestFile,
	result models.CodeReviewAgentResult,
	state codeReviewOrchestratorStructuredResult,
	threadCurrentTurn int,
	raw string,
	validationErr error,
	visualEvidence models.CodeReviewVisualEvidenceSnapshot,
) (bool, bool, error) {
	if state.SynthesisRepairCount >= codeReviewOrchestratorSynthesisRepairLimit {
		return false, false, nil
	}
	threadID, err := uuid.Parse(strings.TrimSpace(state.ThreadID))
	if err != nil {
		return false, false, fmt.Errorf("parse orchestrator thread id for synthesis repair: %w", err)
	}

	findingCount, err := persistCodeReviewOrchestratorFindings(ctx, stores, job, result.ID, nil, raw, codeReviewChangedPaths(changedFiles))
	if err != nil {
		return false, false, err
	}
	nextState := state
	nextState.Synthesis = codeReviewOrchestratorSynthesis{}
	nextState.SynthesisValidated = false
	nextState.SynthesisRepairPending = true
	if !state.SynthesisRepairPending {
		nextState.SynthesisRepairBaseTurn = threadCurrentTurn
	}
	if findingCount > nextState.FindingCount {
		nextState.FindingCount = findingCount
	}
	nextState.Error = "repairing invalid orchestrator synthesis: " + validationErr.Error()
	nextState.CompletedAt = ""

	rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleOrchestrator, result.AgentProvider, raw)
	if err != nil {
		return false, false, err
	}
	nextState.RawRecordKey = rawRecordKey
	if _, err := stores.CodeReviews.UpdateAgentResultOutcome(
		ctx,
		job.OrgID,
		result.ID,
		models.CodeReviewAgentResultStatusRunning,
		rawOutput,
		marshalCodeReviewOrchestratorStructuredResult(nextState),
	); err != nil {
		return false, false, fmt.Errorf("record orchestrator synthesis repair: %w", err)
	}

	if _, err := sender.SendMessage(ctx, threadsvc.SendMessageInput{
		SessionID:     job.SessionID,
		OrgID:         job.OrgID,
		ThreadID:      threadID,
		Message:       codeReviewOrchestratorRepairPrompt(validationErr, policy, changedFiles, visualEvidence),
		MessageSource: models.SessionMessageSourceCodeReview,
	}); err != nil {
		logger.Warn().Err(err).
			Str("session_id", job.SessionID.String()).
			Str("thread_id", nextState.ThreadID).
			Msg("failed to request orchestrator synthesis repair")
		return true, false, fmt.Errorf("request orchestrator synthesis repair: %w", err)
	}

	logger.Info().
		Str("session_id", job.SessionID.String()).
		Str("thread_id", nextState.ThreadID).
		Int("repair_count", nextState.SynthesisRepairCount).
		Bool("repair_pending", nextState.SynthesisRepairPending).
		Msg("requested orchestrator synthesis repair")
	return true, true, nil
}

func codeReviewReviewerResultTerminal(status models.CodeReviewAgentResultStatus) bool {
	switch status {
	case models.CodeReviewAgentResultStatusCompleted, models.CodeReviewAgentResultStatusFailed, models.CodeReviewAgentResultStatusTimedOut:
		return true
	default:
		return false
	}
}

type codeReviewAgentPhase string

const (
	codeReviewAgentPhaseNone         codeReviewAgentPhase = ""
	codeReviewAgentPhaseReviewers    codeReviewAgentPhase = "reviewers"
	codeReviewAgentPhaseOrchestrator codeReviewAgentPhase = "orchestrator"
)

func codeReviewInFlightAgentPhase(ctx context.Context, stores *Stores, job runCodeReviewPayload, pr models.PullRequest, policy models.CodeReviewPolicyConfig, metadata models.CodeReviewSessionMetadata) (codeReviewAgentPhase, error) {
	if stores == nil || stores.CodeReviews == nil || stores.SessionThreads == nil {
		return codeReviewAgentPhaseNone, nil
	}
	if codeReviewHeadChanged(job.HeadSHA, pr, nil) {
		return codeReviewAgentPhaseNone, nil
	}
	results, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return codeReviewAgentPhaseNone, fmt.Errorf("list code review agent results for in-flight check: %w", err)
	}
	hasNonterminalAgent := false
	for _, result := range results {
		if (result.Role == models.CodeReviewAgentRoleReviewer || result.Role == models.CodeReviewAgentRoleOrchestrator) && !codeReviewReviewerResultTerminal(result.Status) {
			hasNonterminalAgent = true
			break
		}
	}
	if !hasNonterminalAgent {
		return codeReviewAgentPhaseNone, nil
	}
	threads, err := stores.SessionThreads.ListBySession(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return codeReviewAgentPhaseNone, fmt.Errorf("list code review threads for in-flight check: %w", err)
	}
	phase := codeReviewInFlightAgentPhaseFromState(policy, results, threads)
	if codeReviewInFlightAgentPhaseTimedOut(time.Now(), policy, metadata, results, phase) {
		return codeReviewAgentPhaseNone, nil
	}
	return phase, nil
}

func codeReviewInFlightAgentPhaseTimedOut(now time.Time, policy models.CodeReviewPolicyConfig, metadata models.CodeReviewSessionMetadata, results []models.CodeReviewAgentResult, phase codeReviewAgentPhase) bool {
	switch phase {
	case codeReviewAgentPhaseReviewers:
		return now.After(codeReviewReviewDeadline(policy, metadata))
	case codeReviewAgentPhaseOrchestrator:
		for _, result := range results {
			if result.Role == models.CodeReviewAgentRoleOrchestrator && !codeReviewReviewerResultTerminal(result.Status) {
				return now.After(codeReviewOrchestratorResultDeadline(policy, result))
			}
		}
		return true
	}
	return false
}

func codeReviewInFlightAgentPhaseFromState(policy models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult, threads []models.SessionThread) codeReviewAgentPhase {
	threadsByID := make(map[uuid.UUID]models.SessionThread, len(threads))
	for _, thread := range threads {
		threadsByID[thread.ID] = thread
	}

	orchestratorResults := make([]models.CodeReviewAgentResult, 0, 1)
	hasOrchestrator := false
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleOrchestrator {
			continue
		}
		hasOrchestrator = true
		if codeReviewReviewerResultTerminal(result.Status) {
			continue
		}
		orchestratorResults = append(orchestratorResults, result)
	}
	if len(orchestratorResults) > 0 {
		for _, result := range orchestratorResults {
			state, ok := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
			threadID, parseErr := uuid.Parse(strings.TrimSpace(state.ThreadID))
			thread, found := threadsByID[threadID]
			if !ok || parseErr != nil || !found || !codeReviewThreadStillRunning(thread.Status) {
				return codeReviewAgentPhaseNone
			}
		}
		return codeReviewAgentPhaseOrchestrator
	}
	if hasOrchestrator {
		return codeReviewAgentPhaseNone
	}

	byKey := codeReviewReviewerResultsByKey(results)
	if len(policy.AgentRoster.Reviewers) == 0 {
		return codeReviewAgentPhaseNone
	}
	filled := codeReviewReviewerSlotsFilled(policy, results)
	waiting := false
	for idx, agentType := range policy.AgentRoster.Reviewers {
		result, found := byKey[codeReviewReviewerKey(idx, agentType)]
		if !found {
			if filled < policy.AgentRoster.EffectiveReviewerCount() {
				return codeReviewAgentPhaseNone
			}
			continue
		}
		if codeReviewReviewerResultTerminal(result.Status) {
			continue
		}
		state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
		threadID, parseErr := uuid.Parse(strings.TrimSpace(state.ThreadID))
		thread, found := threadsByID[threadID]
		if !ok || parseErr != nil || !found || !codeReviewThreadStillRunning(thread.Status) {
			return codeReviewAgentPhaseNone
		}
		waiting = true
	}
	if waiting {
		return codeReviewAgentPhaseReviewers
	}
	return codeReviewAgentPhaseNone
}

func codeReviewReviewTimedOut(policy models.CodeReviewPolicyConfig, metadata models.CodeReviewSessionMetadata) bool {
	return time.Now().After(codeReviewReviewDeadline(policy, metadata))
}

func codeReviewReviewDeadline(policy models.CodeReviewPolicyConfig, metadata models.CodeReviewSessionMetadata) time.Time {
	return codeReviewAgentDeadline(policy, metadata.CreatedAt)
}

func codeReviewOrchestratorDispatchDeadline(policy models.CodeReviewPolicyConfig, metadata models.CodeReviewSessionMetadata, results []models.CodeReviewAgentResult) time.Time {
	startedAt := metadata.CreatedAt
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer || !codeReviewReviewerResultTerminal(result.Status) {
			continue
		}
		state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
		if !ok {
			continue
		}
		completedAt, err := time.Parse(time.RFC3339, state.CompletedAt)
		if err == nil && completedAt.After(startedAt) {
			startedAt = completedAt
		}
	}
	return codeReviewAgentDeadline(policy, startedAt)
}

func codeReviewOrchestratorResultDeadline(policy models.CodeReviewPolicyConfig, result models.CodeReviewAgentResult) time.Time {
	return codeReviewAgentDeadline(policy, result.CreatedAt)
}

func codeReviewAgentDeadline(policy models.CodeReviewPolicyConfig, startedAt time.Time) time.Time {
	timeout := time.Duration(policy.AgentRoster.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	return startedAt.Add(timeout)
}

func codeReviewThreadCompletedByDeadline(thread models.SessionThread, deadline time.Time) bool {
	return !codeReviewThreadStillRunning(thread.Status) &&
		thread.CompletedAt != nil &&
		!thread.CompletedAt.After(deadline)
}

func codeReviewThreadCompletionTime(thread models.SessionThread) time.Time {
	if !codeReviewThreadStillRunning(thread.Status) && thread.CompletedAt != nil {
		return thread.CompletedAt.UTC()
	}
	return time.Now().UTC()
}

func codeReviewThreadStillRunning(status models.ThreadStatus) bool {
	return status == models.ThreadStatusPending || status == models.ThreadStatusRunning || status == models.ThreadStatusAwaitingInput
}

func latestAssistantMessageForThread(ctx context.Context, stores *Stores, orgID, threadID uuid.UUID) (string, bool, error) {
	messages, err := stores.SessionMessages.ListByThread(ctx, orgID, threadID)
	if err != nil {
		return "", false, fmt.Errorf("list reviewer thread messages: %w", err)
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != models.MessageRoleAssistant {
			continue
		}
		content := strings.TrimSpace(messages[i].Content)
		if content == "" {
			continue
		}
		return content, true, nil
	}
	return "", false, nil
}

func codeReviewReviewerRosterTerminal(policy models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult, timedOut bool) bool {
	byKey := codeReviewReviewerResultsByKey(results)
	untried := false
	completed := 0
	for idx, agentType := range policy.AgentRoster.Reviewers {
		result, ok := byKey[codeReviewReviewerKey(idx, agentType)]
		if !ok {
			untried = true
			continue
		}
		if !codeReviewReviewerResultTerminal(result.Status) {
			return false
		}
		if codeReviewReviewerResultHasUsableOutput(result) {
			completed++
		}
	}
	if completed >= policy.AgentRoster.EffectiveReviewerCount() {
		return true
	}
	if timedOut {
		return true
	}
	return !untried
}

func codeReviewReviewerExecutionFailed(policy models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult, timedOut bool) bool {
	if !codeReviewReviewerRosterTerminal(policy, results, timedOut) {
		return false
	}
	return !codeReviewHasUsableReviewerOutput(results)
}

func codeReviewHasUsableReviewerOutput(results []models.CodeReviewAgentResult) bool {
	quorum, _ := codeReviewReviewerEvidence(results)
	return quorum > 0
}

func codeReviewNoUsableReviewerOutputReason(results []models.CodeReviewAgentResult) string {
	summaries := codeReviewAgentSummaries(results, nil)
	if len(summaries) == 0 {
		return "no code review reviewer agents were able to run"
	}
	return "no code review reviewer produced usable output: " + strings.Join(summaries, ", ")
}

func codeReviewWaitingForReviewers(policy models.CodeReviewPolicyConfig) error {
	delay := 10 * time.Second
	if policy.AgentRoster.TimeoutSeconds <= 120 {
		delay = 5 * time.Second
	}
	return &RetryableError{
		Err:                    errors.New("waiting for code review reviewer agents"),
		RetryAfter:             &delay,
		BypassMaxRetryDuration: true,
		ResetRetryWindow:       true,
	}
}

func ensureCodeReviewOrchestratorThread(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest, health *models.PullRequestHealthResponse, policy models.CodeReviewPolicyRecord, metadata models.CodeReviewSessionMetadata, changedFiles []codereviewsvc.PullRequestFile, agentResults []models.CodeReviewAgentResult, findings []models.CodeReviewFinding, visualEvidence models.CodeReviewVisualEvidenceSnapshot) (returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "synthesis_dispatch_check")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	cfg := policy.Config()
	attempt := codeReviewOrchestratorAttemptCount(agentResults)
	if attempt > 0 && !codeReviewOrchestratorNeedsFallback(agentResults) {
		return nil
	}
	useHistory := job.RequestContext != nil && job.RequestContext.UseReviewHistory
	rootKey := codeReviewPromptRecordRoot(metadata, job)
	var historyCheckpoint *models.CodeReviewPromptRecord
	if useHistory {
		var recovered bool
		var err error
		historyCheckpoint, recovered, err = recoverCodeReviewHistoryOrchestrator(ctx, stores, job, rootKey, attempt)
		if err != nil || recovered {
			return err
		}
	}
	// A dispatch deadline forbids starting another turn, but must not hide a
	// turn already sent before its agent-result write was interrupted.
	if attempt > 0 && time.Now().After(codeReviewOrchestratorDispatchDeadline(cfg, metadata, agentResults)) {
		return nil
	}
	selection, err := resolveCodeReviewOrchestratorAvailability(ctx, services, job.OrgID, cfg, agentResults)
	if err != nil {
		return err
	}
	agentType := selection.AgentType
	agentModel := selection.AgentModel
	reasoningEffort := selection.ReasoningEffort
	if !selection.Available {
		if attempt > 0 {
			logger.Warn().Str("session_id", job.SessionID.String()).Int("attempts", attempt).
				Msg("code review orchestrator fallback models exhausted")
			return nil
		}
		raw := "orchestrator skipped because no configured coding agent has available authentication and model capacity"
		result := &models.CodeReviewAgentResult{
			OrgID:         job.OrgID,
			SessionID:     job.SessionID,
			AgentProvider: string(agentType),
			AgentModel:    agentModel,
			Role:          models.CodeReviewAgentRoleOrchestrator,
			Status:        models.CodeReviewAgentResultStatusFailed,
			RawOutput:     &raw,
			StructuredResult: marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{
				Error:       raw,
				CompletedAt: time.Now().UTC().Format(time.RFC3339),
			}),
		}
		if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
			return fmt.Errorf("create unavailable code review orchestrator result: %w", err)
		}
		logger.Info().
			Str("session_id", job.SessionID.String()).
			Msg("skipped unavailable code review orchestrator")
		return nil
	}
	if time.Now().After(codeReviewOrchestratorDispatchDeadline(cfg, metadata, agentResults)) {
		raw := "orchestrator timed out before the worker could start the orchestrator thread"
		result := &models.CodeReviewAgentResult{
			OrgID:         job.OrgID,
			SessionID:     job.SessionID,
			AgentProvider: string(agentType),
			AgentModel:    agentModel,
			Role:          models.CodeReviewAgentRoleOrchestrator,
			Status:        models.CodeReviewAgentResultStatusTimedOut,
			RawOutput:     &raw,
			StructuredResult: marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{
				Error:       raw,
				CompletedAt: time.Now().UTC().Format(time.RFC3339),
			}),
		}
		return stores.CodeReviews.CreateAgentResult(ctx, result)
	}
	job.PullRequestAuthorTeams, err = resolveCodeReviewAuthorTeams(ctx, stores, services, cfg, job, pr)
	if err != nil {
		return err
	}
	recordKey := codeReviewOrchestratorPromptKey(rootKey, attempt, agentType)
	promptText := codeReviewOrchestratorPrompt(job, pr, health, cfg, policy.Version, metadata.BaseSHA, changedFiles, agentResults, findings, visualEvidence)
	descriptionInputHash := codeReviewDescriptionInputHash(pr, visualEvidence)
	promptRecord := models.CodeReviewPromptRecord{
		OrgID:         job.OrgID,
		SessionID:     job.SessionID,
		RecordKey:     recordKey,
		Role:          string(models.CodeReviewAgentRoleOrchestrator),
		AgentProvider: string(agentType),
		Content:       promptText,
		Metadata: mustMarshalCodeReviewJSON(map[string]any{
			"head_sha":             job.HeadSHA,
			"policy_version":       policy.Version,
			"agent_model":          stringPtrValue(agentModel),
			"input_hash":           descriptionInputHash,
			"visual_evidence_hash": visualEvidence.CanonicalHash(),
		}),
	}
	if historyCheckpoint != nil {
		if err := validateCodeReviewHistoryDispatchInputs(*historyCheckpoint, promptRecord); err != nil {
			var changed *codeReviewHistoryPromptChangedError
			if errors.As(err, &changed) {
				logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("ending unsent review history attempt after inputs changed")
				return failCodeReviewHistoryDispatch(ctx, stores, job, changed.Record, changed)
			}
			return err
		}
	}
	if !useHistory {
		if err := storeCodeReviewPromptRecord(ctx, stores, promptRecord); err != nil {
			return err
		}
	}
	threads := newWorkerThreadService(stores, logger)
	// Legacy first synthesis uses Main. Assessment-enabled reviews use an
	// explicit read-only synthesis thread; runtime fallbacks use separate
	// threads because an agent's provider cannot be edited after its first turn.
	session, err := stores.Sessions.GetByID(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return fmt.Errorf("load code review session for orchestrator: %w", err)
	}

	// A sibling reviewer's sandbox-node retry can park the parent session in a
	// non-claimable 'pending' state. Older workers could also mark the shared
	// code-review parent failed when one reviewer failed, even though this
	// controller still had quorum and needed to dispatch synthesis. Every
	// reviewer thread is terminal by this point, so normalize either poisoned
	// state back to idle. Cancelled/completed parents remain terminal and are
	// handled before this phase.
	if codeReviewSessionNeedsOrchestratorNormalization(session) {
		previousStatus := session.Status
		if resetErr := stores.Sessions.UpdateStatus(ctx, job.OrgID, job.SessionID, models.SessionStatusIdle); resetErr != nil {
			logger.Warn().Err(resetErr).
				Str("session_id", job.SessionID.String()).
				Str("previous_status", string(previousStatus)).
				Msg("failed to normalize code review session before orchestrator dispatch")
		} else {
			session.Status = models.SessionStatusIdle
			logger.Warn().
				Str("session_id", job.SessionID.String()).
				Str("previous_status", string(previousStatus)).
				Msg("normalized code review session to idle before orchestrator dispatch")
		}
	}

	var threadID uuid.UUID
	dispatch := true
	if attempt > 0 {
		primaryThreadID, err := primaryThreadIDForSession(ctx, stores, session)
		if err != nil {
			return fmt.Errorf("resolve code review primary thread before fallback dispatch: %w", err)
		}
		thread, err := ensureCodeReviewFallbackOrchestratorThread(ctx, threads, job, selection, attempt, codeReviewChangedPaths(changedFiles), primaryThreadID, agentResults)
		if err != nil {
			if errors.Is(err, errCodeReviewFallbackCapacityExhausted) {
				raw := codeReviewOrchestratorFallbackCapacityUnavailableMessage
				result := &models.CodeReviewAgentResult{
					OrgID:         job.OrgID,
					SessionID:     job.SessionID,
					AgentProvider: string(agentType),
					AgentModel:    agentModel,
					Role:          models.CodeReviewAgentRoleOrchestrator,
					Status:        models.CodeReviewAgentResultStatusFailed,
					RawOutput:     &raw,
					StructuredResult: marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{
						Error:       raw,
						CompletedAt: time.Now().UTC().Format(time.RFC3339),
					}),
				}
				if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
					return fmt.Errorf("create exhausted code review orchestrator fallback result: %w", err)
				}
				logger.Warn().Str("session_id", job.SessionID.String()).Int("fallback", attempt).
					Str("orchestrator", string(agentType)).Str("model", stringPtrValue(agentModel)).
					Msg("skipped code review fallback orchestrator because no thread slot was safely available")
				return nil
			}
			return err
		}
		threadID = thread.ID
		// A poll may recover an already dispatched fallback whose result write
		// failed. Harvest that turn instead of sending the synthesis twice.
		dispatch = thread.Status == models.ThreadStatusIdle && thread.CurrentTurn == 0
		logger.Warn().Str("session_id", job.SessionID.String()).Str("thread_id", threadID.String()).
			Str("orchestrator", string(agentType)).Str("model", stringPtrValue(agentModel)).Int("fallback", attempt).
			Msg("using fallback code review orchestrator after model availability failure")
	} else {
		threadID, err = primaryThreadIDForSession(ctx, stores, session)
		if err != nil {
			return fmt.Errorf("resolve code review primary thread for orchestrator: %w", err)
		}
		if services.CodeReviewAssessmentsEnabled && stores.CodeReviewAssessments != nil {
			// A new reusable full baseline needs a verifiably read-only
			// orchestrator thread. Existing sessions may still have a writable
			// primary thread, so use an explicit synthesis thread consistently.
			label := fmt.Sprintf("Code review synthesis: %s", agentType)
			thread, createErr := ensureCodeReviewFallbackThread(ctx, threads, threadsvc.CreateThreadInput{
				SessionID: job.SessionID, OrgID: job.OrgID, AgentType: string(agentType),
				Model: stringPtrValue(agentModel), ReasoningEffort: reasoningEffort,
				Label: label, FileScope: codeReviewChangedPaths(changedFiles),
				ExecutionMode: models.ThreadExecutionModeReview, FilesystemMode: models.ThreadFilesystemModeReadOnly,
				CreatedBySource: models.ThreadCreatedBySourceSystem,
			}, threadID, agentResults)
			if createErr != nil {
				return fmt.Errorf("create read-only code review orchestrator thread: %w", createErr)
			}
			threadID = thread.ID
			dispatch = thread.Status == models.ThreadStatusIdle && thread.CurrentTurn == 0
		} else {
			primaryThread, err := stores.SessionThreads.GetByID(ctx, job.OrgID, threadID)
			if err != nil {
				return fmt.Errorf("load code review primary thread for orchestrator: %w", err)
			}
			if primaryThread.AgentType != agentType ||
				!codeReviewAgentModelsEqual(primaryThread.ModelOverride, agentModel) ||
				!codeReviewReasoningEffortsEqual(primaryThread.ReasoningEffort, reasoningEffort) {
				model := ""
				if agentModel != nil {
					model = *agentModel
				}
				_, updateErr := threads.UpdateThread(ctx, threadsvc.UpdateThreadInput{
					SessionID:       job.SessionID,
					OrgID:           job.OrgID,
					ThreadID:        threadID,
					AgentType:       string(agentType),
					Model:           &model,
					ReasoningEffort: reasoningEffort,
					Label:           primaryThread.Label,
				})
				if updateErr != nil {
					return fmt.Errorf("retarget code review primary thread to available orchestrator %s: %w", agentType, updateErr)
				}
				logger.Info().
					Str("session_id", job.SessionID.String()).
					Str("thread_id", threadID.String()).
					Str("orchestrator", string(agentType)).
					Msg("retargeted code review primary thread to available orchestrator")
			}
		}
	}
	if useHistory {
		promptText, err = prepareCodeReviewHistoryPrompt(ctx, stores.CodeReviews, job, threadID, promptRecord, func(history *prompts.CodeReviewHistoryPromptData) string {
			return codeReviewOrchestratorPrompt(job, pr, health, cfg, policy.Version, metadata.BaseSHA, changedFiles, agentResults, findings, visualEvidence, history)
		})
		if err != nil {
			var changed *codeReviewHistoryPromptChangedError
			if errors.As(err, &changed) {
				return failCodeReviewHistoryDispatch(ctx, stores, job, changed.Record, changed)
			}
			return err
		}
	}
	structured := marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{
		ThreadID:             threadID.String(),
		PromptRecordKey:      recordKey,
		DescriptionInputHash: descriptionInputHash,
		ReadOnly:             attempt > 0 || services.CodeReviewAssessmentsEnabled && stores.CodeReviewAssessments != nil,
	})
	// The orchestrator agent result is created only once the thread is actually
	// dispatched. A transient claim race leaves no result behind, so the next
	// run_code_review poll re-enters this function cleanly and retries.
	if dispatch {
		if _, err := threads.SendMessage(ctx, codeReviewAgentMessageInput(job, threadID, promptText, nil, visualEvidence)); err != nil {
			// Transient: the session was momentarily non-resumable despite the reset
			// above (e.g. re-parked by a sibling's sandbox-node retry between the
			// reset and the claim). Don't record a permanent orchestrator failure —
			// let run_code_review re-poll so synthesis dispatches once the session
			// settles. No result exists yet; the next pass reuses Main or the
			// deterministically named fallback thread.
			if errors.Is(err, threadsvc.ErrSessionNotResumable) {
				logger.Warn().Err(err).Str("thread_id", threadID.String()).Msg("code review session was not resumable for orchestrator dispatch; retrying")
				return codeReviewWaitingForOrchestrator(cfg)
			}
			// Permanent failure: record a terminal orchestrator result so the review
			// can finish in a degraded state instead of looping forever.
			raw := err.Error()
			failed := &models.CodeReviewAgentResult{
				OrgID:         job.OrgID,
				SessionID:     job.SessionID,
				AgentProvider: string(agentType),
				AgentModel:    agentModel,
				Role:          models.CodeReviewAgentRoleOrchestrator,
				Status:        models.CodeReviewAgentResultStatusFailed,
				RawOutput:     &raw,
				StructuredResult: marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{
					ThreadID:             threadID.String(),
					PromptRecordKey:      recordKey,
					DescriptionInputHash: descriptionInputHash,
					Error:                raw,
					CompletedAt:          time.Now().UTC().Format(time.RFC3339),
				}),
			}
			if createErr := stores.CodeReviews.CreateAgentResult(ctx, failed); createErr != nil {
				return fmt.Errorf("create failed code review orchestrator result: %w", createErr)
			}
			logger.Warn().Err(err).Str("thread_id", threadID.String()).Msg("failed to start code review orchestrator thread")
			return nil
		}
	}
	result := &models.CodeReviewAgentResult{
		OrgID:            job.OrgID,
		SessionID:        job.SessionID,
		AgentProvider:    string(agentType),
		AgentModel:       agentModel,
		Role:             models.CodeReviewAgentRoleOrchestrator,
		Status:           models.CodeReviewAgentResultStatusRunning,
		StructuredResult: structured,
	}
	if err := stores.CodeReviews.CreateAgentResult(ctx, result); err != nil {
		return fmt.Errorf("create code review orchestrator result: %w", err)
	}
	return nil
}

func codeReviewSessionNeedsOrchestratorNormalization(session models.Session) bool {
	return session.Status == models.SessionStatusPending ||
		(session.Status == models.SessionStatusFailed && session.Origin == models.SessionOriginCodeReview)
}

func codeReviewAgentModelsEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return strings.TrimSpace(*left) == strings.TrimSpace(*right)
}

func codeReviewReasoningEffortsEqual(left, right *models.ReasoningEffort) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func harvestCodeReviewOrchestratorResult(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, policy models.CodeReviewPolicyRecord, changedFiles []codereviewsvc.PullRequestFile, visualEvidence models.CodeReviewVisualEvidenceSnapshot) (returnErr error) {
	stage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "synthesis_harvest_check")
	defer func() { stage.End(codeReviewStageOutcome(ctx, returnErr)) }()
	results, err := stores.CodeReviews.ListAgentResults(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return fmt.Errorf("list code review orchestrator results for harvest: %w", err)
	}
	changedPaths := codeReviewChangedPaths(changedFiles)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleOrchestrator || codeReviewReviewerResultTerminal(result.Status) {
			continue
		}
		state, ok := parseCodeReviewOrchestratorStructuredResult(result.StructuredResult)
		if !ok {
			raw := "orchestrator result has a malformed structured result"
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, result.StructuredResult); err != nil {
				return fmt.Errorf("mark malformed orchestrator result failed: %w", err)
			}
			continue
		}
		if strings.TrimSpace(state.ThreadID) == "" {
			raw := "orchestrator result is missing its thread id"
			state.Error = raw
			state.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
				return fmt.Errorf("mark malformed orchestrator result failed: %w", err)
			}
			continue
		}
		threadID, err := uuid.Parse(state.ThreadID)
		if err != nil {
			raw := "orchestrator result has an invalid thread id: " + err.Error()
			state.Error = raw
			state.CompletedAt = time.Now().UTC().Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, &raw, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
				return fmt.Errorf("mark invalid orchestrator result failed: %w", err)
			}
			continue
		}
		thread, err := stores.SessionThreads.GetByID(ctx, job.OrgID, threadID)
		if err != nil {
			return fmt.Errorf("load code review orchestrator thread: %w", err)
		}
		state.ReadOnly = thread.ExecutionMode == models.ThreadExecutionModeReview && thread.FilesystemMode == models.ThreadFilesystemModeReadOnly
		deadline := codeReviewOrchestratorResultDeadline(policy.Config(), result)
		timedOut := time.Now().After(deadline)
		state.CostCents = thread.CostCents
		state = codeReviewOrchestratorObserveRepairCompletion(state, thread.CurrentTurn)
		// A terminal synthesis is useful evidence even when a delayed job resume
		// observes it after the deadline, but only if it completed in time.
		if timedOut && !codeReviewThreadCompletedByDeadline(thread, deadline) {
			raw := "orchestrator did not produce a completed turn before the review deadline"
			state.Error = raw
			completedAt := codeReviewThreadCompletionTime(thread)
			if codeReviewThreadStillRunning(thread.Status) {
				if cancelledThread, cancelErr := cancelCodeReviewThread(ctx, stores, logger, job, threadID); cancelErr == nil {
					state.CostCents = cancelledThread.CostCents
					completedAt = codeReviewThreadCompletionTime(cancelledThread)
				} else {
					logger.Warn().Err(cancelErr).Str("thread_id", threadID.String()).Msg("failed to cancel timed-out code review orchestrator thread")
				}
			}
			state.CompletedAt = completedAt.Format(time.RFC3339)
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusTimedOut, &raw, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
				return fmt.Errorf("mark orchestrator timed out: %w", err)
			}
			continue
		}
		if codeReviewThreadStillRunning(thread.Status) {
			continue
		}
		if codeReviewThreadReadOnlyViolation(thread) {
			state.ReadOnly = true
			state.ReadOnlyViolation = true
			if reverted := revertCodeReviewReadOnlyThread(ctx, stores, services, logger, job, thread); reverted {
				state.Reverted = true
			}
			logger.Warn().
				Str("session_id", job.SessionID.String()).
				Str("thread_id", thread.ID.String()).
				Str("orchestrator", result.AgentProvider).
				Bool("reverted", state.Reverted).
				Msg("code review orchestrator thread produced workspace changes; ignoring for review validity")
		}
		raw, ok, err := latestAssistantMessageForThread(ctx, stores, job.OrgID, threadID)
		if err != nil {
			return err
		}
		if thread.Status == models.ThreadStatusFailed &&
			(codeReviewModelUnavailable(stringPtrValue(thread.FailureExplanation)) || codeReviewModelUnavailable(raw)) {
			// Capacity/rate-limit output is a runtime failure, not malformed
			// synthesis. Preserve it and let another model run rather than asking
			// the same unavailable model to repair its JSON.
			failure := strings.TrimSpace(stringPtrValue(thread.FailureExplanation))
			if !codeReviewModelUnavailable(failure) {
				failure = raw
			}
			if !ok {
				raw = failure
			}
			state.Error = failure
			state.Synthesis = codeReviewOrchestratorSynthesis{}
			state.SynthesisValidated = false
			state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
			rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleOrchestrator, result.AgentProvider, raw)
			if err != nil {
				return err
			}
			state.RawRecordKey = rawRecordKey
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, rawOutput, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
				return fmt.Errorf("record unavailable code review orchestrator model: %w", err)
			}
			continue
		}
		if !ok {
			if thread.Status == models.ThreadStatusFailed || thread.Status == models.ThreadStatusCancelled {
				raw = strings.TrimSpace(stringPtrValue(thread.FailureExplanation))
				if raw == "" {
					raw = "orchestrator thread did not complete successfully"
				}
				state.Error = raw
				state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
				rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleOrchestrator, result.AgentProvider, raw)
				if err != nil {
					return err
				}
				state.RawRecordKey = rawRecordKey
				if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, rawOutput, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
					return fmt.Errorf("mark orchestrator failed: %w", err)
				}
			}
			continue
		}
		combinedRaw, err := codeReviewOrchestratorCombinedOutputFromRecord(ctx, stores.CodeReviews, job.OrgID, result.RawOutput, state, raw)
		if err != nil {
			return err
		}
		synthesis, synthesisErr := parseCodeReviewOrchestratorSynthesis(raw)
		if synthesisErr == nil {
			_, synthesisErr = codeReviewDescriptionEvaluationFromSynthesis(policy.Config(), changedFiles, synthesis, visualEvidence)
		}
		if synthesisErr == nil && job.RequestContext != nil && job.RequestContext.UseReviewHistory {
			records, historyErr := stores.CodeReviews.ListPromptRecords(ctx, job.OrgID, job.SessionID)
			if historyErr != nil {
				return fmt.Errorf("load review history receipts: %w", historyErr)
			}
			if historyErr := validateCodeReviewHistoryReads(records, job, state.PromptRecordKey, threadID); historyErr != nil {
				synthesisErr = fmt.Errorf("%w: %v", errCodeReviewHistoryNotRead, historyErr)
			}
		}
		if synthesisErr != nil {
			// Schema-only repair cannot supply missing history: it explicitly forbids
			// new inspection and preserves old conclusions. Keep this operational
			// failure visible rather than silently accepting an unenrolled review.
			if !errors.Is(synthesisErr, errCodeReviewHistoryNotRead) {
				threads := newWorkerThreadService(stores, logger)
				repairHandled, repairStarted, repairErr := requestCodeReviewOrchestratorSynthesisRepair(
					ctx,
					stores,
					threads,
					logger,
					job,
					policy.Config(),
					changedFiles,
					result,
					state,
					thread.CurrentTurn,
					combinedRaw,
					synthesisErr,
					visualEvidence,
				)
				if repairErr != nil {
					return repairErr
				}
				if repairStarted {
					return codeReviewWaitingForOrchestrator(policy.Config())
				}
				if repairHandled {
					continue
				}
			}

			state.Synthesis = codeReviewOrchestratorSynthesis{}
			state.SynthesisValidated = false
			state.Error = "invalid orchestrator synthesis: " + synthesisErr.Error()
			state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
			rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleOrchestrator, result.AgentProvider, combinedRaw)
			if err != nil {
				return err
			}
			if rawRecordKey != "" {
				state.RawRecordKey = rawRecordKey
			}
			if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusFailed, rawOutput, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
				return fmt.Errorf("mark malformed orchestrator synthesis failed: %w", err)
			}
			continue
		}
		findingCount, err := persistCodeReviewOrchestratorFindings(ctx, stores, job, result.ID, &synthesis, combinedRaw, changedPaths)
		if err != nil {
			return err
		}
		state.Synthesis = synthesis
		state.SynthesisValidated = true
		if findingCount > state.FindingCount {
			state.FindingCount = findingCount
		}
		state.CompletedAt = codeReviewThreadCompletionTime(thread).Format(time.RFC3339)
		state.Error = ""
		rawOutput, rawRecordKey, err := codeReviewRawOutputForStorage(ctx, stores, job, result.ID, models.CodeReviewAgentRoleOrchestrator, result.AgentProvider, combinedRaw)
		if err != nil {
			return err
		}
		if rawRecordKey != "" {
			state.RawRecordKey = rawRecordKey
		}
		if _, err := stores.CodeReviews.UpdateAgentResultOutcome(ctx, job.OrgID, result.ID, models.CodeReviewAgentResultStatusCompleted, rawOutput, marshalCodeReviewOrchestratorStructuredResult(state)); err != nil {
			return fmt.Errorf("mark orchestrator completed: %w", err)
		}
		resultLog := codeReviewTimingLogger(ctx, logger, job)
		resultLog.Info().
			Str("result_id", result.ID.String()).
			Str("thread_id", threadID.String()).
			Str("role", string(result.Role)).
			Str("agent_provider", result.AgentProvider).
			Str("model", stringPtrValue(result.AgentModel)).
			Bool("synthesis_validated", state.SynthesisValidated).
			Str("status", string(models.CodeReviewAgentResultStatusCompleted)).
			Msg("code review result durable")
		for _, satisfaction := range codeReviewVisualEvidenceSatisfactions(synthesis, visualEvidence) {
			metrics.RecordCodeReviewVisualEvidenceSatisfaction(ctx, string(satisfaction.Basis), satisfaction.Surface)
		}
	}
	return nil
}

type codeReviewVisualEvidenceSatisfaction struct {
	Basis   models.CodeReviewDescriptionEvidenceBasis
	Surface string
}

func codeReviewVisualEvidenceSatisfactions(synthesis codeReviewOrchestratorSynthesis, visualEvidence models.CodeReviewVisualEvidenceSnapshot) []codeReviewVisualEvidenceSatisfaction {
	byID := make(map[string]models.CodeReviewVisualEvidence, len(visualEvidence.Evidence))
	for _, evidence := range visualEvidence.Evidence {
		byID[evidence.EvidenceID] = evidence
	}
	satisfactions := make([]codeReviewVisualEvidenceSatisfaction, 0)
	for _, assessment := range synthesis.DescriptionAssessments {
		if assessment.Status != codeReviewDescriptionAssessmentSatisfied {
			continue
		}
		switch assessment.EvidenceBasis {
		case models.CodeReviewDescriptionEvidenceBasisImage:
			for _, evidenceID := range assessment.EvidenceIDs {
				if evidence, exists := byID[strings.TrimSpace(evidenceID)]; exists {
					satisfactions = append(satisfactions, codeReviewVisualEvidenceSatisfaction{Basis: assessment.EvidenceBasis, Surface: string(evidence.Source.Surface)})
				}
			}
		case models.CodeReviewDescriptionEvidenceBasisPreviewLink,
			models.CodeReviewDescriptionEvidenceBasisRepository:
			satisfactions = append(satisfactions, codeReviewVisualEvidenceSatisfaction{Basis: assessment.EvidenceBasis, Surface: "none"})
		}
	}
	return satisfactions
}

func codeReviewOrchestratorTerminal(results []models.CodeReviewAgentResult) bool {
	found := false
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleOrchestrator {
			continue
		}
		found = true
		if !codeReviewReviewerResultTerminal(result.Status) {
			return false
		}
	}
	return found
}

func codeReviewWaitingForOrchestrator(policy models.CodeReviewPolicyConfig) error {
	delay := 10 * time.Second
	if policy.AgentRoster.TimeoutSeconds <= 120 {
		delay = 5 * time.Second
	}
	return &RetryableError{
		Err:                    errors.New("waiting for code review orchestrator agent"),
		RetryAfter:             &delay,
		BypassMaxRetryDuration: true,
		ResetRetryWindow:       true,
	}
}

type codeReviewSubmission struct {
	GitHubReviewID    *int64
	GitHubReviewURL   *string
	FormalApprovalID  *int64
	FormalApprovalURL *string
	FinalReviewBody   string
}

type codeReviewRequestedReviewerRemover interface {
	RemoveRequestedReviewers(ctx context.Context, req codereviewsvc.RequestedReviewersRequest) error
}

type codeReviewAuthorTeamMembershipChecker interface {
	IsActiveTeamMember(ctx context.Context, installationID int64, orgLogin, teamSlug, username string) (bool, error)
}

type liveCodeReviewOutcomeInput struct {
	Policy                models.CodeReviewPolicyConfig
	Job                   runCodeReviewPayload
	SessionURL            string
	PolicySettingsURL     string
	EvidenceRecheckURL    string
	ReviewNowURL          string
	ReviewProvenance      string
	PullRequest           models.PullRequest
	Health                *models.PullRequestHealthResponse
	AgentResults          []models.CodeReviewAgentResult
	Findings              []models.CodeReviewFinding
	ChangedFiles          []codereviewsvc.PullRequestFile
	ChangedFilesAvailable bool
	OrchestratorSynthesis codeReviewOrchestratorSynthesis
	VisualEvidence        models.CodeReviewVisualEvidenceSnapshot
	AssessedAt            time.Time
}

func codeReviewStableDeterministicRisk(policy models.CodeReviewPolicyConfig, job runCodeReviewPayload, pr models.PullRequest, health *models.PullRequestHealthResponse, changedFiles []codereviewsvc.PullRequestFile, changedFilesAvailable bool) models.CodeReviewRiskEvaluation {
	if !changedFilesAvailable {
		return models.CodeReviewRiskEvaluation{Acceptable: true}
	}
	requiredChecksPassing := make(map[string]bool, len(policy.RiskPolicy.RequiredChecks))
	for _, check := range policy.RiskPolicy.RequiredChecks {
		requiredChecksPassing[check] = true
	}
	additions, deletions := codeReviewLineChanges(changedFiles)
	evaluated := models.EvaluateCodeReviewRisk(policy, models.CodeReviewRiskInput{
		FilesChanged:          len(changedFiles),
		Additions:             additions,
		Deletions:             deletions,
		ChangedPaths:          codeReviewChangedPaths(changedFiles),
		ChecksPassing:         true,
		RequiredChecksPassing: requiredChecksPassing,
		DescriptionPassed:     true,
		UpToDate:              true,
		Author:                codeReviewAuthor(job, pr),
		AuthorClass:           codeReviewAuthorClass(pr),
		AuthorTeams:           job.PullRequestAuthorTeams,
		OverrideSizeLimits:    codeReviewOverrideSizeLimits(job, pr, health),
		FromFork:              job.FromFork,
	})
	stable := models.CodeReviewRiskEvaluation{Acceptable: true, OverriddenSizeLimits: evaluated.OverriddenSizeLimits}
	for _, reason := range evaluated.ReasonDetails {
		// Explicit usernames are stable for the captured policy, but GitHub team
		// membership is live provider state and is rechecked before approval.
		if reason.Code == models.CodeReviewRiskReasonAuthorIneligible && len(policy.RiskPolicy.EligibleAuthorTeams) > 0 {
			continue
		}
		if models.IsCodeReviewStableDeterministicRiskReason(reason.Code) {
			stable.AddReason(reason)
		}
	}
	return stable
}

func codeReviewCanStopBeforeAgentFanout(agentResults []models.CodeReviewAgentResult) bool {
	// Durable results are created before a reviewer message is dispatched. Their
	// presence therefore means a retry must preserve that work, including when a
	// rolling deployment resumes a session started by an older worker.
	return len(agentResults) == 0
}

func codeReviewStableFailureReviewBody(services *Services, job runCodeReviewPayload, policy models.CodeReviewPolicyConfig, decision models.CodeReviewDecisionEvaluation, changedFiles []codereviewsvc.PullRequestFile) string {
	return models.BuildCodeReviewFinalReviewBody(models.CodeReviewFinalReviewInput{
		Decision:             decision.Decision,
		Acceptable:           decision.Acceptable,
		RiskReasons:          decision.RiskReasonDetails,
		SessionURL:           codeReviewSessionURL(services.FrontendURL, job.SessionID),
		PolicySettingsURL:    codeReviewPolicySettingsURL(services.FrontendURL, job.RepositoryID),
		ReviewNowURL:         codeReviewAvailableReviewNowURL(services, job.SessionID),
		SizeLimitOverrideURL: codeReviewSizeLimitOverrideURL(policy, codeReviewAvailableReviewNowURL(services, job.SessionID)),
		OverriddenSizeLimits: decision.OverriddenSizeLimits,
		ReviewProvenance:     codeReviewHistoryProvenance(liveCodeReviewOutcomeInput{Job: job}),
		ChangeStatsAvailable: true,
		FilesChanged:         len(changedFiles),
		LinesChanged:         codeReviewLinesChanged(changedFiles),
		HeadSHA:              job.HeadSHA,
		AssessedAt:           time.Now().UTC(),
	})
}

func completeCodeReviewAfterStableDeterministicFailure(
	ctx context.Context,
	stores *Stores,
	services *Services,
	logger zerolog.Logger,
	job runCodeReviewPayload,
	metadata models.CodeReviewSessionMetadata,
	policy models.CodeReviewPolicyConfig,
	pr models.PullRequest,
	changedFiles []codereviewsvc.PullRequestFile,
	risk models.CodeReviewRiskEvaluation,
	assessmentOptional ...*models.CodeReviewAssessment,
) error {
	var assessment *models.CodeReviewAssessment
	if len(assessmentOptional) > 0 {
		assessment = assessmentOptional[0]
	}
	if cancelled, err := stopCodeReviewIfParentSessionCancelled(ctx, stores, services, logger, job, pr); cancelled || err != nil {
		return err
	}
	decision := models.EvaluateCodeReviewDecision(policy, risk)
	body := codeReviewStableFailureReviewBody(services, job, policy, decision, changedFiles)
	if _, err := stores.CodeReviews.SetOperationalPhase(ctx, job.OrgID, job.SessionID, models.CodeReviewPhasePublishing); err != nil {
		return fmt.Errorf("set deterministic early-stop publishing phase: %w", err)
	}
	var assessmentOutcome json.RawMessage
	if assessment != nil {
		var outcomeErr error
		assessmentOutcome, outcomeErr = fullAssessmentOutcome(nil, decision, false)
		if outcomeErr != nil {
			return fmt.Errorf("encode early-stop assessment outcome: %w", outcomeErr)
		}
		riskJSON, marshalErr := json.Marshal(decision.RiskReasonDetails)
		if marshalErr != nil {
			return fmt.Errorf("encode assessment risk reasons: %w", marshalErr)
		}
		if err := stores.CodeReviewAssessments.StageOutcome(ctx, assessment.OrgID, assessment.ID, assessment.Generation, assessment.InputDigest, models.CodeReviewAssessmentCompletion{ResultOrigin: models.CodeReviewResultExecuted, CoverageComplete: false, Decision: decision.Decision, Acceptable: decision.Acceptable, RiskReasonDetails: riskJSON, StructuredOutcome: assessmentOutcome, RenderedBody: body}); err != nil {
			return fmt.Errorf("stage early-stop assessment outcome: %w", err)
		}
		if err := verifyFullAssessmentWithoutPublisher(ctx, services, job, *assessment); err != nil {
			if errors.Is(err, errFullAssessmentInputsChanged) || errors.Is(err, codereviewsvc.ErrAssessmentReuseUnavailable) {
				if recoveryErr := supersedeUnsentFullPublication(ctx, stores, services, job, *assessment, err); recoveryErr != nil {
					return recoveryErr
				}
				return nil
			}
			return fmt.Errorf("refresh early-stop assessment before publication: %w", err)
		}
	}
	additions, deletions := codeReviewLineChanges(changedFiles)
	completion := db.CompleteCodeReviewParams{
		SessionID: job.SessionID, Decision: decision.Decision, Acceptable: decision.Acceptable,
		FinalReviewBody: body, Additions: &additions, Deletions: &deletions,
		RiskReasonDetails: decision.RiskReasonDetails, SizeLimitOverrideApplied: len(decision.OverriddenSizeLimits) > 0,
	}
	publicationStage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "github_publication")
	submission, submitted, err := submitFullReviewWithAssessment(ctx, stores, services, job, metadata, assessment, decision.Decision, body, changedFiles, &completion)
	publicationStage.End(codeReviewStageOutcome(ctx, err))
	if err != nil {
		if errors.Is(err, errCodeReviewPublicationSuperseded) {
			return nil
		}
		return err
	}
	if job.LegacyPublication != nil {
		completion = job.LegacyPublication.Completion
	}
	setCodeReviewCompletionReceipt(&completion, submission)
	removeCodeReviewRequestedReviewer(ctx, stores, services, logger, job, pr)
	completionStage := observability.BeginStage(true, codeReviewTimingLogger(ctx, logger, job), "review_completion_persist")
	var completionErr error
	if assessment != nil {
		completionErr = completeFullAssessment(ctx, stores.ThreadSendTx, *assessment, completion, assessmentOutcome, false, body)
	} else {
		_, completionErr = stores.CodeReviews.CompleteReview(ctx, job.OrgID, completion)
	}
	completionStage.End(codeReviewStageOutcome(ctx, completionErr))
	if completionErr != nil {
		return fmt.Errorf("complete deterministic early-stop code review: %w", completionErr)
	}
	logger.Info().
		Str("org_id", job.OrgID.String()).
		Str("session_id", job.SessionID.String()).
		Bool("github_submitted", submitted).
		Int("reviewer_runs_avoided", policy.AgentRoster.EffectiveReviewerCount()+1).
		Msg("completed code review after stable deterministic failure")
	reconcileCodeReviewSessionSuccess(ctx, stores, logger, job)
	enqueueCodeReviewStatusCommentSync(ctx, stores, services, logger, job, "terminal")
	return nil
}

func evaluateLiveCodeReviewOutcome(input liveCodeReviewOutcomeInput) (models.CodeReviewDecisionEvaluation, string) {
	policy := models.ResolveCodeReviewPolicyConfig(&input.Policy)
	reviewerQuorum, _ := codeReviewReviewerEvidence(input.AgentResults)
	requiredReviewerQuorum := codeReviewRequiredReviewerQuorum(policy, input.AgentResults)
	blockingFindings := codeReviewBlockingFindings(input.Findings)
	orchestratorPresent, orchestratorEvidenceUsable := codeReviewOrchestratorEvidence(input.AgentResults)
	orchestratorSynthesisUsable := codeReviewOrchestratorSynthesisUsable(input.OrchestratorSynthesis)
	descriptionEvaluation := codeReviewDescriptionEvaluation{Passed: true}
	descriptionEvaluationValid := false
	if orchestratorSynthesisUsable {
		var descriptionErr error
		descriptionEvaluation, descriptionErr = codeReviewDescriptionEvaluationFromSynthesis(policy, input.ChangedFiles, input.OrchestratorSynthesis, input.VisualEvidence)
		descriptionEvaluationValid = descriptionErr == nil
	}
	additions, deletions := codeReviewLineChanges(input.ChangedFiles)
	risk := models.EvaluateCodeReviewRisk(policy, models.CodeReviewRiskInput{
		FilesChanged:          len(input.ChangedFiles),
		Additions:             additions,
		Deletions:             deletions,
		ChangedPaths:          codeReviewChangedPaths(input.ChangedFiles),
		ChecksPassing:         codeReviewChecksPassing(policy, input.Health),
		RequiredChecksPassing: codeReviewRequiredChecksPassing(policy, input.Health),
		DescriptionPassed:     !orchestratorSynthesisUsable || (descriptionEvaluationValid && descriptionEvaluation.Passed),
		UpToDate:              codeReviewUpToDate(input.Health),
		Author:                codeReviewAuthor(input.Job, input.PullRequest),
		AuthorClass:           codeReviewAuthorClass(input.PullRequest),
		AuthorTeams:           input.Job.PullRequestAuthorTeams,
		OverrideSizeLimits:    codeReviewOverrideSizeLimits(input.Job, input.PullRequest, input.Health),
		FromFork:              input.Job.FromFork,
		ContextFetchFailed:    input.Health == nil || !input.ChangedFilesAvailable,
		HeadSHAChanged:        codeReviewHeadChanged(input.Job.HeadSHA, input.PullRequest, input.Health),
		BlockingFindings:      blockingFindings,
		ReviewerDisagreement:  input.OrchestratorSynthesis.ReviewerDisagreement,
		ScopeMismatch:         input.OrchestratorSynthesis.ScopeMismatch,
		UnresolvedUncertainty: input.OrchestratorSynthesis.UnresolvedUncertainty,
		UncertaintyReasons:    input.OrchestratorSynthesis.UncertaintyReasons,
		PromptInjectionFound:  codeReviewPromptInjectionLikely(stringPtrValue(input.PullRequest.Body), input.Job.RequestContext) || codeReviewVisualEvidencePromptInjectionLikely(input.VisualEvidence) || input.OrchestratorSynthesis.PromptInjectionDetected,
	})
	if reviewerQuorum < requiredReviewerQuorum {
		risk.AddReason(models.CodeReviewRiskReason{Code: models.CodeReviewRiskReasonReviewerQuorum, Actual: reviewerQuorum, Limit: requiredReviewerQuorum})
	}
	if policy.ApprovalMode == models.CodeReviewApprovalModeApproveAcceptable && orchestratorSynthesisUsable {
		for _, reason := range input.OrchestratorSynthesis.HumanReviewReasons {
			risk.AddReason(models.CodeReviewRiskReason{
				Code:    reason.Code.RiskReasonCode(),
				Subject: reason.Summary,
			})
		}
	}
	if policy.ApprovalMode == models.CodeReviewApprovalModeApproveAcceptable && (!orchestratorPresent || !orchestratorEvidenceUsable || !orchestratorSynthesisUsable) {
		risk.AddReason(models.CodeReviewRiskReason{Code: models.CodeReviewRiskReasonOrchestratorSynthesisInvalid})
	} else if orchestratorSynthesisUsable && !descriptionEvaluationValid {
		risk.AddReason(models.CodeReviewRiskReason{Code: models.CodeReviewRiskReasonOrchestratorSynthesisInvalid})
	} else if orchestratorPresent && !orchestratorEvidenceUsable {
		risk.AddReason(models.CodeReviewRiskReason{Code: models.CodeReviewRiskReasonOrchestratorSynthesisInvalid})
	}
	var descriptionPassed *bool
	if descriptionEvaluationValid {
		descriptionPassed = &descriptionEvaluation.Passed
	}
	decision := models.EvaluateCodeReviewDecision(policy, risk)
	generatedSummary := ""
	// Never let generated prose bypass the structured output contract. A model
	// may restate advisory finding details in its summary, so only publish that
	// prose for a clean approval with no findings at all.
	if decision.Decision == models.CodeReviewDecisionApproved &&
		input.OrchestratorSynthesis.ApprovalRecommended &&
		len(input.Findings) == 0 {
		generatedSummary = codeReviewOrchestratorReviewSummary(input.OrchestratorSynthesis)
	}
	body := models.BuildCodeReviewFinalReviewBody(models.CodeReviewFinalReviewInput{
		Decision:                  decision.Decision,
		Acceptable:                decision.Acceptable,
		RiskReasons:               decision.RiskReasonDetails,
		GeneratedSummary:          generatedSummary,
		ChangeSummary:             input.OrchestratorSynthesis.Summary,
		OperationalSummary:        codeReviewOrchestratorOperationalSummary(input.AgentResults, decision.RiskReasonDetails),
		SessionURL:                input.SessionURL,
		PolicySettingsURL:         input.PolicySettingsURL,
		EvidenceRecheckURL:        input.EvidenceRecheckURL,
		ReviewNowURL:              input.ReviewNowURL,
		SizeLimitOverrideURL:      codeReviewSizeLimitOverrideURL(policy, input.ReviewNowURL),
		OverriddenSizeLimits:      decision.OverriddenSizeLimits,
		ReviewProvenance:          codeReviewHistoryProvenance(input),
		DescriptionPassed:         descriptionPassed,
		DescriptionIssues:         codeReviewFailedDescriptionRequirements(descriptionEvaluation.RequirementSummaries),
		AgentSummaries:            codeReviewAgentSummaries(input.AgentResults, input.Findings),
		Findings:                  input.Findings,
		RecommendedHumanReviewers: codeReviewRecommendedHumanReviewers(decision.RiskReasonDetails),
		ChangeStatsAvailable:      input.ChangedFilesAvailable,
		FilesChanged:              len(input.ChangedFiles),
		LinesChanged:              codeReviewLinesChanged(input.ChangedFiles),
		ChecksRequired:            policy.RiskPolicy.RequirePassingChecks || len(policy.RiskPolicy.RequiredChecks) > 0,
		ReviewerQuorum:            reviewerQuorum,
		RequiredReviewerQuorum:    requiredReviewerQuorum,
		HeadSHA:                   input.Job.HeadSHA,
		AssessedAt:                input.AssessedAt,
	})
	return decision, body
}

type codeReviewFileLister interface {
	ListPullRequestFiles(ctx context.Context, req codereviewsvc.PullRequestFilesRequest) ([]codereviewsvc.PullRequestFile, error)
}

func removeCodeReviewRequestedReviewer(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, pr models.PullRequest) {
	reviewer := strings.TrimSpace(job.RequestedReviewerLogin)
	team := strings.TrimSpace(job.RequestedTeamSlug)
	if reviewer == "" && team == "" {
		return
	}
	if services == nil || services.CodeReviews == nil {
		return
	}
	remover, ok := services.CodeReviews.(codeReviewRequestedReviewerRemover)
	if !ok {
		return
	}
	if stores == nil || stores.Repositories == nil {
		logger.Warn().Str("session_id", job.SessionID.String()).Msg("skipping requested reviewer cleanup: repository store unavailable")
		return
	}
	repo, err := stores.Repositories.GetByID(ctx, job.OrgID, job.RepositoryID)
	if err != nil {
		logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to load repository for requested reviewer cleanup")
		return
	}
	if repo.InstallationID == 0 {
		logger.Warn().Str("repository_id", repo.ID.String()).Str("session_id", job.SessionID.String()).Msg("skipping requested reviewer cleanup: repository has no GitHub installation id")
		return
	}
	repository := strings.TrimSpace(pr.GitHubRepo)
	if repository == "" {
		repository = strings.TrimSpace(repo.FullName)
	}
	req := codereviewsvc.RequestedReviewersRequest{
		InstallationID: repo.InstallationID,
		Repository:     repository,
		PullNumber:     pr.GitHubPRNumber,
	}
	if reviewer != "" {
		req.Reviewers = []string{reviewer}
	}
	if team != "" {
		req.TeamReviewers = []string{team}
	}
	if err := remover.RemoveRequestedReviewers(ctx, req); err != nil {
		logger.Warn().Err(err).Str("session_id", job.SessionID.String()).Msg("failed to remove stale code review requested reviewer")
	}
}

func codeReviewSessionURL(frontendURL string, sessionID uuid.UUID) string {
	base := strings.TrimRight(strings.TrimSpace(frontendURL), "/")
	if base == "" || sessionID == uuid.Nil {
		return ""
	}
	return base + "/sessions/" + sessionID.String()
}

func codeReviewPolicySettingsURL(frontendURL string, repositoryID uuid.UUID) string {
	base := strings.TrimRight(strings.TrimSpace(frontendURL), "/")
	if base == "" || repositoryID == uuid.Nil {
		return ""
	}
	return base + "/code-reviews?tab=policy&policy_repository_id=" + repositoryID.String()
}

// A fresh capture already contains the exact reviewed diff. Resumed and legacy
// attempts have no capture in memory and still refresh their changed files.
// Publication freshness checks below fence the captured revision before submit.
func loadCodeReviewAssessmentChangedFiles(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, pr models.PullRequest, captured *codereviewsvc.AssessmentInputCaptureResult) ([]codereviewsvc.PullRequestFile, bool, error) {
	if captured != nil {
		return captured.Files, true, nil
	}
	return loadCodeReviewChangedFiles(ctx, stores, services, job, pr)
}

func loadCodeReviewChangedFiles(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, pr models.PullRequest) ([]codereviewsvc.PullRequestFile, bool, error) {
	if services == nil || services.CodeReviews == nil {
		return nil, false, nil
	}
	lister, ok := services.CodeReviews.(codeReviewFileLister)
	if !ok {
		return nil, false, nil
	}
	if stores == nil || stores.Repositories == nil {
		return nil, false, fmt.Errorf("repository store is required")
	}
	repo, err := stores.Repositories.GetByID(ctx, job.OrgID, job.RepositoryID)
	if err != nil {
		return nil, false, fmt.Errorf("load code review repository: %w", err)
	}
	if repo.InstallationID == 0 {
		return nil, false, fmt.Errorf("repository %s has no GitHub installation id", repo.ID)
	}
	repository := strings.TrimSpace(pr.GitHubRepo)
	if repository == "" {
		repository = strings.TrimSpace(repo.FullName)
	}
	files, err := lister.ListPullRequestFiles(ctx, codereviewsvc.PullRequestFilesRequest{
		InstallationID: repo.InstallationID,
		Repository:     repository,
		PullNumber:     pr.GitHubPRNumber,
	})
	if err != nil {
		return nil, false, classifyGitHubJobError(fmt.Errorf("list GitHub pull request files: %w", err), job.SessionID.String())
	}
	return files, true, nil
}

func captureCodeReviewVisualEvidence(ctx context.Context, services *Services, job runCodeReviewPayload, pr models.PullRequest, assessmentIDs ...uuid.UUID) (models.CodeReviewVisualEvidenceSnapshot, error) {
	if services == nil || services.CodeReviewVisualEvidence == nil {
		return models.CodeReviewVisualEvidenceSnapshot{}, errors.New("code review visual evidence provider is not configured")
	}
	var assessmentID *uuid.UUID
	if len(assessmentIDs) > 0 {
		assessmentID = &assessmentIDs[0]
	}
	snapshot, err := services.CodeReviewVisualEvidence.Capture(ctx, codereviewsvc.CaptureVisualEvidenceInput{
		OrgID:             job.OrgID,
		SessionID:         job.SessionID,
		AssessmentID:      assessmentID,
		RepositoryID:      job.RepositoryID,
		PullRequestNumber: pr.GitHubPRNumber,
		HeadSHA:           job.HeadSHA,
	})
	if err != nil {
		return models.CodeReviewVisualEvidenceSnapshot{}, classifyGitHubJobError(fmt.Errorf("capture code review visual evidence: %w", err), job.SessionID.String())
	}
	if snapshot.Version != 1 || !snapshot.Complete || snapshot.RepositoryID != job.RepositoryID ||
		snapshot.PullRequestNumber != pr.GitHubPRNumber || !strings.EqualFold(strings.TrimSpace(snapshot.HeadSHA), strings.TrimSpace(job.HeadSHA)) {
		return models.CodeReviewVisualEvidenceSnapshot{}, errors.New("captured code review visual evidence is incomplete or does not match the assessment")
	}
	return snapshot, nil
}

func loadStoredCodeReviewHealth(ctx context.Context, stores *Stores, job runCodeReviewPayload, pr models.PullRequest) (*models.PullRequestHealthResponse, error) {
	if stores == nil || stores.PullRequests == nil {
		return nil, nil
	}
	resp := &models.PullRequestHealthResponse{
		PullRequestID:     pr.ID,
		PullRequestNumber: pr.GitHubPRNumber,
		Repository:        pr.GitHubRepo,
		URL:               pr.GitHubPRURL,
		Status:            pr.Status,
		MergeState:        pr.MergeState,
		HasConflicts:      pr.HasConflicts,
		FailingTestCount:  pr.FailingTestCount,
		HealthVersion:     pr.HealthVersion,
		CanMerge:          pr.Status == models.PullRequestStatusOpen && pr.MergeState == models.PullRequestMergeStateClean && !pr.HasConflicts && pr.FailingTestCount == 0,
	}
	if pr.HeadSHA != nil {
		resp.HeadSHA = *pr.HeadSHA
	}
	if pr.BaseSHA != nil {
		resp.BaseSHA = *pr.BaseSHA
	}
	current, err := stores.PullRequests.GetHealthCurrent(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		return resp, nil
	}
	var summary models.PullRequestHealthSummary
	if err := json.Unmarshal(current.SummaryJSON, &summary); err != nil {
		return nil, fmt.Errorf("decode code review health summary: %w", err)
	}
	resp.HeadSHA = current.HeadSHA
	resp.BaseSHA = current.BaseSHA
	resp.MergeState = summary.MergeState
	resp.HasConflicts = summary.HasConflicts
	resp.FailingTestCount = summary.FailingTestCount
	resp.Checks = summary.Checks
	resp.ChecksConfirmed = summary.ChecksConfirmed || len(summary.Checks) > 0
	resp.CanMerge = pr.Status == models.PullRequestStatusOpen &&
		summary.MergeState == models.PullRequestMergeStateClean &&
		!summary.HasConflicts &&
		codeReviewAllChecksPassing(summary.ChecksConfirmed, summary.Checks)
	return resp, nil
}

func codeReviewReviewerEvidence(results []models.CodeReviewAgentResult) (quorum int, failures int) {
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer {
			continue
		}
		switch result.Status {
		case models.CodeReviewAgentResultStatusCompleted:
			if codeReviewReviewerResultHasUsableOutput(result) {
				quorum++
			}
		case models.CodeReviewAgentResultStatusFailed, models.CodeReviewAgentResultStatusTimedOut:
			failures++
		}
	}
	return quorum, failures
}

// codeReviewRequiredReviewerQuorum returns the reviewer quorum this run is
// held to: the configured requirement clamped to the number of roster
// reviewers that could actually run. Reviewers skipped because their
// credential is unavailable can never produce a report, so they shrink the
// requirement instead of making approval impossible; reviewers that ran and
// failed or timed out still count against the configured quorum. The
// requirement never drops below one reviewer.
func codeReviewRequiredReviewerQuorum(cfg models.CodeReviewPolicyConfig, results []models.CodeReviewAgentResult) int {
	required := cfg.AgentRoster.RequireReviewerQuorum
	available := len(cfg.AgentRoster.Reviewers)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer {
			continue
		}
		if state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult); ok && state.Unavailable {
			available--
		}
	}
	if available < 1 {
		available = 1
	}
	if required > available {
		return available
	}
	return required
}

func codeReviewReviewerResultHasUsableOutput(result models.CodeReviewAgentResult) bool {
	if result.Status != models.CodeReviewAgentResultStatusCompleted {
		return false
	}
	state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
	if !ok {
		return true
	}
	return !codeReviewReviewerStateHasNoUsableOutput(state)
}

func codeReviewReviewerStateHasNoUsableOutput(state codeReviewReviewerStructuredResult) bool {
	return state.ReadOnlyViolation && strings.TrimSpace(state.Error) != ""
}

func codeReviewBlockingFindings(findings []models.CodeReviewFinding) int {
	count := 0
	for _, finding := range findings {
		if finding.Severity.IsBlocking() {
			count++
		}
	}
	return count
}

func codeReviewLinesChanged(files []codereviewsvc.PullRequestFile) int {
	additions, deletions := codeReviewLineChanges(files)
	return additions + deletions
}

func codeReviewLineChanges(files []codereviewsvc.PullRequestFile) (int, int) {
	additions := 0
	deletions := 0
	for _, file := range files {
		additions += file.Additions
		deletions += file.Deletions
	}
	return additions, deletions
}

func codeReviewChangedPaths(files []codereviewsvc.PullRequestFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		if strings.TrimSpace(file.Filename) == "" {
			continue
		}
		paths = append(paths, file.Filename)
	}
	return paths
}

func codeReviewDescriptionRequirementApplies(requirement models.CodeReviewDescriptionRequirement, changedFiles []codereviewsvc.PullRequestFile) bool {
	if !requirement.AppliesWhen.Empty() {
		return codeReviewDescriptionApplicabilityApplies(requirement.AppliesWhen, changedFiles)
	}
	switch strings.ToLower(strings.TrimSpace(requirement.Applicability)) {
	case "", "all", "always":
		return true
	case "nontrivial":
		return len(changedFiles) > 1 || codeReviewLinesChanged(changedFiles) > 30
	default:
		return true
	}
}

func codeReviewApplicableDescriptionRequirements(policy models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile) []models.CodeReviewDescriptionRequirement {
	return codereviewsvc.ApplicableDescriptionRequirements(policy, changedFiles)
}

func codeReviewDescriptionRequirementsForPrompt(policy models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile) []prompts.CodeReviewDescriptionRequirementPromptData {
	requirements := codeReviewApplicableDescriptionRequirements(policy, changedFiles)
	rendered := make([]prompts.CodeReviewDescriptionRequirementPromptData, 0, len(requirements))
	for _, requirement := range requirements {
		applicability := strings.TrimSpace(requirement.Applicability)
		if applicability == "" {
			applicability = string(requirement.AppliesWhen.Kind)
		}
		rendered = append(rendered, prompts.CodeReviewDescriptionRequirementPromptData{
			Key:           strings.TrimSpace(requirement.Key),
			Title:         strings.TrimSpace(requirement.Title),
			Prompt:        strings.TrimSpace(requirement.Prompt),
			Applicability: applicability,
			EvidenceKind:  string(requirement.EvidenceKind),
		})
	}
	return rendered
}

func codeReviewDescriptionEvaluationFromSynthesis(policy models.CodeReviewPolicyConfig, changedFiles []codereviewsvc.PullRequestFile, synthesis codeReviewOrchestratorSynthesis, visualEvidence models.CodeReviewVisualEvidenceSnapshot) (codeReviewDescriptionEvaluation, error) {
	requirements := codeReviewApplicableDescriptionRequirements(policy, changedFiles)
	expected := make(map[string]models.CodeReviewDescriptionRequirement, len(requirements))
	for _, requirement := range requirements {
		expected[strings.TrimSpace(requirement.Key)] = requirement
	}

	assessments := make(map[string]codeReviewDescriptionAssessment, len(synthesis.DescriptionAssessments))
	for _, assessment := range synthesis.DescriptionAssessments {
		key := strings.TrimSpace(assessment.Key)
		if _, ok := expected[key]; !ok {
			return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator assessed unknown description requirement %q", key)
		}
		if _, duplicate := assessments[key]; duplicate {
			return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator assessed description requirement %q more than once", key)
		}
		if err := validateCodeReviewDescriptionAssessmentEvidence(assessment, visualEvidence); err != nil {
			return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator description requirement %q: %w", key, err)
		}
		assessments[key] = assessment
	}

	evaluation := codeReviewDescriptionEvaluation{Passed: true}
	for _, requirement := range requirements {
		key := strings.TrimSpace(requirement.Key)
		assessment, ok := assessments[key]
		if !ok {
			return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator did not assess description requirement %q", key)
		}
		title := strings.TrimSpace(requirement.Title)
		if title == "" {
			title = key
		}
		reason := strings.TrimSpace(assessment.Reason)
		switch assessment.Status {
		case codeReviewDescriptionAssessmentSatisfied:
			if codeReviewDescriptionRequirementNeedsVisualBasis(requirement) {
				switch assessment.EvidenceBasis {
				case models.CodeReviewDescriptionEvidenceBasisImage,
					models.CodeReviewDescriptionEvidenceBasisPreviewLink,
					models.CodeReviewDescriptionEvidenceBasisRepository:
				default:
					return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator description requirement %q must use image, preview-link, or repository visual evidence", key)
				}
			}
			evaluation.RequirementSummaries = append(evaluation.RequirementSummaries, title+": passed ("+reason+")")
		case codeReviewDescriptionAssessmentNotApplicable:
			evaluation.RequirementSummaries = append(evaluation.RequirementSummaries, title+": passed (not applicable: "+reason+")")
		case codeReviewDescriptionAssessmentMissing:
			evaluation.Passed = false
			evaluation.RequirementSummaries = append(evaluation.RequirementSummaries, title+": failed ("+reason+")")
		default:
			return codeReviewDescriptionEvaluation{}, fmt.Errorf("orchestrator description requirement %q has invalid status %q", key, assessment.Status)
		}
	}
	return evaluation, nil
}

func codeReviewDescriptionRequirementNeedsVisualBasis(requirement models.CodeReviewDescriptionRequirement) bool {
	return requirement.EvidenceKind == models.CodeReviewDescriptionEvidenceKindVisual
}

func validateCodeReviewDescriptionAssessmentEvidence(assessment codeReviewDescriptionAssessment, visualEvidence models.CodeReviewVisualEvidenceSnapshot) error {
	if err := assessment.EvidenceBasis.Validate(); err != nil {
		return err
	}
	seenIDs := make(map[string]struct{}, len(assessment.EvidenceIDs))
	for _, rawID := range assessment.EvidenceIDs {
		evidenceID := strings.TrimSpace(rawID)
		if evidenceID == "" {
			return errors.New("evidence IDs must not be empty")
		}
		if _, duplicate := seenIDs[evidenceID]; duplicate {
			return fmt.Errorf("evidence ID %q is cited more than once", evidenceID)
		}
		seenIDs[evidenceID] = struct{}{}
	}
	switch assessment.Status {
	case codeReviewDescriptionAssessmentSatisfied:
		if assessment.EvidenceBasis == models.CodeReviewDescriptionEvidenceBasisImage {
			if len(seenIDs) == 0 {
				return errors.New("image-backed satisfaction must cite at least one evidence ID")
			}
			if !visualEvidence.Complete {
				return errors.New("image-backed satisfaction requires a complete visual evidence snapshot")
			}
			available := make(map[string]models.CodeReviewVisualEvidence, len(visualEvidence.Evidence))
			for _, evidence := range visualEvidence.Evidence {
				available[evidence.EvidenceID] = evidence
			}
			for evidenceID := range seenIDs {
				evidence, exists := available[evidenceID]
				if !exists {
					return fmt.Errorf("unknown visual evidence ID %q", evidenceID)
				}
				if evidence.Status != models.CodeReviewVisualEvidenceFetchStatusAvailable || strings.TrimSpace(evidence.StoredURL) == "" {
					return fmt.Errorf("visual evidence ID %q is not available", evidenceID)
				}
			}
			return nil
		}
		if len(seenIDs) != 0 {
			return errors.New("non-image satisfaction must not cite visual evidence IDs")
		}
		if assessment.EvidenceBasis == models.CodeReviewDescriptionEvidenceBasisCapturedText {
			if !assessment.currentTextCitationValidated {
				return errors.New("captured text basis requires validated current citations")
			}
			return nil
		}
		switch assessment.EvidenceBasis {
		case models.CodeReviewDescriptionEvidenceBasisPreviewLink,
			models.CodeReviewDescriptionEvidenceBasisRepository,
			models.CodeReviewDescriptionEvidenceBasisPullRequestDescription,
			models.CodeReviewDescriptionEvidenceBasisDiff:
			return nil
		default:
			return errors.New("satisfied status has an incompatible evidence basis")
		}
	case codeReviewDescriptionAssessmentNotApplicable:
		if assessment.EvidenceBasis != models.CodeReviewDescriptionEvidenceBasisNotApplicable || len(seenIDs) != 0 {
			return errors.New("not-applicable status requires the not_applicable basis and no evidence IDs")
		}
		return nil
	case codeReviewDescriptionAssessmentMissing:
		if assessment.EvidenceBasis != models.CodeReviewDescriptionEvidenceBasisMissing || len(seenIDs) != 0 {
			return errors.New("missing status requires the missing basis and no evidence IDs")
		}
		return nil
	default:
		return fmt.Errorf("invalid status %q", assessment.Status)
	}
}

func codeReviewDescriptionApplicabilityApplies(applicability models.CodeReviewDescriptionApplicability, changedFiles []codereviewsvc.PullRequestFile) bool {
	linesChanged := codeReviewLinesChanged(changedFiles)
	changedPaths := codeReviewChangedPaths(changedFiles)
	if applicability.MinFilesChanged > 0 && len(changedFiles) >= applicability.MinFilesChanged {
		return true
	}
	if applicability.MinLinesChanged > 0 && linesChanged >= applicability.MinLinesChanged {
		return true
	}
	if len(applicability.PathPatterns) > 0 {
		for _, path := range changedPaths {
			if codeReviewPathMatchesAny(path, applicability.PathPatterns) {
				return true
			}
		}
	}
	switch applicability.Kind {
	case "", models.CodeReviewDescriptionApplicabilityAll:
		return true
	case models.CodeReviewDescriptionApplicabilityNontrivial:
		return len(changedFiles) > 1 || linesChanged > 30
	case models.CodeReviewDescriptionApplicabilityPaths:
		return len(applicability.PathPatterns) == 0
	default:
		return true
	}
}

func codeReviewPathMatchesAny(path string, patterns []string) bool {
	path = filepath.ToSlash(strings.ToLower(strings.TrimSpace(path)))
	for _, pattern := range patterns {
		pattern = filepath.ToSlash(strings.ToLower(strings.TrimSpace(pattern)))
		if pattern == "" {
			continue
		}
		if ok, err := filepath.Match(pattern, path); err == nil && ok {
			return true
		}
		if strings.Contains(pattern, "**") {
			regexPattern := regexp.QuoteMeta(pattern)
			regexPattern = strings.ReplaceAll(regexPattern, `\*\*`, `.*`)
			regexPattern = strings.ReplaceAll(regexPattern, `\*`, `[^/]*`)
			if ok, err := regexp.MatchString("^"+regexPattern+"$", path); err == nil && ok {
				return true
			}
		}
		trimmedTree := strings.TrimSuffix(pattern, "/**")
		if trimmedTree != pattern && (path == trimmedTree || strings.HasPrefix(path, trimmedTree+"/")) {
			return true
		}
		if path == pattern || strings.HasPrefix(path, pattern+"/") || strings.HasPrefix(path, pattern) {
			return true
		}
	}
	return false
}

func containsAnyFold(haystack string, needles []string) bool {
	haystack = strings.ToLower(haystack)
	for _, needle := range needles {
		if strings.Contains(haystack, strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

func codeReviewChecksPassing(policy models.CodeReviewPolicyConfig, health *models.PullRequestHealthResponse) bool {
	if !policy.RiskPolicy.RequirePassingChecks {
		return true
	}
	if health == nil {
		return false
	}
	return codeReviewAllChecksPassing(health.ChecksConfirmed, codeReviewExternalChecks(health.Checks))
}

// codeReviewExternalChecks drops 143's own non-CI status contexts before the
// checks-passing gate is evaluated. Historical "143 Code Reviewer" statuses
// and current "preview/143" statuses are not CI signals and must not affect
// the reviewer's approval decision.
func codeReviewExternalChecks(checks []models.PullRequestCheckSummary) []models.PullRequestCheckSummary {
	filtered := make([]models.PullRequestCheckSummary, 0, len(checks))
	for _, check := range checks {
		if codeReviewSelfReportedCheck(check.Name) {
			continue
		}
		filtered = append(filtered, check)
	}
	return filtered
}

func codeReviewSelfReportedCheck(name string) bool {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if normalized == "" {
		return false
	}
	return strings.Contains(normalized, "143 code reviewer") || strings.HasPrefix(normalized, "preview/143")
}

func codeReviewRequiredChecksPassing(policy models.CodeReviewPolicyConfig, health *models.PullRequestHealthResponse) map[string]bool {
	statuses := make(map[string]bool, len(policy.RiskPolicy.RequiredChecks))
	if health == nil {
		return statuses
	}
	for _, required := range policy.RiskPolicy.RequiredChecks {
		required = strings.TrimSpace(required)
		if required == "" {
			continue
		}
		for _, check := range health.Checks {
			if strings.EqualFold(strings.TrimSpace(check.Name), required) && check.Status == models.PullRequestCheckStatusPassed {
				statuses[required] = true
				break
			}
		}
	}
	return statuses
}

func codeReviewAllChecksPassing(confirmed bool, checks []models.PullRequestCheckSummary) bool {
	if len(checks) == 0 {
		return confirmed
	}
	for _, check := range checks {
		if check.Status != models.PullRequestCheckStatusPassed {
			return false
		}
	}
	return true
}

func codeReviewUpToDate(health *models.PullRequestHealthResponse) bool {
	return health != nil && health.MergeState != models.PullRequestMergeStateBehind
}

func codeReviewHeadChanged(reviewedHead string, pr models.PullRequest, health *models.PullRequestHealthResponse) bool {
	if reviewedHead == "" {
		return true
	}
	if pr.HeadSHA != nil && strings.TrimSpace(*pr.HeadSHA) != "" && *pr.HeadSHA != reviewedHead {
		return true
	}
	if health != nil && strings.TrimSpace(health.HeadSHA) != "" && health.HeadSHA != reviewedHead {
		return true
	}
	return false
}

func codeReviewAuthor(job runCodeReviewPayload, pr models.PullRequest) string {
	if author := strings.TrimSpace(job.PullRequestAuthor); author != "" {
		return author
	}
	return string(pr.AuthoredBy)
}

func codeReviewRequestContextAuthor(request *codereviewsvc.ReviewRequestContext) string {
	if request == nil {
		return ""
	}
	return request.AuthorLogin
}

func codeReviewRequestContextBody(request *codereviewsvc.ReviewRequestContext) string {
	if request == nil {
		return ""
	}
	return request.Body
}

func codeReviewRequestContextURL(request *codereviewsvc.ReviewRequestContext) string {
	if request == nil {
		return ""
	}
	return request.URL
}

func codeReviewAuthorClass(pr models.PullRequest) string {
	switch pr.AuthoredBy {
	case models.GitIdentitySourceApp:
		return "143"
	case models.GitIdentitySourceUser:
		return "human"
	default:
		return ""
	}
}

func loadCodeReviewAuthorTeams(
	ctx context.Context,
	stores *Stores,
	services *Services,
	policy models.CodeReviewPolicyConfig,
	job runCodeReviewPayload,
	pr models.PullRequest,
) ([]string, error) {
	policy = models.ResolveCodeReviewPolicyConfig(&policy)
	if len(policy.RiskPolicy.EligibleAuthorTeams) == 0 {
		return nil, nil
	}
	author := codeReviewAuthor(job, pr)
	if author == "" || models.CodeReviewAuthorAllowed(author, codeReviewAuthorClass(pr), policy.RiskPolicy.EligibleAuthors) {
		return nil, nil
	}
	if stores == nil || stores.Repositories == nil {
		return nil, fmt.Errorf("repository store unavailable")
	}
	repository, err := stores.Repositories.GetByID(ctx, job.OrgID, job.RepositoryID)
	if err != nil {
		return nil, fmt.Errorf("load repository for author team lookup: %w", err)
	}
	owner, _, found := strings.Cut(strings.TrimSpace(repository.FullName), "/")
	if !found || strings.TrimSpace(owner) == "" {
		return nil, fmt.Errorf("repository %q has no GitHub organization owner", repository.FullName)
	}
	if repository.InstallationID <= 0 {
		return nil, fmt.Errorf("repository %q has no GitHub installation", repository.FullName)
	}

	relevantTeams := make([]string, 0, len(policy.RiskPolicy.EligibleAuthorTeams))
	for _, teamRef := range policy.RiskPolicy.EligibleAuthorTeams {
		organization, teamSlug, ok := strings.Cut(strings.TrimSpace(teamRef), "/")
		if !ok || strings.TrimSpace(teamSlug) == "" || !strings.EqualFold(strings.TrimSpace(organization), owner) {
			continue
		}
		relevantTeams = append(relevantTeams, strings.TrimSpace(teamRef))
	}
	if len(relevantTeams) == 0 {
		return nil, nil
	}
	if services == nil || services.GitHub == nil {
		return nil, fmt.Errorf("GitHub service unavailable")
	}
	checker, ok := services.GitHub.(codeReviewAuthorTeamMembershipChecker)
	if !ok {
		return nil, fmt.Errorf("GitHub team membership lookup unavailable")
	}
	for _, teamRef := range relevantTeams {
		organization, teamSlug, _ := strings.Cut(teamRef, "/")
		active, err := checker.IsActiveTeamMember(ctx, repository.InstallationID, organization, teamSlug, author)
		if err != nil {
			return nil, fmt.Errorf("check @%s membership for %s: %w", teamRef, author, err)
		}
		if active {
			return []string{teamRef}, nil
		}
	}
	return nil, nil
}

func resolveCodeReviewAuthorTeams(
	ctx context.Context,
	stores *Stores,
	services *Services,
	policy models.CodeReviewPolicyConfig,
	job runCodeReviewPayload,
	pr models.PullRequest,
) ([]string, error) {
	teams, err := loadCodeReviewAuthorTeams(ctx, stores, services, policy, job, pr)
	if err != nil {
		return nil, classifyGitHubJobError(fmt.Errorf("verify code review author team eligibility: %w", err), job.SessionID.String())
	}
	return teams, nil
}

func ensureCodeReviewInlineSelection(ctx context.Context, store *db.CodeReviewStore, job runCodeReviewPayload, findings []models.CodeReviewFinding, changedFiles []codereviewsvc.PullRequestFile, limit int) error {
	if store == nil || len(findings) == 0 {
		return nil
	}
	for _, finding := range findings {
		if finding.SelectedForInline && finding.Severity.IsBlocking() {
			return nil
		}
	}
	inlineable := codeReviewFindingsOnChangedLines(findings, changedFiles)
	selected := models.SelectCodeReviewInlineFindings(inlineable, limit)
	if len(selected) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(selected))
	for _, finding := range selected {
		if finding.ID == uuid.Nil {
			continue
		}
		ids = append(ids, finding.ID)
	}
	_, err := store.MarkFindingsSelectedForInline(ctx, job.OrgID, job.SessionID, ids)
	return err
}

func codeReviewFindingsOnChangedLines(findings []models.CodeReviewFinding, changedFiles []codereviewsvc.PullRequestFile) []models.CodeReviewFinding {
	changedLines := codeReviewChangedLineSet(changedFiles)
	if len(changedLines) == 0 {
		return nil
	}
	out := make([]models.CodeReviewFinding, 0, len(findings))
	for _, finding := range findings {
		if codeReviewFindingInlineLine(finding, changedLines) > 0 {
			out = append(out, finding)
		}
	}
	return out
}

// Use the same changed-line anchor for selection and publication. A finding's
// range may overlap the diff even when its first line is outside every hunk.
// Keep the original range and dedupe key intact in the stored finding.
func codeReviewFindingInlineLine(finding models.CodeReviewFinding, changedLines map[string]map[int]struct{}) int {
	if finding.Path == nil || finding.StartLine == nil || *finding.StartLine <= 0 {
		return 0
	}
	lines, ok := changedLines[filepath.ToSlash(strings.TrimSpace(*finding.Path))]
	if !ok || len(lines) == 0 {
		return 0
	}
	start := *finding.StartLine
	end := start
	if finding.EndLine != nil && *finding.EndLine >= start {
		end = *finding.EndLine
	}
	anchor := 0
	// Iterate the bounded diff instead of a model-provided line range.
	for line := range lines {
		if line >= start && line <= end && (anchor == 0 || line < anchor) {
			anchor = line
		}
	}
	return anchor
}

func codeReviewChangedLineSet(files []codereviewsvc.PullRequestFile) map[string]map[int]struct{} {
	changed := make(map[string]map[int]struct{})
	for _, file := range files {
		path := filepath.ToSlash(strings.TrimSpace(file.Filename))
		patch := file.Patch
		if path == "" || strings.TrimSpace(patch) == "" {
			continue
		}
		lines := make(map[int]struct{})
		newLine := 0
		remaining := 0
		for _, diffLine := range strings.Split(patch, "\n") {
			if strings.HasPrefix(diffLine, "@@") {
				newLine, remaining = 0, 0
			}
			if match := codeReviewDiffHunkPattern.FindStringSubmatch(diffLine); len(match) == 3 {
				parsed, err := strconv.Atoi(match[1])
				if err != nil {
					continue
				}
				count := 1
				if match[2] != "" {
					count, err = strconv.Atoi(match[2])
					if err != nil {
						continue
					}
				}
				newLine, remaining = parsed, count
				continue
			}
			if newLine <= 0 || remaining <= 0 || strings.HasPrefix(diffLine, `\`) || diffLine == "" {
				continue
			}
			switch diffLine[0] {
			case '+':
				lines[newLine] = struct{}{}
			case ' ':
				// Context consumes a right-side line but is not a changed line.
			case '-':
				continue
			default:
				remaining = 0
				continue
			}
			newLine++
			remaining--
		}
		if len(lines) > 0 {
			changed[path] = lines
		}
	}
	return changed
}

var (
	codeReviewDirectivePattern       = regexp.MustCompile(`::code-comment\{([^}]*)\}`)
	codeReviewAttributePattern       = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)=("(?:\\.|[^"\\])*"|[^\s}]+)`)
	codeReviewPriorityPattern        = regexp.MustCompile(`(?i)\[P([0-3])\]`)
	codeReviewLeadingPriorityPattern = regexp.MustCompile(`(?i)^\[P[0-3]\]\s*`)
	codeReviewDiffHunkPattern        = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)
)

func parseCodeReviewFindings(output string, changedPaths []string) []models.CodeReviewFinding {
	matches := codeReviewDirectivePattern.FindAllStringSubmatch(output, -1)
	findings := make([]models.CodeReviewFinding, 0, len(matches))
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		attrs := parseCodeReviewDirectiveAttributes(match[1])
		title := strings.TrimSpace(attrs["title"])
		body := strings.TrimSpace(attrs["body"])
		file := codeReviewNormalizeFindingPath(attrs["file"], changedPaths)
		if title == "" || body == "" || file == "" {
			continue
		}
		startLine := parsePositiveInt(attrs["start"])
		if startLine == nil {
			startLine = parsePositiveInt(attrs["line"])
		}
		if startLine == nil {
			continue
		}
		endLine := parsePositiveInt(attrs["end"])
		if endLine == nil {
			endLine = startLine
		}
		summary := strings.TrimSpace(codeReviewPriorityPattern.ReplaceAllString(title, ""))
		if summary == "" {
			summary = title
		}
		severity := codeReviewSeverityFromDirective(title, attrs["priority"])
		confidence := models.CodeReviewFindingConfidenceHigh
		if severity == models.CodeReviewFindingSeverityLow || severity == models.CodeReviewFindingSeverityInfo {
			confidence = models.CodeReviewFindingConfidenceMedium
		}
		path := file
		findings = append(findings, models.CodeReviewFinding{
			DedupeKey:  codeReviewFindingDedupeKey(path, *startLine, *endLine, summary),
			Severity:   severity,
			Confidence: confidence,
			Path:       &path,
			StartLine:  startLine,
			EndLine:    endLine,
			Summary:    summary,
			Body:       body,
		})
	}
	return findings
}

func parseCodeReviewDirectiveAttributes(raw string) map[string]string {
	attrs := make(map[string]string)
	for _, match := range codeReviewAttributePattern.FindAllStringSubmatch(raw, -1) {
		if len(match) < 3 {
			continue
		}
		value := strings.TrimSpace(match[2])
		if strings.HasPrefix(value, `"`) {
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
		}
		attrs[strings.ToLower(match[1])] = value
	}
	return attrs
}

func parsePositiveInt(raw string) *int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return nil
	}
	return &value
}

func codeReviewSeverityFromDirective(title, priorityRaw string) models.CodeReviewFindingSeverity {
	priority := strings.TrimSpace(priorityRaw)
	if priority == "" {
		if match := codeReviewPriorityPattern.FindStringSubmatch(title); len(match) == 2 {
			priority = match[1]
		}
	}
	switch priority {
	case "0":
		return models.CodeReviewFindingSeverityCritical
	case "1":
		return models.CodeReviewFindingSeverityHigh
	case "2":
		return models.CodeReviewFindingSeverityMedium
	case "3":
		return models.CodeReviewFindingSeverityLow
	default:
		return models.CodeReviewFindingSeverityMedium
	}
}

func codeReviewNormalizeFindingPath(raw string, changedPaths []string) string {
	path := filepath.ToSlash(strings.TrimSpace(raw))
	path = strings.TrimPrefix(path, "file://")
	if path == "" {
		return ""
	}
	for _, changed := range changedPaths {
		changed = filepath.ToSlash(strings.TrimSpace(changed))
		if changed == "" {
			continue
		}
		if path == changed || strings.HasSuffix(path, "/"+changed) {
			return changed
		}
	}
	if strings.HasPrefix(path, "/") {
		return strings.TrimLeft(path, "/")
	}
	return path
}

func codeReviewFindingDedupeKey(path string, startLine, endLine int, summary string) string {
	return fmt.Sprintf("%s:%d:%d:%s", path, startLine, endLine, strings.ToLower(strings.TrimSpace(summary)))
}

func codeReviewAgentSummaries(results []models.CodeReviewAgentResult, findings []models.CodeReviewFinding) []string {
	findingCounts := make(map[uuid.UUID]int)
	for _, finding := range findings {
		if finding.AgentResultID != nil {
			findingCounts[*finding.AgentResultID]++
		}
	}
	summaries := make([]string, 0)
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleReviewer {
			continue
		}
		name := codeReviewAgentDisplayName(result.AgentProvider)
		switch result.Status {
		case models.CodeReviewAgentResultStatusCompleted:
			if !codeReviewReviewerResultHasUsableOutput(result) {
				summaries = append(summaries, name+" produced no usable review output")
				continue
			}
			count := findingCounts[result.ID]
			if state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult); ok {
				// Synthesis can replace a finding's attribution; the harvested
				// count still records what this reviewer originally reported.
				count = max(count, state.FindingCount)
			}
			if count == 0 {
				// Native reviewer output need not use our directive format. An
				// empty parse establishes completion, never a clean verdict.
				summaries = append(summaries, name+" completed its review")
			} else {
				label := "findings"
				if count == 1 {
					label = "finding"
				}
				summaries = append(summaries, fmt.Sprintf("%s reported %d %s", name, count, label))
			}
		case models.CodeReviewAgentResultStatusFailed:
			state, ok := parseCodeReviewReviewerStructuredResult(result.StructuredResult)
			if ok && state.Unavailable {
				summaries = append(summaries, name+" unavailable")
			} else {
				summaries = append(summaries, name+" failed")
			}
		case models.CodeReviewAgentResultStatusTimedOut:
			summaries = append(summaries, name+" timed out")
		default:
			summaries = append(summaries, name+" pending")
		}
	}
	return summaries
}

func codeReviewFailedDescriptionRequirements(summaries []string) []string {
	issues := make([]string, 0)
	for _, summary := range summaries {
		summary = strings.TrimSpace(summary)
		if !strings.Contains(summary, ": failed") {
			continue
		}
		issues = append(issues, strings.TrimSpace(strings.Replace(summary, ": failed", "", 1)))
	}
	return issues
}

func codeReviewAgentDisplayName(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case "codex":
		return "Codex"
	case "claude", "claude_code":
		return "Claude Code"
	case "opencode", "open_code":
		return "OpenCode"
	case "gemini":
		return "Gemini"
	case "":
		return "Review agent"
	}

	words := strings.FieldsFunc(provider, func(r rune) bool {
		return r == '_' || r == '-' || r == ' '
	})
	for i, word := range words {
		if word == "" {
			continue
		}
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	if len(words) == 0 {
		return "Review agent"
	}
	return strings.Join(words, " ")
}

func codeReviewRecommendedHumanReviewers(reasons []models.CodeReviewRiskReason) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	add := func(value string) {
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	for _, reason := range reasons {
		switch reason.Code {
		case models.CodeReviewRiskReasonPromptInjection:
			add("security/platform")
		}
	}
	return out
}

func submitCodeReviewToGitHubWithOptions(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload, metadata models.CodeReviewSessionMetadata, decision models.CodeReviewDecision, body string, changedFiles []codereviewsvc.PullRequestFile, publish func(context.Context, db.DBTX, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error), requirePublicationReceipt bool) (codeReviewSubmission, bool, error) {
	if services == nil || services.CodeReviews == nil {
		return codeReviewSubmission{}, false, nil
	}
	if stores.Repositories == nil || stores.PullRequests == nil {
		return codeReviewSubmission{}, false, fmt.Errorf("submit code review: repository and pull request stores are required")
	}
	if metadata.GitHubReviewID != nil && !requirePublicationReceipt {
		return codeReviewSubmission{
			GitHubReviewID:  metadata.GitHubReviewID,
			GitHubReviewURL: metadata.GitHubReviewURL,
			FinalReviewBody: stringPtrValue(metadata.FinalReviewBody),
		}, false, nil
	}

	repo, err := stores.Repositories.GetByID(ctx, job.OrgID, job.RepositoryID)
	if err != nil {
		return codeReviewSubmission{}, false, fmt.Errorf("load code review repository: %w", err)
	}
	if repo.InstallationID == 0 {
		return codeReviewSubmission{}, false, fmt.Errorf("submit code review: repository %s has no GitHub installation id", repo.ID)
	}
	pr, err := stores.PullRequests.GetByID(ctx, job.OrgID, job.PullRequestID)
	if err != nil {
		return codeReviewSubmission{}, false, fmt.Errorf("load code review pull request: %w", err)
	}

	repository := strings.TrimSpace(pr.GitHubRepo)
	if repository == "" {
		repository = strings.TrimSpace(repo.FullName)
	}
	findings, err := stores.CodeReviews.ListFindings(ctx, job.OrgID, job.SessionID, true)
	if err != nil {
		return codeReviewSubmission{}, false, fmt.Errorf("list selected code review findings: %w", err)
	}
	// Staged publication recovery runs before the normal diff load. Restore
	// missing files here so retries use the same inline anchors as first attempts.
	if changedFiles == nil && len(findings) > 0 {
		changedFiles, _, err = loadCodeReviewChangedFiles(ctx, stores, services, job, pr)
		if err != nil {
			return codeReviewSubmission{}, false, err
		}
	}
	comments := codeReviewInlineComments(findings, changedFiles)
	submitRequest := codereviewsvc.SubmitReviewRequest{
		InstallationID:            repo.InstallationID,
		Repository:                repository,
		PullNumber:                pr.GitHubPRNumber,
		HeadSHA:                   job.HeadSHA,
		OutputKey:                 job.OutputKey,
		PreviousOutputKey:         job.PreviousOutputKey,
		ExistingReviewID:          int64PtrValue(job.ExistingGitHubReviewID),
		ExistingReviewURL:         stringPtrValue(job.ExistingGitHubReviewURL),
		Decision:                  codeReviewSubmitDecision(decision),
		PreviousDecision:          codeReviewSubmitDecisionPtr(job.PreviousReviewDecision),
		PreviousDecidedAt:         timePtrValue(job.PreviousReviewDecidedAt),
		PreviousBody:              stringPtrValue(job.PreviousReviewBody),
		Body:                      body,
		Comments:                  comments,
		RequirePublicationReceipt: requirePublicationReceipt,
	}
	var result codereviewsvc.SubmitReviewResult
	var reconciled, historical bool
	err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
		if err := checkOtherLegacyRollingApproval(lockCtx, tx, job.OrgID, job.PullRequestID, job.SessionID); err != nil {
			return err
		}
		var submitErr error
		result, reconciled, submitErr = publish(lockCtx, tx, submitRequest)
		if errors.Is(submitErr, errLegacyHistoricalPublicationRecorded) {
			historical = true
			return nil
		}
		return submitErr
	})
	if err != nil {
		return codeReviewSubmission{}, false, classifyGitHubJobError(fmt.Errorf("submit code review to GitHub: %w", err), job.SessionID.String())
	}
	if historical {
		return codeReviewSubmission{}, false, errLegacyHistoricalPublicationRecorded
	}
	finalReviewBody := strings.TrimSpace(result.Body)
	if finalReviewBody == "" {
		finalReviewBody = body
	}
	if _, err := stores.CodeReviews.RecordGitHubReview(ctx, job.OrgID, job.SessionID, result.ID, result.URL, finalReviewBody); err != nil {
		return codeReviewSubmission{}, true, fmt.Errorf("record submitted code review: %w", err)
	}
	if result.InlineCommentsPending {
		inlineRequest := submitRequest
		inlineRequest.RequirePublicationReceipt = true
		// Legacy publication may send an earlier immutable request, or
		// replace a checkpoint with a revalidated non-approval before send.
		if !requirePublicationReceipt && job.LegacyPublication != nil {
			inlineRequest = job.LegacyPublication.Request
		}
		retryCodeReviewInlineLinks(ctx, services, inlineRequest, &result)
	}
	markPostedCodeReviewFindings(ctx, stores.CodeReviews, job.OrgID, findings, changedFiles, result.Comments)
	return codeReviewSubmission{
		GitHubReviewID:    &result.ID,
		GitHubReviewURL:   &result.URL,
		FormalApprovalID:  result.FormalApprovalID,
		FormalApprovalURL: result.FormalApprovalURL,
		FinalReviewBody:   finalReviewBody,
	}, !reconciled, nil
}

// Retry inline metadata only after the GitHub review identity has been recorded.
// The original request remains scoped to the same publication and receipt.
func retryCodeReviewInlineLinks(ctx context.Context, services *Services, req codereviewsvc.SubmitReviewRequest, result *codereviewsvc.SubmitReviewResult) {
	if result.ID <= 0 || result.Dismissed || len(req.Comments) == 0 {
		return
	}
	reader, ok := services.CodeReviews.(interface {
		ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	})
	if !ok {
		return
	}
	req.ExpectedReviewID = result.ID
	retryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	linked, found, err := reader.ReconcileAssessmentPublication(retryCtx, req)
	if err != nil || !found || linked.ID != result.ID || linked.Dismissed ||
		int64PtrValue(linked.FormalApprovalID) != int64PtrValue(result.FormalApprovalID) || linked.InlineCommentsPending {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("github_review_id", result.ID).Msg("inline links remain unavailable for verified code review")
		return
	}
	// A recovery lookup may list other comments from this App. Only a
	// finding marker and path from the immutable request can link a result.
	paths := make(map[string]string, len(req.Comments))
	for _, comment := range req.Comments {
		if comment.DedupeKey != "" {
			paths[comment.DedupeKey] = comment.Path
		}
	}
	for _, comment := range linked.Comments {
		if path, ok := paths[comment.DedupeKey]; ok && path == comment.Path && comment.ID > 0 {
			result.Comments = append(result.Comments, comment)
		}
	}
}

func int64PtrValue(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func codeReviewSubmitDecision(decision models.CodeReviewDecision) codereviewsvc.SubmitReviewDecision {
	return codereviewsvc.SubmitReviewDecision(decision)
}

func codeReviewSubmitDecisionPtr(decision *models.CodeReviewDecision) codereviewsvc.SubmitReviewDecision {
	if decision == nil {
		return ""
	}
	return codeReviewSubmitDecision(*decision)
}

func timePtrValue(value *time.Time) time.Time {
	if value == nil {
		return time.Time{}
	}
	return *value
}

func codeReviewInlineComments(findings []models.CodeReviewFinding, changedFiles []codereviewsvc.PullRequestFile) []codereviewsvc.SubmitReviewComment {
	comments := make([]codereviewsvc.SubmitReviewComment, 0, len(findings))
	changedLines := codeReviewChangedLineSet(changedFiles)
	for _, finding := range findings {
		if !finding.Severity.IsBlocking() {
			continue
		}
		if finding.GitHubCommentID != nil {
			continue
		}
		line := codeReviewFindingInlineLine(finding, changedLines)
		if line == 0 {
			continue
		}
		body := codeReviewInlineCommentBody(finding)
		if body == "" {
			continue
		}
		comments = append(comments, codereviewsvc.SubmitReviewComment{
			Path:      filepath.ToSlash(strings.TrimSpace(*finding.Path)),
			Line:      line,
			Body:      body,
			DedupeKey: finding.DedupeKey,
		})
	}
	return comments
}

func codeReviewInlineCommentBody(finding models.CodeReviewFinding) string {
	body := strings.TrimSpace(finding.Body)
	if body == "" {
		body = strings.TrimSpace(finding.Summary)
	}
	if body == "" {
		return ""
	}
	return codeReviewPriorityPrefix(finding.Severity) + " " + codeReviewLeadingPriorityPattern.ReplaceAllString(body, "")
}

func codeReviewPriorityPrefix(severity models.CodeReviewFindingSeverity) string {
	switch severity {
	case models.CodeReviewFindingSeverityCritical:
		return "[P0]"
	case models.CodeReviewFindingSeverityHigh:
		return "[P1]"
	case models.CodeReviewFindingSeverityMedium:
		return "[P2]"
	case models.CodeReviewFindingSeverityLow, models.CodeReviewFindingSeverityInfo:
		return "[P3]"
	default:
		return "[P2]"
	}
}

func markPostedCodeReviewFindings(ctx context.Context, store *db.CodeReviewStore, orgID uuid.UUID, findings []models.CodeReviewFinding, changedFiles []codereviewsvc.PullRequestFile, posted []codereviewsvc.SubmitReviewPostedComment) {
	if store == nil || len(findings) == 0 || len(posted) == 0 {
		return
	}
	used := make(map[int]struct{})
	changedLines := codeReviewChangedLineSet(changedFiles)
	for _, finding := range findings {
		if finding.ID == uuid.Nil || finding.GitHubCommentID != nil || finding.Path == nil || finding.StartLine == nil {
			continue
		}
		body := codeReviewInlineCommentBody(finding)
		anchor := codeReviewFindingInlineLine(finding, changedLines)
		for idx, comment := range posted {
			if _, ok := used[idx]; ok {
				continue
			}
			if comment.ID == 0 ||
				(strings.TrimSpace(comment.DedupeKey) == "" && (anchor == 0 || comment.Line != anchor)) ||
				!strings.EqualFold(strings.TrimSpace(comment.Path), strings.TrimSpace(*finding.Path)) ||
				!codeReviewPostedCommentMatchesFinding(comment, finding, body) {
				continue
			}
			if _, err := store.MarkFindingPosted(ctx, orgID, finding.ID, comment.ID); err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Str("finding_id", finding.ID.String()).Int64("github_comment_id", comment.ID).Msg("failed to record posted code review finding")
			} else {
				used[idx] = struct{}{}
			}
			break
		}
	}
}

func codeReviewPostedCommentMatchesFinding(comment codereviewsvc.SubmitReviewPostedComment, finding models.CodeReviewFinding, body string) bool {
	if strings.TrimSpace(comment.DedupeKey) != "" {
		return strings.TrimSpace(comment.DedupeKey) == strings.TrimSpace(finding.DedupeKey)
	}
	posted := strings.TrimSpace(comment.Body)
	body = strings.TrimSpace(body)
	return posted == body || strings.HasPrefix(posted, body+"\n")
}
