package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

const codeReviewStatusCommentJobMaxAttempts = 3

func newSyncCodeReviewStatusCommentHandler(stores *Stores, services *Services, logger zerolog.Logger) JobHandler {
	return func(ctx context.Context, _ string, payload json.RawMessage) error {
		if stores == nil || stores.CodeReviews == nil {
			return fmt.Errorf("code review store is unavailable")
		}
		if services == nil || services.CodeReviews == nil {
			return nil
		}
		updater, ok := services.CodeReviews.(codeReviewStatusCommentUpdater)
		if !ok {
			return nil
		}
		var job codereviewsvc.SyncReviewStatusCommentJobPayload
		if err := json.Unmarshal(payload, &job); err != nil {
			return fmt.Errorf("decode code review status comment job payload: %w", err)
		}
		if job.OrgID == uuid.Nil || job.SessionID == uuid.Nil {
			return fmt.Errorf("org_id and session_id are required")
		}
		metadata, err := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
		if err != nil {
			return fmt.Errorf("load code review for status comment: %w", err)
		}
		if job.TriggeringDisputeID == nil && metadata.TriggerSource == models.CodeReviewTriggerSourceDisputeReassessment {
			job.TriggeringDisputeID, err = stores.CodeReviews.GetTriggeringDisputeID(ctx, job.OrgID, job.SessionID)
			if err != nil {
				return fmt.Errorf("load triggering dispute for status comment: %w", err)
			}
		}
		if job.TriggeringDisputeID != nil && codeReviewMetadataTerminal(metadata.Status) && services.CodeReviewDisputes != nil {
			deferred, err := codeReviewCapturedDisputeHandoff(ctx, stores, job.OrgID, *job.TriggeringDisputeID, job.SessionID, metadata.Status)
			if err != nil {
				return err
			}
			if !deferred {
				if err := services.CodeReviewDisputes.EnqueueReply(ctx, job.OrgID, *job.TriggeringDisputeID, "status_sync_terminal"); err != nil {
					return fmt.Errorf("enqueue terminal dispute reconciliation: %w", err)
				}
			}
		}
		latest, err := stores.CodeReviews.GetLatestByPullRequest(ctx, job.OrgID, metadata.PullRequestID)
		if err != nil {
			return fmt.Errorf("load latest code review for status comment: %w", err)
		}
		if latest.SessionID != metadata.SessionID {
			logger.Info().
				Str("session_id", metadata.SessionID.String()).
				Str("latest_session_id", latest.SessionID.String()).
				Msg("skipping superseded code review status comment sync")
			return nil
		}
		if stores.Repositories == nil || stores.PullRequests == nil {
			return fmt.Errorf("code review status comment repository stores are unavailable")
		}
		repository, err := stores.Repositories.GetByID(ctx, job.OrgID, metadata.RepositoryID)
		if err != nil {
			return fmt.Errorf("load repository for code review status comment: %w", err)
		}
		if repository.InstallationID == 0 {
			return fmt.Errorf("repository %s has no GitHub installation id", repository.ID)
		}
		pullRequest, err := stores.PullRequests.GetByID(ctx, job.OrgID, metadata.PullRequestID)
		if err != nil {
			return fmt.Errorf("load pull request for code review status comment: %w", err)
		}
		repositoryName := strings.TrimSpace(pullRequest.GitHubRepo)
		if repositoryName == "" {
			repositoryName = strings.TrimSpace(repository.FullName)
		}
		var (
			commentID int64
			status    models.CodeReviewSessionStatus
			updated   bool
			reviewID  int64
		)
		err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, metadata.PullRequestID, func(lockCtx context.Context, lockDB db.DBTX) error {
			lockedCodeReviews := db.NewCodeReviewStore(lockDB)
			lockedPullRequests := db.NewPullRequestStore(lockDB)
			lockedLatest, latestErr := lockedCodeReviews.GetLatestByPullRequest(lockCtx, job.OrgID, metadata.PullRequestID)
			if latestErr != nil {
				return fmt.Errorf("recheck latest code review under status comment lock: %w", latestErr)
			}
			if lockedLatest.SessionID != metadata.SessionID {
				logger.Info().
					Str("session_id", metadata.SessionID.String()).
					Str("latest_session_id", lockedLatest.SessionID.String()).
					Msg("skipping superseded code review status comment sync under lock")
				return nil
			}
			var currentAssessment *models.CodeReviewAssessment
			queuedReplacement := false
			if stores.CodeReviewAssessments != nil {
				assessment, loadErr := db.NewCodeReviewAssessmentStore(lockDB).GetLatestForPR(lockCtx, job.OrgID, metadata.PullRequestID)
				if loadErr != nil && !errors.Is(loadErr, pgx.ErrNoRows) {
					return loadErr
				}
				if loadErr == nil && assessment.SessionID == lockedLatest.SessionID {
					detail := stringPtrValue(assessment.FailureDetail)
					queuedReplacement = strings.HasPrefix(detail, "full_review_queued:") && (assessment.ReviewScope != models.CodeReviewScopeFull || models.FullReviewRetirementReason(detail) == "")
				}
				if loadErr == nil && assessment.SessionID == lockedLatest.SessionID && assessment.ReviewScope == models.CodeReviewScopeEvidenceOnly {
					currentAssessment = &assessment
					lockedLatest = codeReviewAssessmentStatusMetadata(lockedLatest, assessment)
				}
			}
			var previousCompleted *models.CodeReviewSessionMetadata
			if !codeReviewMetadataTerminal(lockedLatest.Status) {
				previous, previousErr := lockedCodeReviews.GetLatestPublishedReviewForStatus(lockCtx, job.OrgID, metadata.PullRequestID)
				if previousErr == nil {
					previousCompleted = &previous
					if previous.GitHubReviewID != nil && strings.TrimSpace(stringPtrValue(previous.GitHubReviewURL)) != "" && !isHistoricalCodeReviewPublication(previous) {
						// Older publishers shortened this body or hid it entirely.
						// Restore it before replacing the old issue-comment summary.
						previousBody := codeReviewStatusCommentBody(previous, nil, codeReviewSessionURL(services.FrontendURL, previous.SessionID), "", false)
						if err := updater.SyncReviewSummary(lockCtx, codereviewsvc.SyncReviewSummaryRequest{
							InstallationID: repository.InstallationID,
							Repository:     repositoryName,
							PullNumber:     pullRequest.GitHubPRNumber,
							ReviewID:       *previous.GitHubReviewID,
							OutputKey:      previous.ReviewOutputKey,
							Body:           previousBody,
						}); err != nil {
							return fmt.Errorf("restore previous code review summary: %w", err)
						}
					}
				} else if !errors.Is(previousErr, pgx.ErrNoRows) {
					return fmt.Errorf("load previous completed code review for status comment: %w", previousErr)
				}
			}
			reviewNowURL := codeReviewAvailableReviewNowURL(services, lockedLatest.SessionID)
			detailURL := codeReviewSessionURL(services.FrontendURL, lockedLatest.SessionID)
			if currentAssessment != nil {
				detailURL = codeReviewAssessmentURL(services.FrontendURL, currentAssessment.ID)
				reviewNowURL = ""
			}
			if lockedLatest.Status == models.CodeReviewSessionStatusStale && lockedLatest.SupersededBySessionID == nil && !queuedReplacement {
				queuedReplacement, err = lockedCodeReviews.HasQueuedReplacement(lockCtx, job.OrgID, lockedLatest.PullRequestID, lockedLatest.SessionID)
				if err != nil {
					return fmt.Errorf("load queued replacement for review status: %w", err)
				}
			}
			body := codeReviewStatusCommentBody(lockedLatest, previousCompleted, detailURL, reviewNowURL, queuedReplacement)
			status = lockedLatest.Status
			if codeReviewMetadataTerminal(lockedLatest.Status) && lockedLatest.GitHubReviewID != nil && !isHistoricalCodeReviewPublication(lockedLatest) {
				reviewID = *lockedLatest.GitHubReviewID
				if err := updater.SyncReviewSummary(lockCtx, codereviewsvc.SyncReviewSummaryRequest{
					InstallationID:        repository.InstallationID,
					Repository:            repositoryName,
					PullNumber:            pullRequest.GitHubPRNumber,
					ReviewID:              reviewID,
					OutputKey:             lockedLatest.ReviewOutputKey,
					Body:                  body,
					RemoveProgressComment: true,
				}); err != nil {
					return fmt.Errorf("finalize code review summary: %w", err)
				}
				if err := lockedPullRequests.ClearCodeReviewStatusCommentID(lockCtx, job.OrgID, metadata.PullRequestID); err != nil {
					return err
				}
				updated = true
				return nil
			}
			existingCommentID, existingErr := lockedPullRequests.GetCodeReviewStatusCommentID(lockCtx, job.OrgID, metadata.PullRequestID)
			if existingErr != nil {
				return fmt.Errorf("load durable code review status comment id: %w", existingErr)
			}
			var updateErr error
			commentID, updateErr = updater.UpsertReviewStatusComment(lockCtx, codereviewsvc.UpsertReviewStatusCommentRequest{
				InstallationID:    repository.InstallationID,
				Repository:        repositoryName,
				PullNumber:        pullRequest.GitHubPRNumber,
				Body:              body,
				ExistingCommentID: existingCommentID,
			})
			if updateErr == nil {
				updateErr = lockedPullRequests.SetCodeReviewStatusCommentID(lockCtx, job.OrgID, metadata.PullRequestID, commentID)
			}
			updated = updateErr == nil
			return updateErr
		})
		if err != nil {
			return classifyGitHubJobError(fmt.Errorf("synchronize code review GitHub publication: %w", err), metadata.SessionID.String())
		}
		if !updated {
			return nil
		}
		logger.Info().
			Str("org_id", job.OrgID.String()).
			Str("session_id", job.SessionID.String()).
			Int64("github_comment_id", commentID).
			Int64("github_review_id", reviewID).
			Bool("github_review_summary_finalized", reviewID > 0).
			Str("review_status", string(status)).
			Msg("synchronized code review status comment")
		return nil
	}
}

func codeReviewStatusCommentBody(metadata models.CodeReviewSessionMetadata, previousCompleted *models.CodeReviewSessionMetadata, sessionURL, reviewNowURL string, queuedReplacement bool) string {
	var paragraphs []string
	footer := models.CodeReviewCommentFooter{
		DetailURL:   sessionURL,
		DetailLabel: models.CodeReviewCommentDetailLabel(sessionURL, !codeReviewMetadataTerminal(metadata.Status)),
	}
	switch metadata.Status {
	case models.CodeReviewSessionStatusCompleted:
		if isHistoricalCodeReviewPublication(metadata) {
			paragraphs = append(paragraphs, models.CodeReviewHistoricalPublicationMessage)
			if reviewURL := strings.TrimSpace(stringPtrValue(metadata.GitHubReviewURL)); reviewURL != "" {
				paragraphs = append(paragraphs, fmt.Sprintf("[View GitHub review](%s)", reviewURL))
			}
			break
		}
		body, savedFooter := models.SplitCodeReviewCommentFooter(stringPtrValue(metadata.FinalReviewBody), sessionURL)
		if body != "" {
			paragraphs = append(paragraphs, body)
		} else if metadata.Decision != nil && *metadata.Decision == models.CodeReviewDecisionApproved {
			paragraphs = append(paragraphs, "143 Code Reviewer approved this PR.")
		} else {
			paragraphs = append(paragraphs, "143 Code Reviewer completed its review.")
		}
		if !codeReviewCommentNeedsNoAction(metadata) {
			footer.EvidenceRecheckURL = savedFooter.EvidenceRecheckURL
			footer.SizeLimitOverrideURL = savedFooter.SizeLimitOverrideURL
			if footer.EvidenceRecheckURL == "" {
				footer.ReviewNowURL = reviewNowURL
			}
		}
	case models.CodeReviewSessionStatusFailed:
		paragraphs = append(paragraphs, "143 Code Reviewer could not complete this review.")
		if message := strings.TrimSpace(stringPtrValue(metadata.StatusMessage)); message != "" {
			paragraphs = append(paragraphs, message)
		}
		footer.ReviewNowURL = reviewNowURL
	case models.CodeReviewSessionStatusStale:
		reason := stringPtrValue(metadata.FailureReason)
		switch {
		case reason == fullAssessmentPolicyDisabledReason:
			paragraphs = append(paragraphs, "143 Code Reviewer stopped this review because reviews were disabled for this repository before publication.")
		case reason == legacyApprovalWithdrawnReason:
			paragraphs = append(paragraphs, "143 Code Reviewer withdrew its approval summary after rechecking the pull request and restored the previous GitHub review summary.")
		case reason == fullAssessmentIneligibleReason:
			paragraphs = append(paragraphs, "143 Code Reviewer stopped this review because it was no longer eligible for publication.")
		case reason == "repository review policy changed before publication":
			paragraphs = append(paragraphs, "143 Code Reviewer superseded this assessment because the repository review policy changed before publication.")
		case strings.HasPrefix(reason, "PR head changed "):
			paragraphs = append(paragraphs, "143 Code Reviewer superseded this assessment because the pull request code changed before publication.")
		default:
			paragraphs = append(paragraphs, "143 Code Reviewer superseded this assessment before publication.")
		}
		if metadata.SupersededBySessionID != nil || queuedReplacement {
			paragraphs = append(paragraphs, "A replacement review was queued.")
		}
	case models.CodeReviewSessionStatusCancelled:
		paragraphs = append(paragraphs, "This 143 code review was cancelled.")
		if message := strings.TrimSpace(stringPtrValue(metadata.StatusMessage)); message != "" {
			paragraphs = append(paragraphs, message)
		}
		footer.ReviewNowURL = reviewNowURL
	default:
		provisionalBody := strings.TrimSpace(stringPtrValue(metadata.FinalReviewBody))
		if !strings.HasPrefix(provisionalBody, models.CodeReviewProvisionalReviewHeading) {
			provisionalBody = ""
		}
		if provisionalBody != "" {
			var savedFooter models.CodeReviewCommentFooter
			provisionalBody, savedFooter = models.SplitCodeReviewCommentFooter(provisionalBody, sessionURL)
			paragraphs = append(paragraphs, provisionalBody)
			footer.SizeLimitOverrideURL = savedFooter.SizeLimitOverrideURL
		} else {
			announcement := "143 Code Reviewer has started reviewing this pull request"
			if !metadata.CreatedAt.IsZero() {
				announcement += " at " + models.CodeReviewCommentTime(metadata.CreatedAt)
			}
			paragraphs = append(paragraphs, announcement+".")
		}
		if message := strings.TrimSpace(stringPtrValue(metadata.StatusMessage)); message != "" {
			paragraphs = append(paragraphs, message)
		}
		if previousCompleted != nil {
			if previousURL := strings.TrimSpace(stringPtrValue(previousCompleted.GitHubReviewURL)); previousCompleted.GitHubReviewID != nil && previousURL != "" {
				paragraphs = append(paragraphs, fmt.Sprintf("[View previous review](%s)", previousURL))
				break
			}
			previousBody, previousFooter := models.SplitCodeReviewCommentFooter(stringPtrValue(previousCompleted.FinalReviewBody), sessionURL)
			if previousBody == "" && previousCompleted.Decision != nil && *previousCompleted.Decision == models.CodeReviewDecisionApproved {
				previousBody = "143 Code Reviewer approved this PR."
			} else if previousBody == "" {
				previousBody = "143 Code Reviewer completed its previous review."
			}
			if previousFooter.DetailURL != "" {
				previousBody += fmt.Sprintf("\n\n[View previous review](%s)", previousFooter.DetailURL)
			}
			previousBody = codereviewsvc.WithCodeReviewReassessmentHistory(previousBody, metadata.HeadSHA, metadata.CreatedAt, sessionURL)
			paragraphs = append(paragraphs, "<details>\n<summary>Previous review result</summary>\n\n"+previousBody+"\n\n</details>")
		}
	}
	return models.WithCodeReviewCommentFooter(strings.Join(paragraphs, "\n\n"), footer)
}

func codeReviewCapturedDisputeHandoff(ctx context.Context, stores *Stores, orgID, disputeID, sessionID uuid.UUID, status models.CodeReviewSessionStatus) (bool, error) {
	if (status != models.CodeReviewSessionStatusStale && status != models.CodeReviewSessionStatusFailed) || stores == nil || stores.CodeReviewDisputes == nil {
		return false, nil
	}
	return stores.CodeReviewDisputes.IsCapturedIdentityReassessmentSource(ctx, orgID, disputeID, sessionID)
}

func codeReviewCommentNeedsNoAction(metadata models.CodeReviewSessionMetadata) bool {
	return metadata.Decision != nil && *metadata.Decision == models.CodeReviewDecisionApproved || metadata.Acceptable != nil && *metadata.Acceptable
}

func codeReviewAvailableReviewNowURL(services *Services, sessionID uuid.UUID) string {
	if services == nil {
		return ""
	}
	if scheduler, ok := services.CodeReviewLifecycle.(codeReviewScheduler); ok && scheduler.SchedulingEnabled() {
		return codeReviewNowURL(services.FrontendURL, sessionID)
	}
	return ""
}

func codeReviewOverrideSizeLimits(job runCodeReviewPayload, pr models.PullRequest, health *models.PullRequestHealthResponse) bool {
	requestContext := job.RequestContext
	if requestContext == nil || !requestContext.OverrideSizeLimits ||
		requestContext.OverrideSizeLimitsHeadSHA == "" || requestContext.OverrideSizeLimitsBaseSHA == "" ||
		requestContext.OverrideSizeLimitsBaseRef == "" ||
		!strings.EqualFold(requestContext.OverrideSizeLimitsHeadSHA, strings.TrimSpace(job.HeadSHA)) {
		return false
	}
	// The scheduler verifies the live base ref before execution and validates
	// the original target at dispatch. Also check the base SHA from the PR
	// refresh, which can observe a change after the scheduling check.
	baseSHA := strings.TrimSpace(stringPtrValue(pr.BaseSHA))
	if baseSHA != "" && !strings.EqualFold(baseSHA, requestContext.OverrideSizeLimitsBaseSHA) {
		return false
	}
	if health != nil && strings.TrimSpace(health.BaseSHA) != "" {
		return strings.EqualFold(strings.TrimSpace(health.BaseSHA), requestContext.OverrideSizeLimitsBaseSHA)
	}
	return baseSHA != ""
}

func codeReviewSizeLimitOverrideURL(policy models.CodeReviewPolicyConfig, reviewNowURL string) string {
	if !policy.RiskPolicy.AllowSizeLimitOverride {
		return ""
	}
	target, err := url.Parse(reviewNowURL)
	if err != nil || target.Host == "" {
		return ""
	}
	query := target.Query()
	query.Set("override_size_limits", "true")
	target.RawQuery = query.Encode()
	return target.String()
}

// This is a read-only destination. The authenticated page requires a separate
// button click to POST, so GitHub link previews cannot spend review capacity.
func codeReviewNowURL(frontendURL string, sessionID uuid.UUID) string {
	return codeReviewRequestURL(frontendURL, sessionID, "review_now")
}

func codeReviewRequestURL(frontendURL string, id uuid.UUID, action string) string {
	if strings.TrimSpace(frontendURL) == "" || id == uuid.Nil {
		return ""
	}
	target, err := url.Parse(strings.TrimRight(strings.TrimSpace(frontendURL), "/"))
	if err != nil || target.Host == "" || (target.Scheme != "https" && target.Scheme != "http") {
		return ""
	}
	target.Path = strings.TrimRight(target.Path, "/") + "/code-reviews"
	target.RawPath = ""
	target.RawQuery = url.Values{action: {id.String()}}.Encode()
	target.Fragment = ""
	return target.String()
}

func codeReviewEvidenceRecheckURL(services *Services, policy models.CodeReviewPolicyConfig, assessmentID uuid.UUID, coverageComplete bool) string {
	if services == nil || !services.CodeReviewAssessmentsEnabled || !services.CodeReviewRechecksEnabled || !policy.ContinuationPolicy.Effective().Enabled || !coverageComplete {
		return ""
	}
	return codeReviewRequestURL(services.FrontendURL, assessmentID, "recheck")
}

func enqueueCodeReviewStatusCommentSync(ctx context.Context, stores *Stores, services *Services, logger zerolog.Logger, job runCodeReviewPayload, stage string) {
	if strings.TrimSpace(stage) == "terminal" && job.TriggeringDisputeID != nil &&
		stores != nil && stores.CodeReviews != nil && stores.CodeReviewDisputes != nil &&
		services != nil && services.CodeReviewDisputes != nil {
		metadata, err := stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
		if err != nil {
			logger.Warn().Err(err).
				Str("session_id", job.SessionID.String()).
				Str("dispute_id", job.TriggeringDisputeID.String()).
				Msg("failed to load terminal reassessment for dispute reconciliation")
		} else if !codeReviewMetadataTerminal(metadata.Status) {
			logger.Debug().Str("session_id", job.SessionID.String()).
				Msg("skipping dispute completion for a nonterminal review")
		} else if deferred, handoffErr := codeReviewCapturedDisputeHandoff(ctx, stores, job.OrgID, *job.TriggeringDisputeID, job.SessionID, metadata.Status); handoffErr != nil {
			logger.Warn().Err(handoffErr).Str("session_id", job.SessionID.String()).
				Msg("failed to check captured-identity reassessment handoff")
		} else if !deferred {
			detail := codereviewsvc.DisputeReassessmentDetail(metadata)
			transitioned, completeErr := stores.CodeReviewDisputes.CompleteReassessmentOnce(ctx, job.OrgID, *job.TriggeringDisputeID, job.SessionID, metadata.Status, metadata.Decision, detail)
			if completeErr != nil {
				logger.Warn().Err(completeErr).
					Str("session_id", job.SessionID.String()).
					Str("dispute_id", job.TriggeringDisputeID.String()).
					Msg("failed to reconcile terminal reassessment with dispute")
			}
			if err := services.CodeReviewDisputes.EnqueueReply(ctx, job.OrgID, *job.TriggeringDisputeID, "terminal"); err != nil {
				logger.Warn().Err(err).
					Str("session_id", job.SessionID.String()).
					Str("dispute_id", job.TriggeringDisputeID.String()).
					Msg("failed to enqueue terminal dispute reply")
			} else if completeErr == nil && transitioned && stores.AuditLogs != nil {
				resourceID := job.TriggeringDisputeID.String()
				details, marshalErr := json.Marshal(map[string]any{
					"reassessment_session_id": job.SessionID,
					"status":                  metadata.Status,
					"decision":                metadata.Decision,
				})
				if marshalErr != nil {
					logger.Warn().Err(marshalErr).Str("dispute_id", resourceID).Msg("failed to marshal code review dispute reassessment audit")
				} else {
					db.NewAuditEmitter(stores.AuditLogs, logger).EmitSystemAction(ctx, db.SystemActionParams{
						OrgID: job.OrgID, ActorID: "code_review_dispute_reassessment",
						Action: models.AuditActionCodeReviewDisputeReassessed, ResourceType: models.AuditResourceCodeReviewDispute,
						ResourceID: &resourceID, Details: details, SessionID: &job.SessionID,
					})
				}
			}
		}
	}
	if strings.TrimSpace(stage) == "terminal" && stores != nil && stores.Jobs != nil &&
		services != nil && services.CodeReviewInsights != nil {
		dedupeKey := fmt.Sprintf("code_review_outcome:%s", job.SessionID)
		if _, err := stores.Jobs.EnqueueWithOpts(ctx, job.OrgID, db.EnqueueOpts{
			Queue: "feedback", JobType: models.JobTypeReconcileCodeReviewOutcomes,
			Payload:  codeReviewInsightJobPayload{OrgID: job.OrgID, SessionID: &job.SessionID},
			Priority: 3, DedupeKey: &dedupeKey,
		}); err != nil {
			logger.Warn().Err(err).Str("session_id", job.SessionID.String()).
				Msg("failed to enqueue code review decision outcome projection")
		}
	}
	if stores == nil || stores.Jobs == nil || services == nil || services.CodeReviews == nil {
		return
	}
	if _, ok := services.CodeReviews.(codeReviewStatusCommentUpdater); !ok {
		return
	}
	dedupeKey := fmt.Sprintf("code_review_status_comment:%s:%s", job.SessionID, strings.TrimSpace(stage))
	if _, err := stores.Jobs.EnqueueWithOpts(ctx, job.OrgID, db.EnqueueOpts{
		Queue:   "default",
		JobType: models.JobTypeSyncCodeReviewStatusComment,
		Payload: codereviewsvc.SyncReviewStatusCommentJobPayload{
			OrgID:               job.OrgID,
			SessionID:           job.SessionID,
			RepositoryID:        job.RepositoryID,
			PullRequestID:       job.PullRequestID,
			TriggeringDisputeID: job.TriggeringDisputeID,
		},
		Priority:    3,
		DedupeKey:   &dedupeKey,
		MaxAttempts: codeReviewStatusCommentJobMaxAttempts,
	}); err != nil {
		logger.Warn().Err(err).
			Str("session_id", job.SessionID.String()).
			Str("stage", stage).
			Msg("failed to enqueue best-effort code review status comment sync")
	}
}

func isHistoricalCodeReviewPublication(metadata models.CodeReviewSessionMetadata) bool {
	return metadata.Status == models.CodeReviewSessionStatusCompleted && metadata.Decision == nil &&
		stringPtrValue(metadata.StatusMessage) == models.CodeReviewHistoricalPublicationMessage
}
