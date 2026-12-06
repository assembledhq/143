package codereview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type scheduleSnapshotter interface {
	PrepareCodeReviewPullRequestSnapshot(context.Context, uuid.UUID, uuid.UUID) (ghservice.CodeReviewPullRequestSnapshotReader, error)
}

type schedulingDependencies struct {
	store             *db.CodeReviewScheduleStore
	snapshots         scheduleSnapshotter
	assessmentCapture AssessmentInputCapturer
	rechecksEnabled   bool
	now               func() time.Time
}

func (s *Service) SetScheduling(store *db.CodeReviewScheduleStore, snapshots scheduleSnapshotter) {
	s.scheduling = &schedulingDependencies{store: store, snapshots: snapshots, now: func() time.Time { return time.Now().UTC() }}
}

// SetSandboxAdmission enables fleet admission before a new review clock starts.
// Call after configuring scheduling; production API and worker share this gate.
func (s *Service) SetSandboxAdmission() {
	s.sandboxAdmission = true
}

// SetCodexCredentialBudget paces review admission per org: while the org's
// roster runs Codex on OpenAI subscriptions, at most perCredential reviews may
// be in flight per healthy subscription. Zero disables pacing. Production API
// and worker processes must configure the same value.
func (s *Service) SetCodexCredentialBudget(perCredential int) {
	s.codexReviewsPerCredential = max(perCredential, 0)
}

// admissionWait names why reviewAdmissionAvailable deferred a start. Both
// reasons persist as the sandbox_capacity wait so the cheap capacity preflight
// keeps pending PRs from re-hydrating; logs and retry messages tell them apart.
type admissionWait string

const (
	admissionWaitNone        admissionWait = ""
	admissionWaitSandbox     admissionWait = "waiting for review sandbox capacity"
	admissionWaitCodexBudget admissionWait = "waiting for the organization's Codex credential budget"
)

// reviewAdmissionAvailable is fleet sandbox admission plus the org's Codex
// credential budget, both under the review admission lock taken in tx.
func (s *Service) reviewAdmissionAvailable(ctx context.Context, tx pgx.Tx, orgID, warmSessionID uuid.UUID) (bool, error) {
	wait, err := s.reviewAdmissionWait(ctx, tx, orgID, warmSessionID)
	return wait == admissionWaitNone, err
}

func (s *Service) reviewAdmissionWait(ctx context.Context, tx pgx.Tx, orgID, warmSessionID uuid.UUID) (admissionWait, error) {
	available, err := db.CodeReviewSandboxAvailable(ctx, tx, orgID, warmSessionID)
	if err != nil {
		return admissionWaitNone, err
	}
	if !available {
		return admissionWaitSandbox, nil
	}
	if s.codexReviewsPerCredential <= 0 {
		return admissionWaitNone, nil
	}
	budget, err := db.CodeReviewCodexCredentialBudget(ctx, tx, orgID, s.codexReviewsPerCredential, codexInRoster(models.DefaultCodeReviewPolicyConfig().AgentRoster))
	if err != nil {
		return admissionWaitNone, err
	}
	if budget.Available() {
		return admissionWaitNone, nil
	}
	s.logger.Info().
		Str("org_id", orgID.String()).
		Int("in_flight_reviews", budget.InFlight).
		Int("review_limit", budget.Limit).
		Int("subscription_credentials", budget.Credentials).
		Int("healthy_subscription_credentials", budget.HealthyCredentials).
		Msg("deferring code review start: organization Codex credential budget is in use")
	return admissionWaitCodexBudget, nil
}

func codexInRoster(roster models.CodeReviewAgentRoster) bool {
	if roster.Orchestrator == models.AgentTypeCodex {
		return true
	}
	return slices.Contains(roster.Reviewers, models.AgentTypeCodex)
}

// ReviewSandboxAvailable is a cheap preflight for durable dedicated starters.
// Final reservation still occurs in the transaction that creates the attempt.
func (s *Service) ReviewSandboxAvailable(ctx context.Context, orgID, repositoryID, prID uuid.UUID) (bool, error) {
	if !s.sandboxAdmission {
		return true, nil
	}
	if !s.SchedulingEnabled() {
		return false, fmt.Errorf("review sandbox admission requires scheduling")
	}
	var available bool
	err := s.scheduling.store.WithLockedPR(ctx, orgID, repositoryID, prID, func(tx pgx.Tx, _ *models.CodeReviewPRState) error {
		var err error
		available, err = s.reviewAdmissionAvailable(ctx, tx, orgID, uuid.Nil)
		return err
	})
	return available, err
}

// SetAssessmentContinuation enables admission only after compatible capture,
// assessment readers, the recheck worker, and its handler are deployed.
func (s *Service) SetAssessmentContinuation(capturer AssessmentInputCapturer, enabled bool) {
	if s.scheduling != nil {
		s.scheduling.assessmentCapture = capturer
		s.scheduling.rechecksEnabled = enabled && capturer != nil
	}
}
func (s *Service) SetSchedulingStreams(streams *cache.CodeReviewStreams) {
	if s.scheduling != nil {
		s.scheduling.store.SetStreams(streams, s.logger)
	}
}

func (s *Service) SchedulingEnabled() bool {
	return s.scheduling != nil && s.scheduling.snapshots != nil
}

// Preparation happens outside the transaction, but its error is returned only
// when fresh provider data is needed. Recorded replays and terminal workers
// must keep their existing fast paths during an installation-credential outage.
func (s *Service) prepareScheduleSnapshot(ctx context.Context, orgID, repositoryID uuid.UUID) ghservice.CodeReviewPullRequestSnapshotReader {
	read, err := s.scheduling.snapshots.PrepareCodeReviewPullRequestSnapshot(ctx, orgID, repositoryID)
	if err != nil {
		cause := fmt.Errorf("%w: %w", errScheduleSnapshotUnavailable, err)
		return func(context.Context, int) (ghservice.CodeReviewPullRequestSnapshot, error) {
			return ghservice.CodeReviewPullRequestSnapshot{}, cause
		}
	}
	return read
}

type scheduledReviewIntent struct {
	Input       ReviewChangedInput           `json:"input"`
	Mode        models.CodeReviewRequestMode `json:"mode"`
	Force       bool                         `json:"force"`
	RequesterID *uuid.UUID                   `json:"requester_id,omitempty"`
	Inputs      *scheduledReviewInputs       `json:"inputs,omitempty"`
	// Intake may arrive between a wake's hydration and dispatch transactions.
	// Only a locked snapshot refresh clears this marker.
	NeedsSnapshot bool `json:"needs_snapshot,omitempty"`
}

func reviewRequestHash(prID uuid.UUID, mode models.CodeReviewRequestMode, context *ReviewRequestContext, force bool) (string, error) {
	raw, err := json.Marshal(struct {
		PR      uuid.UUID
		Mode    models.CodeReviewRequestMode
		Context *ReviewRequestContext
		Force   bool
	}{prID, mode, context, force})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

type ScheduleRequestInput struct {
	OrgID                   uuid.UUID
	PullRequestID           uuid.UUID
	RequestID               uuid.UUID
	RequesterID             *uuid.UUID
	Mode                    models.CodeReviewRequestMode
	Reason                  string
	RequestContext          *ReviewRequestContext
	TriggerSource           models.CodeReviewTriggerSource
	OverridePRSizeLimits    bool
	OverrideSizeLimits      bool
	OverrideReviewSessionID *uuid.UUID
	UseReviewHistory        bool
}

// ValidateSizeLimitOverride requires an override to identify its source review.
func (req ScheduleRequestInput) ValidateSizeLimitOverride() error {
	if req.OverridePRSizeLimits && req.OverrideSizeLimits {
		return errors.New("choose one size limit override")
	}
	if !req.OverrideSizeLimits && !req.OverridePRSizeLimits {
		if req.OverrideReviewSessionID != nil {
			return errors.New("override_review_session_id requires a size limit override")
		}
		return nil
	}
	if req.Mode != models.CodeReviewReviewNow {
		return errors.New("a size limit override requires review_now")
	}
	if req.OverrideReviewSessionID == nil || *req.OverrideReviewSessionID == uuid.Nil {
		return errors.New("a size limit override requires override_review_session_id")
	}
	return nil
}

type ScheduleRequestResult struct {
	RequestID          uuid.UUID                           `json:"request_id"`
	SessionID          *uuid.UUID                          `json:"session_id"`
	Disposition        models.CodeReviewRequestDisposition `json:"disposition"`
	Schedule           models.CodeReviewPRState            `json:"schedule"`
	AssessmentID       *uuid.UUID                          `json:"assessment_id,omitempty"`
	SourceAssessmentID *uuid.UUID                          `json:"source_assessment_id,omitempty"`
}

var ErrReviewIneligible = errors.New("pull request is not eligible for review")
var ErrStaleSizeLimitOverride = errors.New("linked review does not match the current pull request comparison")
var ErrPRSizeLimitOverrideUnavailable = errors.New("pull request size limit overrides are unavailable during rollout")
var ErrSizeLimitOverrideDisabled = errors.New("review policy does not allow a size limit override")
var errScheduleSnapshotUnavailable = errors.New("review scheduling snapshot unavailable")

func (s *Service) GetSchedule(ctx context.Context, orgID, prID uuid.UUID) (models.CodeReviewPRState, error) {
	if !s.SchedulingEnabled() {
		return models.CodeReviewPRState{}, fmt.Errorf("review scheduling unavailable")
	}
	state, err := s.scheduling.store.Get(ctx, orgID, prID)
	if err != nil || state.PendingInput != nil || state.ActiveAssessmentID != nil || state.State != models.CodeReviewScheduleRunning || state.ActiveSessionID == nil {
		return state, err
	}
	metadata, err := s.metadata.GetBySessionID(ctx, orgID, *state.ActiveSessionID)
	if err != nil {
		return state, err
	}
	switch metadata.Status {
	case models.CodeReviewSessionStatusCompleted:
		state.State = models.CodeReviewScheduleIdle
		if metadata.HeadSHA == state.HeadSHA && metadata.BaseSHA == state.BaseSHA {
			state.State = models.CodeReviewScheduleCovered
		}
	case models.CodeReviewSessionStatusFailed, models.CodeReviewSessionStatusCancelled, models.CodeReviewSessionStatusStale:
		state.State = models.CodeReviewScheduleIdle
	}
	return state, nil
}

func (s *Service) RequestScheduledReview(ctx context.Context, req ScheduleRequestInput) (ScheduleRequestResult, error) {
	if err := req.Mode.Validate(); err != nil {
		return ScheduleRequestResult{}, err
	}
	if err := req.ValidateSizeLimitOverride(); err != nil {
		return ScheduleRequestResult{}, err
	}
	if req.UseReviewHistory && req.Mode != models.CodeReviewReviewNow {
		return ScheduleRequestResult{}, errors.New("use_review_history requires review_now")
	}
	if req.RequestID == uuid.Nil {
		return ScheduleRequestResult{}, fmt.Errorf("request_id is required")
	}
	if req.Mode == models.CodeReviewRecheck || req.Mode == models.CodeReviewForceFresh {
		return s.requestAssessmentReview(ctx, req)
	}
	// A UI request operates on a previously monitored PR; it cannot turn an
	// arbitrary tenant PR UUID into a new review without the existing trigger.
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		latest, loadErr := s.metadata.GetLatestByPullRequest(ctx, req.OrgID, req.PullRequestID)
		if loadErr != nil {
			return ScheduleRequestResult{}, loadErr
		}
		state.RepositoryID = latest.RepositoryID
	} else if err != nil {
		return ScheduleRequestResult{}, err
	}
	input := ReviewChangedInput{OrgID: req.OrgID, RepositoryID: state.RepositoryID, PullRequestID: req.PullRequestID, ExplicitRequest: true, GitHubDeliveryID: req.RequestID.String(), RequestContext: assessmentRequestContext(req), ChangeReason: "ui.review_now", TriggerSource: models.CodeReviewTriggerSourceSlashCommand}
	result, err := s.scheduleReview(ctx, input, req.Mode, false, req.RequesterID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	state, err = s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	disposition := models.CodeReviewRequestQueued
	if result.Reused {
		disposition = models.CodeReviewRequestJoined
	}
	if result.Reused && !result.Deferred {
		disposition = models.CodeReviewRequestReused
	}
	if result.IgnoredReason == "cancelled" {
		disposition = models.CodeReviewRequestCancelled
	}
	var sessionID *uuid.UUID
	if result.SessionID != uuid.Nil {
		sessionID = &result.SessionID
	}
	return ScheduleRequestResult{RequestID: req.RequestID, SessionID: sessionID, Disposition: disposition, Schedule: state}, err
}

// scheduledSessionStore retains the transaction-scoped store's existing reads
// and row-only updates, but creation must not enter its transaction-owning wrapper.
type scheduledSessionStore struct {
	*db.SessionStore
	tx pgx.Tx
}

func (s *scheduledSessionStore) Create(ctx context.Context, session *models.Session) error {
	if s == nil || s.tx == nil {
		return errors.New("scheduled session create: nil transaction")
	}
	value := reflect.ValueOf(s.tx)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return errors.New("scheduled session create: nil transaction")
		}
	}
	return s.SessionStore.CreateInTx(ctx, s.tx, session)
}

func (s *Service) transactionalService(tx pgx.Tx) *Service {
	scoped := *s
	scoped.scheduling = nil
	scoped.admissionTx = tx
	metadata := db.NewCodeReviewStore(tx)
	scoped.metadata = metadata
	scoped.policies = metadata
	scoped.sessions = &scheduledSessionStore{SessionStore: db.NewSessionStore(tx), tx: tx}
	scoped.jobs = db.NewJobStore(tx)
	scoped.pullRequests = db.NewPullRequestStore(tx)
	// Notifications before commit are unsafe; polling recovers session updates.
	scoped.statusCommentJobs = db.NewJobStore(tx)
	return &scoped
}

func (s *Service) scheduleReview(ctx context.Context, input ReviewChangedInput, mode models.CodeReviewRequestMode, force bool, requesterID *uuid.UUID) (ReviewRequestedResult, error) {
	if !s.SchedulingEnabled() {
		return ReviewRequestedResult{}, fmt.Errorf("review scheduling unavailable")
	}
	if input.OrgID == uuid.Nil || input.RepositoryID == uuid.Nil || input.PullRequestID == uuid.Nil {
		return ReviewRequestedResult{}, fmt.Errorf("review target is required")
	}
	if isGitHubReviewIntake(input, mode, requesterID) {
		result, duplicate, err := s.persistReviewIntake(ctx, input, mode, force)
		if err != nil || duplicate {
			return result, err
		}
		// The committed intent, rather than a possibly superseded webhook, owns
		// hydration. The existing wake also covers a crash before this refresh.
		result, err = s.refreshSchedule(ctx, ReviewChangedInput{OrgID: input.OrgID, RepositoryID: input.RepositoryID, PullRequestID: input.PullRequestID}, models.CodeReviewEnsureCurrent, false, nil)
		if errors.Is(err, errScheduleSnapshotUnavailable) {
			if waitErr := s.waitForReviewIntakeSnapshot(ctx, input, err); waitErr != nil {
				return ReviewRequestedResult{}, waitErr
			}
			return ReviewRequestedResult{Processed: true, Deferred: true}, nil
		}
		return result, err
	}
	return s.refreshSchedule(ctx, input, mode, force, requesterID)
}

func (s *Service) refreshSchedule(ctx context.Context, input ReviewChangedInput, mode models.CodeReviewRequestMode, force bool, requesterID *uuid.UUID) (ReviewRequestedResult, error) {
	if !s.SchedulingEnabled() {
		return ReviewRequestedResult{}, fmt.Errorf("review scheduling unavailable")
	}
	if input.OrgID == uuid.Nil || input.RepositoryID == uuid.Nil || input.PullRequestID == uuid.Nil {
		return ReviewRequestedResult{}, fmt.Errorf("review target is required")
	}
	if !input.ExplicitRequest {
		_, err := s.scheduling.store.Get(ctx, input.OrgID, input.PullRequestID)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = s.metadata.GetLatestByPullRequest(ctx, input.OrgID, input.PullRequestID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ReviewRequestedResult{IgnoredReason: "review_not_previously_requested"}, nil
			}
		}
		if err != nil {
			return ReviewRequestedResult{}, err
		}
	}
	readSnapshot := s.prepareScheduleSnapshot(ctx, input.OrgID, input.RepositoryID)
	result := ReviewRequestedResult{Processed: true, Deferred: true}
	grantRequested := input.ExplicitRequest && input.RequestContext != nil && input.RequestContext.PRSizeLimitOverride && input.RequestContext.OverrideReviewSessionID != nil
	withLock := s.scheduling.store.WithLockedPR
	if grantRequested {
		withLock = s.scheduling.store.WithLockedPRPublication
	}
	err := withLock(ctx, input.OrgID, input.RepositoryID, input.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		scoped := s.transactionalService(tx)
		// Legacy full-review joins have no assessment link. Settle them before
		// replay or generation advancement can retarget their recorded session.
		if err := db.SettleCompletedFullReviewJoins(ctx, tx, input.OrgID, input.PullRequestID); err != nil {
			return err
		}
		latest, latestErr := scoped.metadata.GetLatestByPullRequest(ctx, input.OrgID, input.PullRequestID)
		if latestErr != nil && !errors.Is(latestErr, pgx.ErrNoRows) {
			return latestErr
		}
		if input.ChangeReason == captureIdentityChangeReason {
			// Capture runs outside this lock. Another request may have retired
			// the source in the meantime; that obsolete controller cannot force
			// a new generation or revoke the new owner of the pull request.
			var status models.CodeReviewSessionStatus
			if err := tx.QueryRow(ctx, `SELECT status FROM code_review_session_metadata WHERE org_id=$1 AND pull_request_id=$2 AND session_id=$3 FOR UPDATE`, input.OrgID, input.PullRequestID, input.PriorSessionID).Scan(&status); err != nil {
				return err
			}
			if status != models.CodeReviewSessionStatusQueued && status != models.CodeReviewSessionStatusRunning {
				result = ReviewRequestedResult{Processed: true, Reused: true, IgnoredReason: "source_review_retired"}
				if latestErr == nil {
					result.SessionID, result.MetadataID = latest.SessionID, latest.ID
				}
				return nil
			}
			pr, err := db.NewPullRequestStore(tx).GetByID(ctx, input.OrgID, input.PullRequestID)
			if err != nil {
				return err
			}
			snapshot, err := readSnapshot(ctx, pr.GitHubPRNumber)
			if err != nil {
				return fmt.Errorf("%w: %w", errScheduleSnapshotUnavailable, err)
			}
			// Observe cancellation after the provider read, then hold the parent
			// row through admission so cancellation and recovery have an order.
			var parentStatus models.SessionStatus
			if err := tx.QueryRow(ctx, `SELECT status FROM sessions WHERE org_id=$1 AND id=$2 FOR UPDATE`, input.OrgID, input.PriorSessionID).Scan(&parentStatus); err != nil {
				return err
			}
			if parentStatus == models.SessionStatusCancelled {
				result = ReviewRequestedResult{Processed: true, IgnoredReason: "cancelled"}
				return nil
			}
			readSnapshot = func(context.Context, int) (ghservice.CodeReviewPullRequestSnapshot, error) { return snapshot, nil }
		}
		if !input.ExplicitRequest && errors.Is(latestErr, pgx.ErrNoRows) && state.PendingInput == nil {
			result = ReviewRequestedResult{IgnoredReason: "review_not_previously_requested"}
			return nil
		}
		// Explicit request identity excludes mutable provider revisions. Redelivery
		// remains idempotent after a push while genuinely different intent conflicts.
		var requestID uuid.UUID
		if input.ExplicitRequest {
			identity := strings.TrimSpace(input.GitHubDeliveryID)
			if identity == "" {
				identity = strings.TrimSpace(input.ChangeKey)
			}
			if identity == "" {
				return fmt.Errorf("explicit review requires delivery identity")
			}
			hash, err := reviewRequestHash(input.PullRequestID, mode, input.RequestContext, force)
			if err != nil {
				return err
			}
			kind := "github"
			if requesterID != nil {
				kind = "ui"
			}
			var duplicate bool
			requestID, duplicate, err = db.RecordCodeReviewRequest(ctx, tx, input.OrgID, input.RepositoryID, input.PullRequestID, kind, identity, mode, hash, state.Generation+1, requesterID)
			if err != nil {
				return err
			}
			if duplicate {
				var status string
				var sessionID *uuid.UUID
				if err := tx.QueryRow(ctx, `SELECT session_id,status FROM code_review_requests WHERE org_id=$1 AND id=$2`, input.OrgID, requestID).Scan(&sessionID, &status); err != nil {
					return err
				}
				result.Reused = true
				result.Deferred = status == "pending" || status == "joined"
				if sessionID != nil {
					result.SessionID = *sessionID
				}
				if status == "cancelled" {
					result.IgnoredReason = "cancelled"
				}
				return nil
			}
			if mode == models.CodeReviewRecheck {
				forcedPending, err := pendingForcedFull(state.PendingInput)
				if err != nil {
					return err
				}
				if forcedPending {
					if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND id=$2 AND status='pending'`, input.OrgID, requestID); err != nil {
						return err
					}
					result.IgnoredReason = "cancelled"
					return nil
				}
			}
		}
		now := s.scheduling.now()
		pr, err := db.NewPullRequestStore(tx).GetByID(ctx, input.OrgID, input.PullRequestID)
		if err != nil {
			return err
		}
		snapshot, err := readSnapshot(ctx, pr.GitHubPRNumber)
		if err != nil {
			return fmt.Errorf("%w: %w", errScheduleSnapshotUnavailable, err)
		}
		if (requesterID != nil || grantRequested) && snapshot.State != "open" {
			return ErrReviewIneligible
		}
		policy, err := scoped.policies.ResolvePolicy(ctx, input.OrgID)
		if err != nil {
			return err
		}
		overrideChanged := false
		if input.ExplicitRequest && input.RequestContext != nil && input.RequestContext.OverrideReviewSessionID != nil {
			if err := scoped.validateSizeLimitOverrideSource(ctx, input, snapshot); err != nil {
				return err
			}
			// The source is part of the request identity. Subsequent refreshes
			// and retries use the comparison bound below.
			request := *input.RequestContext
			request.OverrideReviewSessionID = nil
			if grantRequested {
				if !s.cfg.PRSizeLimitOverridesEnabled {
					return ErrPRSizeLimitOverrideUnavailable
				}
				if !policy.Config.Enabled {
					return ErrReviewIneligible
				}
				if !policy.Config.RiskPolicy.AllowSizeLimitOverride {
					return ErrSizeLimitOverrideDisabled
				}
				overrideChanged = !state.SizeLimitsOverridden
				if overrideChanged {
					state.SizeLimitsOverridden = true
					state.SizeLimitOverrideVersion++
				}
				request.PRSizeLimitOverride = false
			}
			input.RequestContext = normalizeReviewRequestContext(&request)
		}
		if latestErr == nil {
			if err := adoptLegacyScheduledSession(ctx, tx, state, latest, snapshot.BaseRef, now); err != nil {
				return err
			}
		}
		var pending scheduledReviewIntent
		if state.PendingInput != nil {
			if err := json.Unmarshal(state.PendingInput, &pending); err != nil {
				return err
			}
		}
		inputs := reviewSnapshotInputs(snapshot)
		var latestInputs *scheduledReviewInputs
		activeFull := latestErr == nil && (latest.Status == models.CodeReviewSessionStatusQueued || latest.Status == models.CodeReviewSessionStatusRunning)
		if activeFull {
			previous, err := scoped.sessions.GetByID(ctx, input.OrgID, latest.SessionID)
			if err != nil {
				return err
			}
			latestInputs, err = scheduledSessionInputs(ctx, tx, input.OrgID, latest.SessionID, previous.RevisionContext)
			if err != nil {
				return err
			}
		}
		observedInputs := latestInputs
		if state.PendingInput != nil {
			observedInputs = pending.Inputs
			if observedInputs == nil && pending.Input.PullRequestTitle != "" {
				observedInputs = &scheduledReviewInputs{Title: pending.Input.PullRequestTitle}
				if latestInputs != nil {
					observedInputs.BodyDigest = latestInputs.BodyDigest
				}
			}
		}
		baseRefChanged := state.BaseRef != snapshot.BaseRef
		// Completed full baselines can support newer evidence-only assessments.
		// Their title/body changes remain governed by recheck admission; only
		// active full analysis and its pending replacement need this fence.
		trackInputs := activeFull || pending.Force || errors.Is(latestErr, pgx.ErrNoRows)
		changed := overrideChanged || state.HeadSHA != snapshot.HeadSHA || state.BaseSHA != snapshot.BaseSHA || baseRefChanged || (trackInputs && observedInputs.changed(inputs))
		analysisChanged := latestInputs.changed(inputs)
		if changed || state.LastMaterialChangeAt == nil {
			state.LastMaterialChangeAt = &now
			state.Generation++
		}
		if state.Generation == 0 {
			state.Generation = 1
		}
		state.HeadSHA = snapshot.HeadSHA
		state.BaseSHA = snapshot.BaseSHA
		state.BaseRef = snapshot.BaseRef
		state.IsDraft = snapshot.IsDraft
		state.SnapshotObservedAt = &now
		input.GitHubRepo = pr.GitHubRepo
		input.GitHubPRNumber = snapshot.Number
		input.GitHubPRURL = snapshot.HTMLURL
		input.PullRequestTitle = snapshot.Title
		input.PullRequestAuthor = snapshot.AuthorLogin
		input.HeadSHA = snapshot.HeadSHA
		input.BaseSHA = snapshot.BaseSHA
		input.FromFork = snapshot.FromFork
		input.ChangeKey, err = MaterialChangeKey(input.HeadSHA)
		if err != nil {
			return err
		}
		if input.ExplicitRequest {
			input.RequestContext = bindSizeLimitOverrideToComparison(input.RequestContext, snapshot)
		}
		// Automated updates move the target but preserve a pending explicit request.
		if pending.Input.ExplicitRequest && !input.ExplicitRequest {
			input.ExplicitRequest = true
			input.AutomaticRecovery = pending.Input.AutomaticRecovery
			input.GitHubDeliveryID = pending.Input.GitHubDeliveryID
			input.RequestContext = pending.Input.RequestContext
			input.TriggerSource = pending.Input.TriggerSource
			input.RequestedTeamSlug = pending.Input.RequestedTeamSlug
			input.RequestedReviewerLogin = pending.Input.RequestedReviewerLogin
			input.ChangeReason = pending.Input.ChangeReason
			input.TriggeringDisputeID = pending.Input.TriggeringDisputeID
			input.ReviewRequestDisputeID = pending.Input.ReviewRequestDisputeID
			mode = pending.Mode
			force = force || pending.Force
		}
		if !input.ExplicitRequest && (pending.Mode == models.CodeReviewReviewNow || pending.Mode == models.CodeReviewRecheck || pending.Mode == models.CodeReviewForceFresh) {
			mode = pending.Mode
		}
		// Generation binds the complete target, including its base branch.
		// Historical approval may have cleared the automatic pending intent;
		// a later explicit request must still not reuse that older target.
		var previousRequest *ReviewRequestContext
		supersededGeneration := false
		if latestErr == nil && latest.HeadSHA == snapshot.HeadSHA {
			previous, err := scoped.sessions.GetByID(ctx, input.OrgID, latest.SessionID)
			if err != nil {
				return err
			}
			generation, bound, err := scheduledSessionGeneration(previous.RevisionContext)
			if err != nil {
				return err
			}
			previousRequest = codeReviewRevisionRequestContext(previous.RevisionContext)
			supersededGeneration = bound && generation != state.Generation
		}
		force = force || overrideChanged || pending.Force || supersededGeneration || analysisChanged || (latestErr == nil && latest.HeadSHA == snapshot.HeadSHA && (latest.BaseSHA != snapshot.BaseSHA || baseRefChanged))
		// A new reviewer-picker team request asks for another full review after
		// completion. Redeliveries already returned above; active full reviews
		// remain joinable because they have not completed yet.
		force = force || (requestID != uuid.Nil && input.ChangeReason == explicitReviewRequestChangeReason &&
			input.TriggerSource == models.CodeReviewTriggerSourceTeamReviewer && latestErr == nil &&
			latest.Status == models.CodeReviewSessionStatusCompleted)
		// A new opt-in request must be able to retrieve the latest completed round.
		force = force || (requestID != uuid.Nil && input.RequestContext != nil && input.RequestContext.UseReviewHistory &&
			latestErr == nil && latest.Status == models.CodeReviewSessionStatusCompleted)
		if latestErr == nil && latest.HeadSHA == snapshot.HeadSHA && !input.ExplicitRequest {
			before := previousRequest != nil && previousRequest.PRSizeLimitOverride
			force = force || before != (s.cfg.PRSizeLimitOverridesEnabled && state.SizeLimitsOverridden && policy.Config.RiskPolicy.AllowSizeLimitOverride)
		}
		if input.ExplicitRequest && latestErr == nil && latest.HeadSHA == snapshot.HeadSHA {
			var hasResults bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM code_review_agent_results WHERE org_id=$1 AND session_id=$2)`, input.OrgID, latest.SessionID).Scan(&hasResults); err != nil {
				return err
			}
			earlyStop := false
			var err error
			if !hasResults {
				earlyStop, err = db.NewCodeReviewStore(tx).HasPriorDeterministicEarlyStop(ctx, input.OrgID, input.PullRequestID, uuid.Nil, snapshot.HeadSHA)
			}
			if err != nil {
				return err
			}
			force = force || earlyStop
			before, err := json.Marshal(previousRequest)
			if err != nil {
				return err
			}
			after, err := json.Marshal(resolvePRSizeLimitOverride(input.RequestContext, s.cfg.PRSizeLimitOverridesEnabled && state.SizeLimitsOverridden && policy.Config.RiskPolicy.AllowSizeLimitOverride, snapshot))
			if err != nil {
				return err
			}
			force = force || string(before) != string(after)
		}
		joinIntake := isGitHubReviewIntake(pending.Input, pending.Mode, pending.RequesterID)
		if !force && snapshot.State == "open" && (state.PendingInput == nil || joinIntake) &&
			latestErr == nil && (state.ActiveSessionID == nil || latest.SessionID == *state.ActiveSessionID) &&
			(latest.Status == models.CodeReviewSessionStatusQueued || latest.Status == models.CodeReviewSessionStatusRunning) &&
			latest.HeadSHA == snapshot.HeadSHA && latest.BaseSHA == snapshot.BaseSHA && !baseRefChanged {
			active, err := db.HasActiveCodeReviewSession(ctx, tx, input.OrgID, input.PullRequestID, latest.SessionID, codeReviewJobEnqueueGracePeriod)
			if err != nil {
				return err
			}
			if active {
				if joinIntake {
					if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='joined',session_id=$3,assessment_id=$4,target_generation=$5 WHERE org_id=$1 AND pull_request_id=$2 AND status='pending'`, input.OrgID, input.PullRequestID, latest.SessionID, state.ActiveAssessmentID, state.Generation); err != nil {
						return err
					}
					state.PendingInput = nil
					state.PendingRequestID = nil
					state.FirstPendingAt = nil
					state.EligibleAt = nil
					state.RetryAt = nil
					state.ActiveSessionID = &latest.SessionID
					state.State = models.CodeReviewScheduleRunning
					state.WaitReason = models.CodeReviewWaitNone
				}
				if requestID != uuid.Nil {
					_, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='joined',session_id=$3,assessment_id=$4,target_generation=$5 WHERE org_id=$1 AND id=$2 AND status='pending'`, input.OrgID, requestID, latest.SessionID, state.ActiveAssessmentID, state.Generation)
					if err != nil {
						return err
					}
				}
				result.Reused = true
				result.Deferred = true
				result.SessionID = latest.SessionID
				return nil
			}
		}
		if force && !pending.Force && !changed && !supersededGeneration {
			state.Generation++
		}
		if requestID != uuid.Nil {
			if err := supersedeOverwrittenCaptureRecovery(ctx, tx, state, pending, input, requestID); err != nil {
				return err
			}
			state.PendingRequestID = &requestID
		}
		if state.FirstPendingAt == nil {
			state.FirstPendingAt = &now
		}
		if _, err = tx.Exec(ctx, `UPDATE code_review_requests SET target_generation=$3 WHERE org_id=$1 AND pull_request_id=$2 AND status IN ('pending','joined')`, input.OrgID, input.PullRequestID, state.Generation); err != nil {
			return err
		}
		state.PendingInput, err = db.EncodeCodeReviewScheduleInput(scheduledReviewIntent{Input: input, Mode: mode, Force: force, RequesterID: requesterID, Inputs: inputs})
		if err != nil {
			return err
		}
		if snapshot.State != "open" {
			if err := db.RevokeScheduledCodeReviews(ctx, tx, input.OrgID, input.PullRequestID, "", nil, state); err != nil {
				return err
			}
			state.State = models.CodeReviewScheduleClosed
			state.WaitReason = models.CodeReviewWaitNone
			state.PendingInput = nil
			state.PendingRequestID = nil
			state.EligibleAt = nil
			state.RetryAt = nil
			return db.ResolveCodeReviewRequests(ctx, tx, input.OrgID, input.PullRequestID, state.Generation, nil, "cancelled")
		}
		// A stopped automatic restart chain stays stopped on the same revision.
		// Explicit requests and a new head/base pass through normal admission.
		if !input.ExplicitRequest && !changed && latestErr == nil && latest.StatusCode != nil &&
			*latest.StatusCode == models.CodeReviewStatusCodeLoopDetected && latest.HeadSHA == snapshot.HeadSHA && latest.BaseSHA == snapshot.BaseSHA {
			state.State = models.CodeReviewScheduleIdle
			state.WaitReason = models.CodeReviewWaitNone
			state.PendingInput = nil
			state.PendingRequestID = nil
			state.FirstPendingAt = nil
			state.EligibleAt = nil
			state.RetryAt = nil
			return nil
		}
		if requesterID != nil && !policy.Config.Enabled {
			return ErrReviewIneligible
		}
		approved, err := scoped.metadata.HasApprovedByPullRequest(ctx, input.OrgID, input.PullRequestID)
		if err != nil {
			return err
		}
		if err := settleApprovedCaptureRecoveryRequest(ctx, tx, state, input, approved); err != nil {
			return err
		}
		applyScheduleWait(state, policy.Config, reviewAdmissionIsExplicit(input), approved, mode, now)
		// Revoke obsolete target revisions in the same transaction as replacement
		// intent. Actual thread cancellation follows commit.
		if overrideChanged {
			if err := db.RevokeUnsentScheduledEvidence(ctx, tx, input.OrgID, state); err != nil {
				return err
			}
		}
		if latestErr == nil && (latest.HeadSHA != snapshot.HeadSHA || latest.BaseSHA != snapshot.BaseSHA || baseRefChanged || analysisChanged || force) {
			head := snapshot.HeadSHA
			if latest.BaseSHA != snapshot.BaseSHA || baseRefChanged || analysisChanged || force {
				head = ""
			}
			if err := db.RevokeScheduledCodeReviews(ctx, tx, input.OrgID, input.PullRequestID, head, nil, state); err != nil {
				return err
			}
		}
		if state.PendingInput == nil {
			return nil
		}
		wake := now
		if state.EligibleAt != nil {
			wake = *state.EligibleAt
		}
		if state.RetryAt != nil {
			wake = *state.RetryAt
		}
		return db.UpsertCodeReviewWake(ctx, tx, input.OrgID, input.PullRequestID, wake)
	})
	if err != nil {
		return ReviewRequestedResult{}, err
	}
	if err := s.cancelForcedEvidenceAssessment(ctx, input.OrgID, input.PullRequestID); err != nil {
		return result, err
	}
	if err := s.cancelStaleScheduledThreads(ctx, input.OrgID, input.PullRequestID); err != nil {
		return result, err
	}

	return result, nil
}

func (s *Service) validateSizeLimitOverrideSource(ctx context.Context, input ReviewChangedInput, snapshot ghservice.CodeReviewPullRequestSnapshot) error {
	sourceID := *input.RequestContext.OverrideReviewSessionID
	source, err := s.metadata.GetBySessionID(ctx, input.OrgID, sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStaleSizeLimitOverride
	}
	if err != nil {
		return fmt.Errorf("read size limit override source: %w", err)
	}
	if source.PullRequestID != input.PullRequestID || source.RepositoryID != input.RepositoryID ||
		source.HeadSHA == "" || source.HeadSHA != snapshot.HeadSHA || source.BaseSHA == "" || source.BaseSHA != snapshot.BaseSHA {
		return ErrStaleSizeLimitOverride
	}
	session, err := s.sessions.GetByID(ctx, input.OrgID, sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStaleSizeLimitOverride
	}
	if err != nil {
		return fmt.Errorf("read size limit override source comparison: %w", err)
	}
	if baseRef := codeReviewRevisionContextString(session.RevisionContext, "base_ref"); baseRef == "" || baseRef != snapshot.BaseRef {
		return ErrStaleSizeLimitOverride
	}
	return nil
}

func (s *Service) cancelStaleScheduledThreads(ctx context.Context, orgID, prID uuid.UUID) error {
	ids, err := s.scheduling.store.StaleActiveSessions(ctx, orgID, prID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if s.threadCanceller == nil {
		return fmt.Errorf("review thread cancellation unavailable")
	}
	_, err = s.threadCanceller.CancelActiveThreads(ctx, orgID, ids)
	return err
}

// Approval clears automatic recovery intent permanently. Settle its exact
// delivery before removing the request pointer, so later human requests cannot
// attach the stopped recovery to an unrelated review.
func settleApprovedCaptureRecoveryRequest(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState, input ReviewChangedInput, approved bool) error {
	if !approved || !input.AutomaticRecovery || state.PendingRequestID == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='cancelled' WHERE org_id=$1 AND pull_request_id=$2 AND id=$3 AND source_identity=$4 AND status='pending'`, state.OrgID, state.PullRequestID, *state.PendingRequestID, input.GitHubDeliveryID)
	if err != nil {
		return err
	}
	return db.SettleRetiredCapturedIdentityReassessments(ctx, tx, state.OrgID, state.PullRequestID)
}

// A new human request owns its own intent. Retire only the capture replacement
// it actually overwrites rather than attaching the old dispute to that request.
func supersedeOverwrittenCaptureRecovery(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState, pending scheduledReviewIntent, input ReviewChangedInput, requestID uuid.UUID) error {
	if !reviewAdmissionIsExplicit(input) || input.ChangeReason == captureIdentityChangeReason ||
		pending.Input.ChangeReason != captureIdentityChangeReason || state.PendingRequestID == nil || *state.PendingRequestID == requestID {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND pull_request_id=$2 AND id=$3 AND source_identity=$4 AND status='pending'`, state.OrgID, state.PullRequestID, *state.PendingRequestID, pending.Input.GitHubDeliveryID)
	if err != nil {
		return err
	}
	return db.SettleRetiredCapturedIdentityReassessments(ctx, tx, state.OrgID, state.PullRequestID)
}

func applyScheduleWait(state *models.CodeReviewPRState, policy models.CodeReviewPolicyConfig, explicit, approved bool, mode models.CodeReviewRequestMode, now time.Time) {
	state.State = models.CodeReviewScheduleWaiting
	state.WaitReason = models.CodeReviewWaitNone
	state.RetryAt = nil
	settings := policy.SchedulingPolicy.Effective()
	// Approval is permanent for automatic admission. Clear the intent before
	// policy/pause holds can turn it into a perpetual polling loop.
	if !explicit && approved {
		state.State = models.CodeReviewSchedulePaused
		state.WaitReason = models.CodeReviewWaitApproved
		state.PendingInput = nil
		state.PendingRequestID = nil
		state.FirstPendingAt = nil
		state.EligibleAt = nil
		return
	}
	switch {
	case !policy.Enabled:
		state.WaitReason = models.CodeReviewWaitPolicy
	case !explicit && (state.AutomaticPaused || !settings.AutomaticReReview):
		state.WaitReason = models.CodeReviewWaitPaused
	}
	if state.WaitReason != models.CodeReviewWaitNone {
		state.State = models.CodeReviewSchedulePaused
		state.EligibleAt = nil
		retry := now.Add(5 * time.Minute)
		state.RetryAt = &retry
		return
	}
	due := now
	if mode != models.CodeReviewReviewNow && mode != models.CodeReviewRecheck && mode != models.CodeReviewForceFresh && state.LastMaterialChangeAt != nil {
		due = settings.EligibleAt(*state.LastMaterialChangeAt, state.LastAgentStartAt)
	}
	state.EligibleAt = &due
	if due.After(now) {
		state.WaitReason = models.CodeReviewWaitQuiet
		if state.LastAgentStartAt != nil && state.LastAgentStartAt.Add(time.Duration(settings.MinimumIntervalSeconds)*time.Second).After(state.LastMaterialChangeAt.Add(time.Duration(settings.QuietPeriodSeconds)*time.Second)) {
			state.WaitReason = models.CodeReviewWaitInterval
		}
	}
}

// ReconcileSchedule refreshes GitHub, then claims the current target while
// holding the PR lock. Session, metadata, queue insertion, and request linkage
// commit together. A lost wake-job lease rolls the transaction back.
func (s *Service) ReconcileSchedule(ctx context.Context, wake models.CodeReviewScheduleWake) error {
	state, err := s.GetSchedule(ctx, wake.OrgID, wake.PullRequestID)
	if err != nil {
		return err
	}
	if err := s.scheduling.store.ReconcileTerminalReviews(ctx, wake.OrgID, state.RepositoryID, wake.PullRequestID); err != nil {
		return err
	}
	// Repeated capacity waits must not hydrate every pending PR from GitHub.
	// This is only a preflight; the final start still reserves under the same
	// fleet lock in its creation transaction after provider freshness checks.
	if s.sandboxAdmission && state.WaitReason == models.CodeReviewWaitCapacity && state.PendingInput != nil {
		deferred, err := s.deferCapacitySchedule(ctx, wake, state.RepositoryID)
		if err != nil || deferred {
			return err
		}
	}
	if state.PendingInput != nil {
		var pending scheduledReviewIntent
		if err := json.Unmarshal(state.PendingInput, &pending); err != nil {
			return err
		}
		if pending.Mode == models.CodeReviewRecheck && !pending.Force && s.scheduling.rechecksEnabled {
			requestID, parseErr := uuid.Parse(pending.Input.GitHubDeliveryID)
			if parseErr != nil {
				return parseErr
			}
			reason := ""
			if pending.Input.RequestContext != nil {
				reason = pending.Input.RequestContext.Body
			}
			_, err = s.requestAssessmentReview(ctx, ScheduleRequestInput{OrgID: wake.OrgID, PullRequestID: wake.PullRequestID, RequestID: requestID, RequesterID: pending.RequesterID, Mode: models.CodeReviewRecheck, Reason: reason, RequestContext: pending.Input.RequestContext, TriggerSource: pending.Input.TriggerSource}, true)
			if errors.Is(err, ErrRecheckUnavailable) {
				// Admission durably settled this request. Finish the wake below;
				// a concurrently admitted newer request still owns its own state.
				err = nil
			}
		} else if pending.Mode == models.CodeReviewRecheck && !s.scheduling.rechecksEnabled {
			fallbackID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("code-review-disabled-pending:"+pending.Input.GitHubDeliveryID))
			_, err = s.scheduleReview(ctx, ReviewChangedInput{OrgID: wake.OrgID, RepositoryID: state.RepositoryID, PullRequestID: wake.PullRequestID, ExplicitRequest: true, GitHubDeliveryID: fallbackID.String(), RequestContext: pending.Input.RequestContext, TriggerSource: pending.Input.TriggerSource, ChangeReason: "assessment.continuation_disabled"}, models.CodeReviewReviewNow, false, pending.RequesterID)
		} else {
			_, err = s.scheduleReview(ctx, ReviewChangedInput{OrgID: wake.OrgID, RepositoryID: state.RepositoryID, PullRequestID: wake.PullRequestID}, models.CodeReviewEnsureCurrent, false, nil)
		}
		if err != nil {
			if errors.Is(err, errScheduleSnapshotUnavailable) {
				return s.deferUnavailableSchedule(ctx, wake, state, err)
			}
			return err
		}
	}
	if err := s.cancelForcedEvidenceAssessment(ctx, wake.OrgID, wake.PullRequestID); err != nil {
		return err
	}
	if err := s.cancelStaleScheduledThreads(ctx, wake.OrgID, wake.PullRequestID); err != nil {
		return err
	}
	return s.scheduling.store.WithLockedPR(ctx, wake.OrgID, state.RepositoryID, wake.PullRequestID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		jobs := db.NewJobStore(tx)
		jobID, hasJob := jobctx.JobIDFromContext(ctx)
		token, hasToken := jobctx.LockTokenFromContext(ctx)
		if !hasJob || !hasToken {
			return fmt.Errorf("schedule reconciliation requires a worker lease")
		}
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND lease_expires_at>now())`, wake.OrgID, jobID, token).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return fmt.Errorf("schedule wake lease lost")
		}
		now := s.scheduling.now()
		finish := func() error {
			ok, err := jobs.MarkSucceededWithLease(ctx, jobID, token)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("schedule wake lease lost")
			}
			return nil
		}
		wait := func(at time.Time) error {
			ok, err := jobs.RetryWithoutConsumingAttemptWithLease(ctx, jobID, token, "waiting for review eligibility", at)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("schedule wake lease lost")
			}
			return nil
		}
		if current.PendingInput == nil {
			return finish()
		}
		var intent scheduledReviewIntent
		if err := json.Unmarshal(current.PendingInput, &intent); err != nil {
			return err
		}
		// Evidence admission owns these deliberately unhydrated intents. Its
		// active/context wait must survive this full-review dispatch phase.
		if intent.Mode == models.CodeReviewRecheck && !intent.Force {
			at := now.Add(15 * time.Second)
			if current.RetryAt != nil && current.RetryAt.After(at) {
				at = *current.RetryAt
			}
			current.RetryAt = &at
			if current.WaitReason == models.CodeReviewWaitNone {
				current.WaitReason = models.CodeReviewWaitContext
			}
			return wait(at)
		}
		// An intake committed after this wake's snapshot phase must be refreshed
		// by the next wake before policy timing can clear its context wait.
		if intent.NeedsSnapshot || !reviewIntakeHasTarget(intent.Input) ||
			intent.Input.HeadSHA != current.HeadSHA || intent.Input.BaseSHA != current.BaseSHA {
			current.State = models.CodeReviewScheduleWaiting
			current.WaitReason = models.CodeReviewWaitContext
			current.EligibleAt = nil
			current.RetryAt = &now
			return wait(now)
		}
		scoped := s.transactionalService(tx)
		policy, err := scoped.policies.ResolvePolicy(ctx, wake.OrgID)
		if err != nil {
			return err
		}
		approved, err := scoped.metadata.HasApprovedByPullRequest(ctx, wake.OrgID, wake.PullRequestID)
		if err != nil {
			return err
		}
		// MIN per session is its first real reviewer dispatch; MAX across sessions
		// yields the last review start. Queued sessions and pure policy checks have
		// no started reviewer thread and therefore do not consume cadence.
		var lastStart *time.Time
		err = tx.QueryRow(ctx, `SELECT MAX(first_start) FROM (SELECT MIN(t.started_at) AS first_start FROM session_threads t JOIN code_review_session_metadata m ON m.org_id=t.org_id AND m.session_id=t.session_id WHERE m.org_id=$1 AND m.pull_request_id=$2 AND t.label LIKE 'Code review:%' GROUP BY m.session_id) starts`, wake.OrgID, wake.PullRequestID).Scan(&lastStart)
		if err != nil {
			return err
		}
		if lastStart != nil {
			current.LastAgentStartAt = lastStart
		}
		if err := settleApprovedCaptureRecoveryRequest(ctx, tx, current, intent.Input, approved); err != nil {
			return err
		}
		applyScheduleWait(current, policy.Config, reviewAdmissionIsExplicit(intent.Input), approved, intent.Mode, now)
		if current.PendingInput == nil {
			return finish()
		}
		if current.RetryAt != nil {
			return wait(*current.RetryAt)
		}
		if current.EligibleAt != nil && current.EligibleAt.After(now) {
			return wait(*current.EligibleAt)
		}
		// Serialize across all heads/policies, including stale threads still draining.
		active, err := db.HasActiveCodeReview(ctx, tx, wake.OrgID, wake.PullRequestID, codeReviewJobEnqueueGracePeriod)
		if err != nil {
			return err
		}
		if active {
			current.WaitReason = models.CodeReviewWaitActive
			at := now.Add(15 * time.Second)
			current.RetryAt = &at
			return wait(at)
		}
		in := intent.Input
		requestContext := resolvePRSizeLimitOverride(in.RequestContext, s.cfg.PRSizeLimitOverridesEnabled && current.SizeLimitsOverridden && policy.Config.RiskPolicy.AllowSizeLimitOverride,
			ghservice.CodeReviewPullRequestSnapshot{HeadSHA: in.HeadSHA, BaseSHA: in.BaseSHA, BaseRef: current.BaseRef})
		requested := ReviewRequestedInput{OrgID: in.OrgID, RepositoryID: in.RepositoryID, PullRequestID: in.PullRequestID, GitHubRepo: in.GitHubRepo, GitHubPRNumber: in.GitHubPRNumber, GitHubPRURL: in.GitHubPRURL, PullRequestTitle: in.PullRequestTitle, PullRequestAuthor: in.PullRequestAuthor, BaseSHA: in.BaseSHA, BaseRef: current.BaseRef, HeadSHA: in.HeadSHA, FromFork: in.FromFork, RequestedLogin: in.RequestedReviewerLogin, RequestedTeam: in.RequestedTeamSlug, RequestContext: requestContext, DeliveryID: in.GitHubDeliveryID}
		source := in.TriggerSource
		if source == "" {
			source = models.CodeReviewTriggerSourceAutoPolicy
		}
		opts := reviewStartOptions{triggerSource: source, forceReassessment: intent.Force, changeKey: fmt.Sprintf("schedule:%d", current.Generation), changeReason: in.ChangeReason, triggeringDisputeID: in.TriggeringDisputeID, automaticRecovery: in.AutomaticRecovery}
		submitted, err := scoped.metadata.GetLatestSubmittedByPullRequest(ctx, in.OrgID, in.PullRequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			opts.previousOutputKey = submitted.ReviewOutputKey
			opts.previousReviewDecision = submitted.Decision
			opts.previousReviewDecidedAt = submitted.CompletedAt
			opts.previousReviewBody = submitted.FinalReviewBody
			opts.existingGitHubReviewID = submitted.GitHubReviewID
			opts.existingGitHubReviewURL = submitted.GitHubReviewURL
		}
		result, err := scoped.startReview(ctx, requested, opts)
		if err != nil {
			return err
		}
		if result.Deferred {
			at := now.Add(15 * time.Second)
			if result.IgnoredReason == "sandbox_capacity" {
				current.WaitReason = models.CodeReviewWaitCapacity
				current.RetryAt = &at
			}
			return wait(at)
		}
		if result.SessionID == uuid.Nil {
			current.State = models.CodeReviewSchedulePaused
			current.WaitReason = models.CodeReviewWaitPolicy
			at := now.Add(5 * time.Minute)
			current.RetryAt = &at
			return wait(at)
		}
		if !result.Reused {
			if err := bindScheduledSession(ctx, tx, in.OrgID, result.SessionID, current.Generation); err != nil {
				return err
			}
			if err := bindScheduledInputs(ctx, tx, in.OrgID, result.SessionID, intent.Inputs); err != nil {
				return err
			}
		}
		if in.TriggeringDisputeID != nil {
			if err := db.NewCodeReviewDisputeStore(tx).MarkReassessmentStarted(ctx, in.OrgID, *in.TriggeringDisputeID, result.SessionID); err != nil {
				return err
			}
		}
		current.ActiveSessionID = &result.SessionID
		current.PendingInput = nil
		current.PendingRequestID = nil
		current.FirstPendingAt = nil
		current.EligibleAt = nil
		current.RetryAt = nil
		current.State = models.CodeReviewScheduleRunning
		current.WaitReason = models.CodeReviewWaitNone
		if result.Reused {
			current.State = models.CodeReviewScheduleCovered
		}
		if err = db.ResolveCodeReviewRequests(ctx, tx, wake.OrgID, wake.PullRequestID, current.Generation, &result.SessionID, "satisfied"); err != nil {
			return err
		}
		return finish()
	})
}

func (s *Service) deferCapacitySchedule(ctx context.Context, wake models.CodeReviewScheduleWake, repositoryID uuid.UUID) (bool, error) {
	deferred := false
	err := s.scheduling.store.WithLockedPR(ctx, wake.OrgID, repositoryID, wake.PullRequestID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		if current.PendingInput == nil || current.WaitReason != models.CodeReviewWaitCapacity {
			return nil
		}
		jobID, hasJob := jobctx.JobIDFromContext(ctx)
		token, hasToken := jobctx.LockTokenFromContext(ctx)
		if !hasJob || !hasToken {
			return fmt.Errorf("schedule reconciliation requires a worker lease")
		}
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND lease_expires_at>now())`, wake.OrgID, jobID, token).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return fmt.Errorf("schedule wake lease lost")
		}
		var pending scheduledReviewIntent
		if err := json.Unmarshal(current.PendingInput, &pending); err != nil {
			return err
		}
		warm := uuid.Nil
		if pending.Mode == models.CodeReviewRecheck {
			baseline, err := db.NewCodeReviewScheduleStore(tx).GetLatestFullBaseline(ctx, wake.OrgID, wake.PullRequestID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				warm = baseline.SessionID
			}
		}
		wait, err := s.reviewAdmissionWait(ctx, tx, wake.OrgID, warm)
		if err != nil || wait == admissionWaitNone {
			return err
		}
		at := s.scheduling.now().Add(15 * time.Second)
		ok, err := db.NewJobStore(tx).RetryWithoutConsumingAttemptWithLease(ctx, jobID, token, string(wait), at)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("schedule wake lease lost")
		}
		current.RetryAt = &at
		deferred = true
		return nil
	})
	return deferred, err
}

func (s *Service) PauseSchedule(ctx context.Context, orgID, prID uuid.UUID, paused bool) error {
	state, err := s.GetSchedule(ctx, orgID, prID)
	if err != nil {
		return err
	}
	return s.scheduling.store.WithLockedPR(ctx, orgID, state.RepositoryID, prID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		current.AutomaticPaused = paused
		if current.PendingInput != nil {
			return db.UpsertCodeReviewWake(ctx, tx, orgID, prID, s.scheduling.now())
		}
		return nil
	})
}

// RestoreSizeLimits clears the PR grant while preserving pending review intent.
func (s *Service) RestoreSizeLimits(ctx context.Context, orgID, prID uuid.UUID) (models.CodeReviewPRState, bool, error) {
	if !s.SchedulingEnabled() {
		return models.CodeReviewPRState{}, false, errors.New("review scheduling unavailable")
	}
	state, err := s.scheduling.store.Get(ctx, orgID, prID)
	if err != nil {
		return models.CodeReviewPRState{}, false, err
	}
	changed := false
	err = s.scheduling.store.WithLockedPRPublication(ctx, orgID, state.RepositoryID, prID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		if !current.SizeLimitsOverridden {
			return nil
		}
		changed = true
		current.SizeLimitsOverridden = false
		current.SizeLimitOverrideVersion++
		if current.State == models.CodeReviewScheduleClosed {
			return nil
		}
		if err := db.SettleCompletedFullReviewJoins(ctx, tx, orgID, prID); err != nil {
			return err
		}
		return s.replaceScheduledPROverride(ctx, tx, current)
	})
	if err != nil {
		return models.CodeReviewPRState{}, false, err
	}
	if changed {
		if err := s.cancelStaleScheduledThreads(ctx, orgID, prID); err != nil {
			s.logger.Warn().Err(err).Str("pull_request_id", prID.String()).Msg("cancel superseded review threads after restoring size limits")
		}
	}
	state, err = s.scheduling.store.Get(ctx, orgID, prID)
	return state, changed, err
}

// replaceScheduledPROverride preserves compatible work and replaces only the
// active attempt that relied on the revoked PR grant. Uncertain publication
// remains owned by its original controller until its receipt is reconciled.
func (s *Service) replaceScheduledPROverride(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState) error {
	if state.ActiveSessionID == nil {
		return nil
	}
	orgID, prID, sessionID := state.OrgID, state.PullRequestID, *state.ActiveSessionID
	store := db.NewCodeReviewStore(tx)
	metadata, err := store.GetBySessionID(ctx, orgID, sessionID)
	if err != nil {
		return err
	}
	session, err := db.NewSessionStore(tx).GetByID(ctx, orgID, sessionID)
	if err != nil {
		return err
	}
	request := codeReviewRevisionRequestContext(session.RevisionContext)
	usesGrant := request != nil && request.PRSizeLimitOverride
	evidence := false
	if state.ActiveAssessmentID != nil {
		assessment, err := db.NewCodeReviewAssessmentStore(tx).GetByID(ctx, orgID, *state.ActiveAssessmentID)
		if err != nil {
			return err
		}
		evidence = assessment.ReviewScope == models.CodeReviewScopeEvidenceOnly
		if evidence && assessment.Status != models.CodeReviewAssessmentReserved && assessment.Status != models.CodeReviewAssessmentRunning && assessment.Status != models.CodeReviewAssessmentPublishing {
			return nil
		}
		if evidence {
			manifest, err := decodeAssessmentManifest(assessment.InputManifest)
			if err != nil {
				return err
			}
			usesGrant = manifest.Request.PRSizeLimitOverride
			request = &ReviewRequestContext{Body: manifest.Request.SubstantiveText, UseReviewHistory: manifest.Request.UseReviewHistory}
		}
	}
	activeFull := metadata.Status == models.CodeReviewSessionStatusQueued || metadata.Status == models.CodeReviewSessionStatusRunning
	if !usesGrant || (!evidence && !activeFull) {
		return nil
	}
	state.Generation++
	now := s.scheduling.now()
	if state.PendingInput == nil {
		request = resolvePRSizeLimitOverride(request, false,
			ghservice.CodeReviewPullRequestSnapshot{HeadSHA: state.HeadSHA, BaseSHA: state.BaseSHA, BaseRef: state.BaseRef})
		var disputeID *uuid.UUID
		if recorded := codeReviewRevisionContextString(session.RevisionContext, "triggering_dispute_id"); recorded != "" {
			parsed, err := uuid.Parse(recorded)
			if err != nil {
				return fmt.Errorf("read restored review dispute identity: %w", err)
			}
			disputeID = &parsed
		}
		input := ReviewChangedInput{
			OrgID: orgID, RepositoryID: state.RepositoryID, PullRequestID: prID,
			ExplicitRequest: true, TriggerSource: metadata.TriggerSource, TriggeringDisputeID: disputeID,
			RequestContext: request, ChangeReason: "schedule.restore_size_limits",
			RequestedReviewerLogin: codeReviewRevisionContextString(session.RevisionContext, "requested_reviewer_login"),
			RequestedTeamSlug:      codeReviewRevisionContextString(session.RevisionContext, "requested_team_slug"),
		}
		state.PendingInput, err = db.EncodeCodeReviewScheduleInput(scheduledReviewIntent{
			Input: input, Mode: models.CodeReviewReviewNow, Force: true, NeedsSnapshot: true,
		})
		if err != nil {
			return err
		}
		state.FirstPendingAt = &now
		state.State = models.CodeReviewScheduleWaiting
		state.WaitReason = models.CodeReviewWaitContext
		state.EligibleAt = nil
		state.RetryAt = &now
	}
	// Detach joined deliveries before settling the retired assessment. The
	// replacement wake must fulfill the same intent even for pre-capture joins.
	if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='pending',session_id=NULL,assessment_id=NULL,target_generation=$3
 WHERE org_id=$1 AND pull_request_id=$2 AND (status='pending' OR
 (status='joined' AND session_id=$4 AND (assessment_id=$5 OR (assessment_id IS NULL AND NOT $6))))`,
		orgID, prID, state.Generation, sessionID, state.ActiveAssessmentID, evidence); err != nil {
		return err
	}
	if evidence {
		if err := db.RevokeUnsentScheduledEvidence(ctx, tx, orgID, state); err != nil {
			return err
		}
	} else if err := db.RevokeScheduledCodeReviews(ctx, tx, orgID, prID, "", &sessionID, state); err != nil && !errors.Is(err, db.ErrCodeReviewPublicationPending) {
		return err
	}
	return db.UpsertCodeReviewWake(ctx, tx, orgID, prID, now)
}

func (s *Service) ListPendingSchedules(ctx context.Context, orgID uuid.UUID, repoID, after *uuid.UUID, limit int) ([]models.CodeReviewScheduledTarget, error) {
	if !s.SchedulingEnabled() {
		return nil, fmt.Errorf("review scheduling unavailable")
	}
	return s.scheduling.store.ListPending(ctx, orgID, repoID, after, limit)
}

func (s *Service) retryScheduledReview(ctx context.Context, input RetryReviewInput) (RetryReviewResult, error) {
	source, err := s.metadata.GetBySessionID(ctx, input.OrgID, input.SessionID)
	if err != nil {
		return RetryReviewResult{}, err
	}
	readSnapshot := s.prepareScheduleSnapshot(ctx, input.OrgID, source.RepositoryID)
	var result RetryReviewResult
	err = s.scheduling.store.WithLockedPR(ctx, input.OrgID, source.RepositoryID, source.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		scoped := s.transactionalService(tx)
		identity := "retry:" + source.SessionID.String()
		var existingSession *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT session_id FROM code_review_requests WHERE org_id=$1 AND pull_request_id=$2 AND source_kind='retry' AND source_identity=$3`, input.OrgID, source.PullRequestID, identity).Scan(&existingSession)
		if err == nil && existingSession != nil {
			metadata, loadErr := scoped.metadata.GetBySessionID(ctx, input.OrgID, *existingSession)
			if loadErr != nil {
				return loadErr
			}
			result = RetryReviewResult{SessionID: *existingSession, PreviousSessionID: source.SessionID, MetadataID: metadata.ID}
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		active, err := db.HasActiveCodeReview(ctx, tx, input.OrgID, source.PullRequestID, codeReviewJobEnqueueGracePeriod)
		if err != nil {
			return err
		}
		if active {
			return &RetryReviewConflictError{Code: RetryReviewConflictNewerAttempt, Message: "A review is still active. Wait for it to finish before retrying."}
		}
		pr, err := db.NewPullRequestStore(tx).GetByID(ctx, input.OrgID, source.PullRequestID)
		if err != nil {
			return err
		}
		snapshot, err := readSnapshot(ctx, pr.GitHubPRNumber)
		if err != nil {
			return err
		}
		if snapshot.State != "open" {
			return ErrReviewIneligible
		}
		if snapshot.HeadSHA != source.HeadSHA {
			return &RetryReviewConflictError{Code: RetryReviewConflictHeadChanged, Message: "Pull request head changed. Request a review of the latest revision."}
		}
		result, err = scoped.retryReview(ctx, input, &snapshot, s.cfg.PRSizeLimitOverridesEnabled && state.SizeLimitsOverridden)
		if err != nil {
			return err
		}
		observeScheduledStart(state, snapshot, s.scheduling.now())
		if err := bindScheduledSession(ctx, tx, input.OrgID, result.SessionID, state.Generation); err != nil {
			return err
		}
		if err := bindScheduledInputs(ctx, tx, input.OrgID, result.SessionID, reviewSnapshotInputs(snapshot)); err != nil {
			return err
		}
		state.ActiveSessionID = &result.SessionID
		state.State = models.CodeReviewScheduleRunning
		_, _, err = db.RecordCodeReviewRequest(ctx, tx, input.OrgID, source.RepositoryID, source.PullRequestID, "retry", identity, models.CodeReviewReviewNow, identity, state.Generation, nil)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE code_review_requests SET session_id=$4,retry_of_session_id=$5,status='satisfied' WHERE org_id=$1 AND pull_request_id=$2 AND source_kind='retry' AND source_identity=$3`, input.OrgID, source.PullRequestID, identity, result.SessionID, source.SessionID)
		return err
	})
	return result, err
}

// Disputes keep their individual provenance and dedicated starter jobs. They
// share the PR admission lock without coalescing distinct objections away.
func (s *Service) handleSerializedReviewChanged(ctx context.Context, input ReviewChangedInput) (ReviewRequestedResult, error) {
	available, err := s.ReviewSandboxAvailable(ctx, input.OrgID, input.RepositoryID, input.PullRequestID)
	if err != nil {
		return ReviewRequestedResult{}, err
	}
	if !available {
		return ReviewRequestedResult{Processed: true, Deferred: true, IgnoredReason: "sandbox_capacity"}, nil
	}
	readSnapshot := s.prepareScheduleSnapshot(ctx, input.OrgID, input.RepositoryID)
	var result ReviewRequestedResult
	err = s.scheduling.store.WithLockedPR(ctx, input.OrgID, input.RepositoryID, input.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		scoped := s.transactionalService(tx)
		snapshot, err := readSnapshot(ctx, input.GitHubPRNumber)
		if err != nil {
			return err
		}
		if snapshot.State != "open" {
			result.IgnoredReason = "pull_request_closed"
			return nil
		}
		active, err := db.HasActiveCodeReview(ctx, tx, input.OrgID, input.PullRequestID, codeReviewJobEnqueueGracePeriod)
		if err != nil {
			return err
		}
		if active {
			result.Deferred = true
			return nil
		}
		input.HeadSHA = snapshot.HeadSHA
		input.BaseSHA = snapshot.BaseSHA
		input.BaseRef = snapshot.BaseRef
		policy, err := scoped.policies.ResolvePolicy(ctx, input.OrgID)
		if err != nil {
			return err
		}
		input.RequestContext = resolvePRSizeLimitOverride(input.RequestContext, s.cfg.PRSizeLimitOverridesEnabled && state.SizeLimitsOverridden && policy.Config.RiskPolicy.AllowSizeLimitOverride, snapshot)
		result, err = scoped.HandleReviewChanged(ctx, input)
		if err != nil {
			return err
		}
		if result.SessionID != uuid.Nil && !result.Reused {
			observeScheduledStart(state, snapshot, s.scheduling.now())
			if err := bindScheduledSession(ctx, tx, input.OrgID, result.SessionID, state.Generation); err != nil {
				return err
			}
			if err := bindScheduledInputs(ctx, tx, input.OrgID, result.SessionID, reviewSnapshotInputs(snapshot)); err != nil {
				return err
			}
			state.ActiveSessionID = &result.SessionID
			state.State = models.CodeReviewScheduleRunning
		}
		return nil
	})
	return result, err
}

// schedule_generation is independent of change_key: retries and disputes keep
// their own identity keys, while every newly allocated scheduled session is
// bound to the generation that admitted it in the same transaction.
func bindScheduledSession(ctx context.Context, tx pgx.Tx, orgID, sessionID uuid.UUID, generation int64) error {
	_, err := tx.Exec(ctx, `UPDATE sessions SET revision_context=jsonb_set(COALESCE(revision_context,'{}'::jsonb),'{schedule_generation}',to_jsonb($3::bigint)) WHERE org_id=$1 AND id=$2`, orgID, sessionID, generation)
	return err
}

func scheduledSessionGeneration(raw json.RawMessage) (int64, bool, error) {
	var value struct {
		Generation json.RawMessage `json:"schedule_generation"`
		ChangeKey  string          `json:"change_key"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false, err
	}
	if len(value.Generation) != 0 {
		var generation int64
		if err := json.Unmarshal(value.Generation, &generation); err != nil {
			return 0, false, err
		}
		if generation < 1 {
			return 0, false, fmt.Errorf("invalid review schedule generation")
		}
		return generation, true, nil
	}
	if strings.HasPrefix(value.ChangeKey, "schedule:") {
		generation, err := strconv.ParseInt(strings.TrimPrefix(value.ChangeKey, "schedule:"), 10, 64)
		if err != nil || generation < 1 {
			return 0, false, fmt.Errorf("invalid legacy review schedule generation %q", value.ChangeKey)
		}
		return generation, true, nil
	}
	return 0, false, nil
}

func observeScheduledStart(state *models.CodeReviewPRState, snapshot ghservice.CodeReviewPullRequestSnapshot, now time.Time) {
	state.Generation++
	if state.LastMaterialChangeAt == nil || state.HeadSHA != snapshot.HeadSHA || state.BaseSHA != snapshot.BaseSHA || state.BaseRef != snapshot.BaseRef {
		state.LastMaterialChangeAt = &now
	}
	state.HeadSHA, state.BaseSHA, state.BaseRef = snapshot.HeadSHA, snapshot.BaseSHA, snapshot.BaseRef
	state.IsDraft = snapshot.IsDraft
	state.SnapshotObservedAt = &now
}

// Adopt only the latest, still-active untagged attempt and never reinterpret a
// pending forced replacement as its provenance. Bind before any generation
// advance so old sessions remain fenced even when hashes have not changed.
func adoptLegacyScheduledSession(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState, latest models.CodeReviewSessionMetadata, baseRef string, now time.Time) error {
	if latest.Status != models.CodeReviewSessionStatusQueued && latest.Status != models.CodeReviewSessionStatusRunning {
		return nil
	}
	session, err := db.NewSessionStore(tx).GetByID(ctx, latest.OrgID, latest.SessionID)
	if err != nil {
		return err
	}
	_, bound, err := scheduledSessionGeneration(session.RevisionContext)
	if err != nil || bound {
		return err
	}
	if state.PendingInput != nil {
		var pending scheduledReviewIntent
		if err := json.Unmarshal(state.PendingInput, &pending); err != nil {
			return err
		}
		if pending.Force {
			return nil
		}
	}
	if state.Generation == 0 {
		// Legacy sessions predate the PR state row. Establish their baseline
		// before binding; an equivalent first event must not revoke them.
		state.Generation = 1
		state.HeadSHA, state.BaseSHA, state.BaseRef = latest.HeadSHA, latest.BaseSHA, baseRef
		state.LastMaterialChangeAt = &now
	}
	if state.HeadSHA != latest.HeadSHA || state.BaseSHA != latest.BaseSHA || (state.ActiveSessionID != nil && *state.ActiveSessionID != latest.SessionID) {
		return nil
	}
	return bindScheduledSession(ctx, tx, latest.OrgID, latest.SessionID, state.Generation)
}

// ValidateScheduledExecution fences fan-out and publication by both provider
// revision and persisted admission generation. Revocation is durable because
// workers deliberately finish their jobs successfully when this returns false.
func (s *Service) ValidateScheduledExecution(ctx context.Context, orgID, prID, sessionID uuid.UUID) (bool, error) {
	if !s.SchedulingEnabled() {
		return true, nil
	}
	metadata, err := s.metadata.GetBySessionID(ctx, orgID, sessionID)
	if err != nil {
		return false, err
	}
	readSnapshot := s.prepareScheduleSnapshot(ctx, orgID, metadata.RepositoryID)
	valid, refreshTarget := false, false
	err = s.scheduling.store.WithLockedPR(ctx, orgID, metadata.RepositoryID, prID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		store := db.NewCodeReviewStore(tx)
		metadata, err := store.GetBySessionID(ctx, orgID, sessionID)
		if err != nil {
			return err
		}
		if metadata.PullRequestID != prID {
			return fmt.Errorf("review session does not belong to pull request")
		}
		if metadata.Status == models.CodeReviewSessionStatusStale || metadata.Status == models.CodeReviewSessionStatusCancelled || metadata.Status == models.CodeReviewSessionStatusFailed {
			return nil
		}
		pr, err := db.NewPullRequestStore(tx).GetByID(ctx, orgID, prID)
		if err != nil {
			return err
		}
		snapshot, err := readSnapshot(ctx, pr.GitHubPRNumber)
		if err != nil {
			return err
		}
		latest, err := store.GetLatestByPullRequest(ctx, orgID, prID)
		if err != nil {
			return err
		}
		if latest.SessionID == sessionID {
			if err := adoptLegacyScheduledSession(ctx, tx, state, latest, snapshot.BaseRef, s.scheduling.now()); err != nil {
				return err
			}
		}
		session, err := db.NewSessionStore(tx).GetByID(ctx, orgID, sessionID)
		if err != nil {
			return err
		}
		generation, bound, err := scheduledSessionGeneration(session.RevisionContext)
		if err != nil {
			return err
		}
		var inputs *scheduledReviewInputs
		if metadata.Status == models.CodeReviewSessionStatusQueued || metadata.Status == models.CodeReviewSessionStatusRunning {
			inputs, err = scheduledSessionInputs(ctx, tx, orgID, sessionID, session.RevisionContext)
			if err != nil {
				return err
			}
		}
		refreshTarget = snapshot.State != "open" || snapshot.HeadSHA != metadata.HeadSHA || snapshot.BaseSHA != metadata.BaseSHA || snapshot.BaseRef != state.BaseRef || inputs.changed(reviewSnapshotInputs(snapshot))
		valid = !refreshTarget && bound && generation == state.Generation
		if valid {
			now := s.scheduling.now()
			state.IsDraft = snapshot.IsDraft
			state.SnapshotObservedAt = &now
		}
		if !valid && !refreshTarget && (metadata.Status == models.CodeReviewSessionStatusQueued || metadata.Status == models.CodeReviewSessionStatusRunning) {
			err = db.RevokeScheduledCodeReviews(ctx, tx, orgID, prID, "", &sessionID, state)
		}
		return err
	})
	if err != nil || valid {
		return valid, err
	}
	if refreshTarget {
		// Persist replacement intent before revoking the old session. If the
		// refresh fails, its worker must retry and can still recover the intent.
		if _, err = s.scheduleReview(ctx, ReviewChangedInput{OrgID: orgID, RepositoryID: metadata.RepositoryID, PullRequestID: prID}, models.CodeReviewEnsureCurrent, false, nil); err != nil {
			return false, err
		}
		err = s.scheduling.store.WithLockedPR(ctx, orgID, metadata.RepositoryID, prID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
			store := db.NewCodeReviewStore(tx)
			current, err := store.GetBySessionID(ctx, orgID, sessionID)
			if err != nil {
				return err
			}
			if current.Status != models.CodeReviewSessionStatusQueued && current.Status != models.CodeReviewSessionStatusRunning {
				return nil
			}
			err = db.RevokeScheduledCodeReviews(ctx, tx, orgID, prID, "", &sessionID, state)
			return err
		})
		if err != nil {
			return false, err
		}
	}
	return false, s.cancelStaleScheduledThreads(ctx, orgID, prID)
}

// Provider outages retain intent with a visible reason and release the worker
// lease without burning attempts or repeatedly allocating replacement jobs.
func (s *Service) deferUnavailableSchedule(ctx context.Context, wake models.CodeReviewScheduleWake, state models.CodeReviewPRState, cause error) error {
	s.logger.Warn().Err(cause).Str("org_id", wake.OrgID.String()).Str("pull_request_id", wake.PullRequestID.String()).Msg("review scheduling waiting for GitHub")
	now := s.scheduling.now()
	delay := time.Minute
	classification := ghservice.ClassifyRetry(cause, now)
	if classification.RetryAfter != nil && *classification.RetryAfter > delay {
		delay = *classification.RetryAfter
	}
	at := now.Add(delay)
	return s.scheduling.store.WithLockedPR(ctx, wake.OrgID, state.RepositoryID, wake.PullRequestID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		id, hasID := jobctx.JobIDFromContext(ctx)
		token, hasToken := jobctx.LockTokenFromContext(ctx)
		if !hasID || !hasToken {
			return fmt.Errorf("schedule context wait requires worker lease")
		}
		jobs := db.NewJobStore(tx)
		var ok bool
		var err error
		if current.PendingInput == nil {
			ok, err = jobs.MarkSucceededWithLease(ctx, id, token)
		} else {
			current.State = models.CodeReviewScheduleWaiting
			current.WaitReason = models.CodeReviewWaitContext
			current.RetryAt = &at
			current.EligibleAt = nil
			ok, err = jobs.RetryWithoutConsumingAttemptWithLease(ctx, id, token, "waiting for GitHub snapshot", at)
		}
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("schedule wake lease lost")
		}
		return nil
	})
}
