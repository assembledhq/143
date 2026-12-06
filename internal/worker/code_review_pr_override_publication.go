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
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

var (
	errUncapturedPROverridePublicationChanged = errors.New("pull request size limit override changed before publication")
	errUncapturedPublicationPending           = errors.New("uncaptured review publication requires receipt reconciliation")
)

type uncapturedPublicationIntent struct {
	Request    codereviewsvc.SubmitReviewRequest
	Completion *db.CompleteCodeReviewParams
}

type uncapturedPublicationAttempt struct {
	intent    uncapturedPublicationIntent
	firstSend bool
	completed *models.CodeReviewSessionMetadata
	terminal  bool
}

func (a *uncapturedPublicationAttempt) prepare(ctx context.Context, intentStore *db.CodeReviewStore, lockDB db.DBTX, services *Services, job runCodeReviewPayload, request *codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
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
	intent, err := loadUncapturedPublicationIntent(ctx, reviews, job)
	if err != nil {
		return result, false, err
	}
	if intent != nil {
		if a == nil {
			return result, false, retryUncapturedPublication()
		}
		a.intent = *intent
		*request = intent.Request
		receipt, found, err := reconcileUncapturedPublication(ctx, services, intent.Request)
		if err != nil {
			return result, false, err
		}
		if found {
			err := a.recordReceipt(ctx, reviews, job, receipt)
			return receipt, err == nil, err
		}
		return result, false, retryUncapturedPublication()
	}
	if current.Status != models.CodeReviewSessionStatusRunning {
		return result, false, errCodeReviewPublicationSuperseded
	}
	if job.RequestContext != nil && job.RequestContext.PRSizeLimitOverride {
		if !services.CodeReviewPRSizeLimitOverridesEnabled {
			return result, false, errUncapturedPROverridePublicationChanged
		}
		if err := validateUncapturedPROverride(ctx, lockDB, reviews, job); err != nil {
			return result, false, err
		}
	}
	if a != nil {
		// Keep the publication independent of the prior summary, whose ID
		// legacy workers may still select while this receipt is unresolved.
		// This also publishes approval prose and formal approval together.
		separateCodeReviewPublication(request)
	} else {
		if err := routeReviewSummaryPublication(ctx, reviews, intentStore, job.OrgID, job.PullRequestID, job.SessionID, current.CreatedAt, true, true, request); err != nil {
			return result, false, err
		}
	}
	if a == nil {
		return result, false, nil
	}
	request.RequirePublicationReceipt = true
	a.intent.Request = *request
	encoded, err := json.Marshal(a.intent)
	if err != nil {
		return result, false, err
	}
	if err := intentStore.RecordUncapturedPublicationIntent(ctx, job.OrgID, job.SessionID, encoded); err != nil {
		return result, false, err
	}
	a.firstSend = true
	return result, false, nil
}

func validateUncapturedPROverride(ctx context.Context, lockDB db.DBTX, reviews *db.CodeReviewStore, job runCodeReviewPayload) error {
	tx, ok := lockDB.(pgx.Tx)
	if !ok {
		return errors.New("review publication lock did not provide a transaction")
	}
	schedule, err := db.NewCodeReviewScheduleStore(tx).Get(ctx, job.OrgID, job.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !schedule.SizeLimitsOverridden {
		return errUncapturedPROverridePublicationChanged
	}
	if err != nil {
		return err
	}
	if err := reviews.LockPolicyForPublication(ctx, job.OrgID); err != nil {
		return err
	}
	policy, err := reviews.ResolvePolicy(ctx, job.OrgID)
	if err != nil {
		return err
	}
	if !policy.Config.RiskPolicy.AllowSizeLimitOverride ||
		policy.Policy == nil || policy.Policy.ID != job.PolicyID || policy.Policy.Version != job.PolicyVersion {
		return errUncapturedPROverridePublicationChanged
	}
	return nil
}

func loadUncapturedPublicationIntent(ctx context.Context, reviews *db.CodeReviewStore, job runCodeReviewPayload) (*uncapturedPublicationIntent, error) {
	raw, err := reviews.GetUncapturedPublicationIntent(ctx, job.OrgID, job.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var intent uncapturedPublicationIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return nil, fmt.Errorf("decode uncaptured review publication: %w", err)
	}
	if intent.Request.OutputKey != job.OutputKey || intent.Request.HeadSHA != job.HeadSHA {
		return nil, errors.New("uncaptured review publication intent does not match the review attempt")
	}
	return &intent, nil
}

type uncapturedPublicationReconciler interface {
	ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
}

func reconcileUncapturedPublication(ctx context.Context, services *Services, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	reconciler, ok := services.CodeReviews.(uncapturedPublicationReconciler)
	if !ok {
		return codereviewsvc.SubmitReviewResult{}, false, errUncapturedPublicationPending
	}
	receipt, found, err := reconciler.ReconcileAssessmentPublication(ctx, request)
	if err != nil || !found {
		return receipt, found, err
	}
	if request.ExistingReviewID != 0 {
		found = receipt.ID == request.ExistingReviewID
	} else {
		expectedState := "COMMENTED"
		if request.Decision == codereviewsvc.SubmitReviewDecisionApproved {
			expectedState = "APPROVED"
		}
		found = receipt.ID > 0 && strings.EqualFold(receipt.SubmittedCommitSHA, request.HeadSHA) && receipt.ReviewState == expectedState
	}
	if request.Decision == codereviewsvc.SubmitReviewDecisionApproved {
		found = found && receipt.FormalApprovalID != nil && *receipt.FormalApprovalID > 0
	}
	return receipt, found, nil
}

func recoverUncapturedPublication(ctx context.Context, stores *Stores, services *Services, job runCodeReviewPayload) (bool, error) {
	if services == nil || services.CodeReviews == nil {
		return false, nil
	}
	if _, ok := services.CodeReviews.(uncapturedPublicationReconciler); !ok {
		return false, nil
	}
	intent, err := loadUncapturedPublicationIntent(ctx, stores.CodeReviews, job)
	if err != nil || intent == nil {
		return false, err
	}
	var attempt uncapturedPublicationAttempt
	err = stores.CodeReviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, lockDB db.DBTX) error {
		reviews := db.NewCodeReviewStore(lockDB)
		intent, err := loadUncapturedPublicationIntent(lockCtx, reviews, job)
		if err != nil || intent == nil {
			return err
		}
		receipt, found, err := reconcileUncapturedPublication(lockCtx, services, intent.Request)
		if err != nil {
			return err
		}
		if !found {
			return retryUncapturedPublication()
		}
		attempt.intent = *intent
		if err := attempt.recordReceipt(lockCtx, reviews, job, receipt); err != nil {
			return err
		}
		if len(receipt.Comments) != 0 {
			findings, err := reviews.ListFindings(lockCtx, job.OrgID, job.SessionID, true)
			if err != nil {
				return fmt.Errorf("load inline findings for recovered review: %w", err)
			}
			markPostedCodeReviewFindings(lockCtx, reviews, job.OrgID, findings, nil, receipt.Comments)
		}
		return nil
	})
	if err == nil && attempt.completed != nil {
		stores.CodeReviews.PublishUncapturedCompletion(ctx, attempt.completed)
	}
	return attempt.completed != nil, classifyGitHubJobError(err, job.SessionID.String())
}

func retryUncapturedPublication() error {
	delay, window := 15*time.Second, githubRateLimitMaxRetryDuration
	return &RetryableError{Err: errUncapturedPublicationPending, RetryAfter: &delay, MaxRetryDuration: &window}
}

func guardReviewSummaryEdit(ctx context.Context, reviews *db.CodeReviewStore, orgID, prID, sessionID uuid.UUID, reviewID int64) error {
	if reviewID == 0 {
		return nil
	}
	pending, err := reviews.HasUnreconciledReviewSummaryEdit(ctx, orgID, prID, sessionID, reviewID)
	if err != nil {
		return err
	}
	if pending {
		return retryUncapturedPublication()
	}
	return nil
}

// Route an authorized later publication to its own formal review if its
// predecessor can no longer release the existing summary automatically.
// Never switch the target of an already uncertain attempt.
func routeReviewSummaryPublication(ctx context.Context, reviews, durable *db.CodeReviewStore, orgID, prID, sessionID uuid.UUID, createdAt time.Time, allowWrite, unsent bool, request *codereviewsvc.SubmitReviewRequest) error {
	if request.ExistingReviewID == 0 {
		return nil
	}
	target, err := reviews.GetReviewSummaryPublicationTarget(ctx, orgID, prID, sessionID, request.OutputKey, request.ExistingReviewID)
	if err != nil {
		return err
	}
	if !target.SeparateReview {
		if !target.ProtectedSummary || !allowWrite {
			return nil
		}
		if target.LiveIntent || !unsent || target.IntentCreatedAt == nil || !createdAt.After(*target.IntentCreatedAt) {
			return retryUncapturedPublication()
		}
		if err := durable.RecordSeparatePublicationTarget(ctx, orgID, sessionID, request.OutputKey); err != nil {
			return fmt.Errorf("record separate review publication target: %w", err)
		}
	}
	separateCodeReviewPublication(request)
	return nil
}

func separateCodeReviewPublication(request *codereviewsvc.SubmitReviewRequest) {
	if request.ExistingReviewID > 0 {
		request.ExistingReviewID = 0
		request.ExistingReviewURL = ""
		request.IncludePreviousReviewHistory = true
	}
}

func (a *uncapturedPublicationAttempt) recordReceipt(ctx context.Context, reviews *db.CodeReviewStore, job runCodeReviewPayload, result codereviewsvc.SubmitReviewResult) error {
	if result.ID <= 0 {
		return errUncapturedPublicationPending
	}
	body := result.Body
	if body == "" {
		body = a.intent.Request.Body
	}
	status, err := reviews.LockUncapturedPublicationReviewStatus(ctx, job.OrgID, job.SessionID)
	if err != nil {
		return err
	}
	a.terminal = codeReviewMetadataTerminal(status)
	if a.intent.Completion != nil && status == models.CodeReviewSessionStatusRunning {
		completion := *a.intent.Completion
		completion.GitHubReviewID, completion.GitHubReviewURL, completion.FinalReviewBody = &result.ID, &result.URL, body
		completed, err := reviews.CompleteReview(ctx, job.OrgID, completion)
		if err != nil {
			return err
		}
		a.completed = &completed
	} else if _, err := reviews.RecordGitHubReview(ctx, job.OrgID, job.SessionID, result.ID, result.URL, body); err != nil {
		return err
	}
	return reviews.ClearUncapturedPublicationIntent(ctx, job.OrgID, job.SessionID)
}

func (a *uncapturedPublicationAttempt) reject(ctx context.Context, reviews *db.CodeReviewStore, job runCodeReviewPayload, submitErr error) error {
	if !a.firstSend || !codeReviewPublicationDefinitelyUnsent(submitErr) {
		return submitErr
	}
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := reviews.ClearUncapturedPublicationIntent(recoveryCtx, job.OrgID, job.SessionID); err != nil {
		return errors.Join(submitErr, fmt.Errorf("clear rejected uncaptured publication: %w", err))
	}
	return submitErr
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
