package codereview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

type PolicyStore interface {
	ResolvePolicy(ctx context.Context, orgID uuid.UUID) (models.CodeReviewResolvedPolicy, error)
	SavePolicy(ctx context.Context, orgID uuid.UUID, config models.CodeReviewPolicyConfig, createdByUserID *uuid.UUID) (models.CodeReviewPolicyRecord, error)
}

type MetadataStore interface {
	CreateSessionMetadata(ctx context.Context, metadata *models.CodeReviewSessionMetadata) error
	GetByOutputKey(ctx context.Context, orgID uuid.UUID, outputKey string) (models.CodeReviewSessionMetadata, error)
	GetBySessionID(ctx context.Context, orgID, sessionID uuid.UUID) (models.CodeReviewSessionMetadata, error)
	GetLatestByPullRequest(ctx context.Context, orgID, pullRequestID uuid.UUID) (models.CodeReviewSessionMetadata, error)
	GetLatestSubmittedByPullRequest(ctx context.Context, orgID, pullRequestID uuid.UUID) (models.CodeReviewSessionMetadata, error)
	HasApprovedByPullRequest(ctx context.Context, orgID, pullRequestID uuid.UUID) (bool, error)
	GetLatestByPullRequestHead(ctx context.Context, orgID, pullRequestID uuid.UUID, headSHA string, policyID uuid.UUID) (models.CodeReviewSessionMetadata, error)
	FailReview(ctx context.Context, orgID, sessionID uuid.UUID, reason string) (models.CodeReviewSessionMetadata, error)
	FailReviewWithStatus(ctx context.Context, orgID uuid.UUID, params db.FailCodeReviewParams) (models.CodeReviewSessionMetadata, error)
	MarkSupersededBy(ctx context.Context, orgID, sessionID, replacementSessionID uuid.UUID) (models.CodeReviewSessionMetadata, error)
	MarkStaleForPullRequestExceptHead(ctx context.Context, orgID, pullRequestID uuid.UUID, currentHeadSHA string, supersededBySessionID *uuid.UUID) ([]models.CodeReviewSessionMetadata, error)
}

type PullRequestStore interface {
	GetByID(ctx context.Context, orgID, pullRequestID uuid.UUID) (models.PullRequest, error)
	GetHealthCurrent(ctx context.Context, orgID, pullRequestID uuid.UUID) (models.PullRequestHealthCurrent, error)
}

type PullRequestSyncer interface {
	SyncPullRequestState(ctx context.Context, orgID, pullRequestID uuid.UUID) error
}

type SessionStore interface {
	Create(ctx context.Context, session *models.Session) error
	GetByID(ctx context.Context, orgID, sessionID uuid.UUID) (models.Session, error)
	UpdateStatus(ctx context.Context, orgID, sessionID uuid.UUID, status models.SessionStatus) error
	UpdateFailure(ctx context.Context, orgID, sessionID uuid.UUID, explanation, category string, nextSteps []string, retryAdvised bool) error
}

type JobStore interface {
	EnqueueWithOpts(ctx context.Context, orgID uuid.UUID, opts db.EnqueueOpts) (uuid.UUID, error)
	HasActiveByDedupeKey(ctx context.Context, orgID uuid.UUID, queue, dedupeKey string) (bool, error)
}

type ReviewThreadCanceller interface {
	CancelActiveThreads(ctx context.Context, orgID uuid.UUID, sessionIDs []uuid.UUID) (int, error)
}

const (
	codeReviewJobMaxAttempts          = 8
	codeReviewJobEnqueueGracePeriod   = time.Minute
	defaultReassessmentDebounce       = time.Minute
	explicitReviewRequestChangeReason = "pull_request.review_requested"
	commentMentionChangeReason        = "issue_comment.mentioned"
	codeReviewUndispatchedReason      = "code review job was not queued"
	reviewRequestContextMaxRunes      = 4_000
)

var githubTeamMentionPattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])@([a-z0-9](?:[a-z0-9-]*[a-z0-9])?)/([a-z0-9](?:[a-z0-9-]*[a-z0-9])?)`)

type Service struct {
	scheduling        *schedulingDependencies
	sandboxAdmission  bool
	admissionTx       pgx.Tx
	policies          PolicyStore
	metadata          MetadataStore
	sessions          SessionStore
	jobs              JobStore
	statusCommentJobs JobStore
	triggers          GitHubTriggerStore
	pullRequests      PullRequestStore
	pullRequestSyncer PullRequestSyncer
	retryCandidates   RetryCandidateStore
	threadCanceller   ReviewThreadCanceller
	logger            zerolog.Logger
	cfg               Config

	// codexReviewsPerCredential paces admission per org Codex credential pool;
	// zero disables it. See db.CodeReviewCodexCredentialBudget.
	codexReviewsPerCredential int
}

type Config struct {
	AppReviewerLogins           []string
	AliasLogins                 []string
	TeamSlugs                   []string
	ReassessmentDebounce        time.Duration
	PRSizeLimitOverridesEnabled bool
}

type ReviewRequestedInput struct {
	OrgID             uuid.UUID
	RepositoryID      uuid.UUID
	PullRequestID     uuid.UUID
	GitHubRepo        string
	GitHubPRNumber    int
	GitHubPRURL       string
	PullRequestTitle  string
	PullRequestAuthor string
	BaseSHA           string
	BaseRef           string
	HeadSHA           string
	FromFork          bool
	RequestedLogin    string
	RequestedTeam     string
	DeliveryID        string
	RequestContext    *ReviewRequestContext
}

// ReviewRequestContext carries the reason and options for an explicit review.
// Only the orchestrator synthesis prompt receives the request text.
type ReviewRequestContext struct {
	Source                   string `json:"source"`
	AuthorLogin              string `json:"author_login,omitempty"`
	Body                     string `json:"body"`
	URL                      string `json:"url,omitempty"`
	UseReviewHistory         bool   `json:"use_review_history,omitempty"`
	OneTimeSizeLimitOverride bool   `json:"one_time_size_limit_override,omitempty"`
	PRSizeLimitOverride      bool   `json:"pr_size_limit_override,omitempty"`
	// OverrideSizeLimits carries only an independent one-time authorization.
	// Older workers understand this field and ignore PRSizeLimitOverride.
	OverrideSizeLimits        bool       `json:"override_size_limits,omitempty"`
	OverrideReviewSessionID   *uuid.UUID `json:"override_review_session_id,omitempty"`
	OverrideSizeLimitsHeadSHA string     `json:"override_size_limits_head_sha,omitempty"`
	OverrideSizeLimitsBaseSHA string     `json:"override_size_limits_base_sha,omitempty"`
	OverrideSizeLimitsBaseRef string     `json:"override_size_limits_base_ref,omitempty"`
}

type ReviewMentionedInput struct {
	ReviewRequestedInput
	CommentID     int64
	CommentAuthor string
	CommentBody   string
	CommentURL    string
}

// ReviewChangedInput describes a new externally-observed state or explicit
// request for a pull request already assigned to 143 Code Reviewer. ChangeKey
// must be stable for equivalent webhook deliveries so redeliveries reuse the
// same assessment.
type ReviewChangedInput struct {
	OrgID                  uuid.UUID                      `json:"org_id"`
	RepositoryID           uuid.UUID                      `json:"repository_id"`
	PullRequestID          uuid.UUID                      `json:"pull_request_id"`
	PriorSessionID         uuid.UUID                      `json:"prior_session_id"`
	GitHubRepo             string                         `json:"github_repo"`
	GitHubPRNumber         int                            `json:"github_pr_number"`
	GitHubPRURL            string                         `json:"github_pr_url"`
	PullRequestTitle       string                         `json:"pull_request_title"`
	PullRequestAuthor      string                         `json:"pull_request_author,omitempty"`
	BaseSHA                string                         `json:"base_sha"`
	BaseRef                string                         `json:"base_ref,omitempty"`
	HeadSHA                string                         `json:"head_sha"`
	FromFork               bool                           `json:"from_fork"`
	ChangeKey              string                         `json:"change_key"`
	ChangeReason           string                         `json:"change_reason"`
	GitHubDeliveryID       string                         `json:"github_delivery_id,omitempty"`
	RequestedReviewerLogin string                         `json:"requested_reviewer_login,omitempty"`
	RequestedTeamSlug      string                         `json:"requested_team_slug,omitempty"`
	RequestContext         *ReviewRequestContext          `json:"request_context,omitempty"`
	ExplicitRequest        bool                           `json:"explicit_request,omitempty"`
	AutomaticRecovery      bool                           `json:"automatic_recovery,omitempty"`
	TriggerSource          models.CodeReviewTriggerSource `json:"trigger_source,omitempty"`
	TriggeringDisputeID    *uuid.UUID                     `json:"triggering_dispute_id,omitempty"`
	// ReviewRequestDisputeID correlates a classified ordinary review request
	// with starter failures only. Unlike TriggeringDisputeID, it must never flow
	// into review metadata or the dispute reassessment/reply lifecycle.
	ReviewRequestDisputeID *uuid.UUID `json:"review_request_dispute_id,omitempty"`
}

type ReviewRequestedResult struct {
	Processed         bool
	Reused            bool
	Deferred          bool
	DispatchConfirmed bool
	SessionID         uuid.UUID
	MetadataID        uuid.UUID
	JobID             uuid.UUID
	TriggerSource     models.CodeReviewTriggerSource
	IgnoredReason     string
}

type RetryReviewInput struct {
	OrgID     uuid.UUID
	SessionID uuid.UUID
}

type RetryReviewResult struct {
	PreviousSessionID uuid.UUID `json:"previous_session_id"`
	SessionID         uuid.UUID `json:"session_id"`
	MetadataID        uuid.UUID `json:"metadata_id"`
	JobID             uuid.UUID `json:"job_id"`
}

type RetryReviewConflictCode string

const (
	RetryReviewConflictCompleted    RetryReviewConflictCode = "completed"
	RetryReviewConflictSuperseded   RetryReviewConflictCode = "superseded"
	RetryReviewConflictNotRetryable RetryReviewConflictCode = "not_retryable"
	RetryReviewConflictNewerAttempt RetryReviewConflictCode = "newer_attempt"
	RetryReviewConflictHeadChanged  RetryReviewConflictCode = "head_changed"
	RetryReviewConflictPRClosed     RetryReviewConflictCode = "pull_request_closed"
	RetryReviewConflictPolicyOff    RetryReviewConflictCode = "policy_disabled"
	RetryReviewConflictCapacity     RetryReviewConflictCode = "capacity_unavailable"
)

type RetryReviewConflictError struct {
	Code    RetryReviewConflictCode
	Message string
}

func (e *RetryReviewConflictError) Error() string { return e.Message }

type RunCodeReviewJobPayload struct {
	OrgID                   uuid.UUID                  `json:"org_id"`
	SessionID               uuid.UUID                  `json:"session_id"`
	MetadataID              uuid.UUID                  `json:"metadata_id"`
	RepositoryID            uuid.UUID                  `json:"repository_id"`
	PullRequestID           uuid.UUID                  `json:"pull_request_id"`
	PolicyID                uuid.UUID                  `json:"policy_id"`
	PolicyVersion           int                        `json:"policy_version"`
	HeadSHA                 string                     `json:"head_sha"`
	FromFork                bool                       `json:"from_fork"`
	PullRequestAuthor       string                     `json:"pull_request_author,omitempty"`
	OutputKey               string                     `json:"review_output_key"`
	RequestedReviewerLogin  string                     `json:"requested_reviewer_login,omitempty"`
	RequestedTeamSlug       string                     `json:"requested_team_slug,omitempty"`
	RequestContext          *ReviewRequestContext      `json:"request_context,omitempty"`
	PreviousOutputKey       string                     `json:"previous_review_output_key,omitempty"`
	PreviousReviewDecision  *models.CodeReviewDecision `json:"previous_review_decision,omitempty"`
	PreviousReviewDecidedAt *time.Time                 `json:"previous_review_decided_at,omitempty"`
	PreviousReviewBody      *string                    `json:"previous_review_body,omitempty"`
	ExistingGitHubReviewID  *int64                     `json:"existing_github_review_id,omitempty"`
	ExistingGitHubReviewURL *string                    `json:"existing_github_review_url,omitempty"`
	TriggeringDisputeID     *uuid.UUID                 `json:"triggering_dispute_id,omitempty"`
}

type SyncReviewStatusCommentJobPayload struct {
	OrgID               uuid.UUID  `json:"org_id"`
	SessionID           uuid.UUID  `json:"session_id"`
	RepositoryID        uuid.UUID  `json:"repository_id"`
	PullRequestID       uuid.UUID  `json:"pull_request_id"`
	TriggeringDisputeID *uuid.UUID `json:"triggering_dispute_id,omitempty"`
}

type reviewStartOptions struct {
	automaticRecovery       bool
	triggerSource           models.CodeReviewTriggerSource
	forceReassessment       bool
	changeKey               string
	changeReason            string
	previousOutputKey       string
	previousReviewDecision  *models.CodeReviewDecision
	previousReviewDecidedAt *time.Time
	previousReviewBody      *string
	existingGitHubReviewID  *int64
	existingGitHubReviewURL *string
	triggeringDisputeID     *uuid.UUID
}

func NewService(policies PolicyStore, metadata MetadataStore, sessions SessionStore, jobs JobStore, logger zerolog.Logger, cfg Config) *Service {
	return &Service{
		policies: policies,
		metadata: metadata,
		sessions: sessions,
		jobs:     jobs,
		logger:   logger,
		cfg:      normalizeConfig(cfg),
	}
}

func (s *Service) SetGitHubTriggerStore(triggers GitHubTriggerStore) {
	s.triggers = triggers
}

func (s *Service) SetRetryDependencies(pullRequests PullRequestStore, syncer PullRequestSyncer) {
	s.pullRequests = pullRequests
	s.pullRequestSyncer = syncer
}

// SetThreadCanceller enables immediate cancellation of reviewer and
// orchestrator threads when a new pull request head supersedes their review.
func (s *Service) SetThreadCanceller(canceller ReviewThreadCanceller) {
	s.threadCanceller = canceller
}

// SetReviewStatusCommentJobs enables asynchronous, best-effort PR status
// comments. It is opt-in so callers that only need lifecycle calculations do
// not unexpectedly enqueue external writes.
func (s *Service) SetReviewStatusCommentJobs(jobs JobStore) {
	s.statusCommentJobs = jobs
}

// RetryReview creates a replacement attempt for a terminal retryable failure.
// It never mutates the terminal status of the selected attempt. Concurrent
// requests converge through startReview's deterministic retry output key, then
// compare-and-set the old row's supersession link to that winner.
func (s *Service) RetryReview(ctx context.Context, input RetryReviewInput) (RetryReviewResult, error) {
	if s.SchedulingEnabled() {
		return s.retryScheduledReview(ctx, input)
	}
	return s.retryReview(ctx, input, nil, false)
}

// Scheduled retries already hold a live provider snapshot under the PR lock.
// Reuse that authority instead of invoking the pool-backed mirror synchronizer
// from inside the admission transaction. Legacy callers retain their refresh.
func (s *Service) retryReview(ctx context.Context, input RetryReviewInput, currentSnapshot *ghservice.CodeReviewPullRequestSnapshot, prOverride bool) (RetryReviewResult, error) {
	if input.OrgID == uuid.Nil || input.SessionID == uuid.Nil {
		return RetryReviewResult{}, fmt.Errorf("org_id and session_id are required")
	}
	if s.pullRequests == nil || (currentSnapshot == nil && s.pullRequestSyncer == nil) {
		return RetryReviewResult{}, fmt.Errorf("code review retry dependencies are unavailable")
	}

	failed, err := s.metadata.GetBySessionID(ctx, input.OrgID, input.SessionID)
	if err != nil {
		return RetryReviewResult{}, fmt.Errorf("load code review retry source: %w", err)
	}
	if err := validateRetrySource(failed); err != nil {
		return RetryReviewResult{}, err
	}
	approved, err := s.metadata.HasApprovedByPullRequest(ctx, input.OrgID, failed.PullRequestID)
	if err != nil {
		return RetryReviewResult{}, fmt.Errorf("check prior code review approval before retry: %w", err)
	}
	if approved {
		return RetryReviewResult{}, &RetryReviewConflictError{
			Code: RetryReviewConflictCompleted, Message: "This pull request already has a completed approval.",
		}
	}
	if err := s.ensureLatestRetrySource(ctx, failed); err != nil {
		return RetryReviewResult{}, err
	}

	if currentSnapshot == nil {
		syncCtx := ghservice.WithPullRequestSyncReason(ctx, ghservice.PullRequestSyncReasonCodeReview)
		if err := s.pullRequestSyncer.SyncPullRequestState(syncCtx, input.OrgID, failed.PullRequestID); err != nil && !errors.Is(err, ghservice.ErrPullRequestMergeabilityPending) {
			return RetryReviewResult{}, fmt.Errorf("refresh pull request before code review retry: %w", err)
		}
	}
	pr, err := s.pullRequests.GetByID(ctx, input.OrgID, failed.PullRequestID)
	if err != nil {
		return RetryReviewResult{}, fmt.Errorf("load refreshed pull request before code review retry: %w", err)
	}
	open := pr.Status == models.PullRequestStatusOpen
	if currentSnapshot != nil {
		open = currentSnapshot.State == "open"
	}
	if !open {
		return RetryReviewResult{}, &RetryReviewConflictError{
			Code: RetryReviewConflictPRClosed, Message: "This pull request is no longer open.",
		}
	}
	var currentHead, currentBase, currentBaseRef string
	if currentSnapshot != nil {
		currentHead, currentBase = strings.TrimSpace(currentSnapshot.HeadSHA), strings.TrimSpace(currentSnapshot.BaseSHA)
		currentBaseRef = currentSnapshot.BaseRef
	} else {
		health, err := s.pullRequests.GetHealthCurrent(ctx, input.OrgID, failed.PullRequestID)
		if err != nil {
			return RetryReviewResult{}, fmt.Errorf("load refreshed pull request head before code review retry: %w", err)
		}
		currentHead, currentBase = strings.TrimSpace(health.HeadSHA), strings.TrimSpace(health.BaseSHA)
	}
	if currentHead == "" || currentHead != strings.TrimSpace(failed.HeadSHA) {
		return RetryReviewResult{}, &RetryReviewConflictError{
			Code: RetryReviewConflictHeadChanged, Message: "The pull request head changed; wait for or request a review of the current commit.",
		}
	}
	if err := s.ensureLatestRetrySource(ctx, failed); err != nil {
		return RetryReviewResult{}, err
	}

	priorSession, err := s.sessions.GetByID(ctx, input.OrgID, failed.SessionID)
	if err != nil {
		return RetryReviewResult{}, fmt.Errorf("load failed code review session: %w", err)
	}
	requested := ReviewRequestedInput{
		OrgID:             input.OrgID,
		RepositoryID:      failed.RepositoryID,
		PullRequestID:     failed.PullRequestID,
		GitHubRepo:        pr.GitHubRepo,
		GitHubPRNumber:    pr.GitHubPRNumber,
		GitHubPRURL:       pr.GitHubPRURL,
		PullRequestTitle:  pr.Title,
		PullRequestAuthor: codeReviewRevisionContextString(priorSession.RevisionContext, "pull_request_author"),
		BaseSHA:           currentBase,
		BaseRef:           currentBaseRef,
		HeadSHA:           currentHead,
		FromFork:          failed.FromFork,
		RequestedLogin:    codeReviewRevisionContextString(priorSession.RevisionContext, "requested_reviewer_login"),
		RequestedTeam:     codeReviewRevisionContextString(priorSession.RevisionContext, "requested_team_slug"),
		RequestContext:    codeReviewRevisionRequestContext(priorSession.RevisionContext),
	}
	if prOverride {
		policy, err := s.policies.ResolvePolicy(ctx, input.OrgID)
		if err != nil {
			return RetryReviewResult{}, err
		}
		prOverride = policy.Config.RiskPolicy.AllowSizeLimitOverride
	}
	requested.RequestContext = resolvePRSizeLimitOverride(requested.RequestContext, prOverride,
		ghservice.CodeReviewPullRequestSnapshot{HeadSHA: currentHead, BaseSHA: currentBase, BaseRef: currentBaseRef})
	submitted := failed
	if submitted.GitHubReviewID == nil {
		submitted, err = s.metadata.GetLatestSubmittedByPullRequest(ctx, input.OrgID, failed.PullRequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return RetryReviewResult{}, fmt.Errorf("load submitted code review before retry: %w", err)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			submitted = models.CodeReviewSessionMetadata{}
		}
	}
	started, err := s.startReview(ctx, requested, reviewStartOptions{
		triggerSource:           failed.TriggerSource,
		previousOutputKey:       submitted.ReviewOutputKey,
		previousReviewDecision:  submitted.Decision,
		previousReviewDecidedAt: submitted.CompletedAt,
		previousReviewBody:      submitted.FinalReviewBody,
		existingGitHubReviewID:  submitted.GitHubReviewID,
		existingGitHubReviewURL: submitted.GitHubReviewURL,
	})
	if err != nil {
		if started.SessionID != uuid.Nil {
			if linkErr := s.linkRetryReplacement(ctx, failed, started.SessionID); linkErr != nil {
				return retryReviewResult(failed.SessionID, started), errors.Join(err, linkErr)
			}
			return retryReviewResult(failed.SessionID, started), err
		}
		return RetryReviewResult{}, err
	}
	if started.IgnoredReason == "policy_disabled" {
		return RetryReviewResult{}, &RetryReviewConflictError{
			Code: RetryReviewConflictPolicyOff, Message: "Code review is disabled by the current policy.",
		}
	}
	if started.Deferred && started.SessionID == uuid.Nil {
		return RetryReviewResult{}, &RetryReviewConflictError{Code: RetryReviewConflictCapacity, Message: "Review capacity is temporarily unavailable. Retry when a sandbox is available."}
	}
	if !started.Processed || started.SessionID == uuid.Nil {
		return RetryReviewResult{}, fmt.Errorf("code review retry did not create a replacement attempt")
	}
	if !started.DispatchConfirmed {
		return RetryReviewResult{}, &RetryReviewConflictError{
			Code: RetryReviewConflictNewerAttempt, Message: "A replacement attempt is still being queued.",
		}
	}
	if err := s.linkRetryReplacement(ctx, failed, started.SessionID); err != nil {
		return RetryReviewResult{}, err
	}
	return retryReviewResult(failed.SessionID, started), nil
}

func (s *Service) linkRetryReplacement(ctx context.Context, failed models.CodeReviewSessionMetadata, replacementSessionID uuid.UUID) error {
	if _, err := s.metadata.MarkSupersededBy(ctx, failed.OrgID, failed.SessionID, replacementSessionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			current, getErr := s.metadata.GetBySessionID(ctx, failed.OrgID, failed.SessionID)
			if getErr == nil && current.SupersededBySessionID != nil && *current.SupersededBySessionID == replacementSessionID {
				return nil
			}
			return &RetryReviewConflictError{
				Code: RetryReviewConflictSuperseded, Message: "This failed review already has a replacement attempt.",
			}
		}
		return fmt.Errorf("link failed code review to replacement: %w", err)
	}
	return nil
}

func validateRetrySource(metadata models.CodeReviewSessionMetadata) error {
	if metadata.Status == models.CodeReviewSessionStatusCompleted {
		return &RetryReviewConflictError{Code: RetryReviewConflictCompleted, Message: "Completed code reviews cannot be retried."}
	}
	if metadata.SupersededBySessionID != nil {
		return &RetryReviewConflictError{Code: RetryReviewConflictSuperseded, Message: "This failed review already has a replacement attempt."}
	}
	if metadata.Status != models.CodeReviewSessionStatusFailed || !metadata.RetryableFailure {
		return &RetryReviewConflictError{Code: RetryReviewConflictNotRetryable, Message: "Only terminal retryable code review failures can be retried."}
	}
	return nil
}

func (s *Service) ensureLatestRetrySource(ctx context.Context, source models.CodeReviewSessionMetadata) error {
	latest, err := s.metadata.GetLatestByPullRequest(ctx, source.OrgID, source.PullRequestID)
	if err != nil {
		return fmt.Errorf("load latest code review attempt: %w", err)
	}
	if latest.SessionID == source.SessionID {
		return nil
	}
	if latest.Status == models.CodeReviewSessionStatusQueued || latest.Status == models.CodeReviewSessionStatusRunning {
		outputKey := strings.TrimSpace(latest.ReviewOutputKey)
		active, activeErr := s.jobs.HasActiveByDedupeKey(ctx, source.OrgID, "agent", "code_review:"+outputKey)
		if activeErr != nil {
			return fmt.Errorf("check newer code review dispatch: %w", activeErr)
		}
		if !active && (latest.CreatedAt.IsZero() || time.Since(latest.CreatedAt) >= codeReviewJobEnqueueGracePeriod) {
			const reason = "code review replacement job was not queued"
			failed, failErr := s.metadata.FailReviewWithStatus(ctx, source.OrgID, db.FailCodeReviewParams{
				SessionID: latest.SessionID,
				Reason:    reason,
				Code:      models.CodeReviewStatusCodeWorkerFailed,
				Message:   "The replacement review was not queued. Retry this attempt to continue.",
				Retryable: true,
			})
			if failErr != nil && !errors.Is(failErr, pgx.ErrNoRows) {
				return fmt.Errorf("recover unqueued code review replacement: %w", failErr)
			}
			if failErr == nil {
				s.reconcileStrandedSession(ctx, source.OrgID, failed.SessionID, reason)
				if linkErr := s.linkRetryReplacement(ctx, source, failed.SessionID); linkErr != nil {
					return linkErr
				}
			}
		}
	}
	return &RetryReviewConflictError{Code: RetryReviewConflictNewerAttempt, Message: "A newer code review attempt already exists."}
}

func retryReviewResult(previousSessionID uuid.UUID, started ReviewRequestedResult) RetryReviewResult {
	return RetryReviewResult{
		PreviousSessionID: previousSessionID,
		SessionID:         started.SessionID,
		MetadataID:        started.MetadataID,
		JobID:             started.JobID,
	}
}

func (s *Service) HandleReviewRequested(ctx context.Context, input ReviewRequestedInput) (ReviewRequestedResult, error) {
	source, ok, err := s.validateAndMatchReviewRequest(ctx, input)
	if err != nil {
		return ReviewRequestedResult{}, err
	}
	if !ok {
		return ReviewRequestedResult{IgnoredReason: "reviewer_not_configured"}, nil
	}
	return s.handleExplicitReviewRequest(ctx, input, source, explicitReviewRequestChangeReason, explicitReviewRequestChangeKey(input.DeliveryID))
}

// HandleReviewMentioned starts a fresh explicit assessment when a PR issue
// comment mentions the configured GitHub reviewer team. The repository owner
// must match the mentioned organization so an identically named team in a
// different organization cannot trigger a review.
func (s *Service) HandleReviewMentioned(ctx context.Context, input ReviewMentionedInput) (ReviewRequestedResult, error) {
	team, _, matched, err := s.matchReviewMention(
		ctx,
		input.OrgID,
		input.RepositoryID,
		input.GitHubRepo,
		input.CommentBody,
	)
	if err != nil {
		return ReviewRequestedResult{}, err
	}
	if !matched {
		return ReviewRequestedResult{IgnoredReason: "reviewer_not_mentioned"}, nil
	}
	requested := input.ReviewRequestedInput
	requested.RequestedLogin = ""
	requested.RequestedTeam = team
	requested.RequestContext = normalizeReviewRequestContext(&ReviewRequestContext{
		Source:      "issue_comment",
		AuthorLogin: input.CommentAuthor,
		Body:        input.CommentBody,
		URL:         input.CommentURL,
	})
	source, stillMatched, err := s.validateAndMatchReviewRequest(ctx, requested)
	if err != nil {
		return ReviewRequestedResult{}, err
	}
	if !stillMatched {
		return ReviewRequestedResult{IgnoredReason: "reviewer_not_mentioned"}, nil
	}
	requestKey := strings.TrimSpace(requested.DeliveryID)
	if requestKey == "" && input.CommentID > 0 {
		requestKey = fmt.Sprintf("issue_comment:%d", input.CommentID)
		requested.DeliveryID = requestKey
	}
	if s.scheduling != nil && s.scheduling.rechecksEnabled && requestKey != "" {
		// A bare team mention carries no new review objection. All accompanying
		// prose stays substantive and is included in the request digest.
		context := requested.RequestContext
		owner, _, _ := strings.Cut(strings.TrimSpace(input.GitHubRepo), "/")
		if strings.EqualFold(strings.TrimSpace(input.CommentBody), "@"+owner+"/"+team) {
			context = nil
		}
		requestID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("code-review-mention:"+requestKey))
		admitted, err := s.RequestScheduledReview(ctx, ScheduleRequestInput{
			OrgID: input.OrgID, PullRequestID: input.PullRequestID, RequestID: requestID,
			Mode: models.CodeReviewRecheck, RequestContext: context, TriggerSource: source,
		})
		if errors.Is(err, ErrRecheckUnavailable) {
			return ReviewRequestedResult{Processed: true, TriggerSource: source, IgnoredReason: "recheck_evidence_unavailable"}, nil
		}
		if err != nil {
			return ReviewRequestedResult{}, err
		}
		result := ReviewRequestedResult{Processed: true, TriggerSource: source, Reused: admitted.Disposition == models.CodeReviewRequestReused || admitted.Disposition == models.CodeReviewRequestJoined, Deferred: admitted.Disposition == models.CodeReviewRequestQueued || admitted.Disposition == models.CodeReviewRequestJoined}
		if admitted.SessionID != nil {
			result.SessionID = *admitted.SessionID
		}
		return result, nil
	}
	return s.handleExplicitReviewRequest(
		ctx,
		requested,
		source,
		commentMentionChangeReason,
		"issue_comment_mentioned:"+requestKey,
	)
}

// MatchesReviewMention reports whether a PR conversation comment mentions the
// configured reviewer team for the repository.
func (s *Service) MatchesReviewMention(ctx context.Context, orgID, repositoryID uuid.UUID, githubRepo, body string) (bool, error) {
	_, _, matched, err := s.matchReviewMention(ctx, orgID, repositoryID, githubRepo, body)
	return matched, err
}

func (s *Service) matchReviewMention(
	ctx context.Context,
	orgID uuid.UUID,
	repositoryID uuid.UUID,
	githubRepo string,
	body string,
) (string, models.CodeReviewTriggerSource, bool, error) {
	if orgID == uuid.Nil || repositoryID == uuid.Nil {
		return "", "", false, fmt.Errorf("org_id and repository_id are required")
	}
	repositoryOwner, _, ok := strings.Cut(strings.TrimSpace(githubRepo), "/")
	if !ok || repositoryOwner == "" {
		return "", "", false, fmt.Errorf("github_repo must use owner/name format")
	}
	for _, mention := range githubTeamMentions(body) {
		if !strings.EqualFold(repositoryOwner, mention.Owner) {
			continue
		}
		source, matched, err := s.matchRequestedReviewer(ctx, ReviewRequestedInput{
			OrgID: orgID, RepositoryID: repositoryID, RequestedTeam: mention.Team,
		})
		if err != nil {
			return "", "", false, err
		}
		if matched {
			return mention.Team, source, true, nil
		}
	}
	return "", "", false, nil
}

func (s *Service) validateAndMatchReviewRequest(ctx context.Context, input ReviewRequestedInput) (models.CodeReviewTriggerSource, bool, error) {
	if input.OrgID == uuid.Nil || input.RepositoryID == uuid.Nil || input.PullRequestID == uuid.Nil {
		return "", false, fmt.Errorf("org_id, repository_id, and pull_request_id are required")
	}
	if strings.TrimSpace(input.HeadSHA) == "" {
		return "", false, fmt.Errorf("head_sha is required")
	}
	source, ok, err := s.matchRequestedReviewer(ctx, input)
	if err != nil {
		return "", false, err
	}
	return source, ok, nil
}

func (s *Service) handleExplicitReviewRequest(
	ctx context.Context,
	input ReviewRequestedInput,
	source models.CodeReviewTriggerSource,
	changeReason string,
	changeKey string,
) (ReviewRequestedResult, error) {
	if s.SchedulingEnabled() {
		return s.scheduleReview(ctx, ReviewChangedInput{
			OrgID: input.OrgID, RepositoryID: input.RepositoryID, PullRequestID: input.PullRequestID,
			GitHubRepo: input.GitHubRepo, GitHubPRNumber: input.GitHubPRNumber, GitHubPRURL: input.GitHubPRURL,
			PullRequestTitle: input.PullRequestTitle, PullRequestAuthor: input.PullRequestAuthor,
			HeadSHA: input.HeadSHA, BaseSHA: input.BaseSHA, FromFork: input.FromFork,
			ExplicitRequest: true, GitHubDeliveryID: input.DeliveryID, RequestContext: normalizeReviewRequestContext(input.RequestContext),
			RequestedReviewerLogin: input.RequestedLogin, RequestedTeamSlug: input.RequestedTeam, TriggerSource: source, ChangeReason: changeReason,
		}, models.CodeReviewReviewNow, false, nil)
	}
	input.RequestContext = normalizeReviewRequestContext(input.RequestContext)
	// A reviewer-picker request or configured-team mention is intentional even
	// after approval; approval is only the terminal gate for automatic changes.
	deliveryID := strings.TrimSpace(input.DeliveryID)
	if deliveryID == "" {
		s.logger.Warn().
			Str("org_id", input.OrgID.String()).
			Str("pull_request_id", input.PullRequestID.String()).
			Msg("code review request is missing GitHub delivery identity; preserving same-head reuse behavior")
		return s.startReview(ctx, input, reviewStartOptions{triggerSource: source})
	}
	if strings.TrimSpace(changeKey) == "" {
		changeKey = explicitReviewRequestChangeKey(deliveryID)
	}

	submitted, err := s.metadata.GetLatestSubmittedByPullRequest(ctx, input.OrgID, input.PullRequestID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ReviewRequestedResult{}, fmt.Errorf("load submitted code review before explicit rerequest: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		submitted = models.CodeReviewSessionMetadata{}
	}
	// A policy-independent delivery key distinguishes an intentional rerequest
	// from a GitHub redelivery. If another assessment is active, startReview
	// returns Deferred and the durable starter below serializes this request.
	result, err := s.startReview(ctx, input, reviewStartOptions{
		triggerSource:           source,
		forceReassessment:       true,
		changeKey:               changeKey,
		changeReason:            changeReason,
		previousOutputKey:       submitted.ReviewOutputKey,
		previousReviewDecision:  submitted.Decision,
		previousReviewDecidedAt: submitted.CompletedAt,
		previousReviewBody:      submitted.FinalReviewBody,
		existingGitHubReviewID:  submitted.GitHubReviewID,
		existingGitHubReviewURL: submitted.GitHubReviewURL,
	})
	if err != nil || !result.Deferred {
		return result, err
	}

	queued, err := s.QueueReviewChanged(ctx, ReviewChangedInput{
		OrgID:                  input.OrgID,
		RepositoryID:           input.RepositoryID,
		PullRequestID:          input.PullRequestID,
		GitHubRepo:             input.GitHubRepo,
		GitHubPRNumber:         input.GitHubPRNumber,
		GitHubPRURL:            input.GitHubPRURL,
		PullRequestTitle:       input.PullRequestTitle,
		PullRequestAuthor:      input.PullRequestAuthor,
		BaseSHA:                input.BaseSHA,
		HeadSHA:                input.HeadSHA,
		FromFork:               input.FromFork,
		ChangeKey:              changeKey,
		ChangeReason:           changeReason,
		GitHubDeliveryID:       deliveryID,
		RequestedReviewerLogin: input.RequestedLogin,
		RequestedTeamSlug:      input.RequestedTeam,
		RequestContext:         input.RequestContext,
		ExplicitRequest:        true,
		TriggerSource:          source,
	})
	if err != nil || !queued.Processed {
		queued.TriggerSource = source
		return queued, err
	}
	queued.Reused = result.Reused
	queued.Deferred = true
	queued.SessionID = result.SessionID
	queued.MetadataID = result.MetadataID
	queued.TriggerSource = source
	return queued, nil
}

// QueueReviewChanged durably records a pass-relevant webhook change. Automatic
// head changes wait for a quiet window; explicit requests remain immediate.
// After the replacement job is durable, automatic head changes mark older
// assessments stale and stop their agent threads immediately.
func (s *Service) QueueReviewChanged(ctx context.Context, input ReviewChangedInput) (ReviewRequestedResult, error) {
	if s.SchedulingEnabled() && input.TriggeringDisputeID == nil && input.ReviewRequestDisputeID == nil {
		mode := models.CodeReviewEnsureCurrent
		if input.ExplicitRequest {
			mode = models.CodeReviewReviewNow
		}
		return s.scheduleReview(ctx, input, mode, input.TriggeringDisputeID != nil, nil)
	}
	if input.OrgID == uuid.Nil || input.RepositoryID == uuid.Nil || input.PullRequestID == uuid.Nil {
		return ReviewRequestedResult{}, fmt.Errorf("org_id, repository_id, and pull_request_id are required")
	}
	if strings.TrimSpace(input.HeadSHA) == "" {
		return ReviewRequestedResult{}, fmt.Errorf("head_sha is required")
	}
	if strings.TrimSpace(input.ChangeKey) == "" {
		return ReviewRequestedResult{}, fmt.Errorf("change_key is required")
	}
	approved, err := s.metadata.HasApprovedByPullRequest(ctx, input.OrgID, input.PullRequestID)
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("check prior code review approval before queueing reassessment: %w", err)
	}
	if approved && !reviewAdmissionIsExplicit(input) {
		return ReviewRequestedResult{IgnoredReason: "already_approved"}, nil
	}
	latest, err := s.metadata.GetLatestByPullRequest(ctx, input.OrgID, input.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReviewRequestedResult{IgnoredReason: "review_not_previously_requested"}, nil
	}
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("load current code review before queueing reassessment: %w", err)
	}
	if !input.ExplicitRequest && strings.EqualFold(strings.TrimSpace(latest.HeadSHA), strings.TrimSpace(input.HeadSHA)) {
		switch latest.Status {
		case models.CodeReviewSessionStatusQueued, models.CodeReviewSessionStatusRunning, models.CodeReviewSessionStatusCompleted:
			result := reusedReviewRequestedResult(latest, latest.TriggerSource)
			result.IgnoredReason = "change_already_reassessed"
			return result, nil
		}
	}
	if input.ChangeReason != captureIdentityChangeReason {
		input.PriorSessionID = latest.SessionID
	}
	dedupeKey := fmt.Sprintf("code_review_reassessment:%s:%s", input.PullRequestID, strings.TrimSpace(input.ChangeKey))
	var runAt *time.Time
	if !input.ExplicitRequest {
		debouncedUntil := time.Now().UTC().Add(s.reassessmentDebounce())
		runAt = &debouncedUntil
	}
	jobID, err := s.jobs.EnqueueWithOpts(ctx, input.OrgID, db.EnqueueOpts{
		Queue:       "agent",
		JobType:     models.JobTypeStartCodeReviewReassessment,
		Payload:     input,
		Priority:    5,
		DedupeKey:   &dedupeKey,
		RunAt:       runAt,
		MaxAttempts: codeReviewJobMaxAttempts,
	})
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("enqueue code review reassessment starter: %w", err)
	}
	result := ReviewRequestedResult{Processed: true, JobID: jobID}
	if input.ExplicitRequest {
		return result, nil
	}
	superseded, err := s.metadata.MarkStaleForPullRequestExceptHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, nil)
	if err != nil {
		return result, fmt.Errorf("mark superseded code reviews stale: %w", err)
	}
	if s.threadCanceller == nil {
		return result, nil
	}
	supersededSessionIDs := make([]uuid.UUID, 0, len(superseded))
	seenSessionIDs := make(map[uuid.UUID]struct{}, len(superseded))
	for _, review := range superseded {
		if review.SessionID == uuid.Nil {
			continue
		}
		if _, exists := seenSessionIDs[review.SessionID]; exists {
			continue
		}
		seenSessionIDs[review.SessionID] = struct{}{}
		supersededSessionIDs = append(supersededSessionIDs, review.SessionID)
	}
	if len(supersededSessionIDs) == 0 {
		return result, nil
	}
	cancelled, cancelErr := s.threadCanceller.CancelActiveThreads(ctx, input.OrgID, supersededSessionIDs)
	if cancelErr != nil {
		return result, fmt.Errorf("cancel superseded code review threads: %w", cancelErr)
	}
	encodedSessionIDs := make([]string, 0, len(supersededSessionIDs))
	for _, sessionID := range supersededSessionIDs {
		encodedSessionIDs = append(encodedSessionIDs, sessionID.String())
	}
	s.logger.Info().
		Str("org_id", input.OrgID.String()).
		Str("pull_request_id", input.PullRequestID.String()).
		Strs("session_ids", encodedSessionIDs).
		Str("current_head", input.HeadSHA).
		Int("threads_cancelled", cancelled).
		Msg("cancelled superseded code review")
	return result, nil
}

func (s *Service) reassessmentDebounce() time.Duration {
	if s.cfg.ReassessmentDebounce > 0 {
		return s.cfg.ReassessmentDebounce
	}
	return defaultReassessmentDebounce
}

// HandleReviewChanged recomputes the recommendation for a PR that previously
// requested 143 Code Reviewer. PRs without review history are intentionally
// ignored so ordinary repository webhook traffic does not become always-on
// code review. Automatic reassessment stops after the reviewer approves the PR,
// while explicit requests may intentionally start another assessment.
func (s *Service) HandleReviewChanged(ctx context.Context, input ReviewChangedInput) (ReviewRequestedResult, error) {
	if s.SchedulingEnabled() {
		return s.handleSerializedReviewChanged(ctx, input)
	}
	if input.OrgID == uuid.Nil || input.RepositoryID == uuid.Nil || input.PullRequestID == uuid.Nil {
		return ReviewRequestedResult{}, fmt.Errorf("org_id, repository_id, and pull_request_id are required")
	}
	if strings.TrimSpace(input.HeadSHA) == "" {
		return ReviewRequestedResult{}, fmt.Errorf("head_sha is required")
	}
	if input.TriggerSource != "" {
		if err := input.TriggerSource.Validate(); err != nil {
			return ReviewRequestedResult{}, fmt.Errorf("validate trigger_source: %w", err)
		}
	}
	if input.ChangeReason == captureIdentityChangeReason {
		parent, err := s.sessions.GetByID(ctx, input.OrgID, input.PriorSessionID)
		if err != nil {
			return ReviewRequestedResult{}, fmt.Errorf("load capture replacement parent cancellation: %w", err)
		}
		if parent.Status == models.SessionStatusCancelled {
			return ReviewRequestedResult{Processed: true, IgnoredReason: "cancelled"}, nil
		}
	}
	approved, err := s.metadata.HasApprovedByPullRequest(ctx, input.OrgID, input.PullRequestID)
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("check prior code review approval before reassessment: %w", err)
	}
	if approved && !reviewAdmissionIsExplicit(input) {
		return ReviewRequestedResult{IgnoredReason: "already_approved"}, nil
	}
	latest, err := s.metadata.GetLatestByPullRequest(ctx, input.OrgID, input.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReviewRequestedResult{IgnoredReason: "review_not_previously_requested"}, nil
	}
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("load latest code review for reassessment: %w", err)
	}
	if input.PriorSessionID != uuid.Nil && latest.SessionID != input.PriorSessionID && !input.ExplicitRequest {
		switch latest.Status {
		case models.CodeReviewSessionStatusQueued, models.CodeReviewSessionStatusRunning, models.CodeReviewSessionStatusCompleted:
			return ReviewRequestedResult{
				Processed: true, Reused: true, SessionID: latest.SessionID, MetadataID: latest.ID,
				TriggerSource: latest.TriggerSource, IgnoredReason: "change_already_reassessed",
			}, nil
		}
	}
	if strings.TrimSpace(input.PullRequestAuthor) == "" {
		priorSession, sessionErr := s.sessions.GetByID(ctx, input.OrgID, latest.SessionID)
		if sessionErr != nil {
			return ReviewRequestedResult{}, fmt.Errorf("load prior code review session for reassessment: %w", sessionErr)
		}
		input.PullRequestAuthor = codeReviewRevisionContextString(priorSession.RevisionContext, "pull_request_author")
	}
	input.FromFork = input.FromFork || latest.FromFork
	submitted := latest
	if submitted.GitHubReviewID == nil {
		submitted, err = s.metadata.GetLatestSubmittedByPullRequest(ctx, input.OrgID, input.PullRequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ReviewRequestedResult{}, fmt.Errorf("load submitted code review for reassessment: %w", err)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			submitted = models.CodeReviewSessionMetadata{}
		}
	}
	requested := ReviewRequestedInput{
		OrgID:             input.OrgID,
		RepositoryID:      input.RepositoryID,
		PullRequestID:     input.PullRequestID,
		GitHubRepo:        input.GitHubRepo,
		GitHubPRNumber:    input.GitHubPRNumber,
		GitHubPRURL:       input.GitHubPRURL,
		PullRequestTitle:  input.PullRequestTitle,
		PullRequestAuthor: input.PullRequestAuthor,
		BaseSHA:           input.BaseSHA,
		BaseRef:           input.BaseRef,
		HeadSHA:           input.HeadSHA,
		FromFork:          input.FromFork,
		RequestedLogin:    input.RequestedReviewerLogin,
		RequestedTeam:     input.RequestedTeamSlug,
		DeliveryID:        input.GitHubDeliveryID,
		RequestContext:    input.RequestContext,
	}
	triggerSource := latest.TriggerSource
	if input.TriggerSource != "" {
		triggerSource = input.TriggerSource
	}
	return s.startReview(ctx, requested, reviewStartOptions{
		automaticRecovery:       input.AutomaticRecovery,
		triggerSource:           triggerSource,
		forceReassessment:       true,
		changeKey:               input.ChangeKey,
		changeReason:            input.ChangeReason,
		previousOutputKey:       submitted.ReviewOutputKey,
		previousReviewDecision:  submitted.Decision,
		previousReviewDecidedAt: submitted.CompletedAt,
		previousReviewBody:      submitted.FinalReviewBody,
		existingGitHubReviewID:  submitted.GitHubReviewID,
		existingGitHubReviewURL: submitted.GitHubReviewURL,
		triggeringDisputeID:     input.TriggeringDisputeID,
	})
}

func codeReviewRevisionContextString(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return ""
	}
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

func codeReviewRevisionRequestContext(raw json.RawMessage) *ReviewRequestContext {
	if len(raw) == 0 {
		return nil
	}
	var values struct {
		RequestContext *ReviewRequestContext `json:"request_context"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	return normalizeReviewRequestContext(values.RequestContext)
}

func (s *Service) startReview(ctx context.Context, input ReviewRequestedInput, opts reviewStartOptions) (ReviewRequestedResult, error) {
	source := opts.triggerSource
	explicitOutputRoot := ""
	outputKey := ""
	if opts.forceReassessment && strings.TrimSpace(input.DeliveryID) != "" {
		explicitOutputRoot = explicitReviewRequestOutputKey(input.PullRequestID, input.DeliveryID)
		outputKey = explicitOutputRoot
		for {
			existing, existingErr := s.metadata.GetByOutputKey(ctx, input.OrgID, outputKey)
			if errors.Is(existingErr, pgx.ErrNoRows) {
				break
			}
			if existingErr != nil {
				return ReviewRequestedResult{}, fmt.Errorf("lookup explicit code review request by output key: %w", existingErr)
			}
			if !codeReviewAttemptNeverDispatched(existing) {
				return reusedReviewRequestedResult(existing, source), nil
			}
			// The delivery is reserved by an immutable attempt whose worker job
			// never reached the queue. Advance from the delivery root using that
			// failed row's identity so concurrent redeliveries converge on one
			// replacement without making policy or head part of delivery identity.
			outputKey = retryOutputKey(explicitOutputRoot, existing.ID)
		}
	}

	resolved, err := s.policies.ResolvePolicy(ctx, input.OrgID)
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("resolve code review policy: %w", err)
	}
	policy := resolved.Policy
	if policy == nil {
		record, err := s.policies.SavePolicy(ctx, input.OrgID, resolved.Config, nil)
		if err != nil {
			return ReviewRequestedResult{}, fmt.Errorf("materialize default code review policy: %w", err)
		}
		policy = &record
	}
	if !resolved.Config.Enabled {
		return ReviewRequestedResult{IgnoredReason: "policy_disabled", TriggerSource: source}, nil
	}
	if outputKey == "" {
		outputKey = StableOutputKey(input.PullRequestID, input.HeadSHA, policy.ID, policy.Version)
	}
	if explicitOutputRoot == "" && opts.forceReassessment && strings.TrimSpace(opts.changeKey) != "" {
		outputKey = reassessmentOutputKey(outputKey, opts.changeKey)
		existing, existingErr := s.metadata.GetByOutputKey(ctx, input.OrgID, outputKey)
		if existingErr == nil {
			return reusedReviewRequestedResult(existing, source), nil
		}
		if !errors.Is(existingErr, pgx.ErrNoRows) {
			return ReviewRequestedResult{}, fmt.Errorf("lookup code review reassessment by output key: %w", existingErr)
		}
	}
	latest, err := s.metadata.GetLatestByPullRequestHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, policy.ID)
	if err == nil {
	resolveLatest:
		for {
			switch latest.Status {
			case models.CodeReviewSessionStatusCompleted:
				if !opts.forceReassessment {
					return reusedReviewRequestedResult(latest, source), nil
				}
				break resolveLatest
			case models.CodeReviewSessionStatusQueued, models.CodeReviewSessionStatusRunning:
				activeOutputKey := strings.TrimSpace(latest.ReviewOutputKey)
				if activeOutputKey == "" {
					activeOutputKey = outputKey
				}
				active, activeErr := s.jobs.HasActiveByDedupeKey(ctx, input.OrgID, "agent", "code_review:"+activeOutputKey)
				if activeErr != nil {
					return ReviewRequestedResult{}, fmt.Errorf("lookup active code review job: %w", activeErr)
				}
				if active {
					result := reusedReviewRequestedResult(latest, source)
					result.Deferred = opts.forceReassessment
					result.DispatchConfirmed = true
					return result, nil
				}
				if !latest.CreatedAt.IsZero() && time.Since(latest.CreatedAt) < codeReviewJobEnqueueGracePeriod {
					result := reusedReviewRequestedResult(latest, source)
					result.Deferred = opts.forceReassessment
					return result, nil
				}

				const reason = "code review job is no longer active; replaced by a new reviewer request"
				failed, failErr := s.metadata.FailReview(ctx, input.OrgID, latest.SessionID, reason)
				if errors.Is(failErr, pgx.ErrNoRows) {
					// Another request changed the latest attempt after our lookup.
					// Re-run the complete state check so a newly queued winner gets
					// the active-job and enqueue-grace protections above.
					latest, failErr = s.metadata.GetLatestByPullRequestHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, policy.ID)
					if failErr != nil {
						return ReviewRequestedResult{}, fmt.Errorf("reload code review after concurrent takeover: %w", failErr)
					}
					continue
				}
				if failErr != nil {
					return ReviewRequestedResult{}, fmt.Errorf("fail stranded code review: %w", failErr)
				}
				s.reconcileStrandedSession(ctx, input.OrgID, failed.SessionID, reason)
				latest = failed
				break resolveLatest
			case models.CodeReviewSessionStatusFailed, models.CodeReviewSessionStatusStale, models.CodeReviewSessionStatusCancelled:
				// A reviewer rerequest is an explicit request for another attempt.
				// Derive the next key from the latest terminal row so concurrent
				// rerequests collapse onto the same replacement attempt.
				break resolveLatest
			default:
				return ReviewRequestedResult{}, fmt.Errorf("unsupported existing code review status %q", latest.Status)
			}
		}
		if !opts.forceReassessment || strings.TrimSpace(opts.changeKey) == "" {
			outputKey = retryOutputKey(outputKey, latest.ID)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ReviewRequestedResult{}, fmt.Errorf("lookup latest code review: %w", err)
	}

	if s.sandboxAdmission {
		if s.admissionTx == nil {
			return ReviewRequestedResult{}, fmt.Errorf("review sandbox admission requires a scheduling transaction")
		}
		available, err := s.reviewAdmissionAvailable(ctx, s.admissionTx, input.OrgID, uuid.Nil)
		if err != nil {
			return ReviewRequestedResult{}, err
		}
		if !available {
			return ReviewRequestedResult{Processed: true, Deferred: true, TriggerSource: source, IgnoredReason: "sandbox_capacity"}, nil
		}
	}
	requestContext := reviewRequestContextForComparison(input.RequestContext, input.HeadSHA, input.BaseSHA, input.BaseRef)
	title := fmt.Sprintf("Code review for %s#%d", input.GitHubRepo, input.GitHubPRNumber)
	modelOverride := resolved.Config.AgentRoster.OrchestratorModel
	reasoningEffort := resolved.Config.AgentRoster.ReasoningEffort
	revisionValues := map[string]any{
		"kind":                     "code_review",
		"github_repo":              input.GitHubRepo,
		"github_pr_number":         input.GitHubPRNumber,
		"github_pr_url":            input.GitHubPRURL,
		"pull_request_title":       input.PullRequestTitle,
		"pull_request_author":      input.PullRequestAuthor,
		"base_sha":                 input.BaseSHA,
		"base_ref":                 input.BaseRef,
		"head_sha":                 input.HeadSHA,
		"from_fork":                input.FromFork,
		"requested_reviewer_login": strings.TrimSpace(input.RequestedLogin),
		"requested_team_slug":      strings.TrimSpace(input.RequestedTeam),
		"policy_id":                policy.ID,
		"policy_version":           policy.Version,
		"trigger_source":           source,
		"change_reason":            strings.TrimSpace(opts.changeReason),
		"change_key":               strings.TrimSpace(opts.changeKey),
		"github_delivery_id":       strings.TrimSpace(input.DeliveryID),
		"request_context":          requestContext,
		"triggering_dispute_id":    opts.triggeringDisputeID,
	}
	if opts.changeReason == captureIdentityChangeReason {
		revisionValues["capture_identity_automatic"] = opts.automaticRecovery
	}
	revisionContext, err := json.Marshal(revisionValues)
	if err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("marshal code review revision context: %w", err)
	}
	session := &models.Session{
		OrgID:            input.OrgID,
		Origin:           models.SessionOriginCodeReview,
		InteractionMode:  models.SessionInteractionModeSingleRun,
		ValidationPolicy: models.SessionValidationPolicySkip,
		AgentType:        resolved.Config.AgentRoster.Orchestrator,
		ModelOverride:    modelOverride,
		ReasoningEffort:  &reasoningEffort,
		Status:           models.SessionStatusIdle,
		AutonomyLevel:    models.SessionAutonomySupervised,
		TokenMode:        models.DefaultSessionTokenMode,
		RepositoryID:     &input.RepositoryID,
		BaseCommitSHA:    &input.HeadSHA,
		RevisionContext:  revisionContext,
		Title:            &title,
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		return ReviewRequestedResult{}, fmt.Errorf("create code review session: %w", err)
	}

	metadata := &models.CodeReviewSessionMetadata{
		OrgID:               input.OrgID,
		SessionID:           session.ID,
		RepositoryID:        input.RepositoryID,
		PullRequestID:       input.PullRequestID,
		PolicyID:            policy.ID,
		BaseSHA:             input.BaseSHA,
		HeadSHA:             input.HeadSHA,
		FromFork:            input.FromFork,
		TriggerSource:       source,
		TriggeringDisputeID: opts.triggeringDisputeID,
		Status:              models.CodeReviewSessionStatusQueued,
		Phase:               codeReviewPhasePtr(models.CodeReviewPhaseSyncingGitHub),
		ReviewOutputKey:     outputKey,
	}
	if err := s.metadata.CreateSessionMetadata(ctx, metadata); err != nil {
		if errors.Is(err, db.ErrCodeReviewActiveHeadConflict) {
			s.reconcileUnclaimedReviewSession(ctx, input.OrgID, session.ID)
			active, activeErr := s.metadata.GetLatestByPullRequestHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, policy.ID)
			if activeErr != nil {
				return ReviewRequestedResult{}, errors.Join(
					fmt.Errorf("create code review metadata: %w", err),
					fmt.Errorf("load concurrent active code review: %w", activeErr),
				)
			}
			result := reusedReviewRequestedResult(active, source)
			result.Deferred = opts.forceReassessment
			return result, nil
		}
		return ReviewRequestedResult{}, fmt.Errorf("create code review metadata: %w", err)
	}
	if metadata.SessionID != session.ID {
		if _, staleErr := s.metadata.MarkStaleForPullRequestExceptHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, &metadata.SessionID); staleErr != nil {
			return ReviewRequestedResult{}, staleErr
		}
		return ReviewRequestedResult{Processed: true, Reused: true, SessionID: metadata.SessionID, MetadataID: metadata.ID, TriggerSource: source}, nil
	}
	if _, err := s.metadata.MarkStaleForPullRequestExceptHead(ctx, input.OrgID, input.PullRequestID, input.HeadSHA, &session.ID); err != nil {
		return ReviewRequestedResult{}, err
	}

	payload := RunCodeReviewJobPayload{
		OrgID:                   input.OrgID,
		SessionID:               session.ID,
		MetadataID:              metadata.ID,
		RepositoryID:            input.RepositoryID,
		PullRequestID:           input.PullRequestID,
		PolicyID:                policy.ID,
		PolicyVersion:           policy.Version,
		HeadSHA:                 input.HeadSHA,
		FromFork:                input.FromFork,
		PullRequestAuthor:       strings.TrimSpace(input.PullRequestAuthor),
		OutputKey:               outputKey,
		RequestedReviewerLogin:  input.RequestedLogin,
		RequestedTeamSlug:       input.RequestedTeam,
		RequestContext:          requestContext,
		PreviousOutputKey:       opts.previousOutputKey,
		PreviousReviewDecision:  opts.previousReviewDecision,
		PreviousReviewDecidedAt: opts.previousReviewDecidedAt,
		PreviousReviewBody:      opts.previousReviewBody,
		ExistingGitHubReviewID:  opts.existingGitHubReviewID,
		ExistingGitHubReviewURL: opts.existingGitHubReviewURL,
		TriggeringDisputeID:     opts.triggeringDisputeID,
	}
	dedupeKey := "code_review:" + outputKey
	jobID, err := s.jobs.EnqueueWithOpts(ctx, input.OrgID, db.EnqueueOpts{
		Queue:       "agent",
		JobType:     models.JobTypeRunCodeReview,
		Payload:     payload,
		Priority:    5,
		DedupeKey:   &dedupeKey,
		MaxAttempts: codeReviewJobMaxAttempts,
	})
	if err != nil {
		reason := fmt.Sprintf("%s: %v", codeReviewUndispatchedReason, err)
		if _, failErr := s.metadata.FailReviewWithStatus(ctx, input.OrgID, db.FailCodeReviewParams{
			SessionID: session.ID,
			Reason:    reason,
			Code:      models.CodeReviewStatusCodeWorkerFailed,
			Message:   "The review could not be queued. Retry the review to start a fresh attempt.",
			Retryable: true,
		}); failErr != nil {
			return ReviewRequestedResult{}, errors.Join(
				fmt.Errorf("enqueue code review job: %w", err),
				fmt.Errorf("mark unqueued code review retryable: %w", failErr),
			)
		}
		s.reconcileStrandedSession(ctx, input.OrgID, session.ID, reason)
		return ReviewRequestedResult{
			Processed: true, SessionID: session.ID, MetadataID: metadata.ID, TriggerSource: source,
		}, fmt.Errorf("enqueue code review job: %w", err)
	}
	s.enqueueReviewStatusComment(ctx, *metadata)
	return ReviewRequestedResult{
		Processed:         true,
		DispatchConfirmed: true,
		SessionID:         session.ID,
		MetadataID:        metadata.ID,
		JobID:             jobID,
		TriggerSource:     source,
	}, nil
}

func (s *Service) enqueueReviewStatusComment(ctx context.Context, metadata models.CodeReviewSessionMetadata) {
	if s.statusCommentJobs == nil {
		return
	}
	dedupeKey := "code_review_status_comment:" + metadata.SessionID.String() + ":started"
	if _, err := s.statusCommentJobs.EnqueueWithOpts(ctx, metadata.OrgID, db.EnqueueOpts{
		Queue:   "default",
		JobType: models.JobTypeSyncCodeReviewStatusComment,
		Payload: SyncReviewStatusCommentJobPayload{
			OrgID:         metadata.OrgID,
			SessionID:     metadata.SessionID,
			RepositoryID:  metadata.RepositoryID,
			PullRequestID: metadata.PullRequestID,
		},
		Priority:    3,
		DedupeKey:   &dedupeKey,
		MaxAttempts: 3,
	}); err != nil {
		s.logger.Warn().Err(err).
			Str("session_id", metadata.SessionID.String()).
			Msg("failed to enqueue best-effort code review status comment")
	}
}

func codeReviewPhasePtr(phase models.CodeReviewPhase) *models.CodeReviewPhase {
	return &phase
}

func (s *Service) reconcileStrandedSession(ctx context.Context, orgID, sessionID uuid.UUID, reason string) {
	if err := s.sessions.UpdateStatus(ctx, orgID, sessionID, models.SessionStatusFailed); err != nil {
		s.logger.Warn().Err(err).
			Str("session_id", sessionID.String()).
			Msg("failed to mark stranded code review session failed")
		return
	}
	if err := s.sessions.UpdateFailure(ctx, orgID, sessionID, reason, "code_review_job_failed",
		[]string{"Request the code reviewer again to start a fresh attempt."}, true); err != nil {
		s.logger.Warn().Err(err).
			Str("session_id", sessionID.String()).
			Msg("failed to record stranded code review session failure")
	}
}

func (s *Service) reconcileUnclaimedReviewSession(ctx context.Context, orgID, sessionID uuid.UUID) {
	if err := s.sessions.UpdateStatus(ctx, orgID, sessionID, models.SessionStatusCancelled); err != nil {
		s.logger.Warn().Err(err).
			Str("org_id", orgID.String()).
			Str("session_id", sessionID.String()).
			Msg("failed to cancel code review session that lost metadata ownership")
	}
}

func StableOutputKey(pullRequestID uuid.UUID, headSHA string, policyID uuid.UUID, policyVersion int) string {
	return fmt.Sprintf("pr:%s:head:%s:policy:%s:v%d", pullRequestID, headSHA, policyID, policyVersion)
}

func retryOutputKey(base string, previousAttemptID uuid.UUID) string {
	return fmt.Sprintf("%s:retry:%s", base, previousAttemptID)
}

func reassessmentOutputKey(base, changeKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(changeKey)))
	return fmt.Sprintf("%s:change:%x", base, sum[:])
}

// MaterialChangeKey identifies the head revision covered by an automatic PR
// reassessment. Both webhook admission and the delayed starter use this exact
// encoding so a newer webhook and a stale starter converge on one durable job.
func MaterialChangeKey(headSHA string) (string, error) {
	raw, err := json.Marshal(struct {
		HeadSHA string `json:"head_sha"`
	}{HeadSHA: strings.TrimSpace(headSHA)})
	if err != nil {
		return "", fmt.Errorf("marshal material assessment state: %w", err)
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("material:%x", sum[:]), nil
}

func explicitReviewRequestOutputKey(pullRequestID uuid.UUID, deliveryID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(deliveryID)))
	return fmt.Sprintf("pr:%s:review-request:%x", pullRequestID, sum[:])
}

func codeReviewAttemptNeverDispatched(metadata models.CodeReviewSessionMetadata) bool {
	if metadata.Status != models.CodeReviewSessionStatusFailed || !metadata.RetryableFailure || metadata.FailureReason == nil {
		return false
	}
	reason := strings.TrimSpace(*metadata.FailureReason)
	return strings.HasPrefix(reason, codeReviewUndispatchedReason+":") ||
		strings.HasPrefix(reason, "enqueue code review job:")
}

func explicitReviewRequestChangeKey(deliveryID string) string {
	return "review_requested:" + strings.TrimSpace(deliveryID)
}

func reusedReviewRequestedResult(metadata models.CodeReviewSessionMetadata, source models.CodeReviewTriggerSource) ReviewRequestedResult {
	return ReviewRequestedResult{
		Processed:     true,
		Reused:        true,
		SessionID:     metadata.SessionID,
		MetadataID:    metadata.ID,
		TriggerSource: source,
	}
}

func (s *Service) matchRequestedReviewer(ctx context.Context, input ReviewRequestedInput) (models.CodeReviewTriggerSource, bool, error) {
	login := strings.ToLower(strings.TrimSpace(input.RequestedLogin))
	team := strings.ToLower(strings.TrimSpace(input.RequestedTeam))
	if team != "" && s.triggers != nil {
		trigger, err := s.triggers.GetActiveGitHubTrigger(ctx, input.OrgID, input.RepositoryID)
		if err == nil && strings.EqualFold(strings.TrimSpace(trigger.TeamSlug), team) {
			return models.CodeReviewTriggerSourceTeamReviewer, true, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("load code review GitHub trigger: %w", err)
		}
	}
	if login != "" && containsFold(s.cfg.AppReviewerLogins, login) {
		return models.CodeReviewTriggerSourceAppReviewer, true, nil
	}
	if login != "" && containsFold(s.cfg.AliasLogins, login) {
		return models.CodeReviewTriggerSourceAliasReviewer, true, nil
	}
	if team != "" && containsFold(s.cfg.TeamSlugs, team) {
		return models.CodeReviewTriggerSourceTeamReviewer, true, nil
	}
	return "", false, nil
}

func normalizeConfig(cfg Config) Config {
	if len(cfg.AppReviewerLogins) == 0 && len(cfg.AliasLogins) == 0 && len(cfg.TeamSlugs) == 0 {
		cfg.AppReviewerLogins = []string{"143-code-reviewer", "143 Code Reviewer"}
	}
	return cfg
}

func containsFold(values []string, needle string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), needle) {
			return true
		}
	}
	return false
}

type githubTeamMention struct {
	Owner string
	Team  string
}

func githubTeamMentions(body string) []githubTeamMention {
	matches := githubTeamMentionPattern.FindAllStringSubmatch(body, -1)
	mentions := make([]githubTeamMention, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		if len(match) != 3 {
			continue
		}
		owner := strings.ToLower(strings.TrimSpace(match[1]))
		team := strings.ToLower(strings.TrimSpace(match[2]))
		key := owner + "/" + team
		if owner == "" || team == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		mentions = append(mentions, githubTeamMention{Owner: owner, Team: team})
	}
	return mentions
}

// HasGitHubTeamMention reports whether a comment contains a syntactically
// valid GitHub organization/team mention.
func HasGitHubTeamMention(body string) bool {
	return len(githubTeamMentions(body)) > 0
}

// resolvePRSizeLimitOverride keeps independently authorized one-time scope
// when the same attempt also inherits a PR grant. Both scopes use the exact
// dispatch comparison; a retarget can only carry forward the PR grant.
func resolvePRSizeLimitOverride(input *ReviewRequestContext, prGrant bool, snapshot ghservice.CodeReviewPullRequestSnapshot) *ReviewRequestContext {
	var request ReviewRequestContext
	if input != nil {
		request = *input
	}
	if bound := reviewRequestContextForComparison(input, snapshot.HeadSHA, snapshot.BaseSHA, snapshot.BaseRef); bound != nil {
		request.OneTimeSizeLimitOverride = bound.OverrideSizeLimits && (!bound.PRSizeLimitOverride || bound.OneTimeSizeLimitOverride)
	} else {
		request.OneTimeSizeLimitOverride = false
	}
	request.PRSizeLimitOverride = prGrant
	request.OverrideSizeLimits = request.OneTimeSizeLimitOverride
	request.OneTimeSizeLimitOverride = prGrant && request.OneTimeSizeLimitOverride
	request.OverrideSizeLimitsHeadSHA = ""
	request.OverrideSizeLimitsBaseSHA = ""
	request.OverrideSizeLimitsBaseRef = ""
	return normalizeReviewRequestContext(bindSizeLimitOverrideToComparison(&request, snapshot))
}

// bindSizeLimitOverrideToComparison records the original comparison once.
// Previously bound requests, including head-only legacy requests, keep their scope.
func bindSizeLimitOverrideToComparison(input *ReviewRequestContext, snapshot ghservice.CodeReviewPullRequestSnapshot) *ReviewRequestContext {
	if input == nil || !(input.OverrideSizeLimits || input.PRSizeLimitOverride) || input.OverrideSizeLimitsHeadSHA != "" ||
		input.OverrideSizeLimitsBaseSHA != "" || input.OverrideSizeLimitsBaseRef != "" {
		return input
	}
	bound := *input
	bound.OverrideSizeLimitsHeadSHA = strings.TrimSpace(snapshot.HeadSHA)
	bound.OverrideSizeLimitsBaseSHA = strings.TrimSpace(snapshot.BaseSHA)
	bound.OverrideSizeLimitsBaseRef = strings.TrimSpace(snapshot.BaseRef)
	return &bound
}

// reviewRequestContextForComparison keeps the request text when the override
// no longer applies or the dispatch path cannot verify the complete comparison.
func reviewRequestContextForComparison(input *ReviewRequestContext, headSHA, baseSHA, baseRef string) *ReviewRequestContext {
	context := normalizeReviewRequestContext(input)
	if context == nil || !(context.OverrideSizeLimits || context.PRSizeLimitOverride) {
		return context
	}
	if context.OverrideSizeLimitsHeadSHA != "" && strings.EqualFold(context.OverrideSizeLimitsHeadSHA, strings.TrimSpace(headSHA)) &&
		context.OverrideSizeLimitsBaseSHA != "" && strings.EqualFold(context.OverrideSizeLimitsBaseSHA, strings.TrimSpace(baseSHA)) &&
		context.OverrideSizeLimitsBaseRef != "" && context.OverrideSizeLimitsBaseRef == strings.TrimSpace(baseRef) {
		return context
	}
	if context.Body == "" && !context.UseReviewHistory {
		return nil
	}
	context.OneTimeSizeLimitOverride = false
	context.PRSizeLimitOverride = false
	context.OverrideSizeLimits = false
	context.OverrideSizeLimitsHeadSHA = ""
	context.OverrideSizeLimitsBaseSHA = ""
	context.OverrideSizeLimitsBaseRef = ""
	return context
}

func normalizeReviewRequestContext(input *ReviewRequestContext) *ReviewRequestContext {
	if input == nil {
		return nil
	}
	normalized := &ReviewRequestContext{
		Source:                    strings.TrimSpace(input.Source),
		AuthorLogin:               strings.TrimSpace(input.AuthorLogin),
		Body:                      strings.TrimSpace(input.Body),
		URL:                       strings.TrimSpace(input.URL),
		UseReviewHistory:          input.UseReviewHistory,
		OneTimeSizeLimitOverride:  input.OneTimeSizeLimitOverride,
		PRSizeLimitOverride:       input.PRSizeLimitOverride,
		OverrideSizeLimits:        input.OverrideSizeLimits,
		OverrideReviewSessionID:   input.OverrideReviewSessionID,
		OverrideSizeLimitsHeadSHA: strings.TrimSpace(input.OverrideSizeLimitsHeadSHA),
		OverrideSizeLimitsBaseSHA: strings.TrimSpace(input.OverrideSizeLimitsBaseSHA),
		OverrideSizeLimitsBaseRef: strings.TrimSpace(input.OverrideSizeLimitsBaseRef),
	}
	if normalized.Body == "" && !normalized.OverrideSizeLimits && !normalized.PRSizeLimitOverride && !normalized.UseReviewHistory {
		return nil
	}
	runes := []rune(normalized.Body)
	if len(runes) > reviewRequestContextMaxRunes {
		normalized.Body = string(runes[:reviewRequestContextMaxRunes]) + "\n…(truncated)"
	}
	return normalized
}

var _ PolicyStore = (*db.CodeReviewStore)(nil)
var _ MetadataStore = (*db.CodeReviewStore)(nil)
var _ GitHubTriggerStore = (*db.CodeReviewStore)(nil)
