package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/github/identity"
	"github.com/assembledhq/143/internal/services/github/ratelimit"
	githubtelemetry "github.com/assembledhq/143/internal/services/github/telemetry"
)

const (
	// prHealthStaleAfter bounds how far behind GitHub the background reconciler
	// is allowed to let an open PR drift. It is deliberately loose because that
	// sweep touches every open PR in the org and is the dominant consumer of the
	// REST budget. PR_HEALTH_SWEEP_STALE_AFTER can widen the sweep's own
	// candidate cutoff; background health reads keep this value.
	prHealthStaleAfter = 10 * time.Minute
	// Five periodic passes provide capacity for an ordinary open population
	// within roughly fifty minutes, before queueing, deferrals, or errors. Keep
	// the candidate list and its population query bounded for larger tenants.
	prHealthCatchupPasses    = 5
	prHealthCandidateLimit   = 200
	prHealthPopulationCap    = prHealthCatchupPasses * prHealthCandidateLimit
	prHealthSweepConcurrency = 2
	// Bound how long a sweep admits new health candidates. An already started
	// shared sync retains its existing two-minute timeout; credential resolution
	// and independent recovery work do not acquire a new overall deadline.
	prHealthSweepStartBudget = 7 * time.Minute
	// prHealthReadStaleAfter is the tighter budget for interactive reads only —
	// GetPullRequestHealth serving the HTTP endpoint. Projected check rebuilds
	// never recompute summary.MergeState (see rebuildProjectedHealthSummary), so
	// an authoritative readback is the only thing that flips a PR from
	// behind/blocked to clean once CI goes green; at prHealthStaleAfter the
	// merge button would stay disabled for ten minutes after the last check
	// passed.
	//
	// Background callers must NOT inherit this budget. getPullRequestHealth is
	// also reached from the auto-repair coordinator, which both the
	// sync_pull_request_state and rebuild_pull_request_health job handlers
	// invoke — letting that path refresh every two minutes would re-request the
	// readback that check projection just avoided. They pass
	// healthBuildOptions.asyncRefreshAfter instead.
	prHealthReadStaleAfter     = 2 * time.Minute
	prHealthSyncQueue          = "default"
	prHealthSyncJobType        = "sync_pull_request_state"
	prHealthRebuildJobType     = "rebuild_pull_request_health"
	prHealthReconcileJobType   = "reconcile_pull_request_state"
	prHealthEnrichJobType      = "enrich_pull_request_health"
	prMergeWhenReadyJobType    = "merge_pull_request_when_ready"
	prHealthWebhookDebounce    = 5 * time.Second
	prHealthCheckBaselineDelay = 15 * time.Second
	prHealthCheckBatchDelay    = 5 * time.Minute
	maxHealthRebuildAttempts   = 3
	requiredChecksCacheTTL     = 24 * time.Hour
	noRequiredChecksCacheTTL   = 6 * time.Hour
	prHealthSyncTimeout        = 2 * time.Minute
)

type PullRequestSyncReason string

const (
	PullRequestSyncReasonInitial          PullRequestSyncReason = "initial"
	PullRequestSyncReasonHeadChanged      PullRequestSyncReason = "head_changed"
	PullRequestSyncReasonBaseChanged      PullRequestSyncReason = "base_changed"
	PullRequestSyncReasonReadyForReview   PullRequestSyncReason = "ready_for_review"
	PullRequestSyncReasonIncomplete       PullRequestSyncReason = "incomplete_check_set"
	PullRequestSyncReasonStaleReconcile   PullRequestSyncReason = "stale_reconcile"
	PullRequestSyncReasonMergeSafety      PullRequestSyncReason = "merge_safety"
	PullRequestSyncReasonCodeReview       PullRequestSyncReason = "code_review"
	PullRequestSyncReasonRepair           PullRequestSyncReason = "repair"
	PullRequestSyncReasonManual           PullRequestSyncReason = "manual"
	PullRequestSyncReasonMergeabilityWait PullRequestSyncReason = "mergeability_wait"
)

func (r PullRequestSyncReason) Validate() error {
	switch r {
	case PullRequestSyncReasonInitial,
		PullRequestSyncReasonHeadChanged,
		PullRequestSyncReasonBaseChanged,
		PullRequestSyncReasonReadyForReview,
		PullRequestSyncReasonIncomplete,
		PullRequestSyncReasonStaleReconcile,
		PullRequestSyncReasonMergeSafety,
		PullRequestSyncReasonCodeReview,
		PullRequestSyncReasonRepair,
		PullRequestSyncReasonManual,
		PullRequestSyncReasonMergeabilityWait:
		return nil
	default:
		return fmt.Errorf("invalid pull request sync reason %q", r)
	}
}

func (r PullRequestSyncReason) coalesces() bool {
	switch r {
	case PullRequestSyncReasonInitial, PullRequestSyncReasonStaleReconcile, PullRequestSyncReasonMergeabilityWait:
		return true
	default:
		return false
	}
}

type pullRequestSyncReasonContextKey struct{}

func WithPullRequestSyncReason(ctx context.Context, reason PullRequestSyncReason) context.Context {
	return context.WithValue(ctx, pullRequestSyncReasonContextKey{}, reason)
}

func PullRequestSyncReasonFromContext(ctx context.Context) PullRequestSyncReason {
	reason, ok := pullRequestSyncReasonAttribute(ctx)
	if !ok {
		return PullRequestSyncReasonManual
	}
	return reason
}

// pullRequestSyncReasonAttribute is the raw lookup behind
// PullRequestSyncReasonFromContext. It keeps "no reason attached" distinct from
// "manual" so GitHub request telemetry can leave requests made outside a sync
// flow unlabeled instead of mislabeling them as operator-initiated.
func pullRequestSyncReasonAttribute(ctx context.Context) (PullRequestSyncReason, bool) {
	reason, ok := ctx.Value(pullRequestSyncReasonContextKey{}).(PullRequestSyncReason)
	if !ok || reason.Validate() != nil {
		return "", false
	}
	return reason, true
}

var (
	ErrPullRequestMergeabilityPending    = errors.New("pull request mergeability is still being checked by GitHub")
	ErrPullRequestRepositoryDisconnected = errors.New("pull request repository is disconnected")
	ErrPullRequestHealthSyncSuperseded   = errors.New("pull request health refresh was superseded")
	defaultMergeabilityRetryDelays       = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}
)

type gitHubPullRequestDetails struct {
	Draft          bool       `json:"draft"`
	Number         int        `json:"number"`
	HTMLURL        string     `json:"html_url"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	State          string     `json:"state"`
	Merged         bool       `json:"merged"`
	MergedAt       *time.Time `json:"merged_at"`
	UpdatedAt      *time.Time `json:"updated_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Mergeable      *bool      `json:"mergeable"`
	MergeableState string     `json:"mergeable_state"`
	Head           struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			Fork bool `json:"fork"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	User struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

type gitHubCheckRunsResponse struct {
	TotalCount int              `json:"total_count"`
	CheckRuns  []gitHubCheckRun `json:"check_runs"`
}

type gitHubCombinedStatusResponse struct {
	TotalCount int                  `json:"total_count"`
	Statuses   []gitHubCommitStatus `json:"statuses"`
}

type gitHubBranchResponse struct {
	Protected  bool `json:"protected"`
	Protection struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	} `json:"protection"`
}

type requiredStatusChecksCacheEntry struct {
	Required  bool      `json:"required"`
	CheckedAt time.Time `json:"checked_at"`
}

type gitHubCheckRun struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	HTMLURL     string     `json:"html_url"`
	Conclusion  string     `json:"conclusion"`
	Status      string     `json:"status"`
	DetailsURL  string     `json:"details_url"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	App         struct {
		Slug string `json:"slug"`
	} `json:"app"`
	Output struct {
		Title            string `json:"title"`
		Summary          string `json:"summary"`
		Text             string `json:"text"`
		AnnotationsCount int    `json:"annotations_count"`
		AnnotationsURL   string `json:"annotations_url"`
	} `json:"output"`
}

type gitHubCommitStatus struct {
	ID          int64      `json:"id"`
	Context     string     `json:"context"`
	State       string     `json:"state"`
	TargetURL   string     `json:"target_url"`
	Description string     `json:"description"`
	CreatedAt   *time.Time `json:"created_at"`
	UpdatedAt   *time.Time `json:"updated_at"`
}

type gitHubCheckRunAnnotation struct {
	Path            string `json:"path"`
	StartLine       int    `json:"start_line"`
	EndLine         int    `json:"end_line"`
	AnnotationLevel string `json:"annotation_level"`
	Message         string `json:"message"`
}

// healthBuildOptions tunes how much derived state a health build populates for
// callers that do not read all of it.
type healthBuildOptions struct {
	// A check projection already schedules its own budgeted verification.
	skipSync bool

	// skipAutoRepairAttemptState omits AutoRepairExhaustedActions, which only
	// the PR health UI consumes. Populating it costs an organization load, a
	// session load, a user load, and up to two attempt-count queries, so the
	// automatic repair coordinator — which resolves its own policy and rechecks
	// the attempt budget directly — skips it on its webhook-driven path.
	skipAutoRepairAttemptState bool

	// asyncRefreshAfter overrides how stale the persisted GitHub snapshot may be
	// before this read enqueues a background readback. Zero means
	// prHealthReadStaleAfter, the tight budget appropriate for a human waiting
	// on the merge button. Background callers pass prHealthStaleAfter so they
	// track the default reconcile cadence instead of re-arming the readback
	// that the check-webhook heuristic just avoided.
	asyncRefreshAfter time.Duration
}

func (o healthBuildOptions) staleAfter() time.Duration {
	if o.asyncRefreshAfter > 0 {
		return o.asyncRefreshAfter
	}
	return prHealthReadStaleAfter
}

func (s *PRService) GetPullRequestHealth(ctx context.Context, orgID, pullRequestID uuid.UUID) (*models.PullRequestHealthResponse, error) {
	return s.getPullRequestHealth(ctx, orgID, pullRequestID, healthBuildOptions{})
}

func (s *PRService) getPullRequestHealth(ctx context.Context, orgID, pullRequestID uuid.UUID, opts healthBuildOptions) (*models.PullRequestHealthResponse, error) {
	pr, err := s.pullRequests.GetByID(ctx, orgID, pullRequestID)
	if err != nil {
		return nil, err
	}

	needsInlineSync := !opts.skipSync && (pr.GitHubStateSyncedAt == nil || pr.HealthVersion == 0) && pr.Status == models.PullRequestStatusOpen
	needsAsyncRefresh := !opts.skipSync && pr.Status == models.PullRequestStatusOpen && pr.GitHubStateSyncedAt != nil && time.Since(*pr.GitHubStateSyncedAt) > opts.staleAfter()
	var linkedRepo *models.Repository
	if pr.Status == models.PullRequestStatusOpen && s.repos != nil {
		repo, repoErr := s.repos.GetByFullNameAnyStatus(ctx, orgID, pr.GitHubRepo)
		if repoErr == nil {
			linkedRepo = &repo
			if repoBlocksPullRequestHealthSync(repo) {
				resp, err := s.buildPullRequestHealthResponse(ctx, pr, opts)
				if err != nil {
					return nil, err
				}
				applyPullRequestHealthRepositoryMetadata(resp, repo)
				blockPullRequestHealthSync(resp)
				return resp, nil
			}
		} else if !errors.Is(repoErr, pgx.ErrNoRows) {
			s.logger.Warn().Err(repoErr).Str("repo", pr.GitHubRepo).Msg("failed to load repository before pull request health sync")
		}
	}

	if needsInlineSync {
		syncCtx := WithPullRequestSyncReason(ctx, PullRequestSyncReasonInitial)
		if err := s.SyncPullRequestState(syncCtx, orgID, pullRequestID); err != nil {
			if errors.Is(err, ErrPullRequestMergeabilityPending) {
				s.enqueuePullRequestStateSync(ctx, pr, PullRequestSyncReasonMergeabilityWait)
			} else if errors.Is(err, ErrPullRequestRepositoryDisconnected) {
				resp, buildErr := s.buildPullRequestHealthResponse(ctx, pr, opts)
				if buildErr != nil {
					return nil, buildErr
				}
				if linkedRepo != nil {
					applyPullRequestHealthRepositoryMetadata(resp, *linkedRepo)
				}
				blockPullRequestHealthSync(resp)
				return resp, nil
			} else {
				s.logger.Warn().Err(err).Str("pull_request_id", pullRequestID.String()).Msg("failed to sync pull request health inline")
			}
		}
		pr, err = s.pullRequests.GetByID(ctx, orgID, pullRequestID)
		if err != nil {
			return nil, err
		}
	} else if needsAsyncRefresh {
		s.enqueuePullRequestStateSync(ctx, pr, PullRequestSyncReasonStaleReconcile)
	}

	resp, err := s.buildPullRequestHealthResponse(ctx, pr, opts)
	if err != nil {
		return nil, err
	}
	if linkedRepo != nil {
		applyPullRequestHealthRepositoryMetadata(resp, *linkedRepo)
	}

	if pr.Status == models.PullRequestStatusOpen && resp.FailingTestCount > 0 && !resp.EnrichmentReady && !resp.EnrichmentRequested {
		s.enqueuePullRequestHealthEnrichment(ctx, pr, resp.HealthVersion)
		resp.EnrichmentRequested = true
	}

	return resp, nil
}

func (s *PRService) buildPullRequestHealthResponse(ctx context.Context, pr models.PullRequest, opts healthBuildOptions) (*models.PullRequestHealthResponse, error) {
	resp := &models.PullRequestHealthResponse{
		PullRequestID:       pr.ID,
		PullRequestNumber:   pr.GitHubPRNumber,
		Repository:          pr.GitHubRepo,
		URL:                 pr.GitHubPRURL,
		Status:              pr.Status,
		MergeState:          pr.MergeState,
		SyncStatus:          pullRequestHealthSyncStatus(pr),
		HasConflicts:        pr.HasConflicts,
		FailingTestCount:    pr.FailingTestCount,
		NeedsAgentAction:    pr.NeedsAgentAction,
		GitHubStateSyncedAt: pr.GitHubStateSyncedAt,
		HealthVersion:       pr.HealthVersion,
		MergeWhenReady: models.PullRequestMergeWhenReadyStatus{
			State:                  pr.MergeWhenReadyState,
			RequestedByUserID:      pr.MergeWhenReadyRequestedBy,
			RequestedAt:            pr.MergeWhenReadyRequestedAt,
			RequestedHeadSHA:       pr.MergeWhenReadyHeadSHA,
			RequestedHealthVersion: pr.MergeWhenReadyHealthVersion,
			LastError:              pr.MergeWhenReadyError,
		},
	}
	derivePullRequestRepairActions(resp)
	if pr.HeadSHA != nil {
		resp.HeadSHA = *pr.HeadSHA
	}
	if pr.BaseSHA != nil {
		resp.BaseSHA = *pr.BaseSHA
	}

	current, err := s.pullRequests.GetHealthCurrent(ctx, pr.OrgID, pr.ID)
	if err == nil {
		// currentMatchesHead suppresses the cached health summary when it
		// describes a SHA the PR has already moved past (e.g. after a "Push
		// changes" follow-up). The HealthVersion != 0 short-circuit relies
		// on PullRequestStore.UpdateHeadSHA resetting health_version to 0
		// on every push — if a future writer changes that invariant the
		// SHA comparison must become unconditional, otherwise stale
		// "Resolve conflicts"/"Fix tests" banners can survive a fresh push.
		// resp.HeadSHA == "" preserves legacy behavior for PRs that never
		// had a head SHA recorded; nothing to compare against.
		currentMatchesHead := pr.HealthVersion != 0 || resp.HeadSHA == "" || current.HeadSHA == resp.HeadSHA
		var summary models.PullRequestHealthSummary
		if currentMatchesHead {
			if unmarshalErr := json.Unmarshal(current.SummaryJSON, &summary); unmarshalErr == nil {
				normalizeStoredCheckSummaries(&summary)
				resp.MergeState = summary.MergeState
				resp.HasConflicts = summary.HasConflicts
				resp.FailingTestCount = summary.FailingTestCount
				resp.NeedsAgentAction = summary.NeedsAgentAction
				resp.Checks = summary.Checks
				resp.HealthVersion = current.Version
				resp.HeadSHA = current.HeadSHA
				resp.BaseSHA = current.BaseSHA
				resp.ChecksConfirmed = summary.ChecksConfirmed
				if summary.CheckSetComplete == nil {
					// Summaries written before check-set completeness was persisted
					// remain readable until the next authoritative reconciliation.
					resp.ChecksConfirmed = resp.ChecksConfirmed || (len(summary.Checks) > 0 && determineChecksConfirmed(summary.Checks, false))
				}
				resp.EnrichmentStatus = current.EnrichmentStatus
				resp.EnrichmentRequested = current.EnrichmentStatus == models.PullRequestHealthEnrichmentStatusPending
				resp.EnrichmentReady = current.EnrichmentStatus == models.PullRequestHealthEnrichmentStatusReady
				derivePullRequestRepairActions(resp)
			}
		} else {
			s.logger.Info().
				Str("pull_request_id", pr.ID.String()).
				Str("pr_head_sha", resp.HeadSHA).
				Str("health_head_sha", current.HeadSHA).
				Msg("skipping stale pull request health summary for newer PR head")
		}

		if resp.EnrichmentReady {
			snapshot, snapshotErr := s.pullRequests.GetHealthSnapshot(ctx, pr.OrgID, pr.ID, current.Version)
			if snapshotErr == nil {
				resp.ConflictDetailAvailable = len(snapshot.ConflictPayload) > 0
				resp.FailingTestDetailAvailable = len(snapshot.FailingTestsPayload) > 0
			}
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if err := s.populateActiveRepairs(ctx, pr, resp); err != nil {
		return nil, err
	}
	if !opts.skipAutoRepairAttemptState {
		if err := s.populateAutoRepairAttemptState(ctx, pr, resp); err != nil {
			return nil, err
		}
	}
	resp.Summary = buildPRHealthSummaryText(*resp)
	return resp, nil
}

func (s *PRService) populateActiveRepairs(ctx context.Context, pr models.PullRequest, resp *models.PullRequestHealthResponse) error {
	if resp.HealthVersion == 0 || s.sessions == nil {
		return nil
	}

	var (
		runs []models.PullRequestRepairRun
		err  error
	)
	if resp.HeadSHA != "" {
		runs, err = s.pullRequests.ListActiveRepairRunsByHead(ctx, pr.OrgID, pr.ID, resp.HeadSHA)
	} else {
		runs, err = s.pullRequests.ListActiveRepairRuns(ctx, pr.OrgID, pr.ID, resp.HealthVersion)
	}
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}

	sessionIDs := make([]uuid.UUID, 0, len(runs))
	seenSessionIDs := make(map[uuid.UUID]struct{}, len(runs))
	for _, run := range runs {
		if _, ok := seenSessionIDs[run.SessionID]; ok {
			continue
		}
		seenSessionIDs[run.SessionID] = struct{}{}
		sessionIDs = append(sessionIDs, run.SessionID)
	}

	sessions, err := s.sessions.ListByIDs(ctx, pr.OrgID, sessionIDs)
	if err != nil {
		return fmt.Errorf("list repair sessions for pull request health: %w", err)
	}
	sessionsByID := make(map[uuid.UUID]models.Session, len(sessions))
	for _, session := range sessions {
		sessionsByID[session.ID] = session
	}

	activeRepairs := make([]models.PullRequestActiveRepair, 0, len(runs))
	for _, run := range runs {
		session, ok := sessionsByID[run.SessionID]
		if !ok || isSessionTerminalStatus(session.Status) {
			continue
		}
		activeRepairs = append(activeRepairs, models.PullRequestActiveRepair{
			ActionType:    run.ActionType,
			SessionID:     run.SessionID,
			ThreadID:      run.ThreadID,
			SessionStatus: session.Status,
			HealthVersion: run.HealthVersion,
			AutoAttempt:   run.AutoAttempt,
		})
	}

	if len(activeRepairs) > 0 {
		resp.ActiveRepairs = activeRepairs
		resp.CanMerge = false
	}
	return nil
}

func (s *PRService) populateAutoRepairAttemptState(ctx context.Context, pr models.PullRequest, resp *models.PullRequestHealthResponse) error {
	if pr.Status != models.PullRequestStatusOpen || resp.HeadSHA == "" || s.pullRequests == nil || s.orgs == nil {
		return nil
	}
	org, err := s.orgs.GetByID(ctx, pr.OrgID)
	if err != nil {
		return fmt.Errorf("load organization settings for automatic repair state: %w", err)
	}
	settings, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		return fmt.Errorf("parse organization settings for automatic repair state: %w", err)
	}
	policy := autoRepairPolicy{
		ResolveConflicts: settings.SessionAutomation.AutomaticFollowThrough.EffectiveResolveConflictsWhenIdle(),
		FixTests:         settings.SessionAutomation.AutomaticFollowThrough.EffectiveFixTestsWhenIdle(),
	}
	// Personal preferences can independently flip either action on or off, so
	// resolve the effective policy whenever the PR has an owning session. This
	// keeps the exhausted-action badges aligned with what MaybeStartAutoRepair
	// would actually attempt.
	if pr.SessionID != nil && s.sessions != nil && s.users != nil {
		session, err := s.sessions.GetByID(ctx, pr.OrgID, *pr.SessionID)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("load session for automatic repair state: %w", err)
			}
		} else {
			policy, _, err = s.applySessionAutoRepairOverride(ctx, policy, session)
			if err != nil {
				return err
			}
		}
	}
	if !policy.ResolveConflicts && !policy.FixTests {
		return nil
	}
	for _, action := range []models.PullRequestRepairActionType{models.PullRequestRepairActionTypeResolveConflicts, models.PullRequestRepairActionTypeFixTests} {
		if action == models.PullRequestRepairActionTypeResolveConflicts && !policy.ResolveConflicts {
			continue
		}
		if action == models.PullRequestRepairActionTypeFixTests && !policy.FixTests {
			continue
		}
		exhausted, err := s.autoRepairBudgetExhausted(ctx, pr.OrgID, pr.ID, action, resp.HeadSHA)
		if err != nil {
			return err
		}
		if exhausted {
			resp.AutoRepairExhaustedActions = append(resp.AutoRepairExhaustedActions, action)
		}
	}
	return nil
}

func derivePullRequestRepairActions(resp *models.PullRequestHealthResponse) {
	if resp.SyncStatus == models.PullRequestHealthSyncStatusBlocked {
		resp.CanResolveConflicts = false
		resp.CanFixTests = false
		resp.CanMerge = false
		return
	}

	resp.CanResolveConflicts = resp.HasConflicts || resp.MergeState == models.PullRequestMergeStateConflicted
	resp.CanFixTests = resp.FailingTestCount > 0 || checkSummariesHaveFailedCheck(resp.Checks)
	// CanMerge is the green-light counterpart to the repair flags: GitHub has
	// confirmed the branch is mergeable and the check state is authoritative.
	// Once GitHub health has been loaded, zero checks means "no CI rules
	// configured" and is mergeable. Before that health snapshot exists, zero
	// checks remains ambiguous and we keep merge hidden.
	resp.CanMerge = resp.Status == models.PullRequestStatusOpen &&
		resp.MergeState == models.PullRequestMergeStateClean &&
		checksAllowMerge(resp.ChecksConfirmed, resp.Checks)
}

func pullRequestHealthSyncStatus(pr models.PullRequest) models.PullRequestHealthSyncStatus {
	if pr.Status == models.PullRequestStatusOpen && (pr.GitHubStateSyncedAt == nil || pr.HealthVersion == 0 || pr.MergeState == models.PullRequestMergeStateMergeabilityPending || pr.MergeState == models.PullRequestMergeStateUnknown) {
		return models.PullRequestHealthSyncStatusPending
	}
	return models.PullRequestHealthSyncStatusSynced
}

func repoBlocksPullRequestHealthSync(repo models.Repository) bool {
	return repo.Status != models.RepositoryStatusActive
}

func applyPullRequestHealthRepositoryMetadata(resp *models.PullRequestHealthResponse, repo models.Repository) {
	resp.RepositoryID = &repo.ID
	resp.RepositoryStatus = &repo.Status
}

func blockPullRequestHealthSync(resp *models.PullRequestHealthResponse) {
	resp.SyncStatus = models.PullRequestHealthSyncStatusBlocked
	resp.SyncBlocker = models.PullRequestHealthSyncBlockerRepositoryDisconnected
	resp.CanResolveConflicts = false
	resp.CanFixTests = false
	resp.CanMerge = false
	resp.Summary = buildPRHealthSummaryText(*resp)
}

func checksAllowMerge(checksConfirmed bool, checks []models.PullRequestCheckSummary) bool {
	if !checksConfirmed {
		return false
	}
	for _, check := range checks {
		if classifyStoredCheckStatus(check) != models.PullRequestCheckStatusPassed {
			return false
		}
	}
	return true
}

func healthSummaryHasRepairableFailedChecks(summary models.PullRequestHealthSummary) bool {
	if summary.FailingTestCount > 0 {
		return true
	}
	return checkSummariesHaveFailedCheck(summary.Checks)
}

func checkSummariesHaveFailedCheck(checks []models.PullRequestCheckSummary) bool {
	for _, check := range checks {
		if classifyStoredCheckStatus(check) == models.PullRequestCheckStatusFailed {
			return true
		}
	}
	return false
}

func (s *PRService) SyncPullRequestState(ctx context.Context, orgID, pullRequestID uuid.UUID) error {
	reason := PullRequestSyncReasonFromContext(ctx)
	if reason == PullRequestSyncReasonIncomplete {
		return s.syncWebhookPullRequestChecks(ctx, orgID, pullRequestID)
	}
	if !reason.coalesces() {
		s.logger.Info().
			Str("org_id", orgID.String()).
			Str("pull_request_id", pullRequestID.String()).
			Str("sync_reason", string(reason)).
			Msg("starting uncoalesced github pull request health sync")
		return s.syncPullRequestState(ctx, orgID, pullRequestID)
	}
	readKey := orgID.String() + ":" + pullRequestID.String()
	if reason == PullRequestSyncReasonInitial {
		readKey += ":initial"
	}
	key := readKey
	var resolved *resolvedPullRequestHealthSync
	if s.backgroundQuotaFlightNeedsResolution(ctx) {
		var err error
		resolved, err = s.resolvePullRequestHealthSync(ctx, orgID, pullRequestID)
		if err != nil {
			reconciliationScopeFromContext(ctx).observe(nil, err)
			return err
		}
		key = s.backgroundQuotaFlightKey(ctx, key, resolved.resolution)
	}
	result := s.prHealthSyncGroup.DoChan(key, func() (any, error) {
		s.logger.Info().
			Str("org_id", orgID.String()).
			Str("pull_request_id", pullRequestID.String()).
			Str("sync_reason", string(reason)).
			Msg("starting github pull request health sync")
		syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), prHealthSyncTimeout)
		defer cancel()
		if key != readKey {
			return nil, s.syncBudgetedPullRequestState(syncCtx, readKey, orgID, pullRequestID, resolved)
		}
		return nil, s.syncResolvedPullRequestState(syncCtx, orgID, pullRequestID, resolved, false)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case completed := <-result:
		reconciliationScopeFromContext(ctx).observe(nil, completed.Err)
		if completed.Shared {
			s.logger.Debug().
				Str("org_id", orgID.String()).
				Str("pull_request_id", pullRequestID.String()).
				Str("requested_sync_reason", string(reason)).
				Msg("shared in-flight github pull request health sync")
		}
		return completed.Err
	}
}

// SyncCodeReviewPullRequestState refreshes authoritative health and returns the
// PR metadata fetched by that same refresh. It is synchronous and uncoalesced:
// a review capture still gets fresh provider inputs, checks and commit statuses.
func (s *PRService) SyncCodeReviewPullRequestState(ctx context.Context, orgID, pullRequestID uuid.UUID) (CodeReviewPullRequestSnapshot, error) {
	ctx = WithPullRequestSyncReason(ctx, PullRequestSyncReasonCodeReview)
	// Re-resolve both the mirror and GitHub after a raced write. Never return
	// metadata from a refresh whose matching health was discarded.
	const maxAttempts = 3
	for range maxAttempts {
		var snapshot CodeReviewPullRequestSnapshot
		err := s.syncResolvedPullRequestStateCapturing(ctx, orgID, pullRequestID, nil, false, func(details *gitHubPullRequestDetails) error {
			if details.Head.SHA == "" {
				return errors.New("pull request head SHA is missing")
			}
			snapshot = codeReviewPullRequestSnapshot(details)
			return nil
		})
		if errors.Is(err, ErrPullRequestHealthSyncSuperseded) {
			continue
		}
		if err != nil {
			return CodeReviewPullRequestSnapshot{}, err
		}
		return snapshot, nil
	}
	return CodeReviewPullRequestSnapshot{}, fmt.Errorf("%w after %d attempts", ErrPullRequestHealthSyncSuperseded, maxAttempts)
}

func (s *PRService) syncPullRequestState(ctx context.Context, orgID, pullRequestID uuid.UUID) error {
	return s.syncResolvedPullRequestState(ctx, orgID, pullRequestID, nil, false)
}

func (s *PRService) syncResolvedPullRequestState(ctx context.Context, orgID, pullRequestID uuid.UUID, resolved *resolvedPullRequestHealthSync, backgroundQuotaAdmitted bool) error {
	return s.syncResolvedPullRequestStateCapturing(ctx, orgID, pullRequestID, resolved, backgroundQuotaAdmitted, nil)
}

func (s *PRService) syncResolvedPullRequestStateCapturing(ctx context.Context, orgID, pullRequestID uuid.UUID, resolved *resolvedPullRequestHealthSync, backgroundQuotaAdmitted bool, capture func(*gitHubPullRequestDetails) error) (resultErr error) {
	var resolution *identity.Resolution
	scope := reconciliationScopeFromContext(ctx)
	defer func() {
		resultErr = reconciliationInstallationFailure(resolution, resultErr)
		scope.observe(resolution, resultErr)
	}()
	if resolved == nil {
		var err error
		resolved, err = s.resolvePullRequestHealthSync(ctx, orgID, pullRequestID)
		if err != nil {
			return err
		}
	}
	pr, repo := resolved.pullRequest, resolved.repository
	ctx = withPullRequestHealthMetadata(ctx, orgID, pr.ID)
	resolution = resolved.resolution
	if err := scope.deferral(resolution); err != nil {
		return err
	}
	if !backgroundQuotaAdmitted && !s.admitBackgroundPullRequestSync(ctx, orgID, pullRequestID, resolution) {
		return errPullRequestBackgroundQuotaDeferred
	}
	ctx = withGitHubResolutionContext(ctx, resolution, repo.InstallationID, "pr_health")
	token := resolution.Token
	checkStateVersion, err := s.pullRequests.ReserveCheckStateVersion(ctx, orgID, pullRequestID)
	if err != nil {
		return err
	}

	owner, repoName := splitRepo(pr.GitHubRepo)
	readStartedAt := time.Now().UTC()
	details, err := s.fetchPullRequestDetails(ctx, token, owner, repoName, pr.GitHubPRNumber)
	if err != nil {
		return err
	}
	if capture != nil {
		if err := capture(details); err != nil {
			return err
		}
	}

	// Terminal review snapshots establish deterministic ineligibility without
	// running close cleanup under the capture's publication lock. Ordinary
	// health reconciliation below still repairs stale-open mirrors.
	if capture != nil && strings.EqualFold(strings.TrimSpace(details.State), "closed") {
		return nil
	}

	// Self-heal: when GitHub reports the PR closed but our DB still has it
	// open, the pull_request:closed webhook never landed (delivery failure,
	// signature mismatch, app restart, etc.). Apply the same transition the
	// webhook handler would have, then stop — a closed PR has no live health
	// to track and re-running follow-ups would just churn idempotent work.
	if strings.EqualFold(strings.TrimSpace(details.State), "closed") && pr.Status == models.PullRequestStatusOpen {
		s.logger.Warn().
			Str("pull_request_id", pullRequestID.String()).
			Str("repo", pr.GitHubRepo).
			Int("number", pr.GitHubPRNumber).
			Bool("merged", details.Merged).
			Msg("self-healing PR status drift during sync; closed-event webhook was likely dropped")
		_, err := s.applyClosedPRTransition(ctx, pr, details.Merged, details.MergedAt, details.UpdatedAt, details.MergeCommitSHA, details.Head.SHA)
		return err
	}
	if strings.EqualFold(strings.TrimSpace(details.State), "open") && pr.Status == models.PullRequestStatusClosed {
		// Repair a missed reopen before ApplyHealthSync checks the mirror's
		// lifecycle. Order against provider observations and fence local
		// changes since resolution, without running reopen side effects.
		observedAt := readStartedAt
		if details.UpdatedAt != nil && !details.UpdatedAt.IsZero() {
			observedAt = details.UpdatedAt.UTC()
		}
		accepted, err := s.pullRequests.ReopenIfUnchanged(ctx, orgID, pullRequestID, pr.UpdatedAt, observedAt)
		if err != nil {
			return fmt.Errorf("reconcile open pull request lifecycle: %w", err)
		}
		if !accepted {
			s.logger.Debug().Str("org_id", orgID.String()).Str("pull_request_id", pullRequestID.String()).Msg("skipping superseded pull request reopen repair")
			if capture != nil {
				return ErrPullRequestHealthSyncSuperseded
			}
			return nil
		}
		s.logger.Warn().Str("org_id", orgID.String()).Str("pull_request_id", pullRequestID.String()).Msg("self-healing closed PR mirror after GitHub reported it open")
	}

	checkRuns, err := s.listCheckRunsForRef(ctx, token, owner, repoName, details.Head.SHA)
	if err != nil {
		return err
	}
	commitStatuses, err := s.listCommitStatusesForRef(ctx, token, owner, repoName, details.Head.SHA)
	checkSetComplete := err == nil
	if err != nil {
		if errors.Is(err, ErrPullRequestCheckRefreshDeferred) || errors.Is(err, errIncompleteCheckPagination) || ClassifyRetry(err, time.Now()).Retryable {
			return fmt.Errorf("fetch GitHub commit statuses during pull request health sync: %w", err)
		}
		s.logger.Warn().Err(err).Str("pull_request_id", pullRequestID.String()).
			Str("head_sha", details.Head.SHA).Msg("failed to fetch GitHub commit statuses during pull request health sync")
		commitStatuses = nil
	}

	requiredChecksConfigured := false
	if len(checkRuns) == 0 && len(commitStatuses) == 0 {
		requiredChecksConfigured, err = s.branchRequiresStatusChecksCached(ctx, orgID.String(), token, owner, repoName, details.Base.Ref)
		if err != nil {
			return err
		}
	}

	var prior *models.PullRequestHealthCurrent
	priorCurrent, priorErr := s.pullRequests.GetHealthCurrent(ctx, orgID, pullRequestID)
	switch {
	case priorErr == nil:
		prior = &priorCurrent
	case errors.Is(priorErr, pgx.ErrNoRows):
		prior = nil
	default:
		return priorErr
	}

	summary := models.PullRequestHealthSummary{
		Checks:           make([]models.PullRequestCheckSummary, 0),
		CheckSetComplete: &checkSetComplete,
	}
	checkStates := make([]models.PullRequestCheckState, 0, len(checkRuns)+len(commitStatuses))
	summary.MergeState, summary.HasConflicts = normalizeMergeState(details.Mergeable, details.MergeableState)
	for _, check := range checkRuns {
		name := strings.TrimSpace(check.Name)
		if name == "" {
			name = fmt.Sprintf("Check run %d", check.ID)
		}
		category := classifyCheckRunCategory(name)
		status := normalizeCheckRunStatus(check)
		if category == models.PullRequestCheckCategoryTest && status == models.PullRequestCheckStatusFailed {
			summary.FailingTestCount++
		}
		checkSummary := models.PullRequestCheckSummary{
			Name:       name,
			Category:   category,
			Status:     status,
			Provider:   check.App.Slug,
			DetailsURL: firstNonEmpty(check.DetailsURL, check.HTMLURL),
			Summary:    firstNonEmpty(check.Output.Title, truncateText(stripWhitespace(check.Output.Summary), 240)),
		}
		summary.Checks = append(summary.Checks, checkSummary)
		checkStates = append(checkStates, models.PullRequestCheckState{
			OrgID:             orgID,
			PullRequestID:     pullRequestID,
			HeadSHA:           details.Head.SHA,
			Source:            models.PullRequestCheckSourceCheckRun,
			ExternalKey:       checkRunExternalKey(check.App.Slug, name, check.ID),
			Name:              checkSummary.Name,
			Category:          checkSummary.Category,
			Status:            checkSummary.Status,
			Provider:          checkSummary.Provider,
			DetailsURL:        checkSummary.DetailsURL,
			Summary:           checkSummary.Summary,
			ProviderSequence:  check.ID,
			ProviderUpdatedAt: firstProviderTimestamp(check.CompletedAt, check.StartedAt),
		})
	}
	for _, status := range commitStatuses {
		name := strings.TrimSpace(status.Context)
		if name == "" {
			name = fmt.Sprintf("Commit status %d", status.ID)
		}
		category := classifyCheckRunCategory(name)
		checkStatus := normalizeCommitStatus(status)
		if category == models.PullRequestCheckCategoryTest && checkStatus == models.PullRequestCheckStatusFailed {
			summary.FailingTestCount++
		}
		checkSummary := models.PullRequestCheckSummary{
			Name:       name,
			Category:   category,
			Status:     checkStatus,
			Provider:   commitStatusProvider(name),
			DetailsURL: status.TargetURL,
			Summary:    truncateText(stripWhitespace(status.Description), 240),
		}
		summary.Checks = append(summary.Checks, checkSummary)
		checkStates = append(checkStates, models.PullRequestCheckState{
			OrgID:             orgID,
			PullRequestID:     pullRequestID,
			HeadSHA:           details.Head.SHA,
			Source:            models.PullRequestCheckSourceCommitStatus,
			ExternalKey:       normalizedCheckExternalKey(name, strconv.FormatInt(status.ID, 10)),
			Name:              checkSummary.Name,
			Category:          checkSummary.Category,
			Status:            checkSummary.Status,
			Provider:          checkSummary.Provider,
			DetailsURL:        checkSummary.DetailsURL,
			Summary:           checkSummary.Summary,
			ProviderSequence:  status.ID,
			ProviderUpdatedAt: firstProviderTimestamp(status.UpdatedAt, status.CreatedAt),
		})
	}
	summary.ChecksConfirmed = checkSetComplete && determineChecksConfirmed(summary.Checks, requiredChecksConfigured)
	summary.NeedsAgentAction = summary.HasConflicts || healthSummaryHasRepairableFailedChecks(summary)

	mergeStateIndeterminate, testsIndeterminate := detectIndeterminateSignals(details.Mergeable, details.MergeableState, checkRuns, commitStatuses)
	if mergeStateIndeterminate || testsIndeterminate {
		if prior != nil && shouldSkipIndeterminateSnapshotWrite(mergeStateIndeterminate, testsIndeterminate, details.Head.SHA, details.Base.SHA, summary.FailingTestCount, *prior) {
			s.logger.Debug().
				Str("pull_request_id", pullRequestID.String()).
				Str("head_sha", details.Head.SHA).
				Bool("merge_state_indeterminate", mergeStateIndeterminate).
				Bool("tests_indeterminate", testsIndeterminate).
				Msg("skipping pull request health snapshot write; GitHub data still indeterminate on same revision")
			if mergeStateIndeterminate {
				return ErrPullRequestMergeabilityPending
			}
			return nil
		}
	}
	current, applied, err := s.pullRequests.ApplyHealthSync(s.logger.WithContext(ctx), orgID, pullRequestID, db.PullRequestHealthSyncSnapshot{
		ExpectedHeadSHA:   stringValue(pr.HeadSHA),
		ExpectedBaseSHA:   stringValue(pr.BaseSHA),
		HeadSHA:           details.Head.SHA,
		BaseSHA:           details.Base.SHA,
		CheckStateVersion: checkStateVersion,
		Checks:            checkStates,
		Summary:           summary,
		CIStatus:          models.PullRequestCIStatus(deriveAggregateCIStatus(summary.Checks)),
	})
	if err != nil {
		return err
	}
	if !applied {
		s.logger.Info().Str("org_id", orgID.String()).Str("pull_request_id", pullRequestID.String()).Int64("check_state_version", checkStateVersion).Msg("skipping superseded pull request health sync")
		if capture != nil {
			return ErrPullRequestHealthSyncSuperseded
		}
		return nil
	}

	projectedHealthChanged := false
	pendingCheckStates, pendingErr := s.pullRequests.HasCheckStatesAfter(ctx, orgID, pullRequestID, details.Head.SHA, checkStateVersion)
	if pendingErr != nil {
		s.logger.Warn().Err(pendingErr).
			Str("pull_request_id", pullRequestID.String()).
			Str("head_sha", details.Head.SHA).
			Msg("failed to detect check webhooks that raced GitHub reconciliation")
	} else if pendingCheckStates {
		var rebuildErr error
		projectedHealthChanged, rebuildErr = s.RebuildPullRequestHealthFromCheckStates(ctx, orgID, pullRequestID)
		if rebuildErr != nil {
			s.logger.Warn().Err(rebuildErr).
				Str("pull_request_id", pullRequestID.String()).
				Str("head_sha", details.Head.SHA).
				Msg("failed to reconcile check webhooks that raced GitHub reconciliation")
		}
	}
	// A changed projection publishes its final aggregate and schedules any
	// needed verification. Otherwise expose the authoritative snapshot.
	if !projectedHealthChanged {
		s.publishPullRequestUpdated(ctx, pr, current)
		s.enqueueMergeWhenReadyProcessing(ctx, pr)
	}
	if mergeStateIndeterminate {
		return ErrPullRequestMergeabilityPending
	}
	return nil
}

func (s *PRService) RebuildPullRequestHealthFromCheckStates(ctx context.Context, orgID, pullRequestID uuid.UUID) (bool, error) {
	projection, err := s.rebuildPullRequestHealthFromCheckStates(ctx, orgID, pullRequestID)
	if err != nil {
		return false, err
	}
	if projection.refreshDelay > 0 {
		if err := s.queuePullRequestStateSyncAfter(ctx, projection.pullRequest, PullRequestSyncReasonIncomplete, projection.refreshDelay); err != nil {
			return projection.healthChanged, err
		}
	}
	return projection.healthChanged, nil
}

func (s *PRService) refreshPullRequestChecksNeeded(ctx context.Context, orgID, pullRequestID uuid.UUID) (bool, error) {
	projection, err := s.loadPullRequestCheckProjection(ctx, orgID, pullRequestID)
	if err != nil || projection.refreshDelay > 0 || !projection.canProject {
		return projection.refreshDelay > 0, err
	}
	if projection.pullRequest.MergeState == models.PullRequestMergeStateMergeabilityPending || projection.pullRequest.MergeState == models.PullRequestMergeStateUnknown {
		// A previous verification can establish coverage while GitHub is still
		// computing mergeability. Its retry must still go through admission.
		return true, nil
	}
	// An older repair can run before the rebuild job that would otherwise
	// expose its coverage gap. Inspect those rows without advancing their
	// projection watermark or consuming the normal worker's repair trigger.
	current := projection.current
	states, err := s.pullRequests.ListCheckStatesAfter(ctx, orgID, pullRequestID, current.HeadSHA, current.CheckStateVersion)
	if err != nil {
		return false, err
	}
	return projectedStatesAddUnknownChecks(projection.summary.Checks, states), nil
}

type pullRequestCheckProjection struct {
	pullRequest   models.PullRequest
	current       models.PullRequestHealthCurrent
	summary       models.PullRequestHealthSummary
	canProject    bool
	healthChanged bool
	refreshDelay  time.Duration
}

func (s *PRService) loadPullRequestCheckProjection(ctx context.Context, orgID, pullRequestID uuid.UUID) (pullRequestCheckProjection, error) {
	pr, err := s.pullRequests.GetByID(ctx, orgID, pullRequestID)
	if err != nil {
		return pullRequestCheckProjection{}, err
	}
	if pr.Status != models.PullRequestStatusOpen {
		return pullRequestCheckProjection{}, nil
	}

	projection := pullRequestCheckProjection{pullRequest: pr}
	if pr.HeadSHA == nil || strings.TrimSpace(*pr.HeadSHA) == "" {
		projection.refreshDelay = prHealthCheckBaselineDelay
		return projection, nil
	}
	current, err := s.pullRequests.GetHealthCurrent(ctx, orgID, pullRequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		projection.refreshDelay = prHealthCheckBaselineDelay
		return projection, nil
	}
	if err != nil {
		return pullRequestCheckProjection{}, err
	}
	if current.HeadSHA != *pr.HeadSHA {
		projection.refreshDelay = prHealthCheckBaselineDelay
		return projection, nil
	}
	var summary models.PullRequestHealthSummary
	if err := json.Unmarshal(current.SummaryJSON, &summary); err != nil {
		s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).
			Msg("pull request health baseline is undecodable; authoritative repair needed")
		projection.refreshDelay = prHealthCheckBaselineDelay
		return projection, nil
	}
	projection.canProject = true
	projection.current = current
	projection.summary = summary
	if !pullRequestHasHealthBaseline(pr) || summary.CheckSetComplete == nil {
		projection.refreshDelay = prHealthCheckBaselineDelay
	} else if !*summary.CheckSetComplete {
		projection.refreshDelay = prHealthCheckBatchDelay
	}
	return projection, nil
}

func (s *PRService) rebuildPullRequestHealthFromCheckStates(ctx context.Context, orgID, pullRequestID uuid.UUID) (pullRequestCheckProjection, error) {
	for attempt := 0; attempt < maxHealthRebuildAttempts; attempt++ {
		projection, err := s.loadPullRequestCheckProjection(ctx, orgID, pullRequestID)
		if err != nil || !projection.canProject {
			return projection, err
		}

		pr, current := projection.pullRequest, projection.current
		states, err := s.pullRequests.ListCheckStatesAfter(ctx, orgID, pullRequestID, current.HeadSHA, current.CheckStateVersion)
		if err != nil {
			return pullRequestCheckProjection{}, err
		}
		// Preserve existing coverage gaps even with no pending rows. A retry after
		// enqueue failure must still schedule repair for the stored projection.
		if len(states) == 0 {
			return projection, nil
		}

		summary := rebuildProjectedHealthSummary(projection.summary, states)
		if projection.refreshDelay == 0 && summary.CheckSetComplete != nil && !*summary.CheckSetComplete {
			projection.refreshDelay = prHealthCheckBatchDelay
		}
		appliedCheckStateVersion := latestProjectedCheckStateVersion(states)

		rebuilt, applied, healthChanged, err := s.pullRequests.UpsertProjectedHealthSummary(
			ctx,
			orgID,
			pullRequestID,
			current.HeadSHA,
			current.BaseSHA,
			summary,
			nil,
			db.ProjectedHealthSummaryOptions{
				ExpectedHealthVersion:     current.Version,
				ExpectedHeadSHA:           current.HeadSHA,
				ExpectedCheckStateVersion: current.CheckStateVersion,
				AppliedCheckStateVersion:  appliedCheckStateVersion,
			},
		)
		if err != nil {
			return pullRequestCheckProjection{}, err
		}
		if !applied {
			continue
		}
		if !healthChanged {
			return projection, nil
		}
		if err := s.pullRequests.UpdateCIStatus(ctx, orgID, pullRequestID, models.PullRequestCIStatus(deriveAggregateCIStatus(summary.Checks))); err != nil {
			s.logger.Warn().Err(err).Str("pull_request_id", pullRequestID.String()).Msg("failed to update CI status during projected pull request health rebuild")
		}
		s.publishPullRequestUpdated(ctx, pr, rebuilt)
		// Merge processing performs its own authoritative read. Wake it once the
		// projected checks settle, or after budgeted verification fills the gap.
		if projection.refreshDelay == 0 && summary.ChecksConfirmed {
			s.enqueueMergeWhenReadyProcessing(ctx, pr)
		}
		projection.healthChanged = true
		return projection, nil
	}
	return pullRequestCheckProjection{}, fmt.Errorf("pull request health changed concurrently during %d projected rebuild attempts", maxHealthRebuildAttempts)
}

func latestProjectedCheckStateVersion(states []models.PullRequestCheckState) int64 {
	var latest int64
	for _, state := range states {
		if state.ProjectionVersion > latest {
			latest = state.ProjectionVersion
		}
	}
	return latest
}

func rebuildProjectedHealthSummary(summary models.PullRequestHealthSummary, states []models.PullRequestCheckState) models.PullRequestHealthSummary {
	checkSetComplete := summary.CheckSetComplete == nil || *summary.CheckSetComplete
	if checkSetComplete && projectedStatesAddUnknownChecks(summary.Checks, states) {
		checkSetComplete = false
		summary.CheckSetComplete = &checkSetComplete
	}
	summary.Checks = mergeProjectedCheckSummaries(summary.Checks, states)
	summary.FailingTestCount = 0
	for _, check := range summary.Checks {
		if check.Category == models.PullRequestCheckCategoryTest && classifyStoredCheckStatus(check) == models.PullRequestCheckStatusFailed {
			summary.FailingTestCount++
		}
	}
	summary.ChecksConfirmed = checkSetComplete && determineChecksConfirmed(summary.Checks, false)
	summary.NeedsAgentAction = summary.HasConflicts || healthSummaryHasRepairableFailedChecks(summary)
	return summary
}

func projectedStatesAddUnknownChecks(existing []models.PullRequestCheckSummary, states []models.PullRequestCheckState) bool {
	known := make(map[string]struct{}, len(existing))
	for _, check := range existing {
		known[projectedCheckSummaryKey(check)] = struct{}{}
	}
	for _, state := range states {
		if _, ok := known[projectedCheckSummaryKey(state.CheckSummary())]; !ok {
			return true
		}
	}
	return false
}

func mergeProjectedCheckSummaries(existing []models.PullRequestCheckSummary, states []models.PullRequestCheckState) []models.PullRequestCheckSummary {
	merged := append([]models.PullRequestCheckSummary(nil), existing...)
	indexByKey := make(map[string]int, len(merged))
	for i, check := range merged {
		indexByKey[projectedCheckSummaryKey(check)] = i
	}
	for _, state := range states {
		check := state.CheckSummary()
		key := projectedCheckSummaryKey(check)
		if index, ok := indexByKey[key]; ok {
			merged[index] = check
			continue
		}
		indexByKey[key] = len(merged)
		merged = append(merged, check)
	}
	return merged
}

func projectedCheckSummaryKey(check models.PullRequestCheckSummary) string {
	return strings.ToLower(strings.TrimSpace(check.Provider)) + "\x00" + strings.ToLower(strings.TrimSpace(check.Name))
}

// reconciliationGitHubScope suppresses only the authenticated installations
// already throttled in this bounded sweep. It is shared with coalesced sync
// goroutines, which can outlive the caller's cancellation.
type reconciliationGitHubScope struct {
	mu      sync.Mutex
	blocked map[int64]error
}

// A coalesced sync can have a leader outside the current sweep. Preserve the
// credential that observed a throttle so every waiter can suppress only that
// installation even in observe mode, where no controller deferral is returned.
type reconciliationInstallationError struct {
	err            error
	installationID int64
}

func (e *reconciliationInstallationError) Error() string { return e.err.Error() }
func (e *reconciliationInstallationError) Unwrap() error { return e.err }

func reconciliationInstallationFailure(resolution *identity.Resolution, err error) error {
	if resolution == nil || resolution.Source != identity.SourceApp || resolution.InstallationID <= 0 || !ClassifyRetry(err, time.Now()).RateLimited {
		return err
	}
	var existing *reconciliationInstallationError
	if errors.As(err, &existing) {
		return err
	}
	return &reconciliationInstallationError{err: err, installationID: resolution.InstallationID}
}

type reconciliationGitHubScopeKey struct{}

func withReconciliationScope(ctx context.Context) context.Context {
	if reconciliationScopeFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, reconciliationGitHubScopeKey{}, &reconciliationGitHubScope{blocked: make(map[int64]error)})
}

func reconciliationScopeFromContext(ctx context.Context) *reconciliationGitHubScope {
	scope, _ := ctx.Value(reconciliationGitHubScopeKey{}).(*reconciliationGitHubScope)
	return scope
}

func (s *reconciliationGitHubScope) observe(resolution *identity.Resolution, err error) {
	if s == nil || !ClassifyRetry(err, time.Now()).RateLimited {
		return
	}
	var installationID int64
	if resolution != nil && resolution.Source == identity.SourceApp {
		installationID = resolution.InstallationID
	}
	var scopedErr *reconciliationInstallationError
	if errors.As(err, &scopedErr) {
		installationID = scopedErr.installationID
	}
	if deferral, ok := ratelimit.AsDeferral(err); ok && deferral.InstallationID > 0 {
		installationID = deferral.InstallationID
	}
	// Unknown/user credentials must not collapse into an organization-wide
	// bucket, and a repository's recorded ID may predate token fallback.
	if installationID <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocked[installationID] = err
}

func (s *reconciliationGitHubScope) deferral(resolution *identity.Resolution) error {
	if s == nil || resolution == nil || resolution.Source != identity.SourceApp || resolution.InstallationID <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocked[resolution.InstallationID]
}

func (s *reconciliationGitHubScope) hasBlockedInstallation() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.blocked) > 0
}

func withPullRequestHealthMetadata(ctx context.Context, orgID, pullRequestID uuid.UUID) context.Context {
	metadata, _ := githubtelemetry.RequestMetadataFromContext(ctx)
	metadata.OrgID = orgID.String()
	metadata.PullRequestID = pullRequestID
	return githubtelemetry.WithRequestMetadata(ctx, metadata)
}

func pullRequestHealthCandidateLimit(limit, openPopulation int) int {
	if limit <= 0 || limit > prHealthCandidateLimit {
		limit = 50
	}
	if openPopulation > prHealthPopulationCap {
		openPopulation = prHealthPopulationCap
	}
	return min(prHealthCandidateLimit, max(limit, (openPopulation+prHealthCatchupPasses-1)/prHealthCatchupPasses))
}

// retainReconciliationThrottle keeps the first occurrence of a retained,
// installation-scoped throttle. Pointer identity preserves distinct controller
// generations and deadlines even when their error messages are identical.
// Unknown principals and joined siblings are never collapsed into one bucket.
func retainReconciliationThrottle(seen map[error]struct{}, err error) bool {
	for cause := err; cause != nil; {
		var retained error
		switch typed := cause.(type) {
		case *reconciliationInstallationError:
			if typed != nil && typed.installationID > 0 {
				retained = typed
			}
		case *ratelimit.Deferral:
			if typed != nil && typed.InstallationID > 0 {
				retained = typed
			}
		case *ratelimit.ControlledError:
			if typed != nil && typed.Deferral.InstallationID > 0 {
				retained = typed
			}
		}
		if retained != nil {
			if _, duplicate := seen[retained]; duplicate {
				return false
			}
			seen[retained] = struct{}{}
			return true
		}
		// A response or transport wrapper can contribute its own retry metadata.
		// Do not discard that distinct outer evidence based on a shared cause.
		if classifyRetryCause(cause, time.Now()).Retryable {
			return true
		}
		wrapped, ok := cause.(interface{ Unwrap() error })
		if !ok {
			break
		}
		cause = wrapped.Unwrap()
	}
	return true
}

func (s *PRService) ReconcilePullRequestState(ctx context.Context, orgID uuid.UUID, limit int) error {
	ctx = withReconciliationScope(ctx)
	scope := reconciliationScopeFromContext(ctx)
	healthStartedAt := time.Now()
	population, countErr := s.pullRequests.CountOpenForHealthSync(ctx, orgID, prHealthPopulationCap)
	if countErr != nil {
		s.logger.Warn().Err(countErr).Str("org_id", orgID.String()).Msg("failed to size pull request health sweep; using requested limit")
	}
	healthLimit := pullRequestHealthCandidateLimit(limit, population)
	stale, err := s.pullRequests.ListOpenStaleForHealthSync(ctx, orgID, time.Now().Add(-s.healthSweepCutoffAge()), healthLimit)
	var reconciliationErrs []error
	if err != nil {
		reconciliationErrs = append(reconciliationErrs, fmt.Errorf("list stale pull requests for reconciliation: %w", err))
	}
	outcomes := runPullRequestHealthCandidates(ctx, stale, healthStartedAt.Add(prHealthSweepStartBudget), time.Now, func(ctx context.Context, pullRequestID uuid.UUID) error {
		return s.SyncPullRequestState(WithPullRequestSyncReason(ctx, PullRequestSyncReasonStaleReconcile), orgID, pullRequestID)
	})
	var started, succeeded, deferred, pending, failed, budgetSkipped, cancelledSkipped int
	retainedThrottles := make(map[error]struct{})
	for i, outcome := range outcomes {
		pr := stale[i]
		if !outcome.started {
			if outcome.budgetExpired {
				budgetSkipped++
			} else {
				cancelledSkipped++
			}
			continue
		}
		started++
		if err := outcome.err; err != nil {
			if errors.Is(err, errPullRequestBackgroundQuotaDeferred) {
				deferred++
				continue
			}
			// The shared sync may have originated outside this sweep. Typed
			// controller deferrals still identify its affected installation.
			scope.observe(nil, err)
			if errors.Is(err, ErrPullRequestMergeabilityPending) {
				pending++
				s.logger.Debug().Str("pull_request_id", pr.ID.String()).Msg("pull request mergeability is still pending during reconciliation")
				continue
			}
			retry := ClassifyRetry(err, time.Now())
			if retry.RateLimited {
				deferred++
				if !retainReconciliationThrottle(retainedThrottles, err) {
					continue
				}
			} else {
				failed++
			}
			s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("failed to reconcile pull request health")
			if retry.Retryable {
				reconciliationErrs = append(reconciliationErrs, fmt.Errorf("reconcile pull request %s: %w", pr.ID, err))
			}
		} else {
			succeeded++
		}
	}
	event := s.logger.Info().Str("org_id", orgID.String())
	if jobID, ok := jobctx.JobIDFromContext(ctx); ok && jobID != uuid.Nil {
		event = event.Str("job_id", jobID.String())
	}
	event.
		Int("health_population", population).Bool("health_population_capped", population == prHealthPopulationCap).
		Bool("health_population_available", countErr == nil).Int("health_candidate_limit", healthLimit).
		Bool("health_selection_available", err == nil).
		Int("health_selected", len(stale)).Int("health_started", started).Int("health_succeeded", succeeded).
		Int("health_deferred", deferred).Int("health_mergeability_pending", pending).Int("health_failed", failed).
		Int("health_budget_skipped", budgetSkipped).Int("health_cancelled_skipped", cancelledSkipped).
		Dur("health_elapsed", time.Since(healthStartedAt)).Msg("completed periodic pull request health sweep")
	if ctx.Err() != nil {
		reconciliationErrs = append(reconciliationErrs, ctx.Err())
	}
	// Independent database recovery runs even when GitHub is throttled or a
	// candidate listing failed. Its candidate lists retain the requested limit.
	if err := s.reconcileStuckPublishActions(ctx, orgID, limit); err != nil {
		reconciliationErrs = append(reconciliationErrs, err)
	}
	queued, err := s.pullRequests.ListMergeWhenReadyForProcessing(ctx, orgID, time.Now().Add(-mergeWhenReadyMergingStaleAfter), limit)
	if err != nil {
		reconciliationErrs = append(reconciliationErrs, fmt.Errorf("list merge-when-ready pull requests: %w", err))
	}
	for _, pr := range queued {
		if scope.hasBlockedInstallation() && s.jobs != nil && isMergeWhenReadyProcessable(pr, time.Now()) {
			repo, err := s.repos.GetByFullName(ctx, orgID, pr.GitHubRepo)
			if err == nil {
				err = s.reconciliationRepositoryDeferral(ctx, orgID, &repo)
			}
			if err != nil {
				s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("deferred merge-when-ready reconciliation")
				reconciliationErrs = append(reconciliationErrs, fmt.Errorf("reconcile merge-when-ready pull request %s: %w", pr.ID, err))
				continue
			}
		}
		s.enqueueMergeWhenReadyProcessing(ctx, pr)
	}
	if err := s.reconcileSessionPublications(ctx, orgID, limit); err != nil {
		reconciliationErrs = append(reconciliationErrs, err)
	}
	return errors.Join(reconciliationErrs...)
}

type pullRequestHealthOutcome struct {
	started       bool
	budgetExpired bool
	err           error
}

// runPullRequestHealthCandidates keeps each PR's operations serial, bounds
// parallelism, and returns results in candidate order for deterministic retry
// classification. A start budget does not cancel an already shared sync.
func runPullRequestHealthCandidates(ctx context.Context, candidates []models.PullRequest, startDeadline time.Time, now func() time.Time, syncCandidate func(context.Context, uuid.UUID) error) []pullRequestHealthOutcome {
	outcomes := make([]pullRequestHealthOutcome, len(candidates))
	indices := make(chan int)
	var workers sync.WaitGroup
	for range min(prHealthSweepConcurrency, len(candidates)) {
		workers.Go(func() {
			for i := range indices {
				if ctx.Err() != nil {
					continue
				}
				if !now().Before(startDeadline) {
					outcomes[i].budgetExpired = true
					continue
				}
				outcomes[i] = pullRequestHealthOutcome{started: true, err: syncCandidate(ctx, candidates[i].ID)}
			}
		})
	}
	for i := range candidates {
		indices <- i
	}
	close(indices)
	workers.Wait()
	return outcomes
}

func (s *PRService) reconciliationRepositoryDeferral(ctx context.Context, orgID uuid.UUID, repo *models.Repository) error {
	scope := reconciliationScopeFromContext(ctx)
	resolution, err := s.getInstallationResolutionForRepo(ctx, orgID, repo)
	if err != nil {
		scope.observe(nil, err)
		return err
	}
	return scope.deferral(resolution)
}

const publicationReconcileDelay = 30 * time.Second

func (s *PRService) reconcileSessionPublications(ctx context.Context, orgID uuid.UUID, limit int) error {
	ctx = withReconciliationScope(ctx)
	if s.publications == nil || s.pullRequests == nil || s.changesets == nil || s.sessions == nil || s.repos == nil {
		return nil
	}
	candidates, err := s.publications.ListReconcileCandidates(ctx, orgID, time.Now().Add(-publicationReconcileDelay), limit)
	if err != nil {
		s.logger.Warn().Err(err).Str("org_id", orgID.String()).Msg("failed to list session publication reconciliation candidates")
		return err
	}
	var reconciliationErrs []error
	for _, publication := range candidates {
		if err := s.reconcileSessionPublication(ctx, publication); err != nil {
			if ClassifyRetry(err, time.Now()).RateLimited {
				s.logger.Warn().Err(err).
					Str("publication_id", publication.ID.String()).
					Str("session_id", publication.SessionID.String()).
					Msg("deferred session publication reconciliation while GitHub is rate-limited")
				reconciliationErrs = append(reconciliationErrs, fmt.Errorf("reconcile publication %s: %w", publication.ID, err))
				continue
			}
			metrics.RecordSessionPublicationReconciliation(ctx, "error")
			metrics.RecordPRPublicationFailure(ctx, false)
			if markErr := s.publications.MarkFailed(
				ctx,
				publication.OrgID,
				publication.SessionID,
				publication.ChangesetID,
				"reconciliation_failed",
				err.Error(),
				false,
			); markErr != nil && !errors.Is(markErr, pgx.ErrNoRows) {
				s.logger.Error().
					Err(markErr).
					Str("publication_id", publication.ID.String()).
					Msg("failed to rotate errored session publication behind the reconciliation window")
			}
			s.logger.Warn().
				Err(err).
				Str("publication_id", publication.ID.String()).
				Str("session_id", publication.SessionID.String()).
				Str("state", string(publication.State)).
				Msg("failed to reconcile session publication")
			if ClassifyRetry(err, time.Now()).Retryable {
				reconciliationErrs = append(reconciliationErrs, fmt.Errorf("reconcile publication %s: %w", publication.ID, err))
			}
		}
	}
	return errors.Join(reconciliationErrs...)
}

func (s *PRService) reconcileSessionPublication(ctx context.Context, publication models.SessionPublication) (resultErr error) {
	var resolution *identity.Resolution
	scope := reconciliationScopeFromContext(ctx)
	defer func() { scope.observe(resolution, resultErr) }()
	executionSource, err := reconciliationPublicationExecutionSource(publication)
	if err != nil {
		return err
	}
	if s.publicationPolicy != nil && !s.publicationPolicy.PublicationExecutionEnabled(executionSource) {
		metrics.RecordSessionPublicationReconciliation(ctx, "publication_paused")
		return nil
	}
	if publication.ReviewGateState == models.SessionPublicationReviewGatePending {
		if s.publicationPolicy != nil && !s.publicationPolicy.ReviewExecutionEnabled(executionSource) {
			metrics.RecordSessionPublicationReconciliation(ctx, "review_paused")
			return nil
		}
		if publication.ReviewLoopID == nil {
			metrics.RecordSessionPublicationReconciliation(ctx, "review_resumed")
			return s.resumeSessionPublicationCreation(ctx, publication)
		}
		metrics.RecordSessionPublicationReconciliation(ctx, "review_running")
		return nil
	}
	if publication.ReviewGateState != models.SessionPublicationReviewGateNotRequired &&
		publication.ReviewGateState != models.SessionPublicationReviewGatePassed {
		metrics.RecordSessionPublicationReconciliation(ctx, "review_blocked")
		return nil
	}
	if publication.HandoffMode == models.PRHandoffModeDraftFirst &&
		publication.ReviewPolicySource != models.PublicationPolicySourceExplicitBypass {
		// Draft-first completion has an additional GitHub side effect (verify
		// the reviewed head and mark ready) that only the guarded open_pr worker
		// performs. Reconciliation must resume that worker even when the draft
		// row already exists; adopting it as completed would strand a draft or
		// skip the final-head check.
		metrics.RecordSessionPublicationReconciliation(ctx, "draft_finalize_resumed")
		return s.resumeSessionPublicationCreation(ctx, publication)
	}
	if existing, err := s.pullRequests.GetByChangesetID(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID); err == nil {
		if err := s.completeReconciledSessionPublication(ctx, publication, existing, existing.MergedAt, &existing.UpdatedAt, ""); err != nil {
			return err
		}
		metrics.RecordSessionPublicationReconciliation(ctx, "already_recorded")
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("look up publication pull request: %w", err)
	}
	repo, err := s.repos.GetByID(ctx, publication.OrgID, publication.RepositoryID)
	if err != nil {
		return fmt.Errorf("load publication repository: %w", err)
	}
	resolution, err = s.getInstallationResolutionForRepo(ctx, publication.OrgID, &repo)
	if err != nil {
		return fmt.Errorf("load publication reconciliation token: %w", err)
	}
	if err := scope.deferral(resolution); err != nil {
		return err
	}
	ctx = withGitHubResolutionContext(ctx, resolution, repo.InstallationID, "publication_reconciliation")
	token := resolution.Token
	owner, repoName := splitRepo(repo.FullName)
	prNumber := 0
	if publication.GitHubPRNumber != nil {
		prNumber = *publication.GitHubPRNumber
	} else {
		prNumber, _, err = s.findPullRequestByHead(ctx, token, owner, repoName, publication.HeadBranch, "all")
		if errors.Is(err, errNoPullRequestForHead) {
			return s.resumeSessionPublicationCreation(ctx, publication)
		}
		if err != nil {
			return err
		}
	}

	details, err := s.fetchPullRequestDetails(ctx, token, owner, repoName, prNumber)
	if publication.GitHubPRNumber != nil && isGitHubStatus(err, http.StatusNotFound) {
		// A stale checkpoint can point at a PR that was deleted or transferred.
		// Re-resolve by the owned head branch before deciding whether the server
		// must resume creation.
		prNumber, _, err = s.findPullRequestByHead(ctx, token, owner, repoName, publication.HeadBranch, "all")
		if errors.Is(err, errNoPullRequestForHead) {
			return s.resumeSessionPublicationCreation(ctx, publication)
		}
		if err != nil {
			return err
		}
		details, err = s.fetchPullRequestDetails(ctx, token, owner, repoName, prNumber)
	}
	if err != nil {
		return fmt.Errorf("fetch publication pull request: %w", err)
	}
	status := models.PullRequestStatusOpen
	if details.Merged {
		status = models.PullRequestStatusMerged
	} else if details.State == "closed" {
		status = models.PullRequestStatusClosed
	}
	body := details.Body
	headSHA := details.Head.SHA
	headRef := details.Head.Ref
	baseSHA := details.Base.SHA
	pr := models.PullRequest{
		SessionID:      &publication.SessionID,
		ChangesetID:    &publication.ChangesetID,
		OrgID:          publication.OrgID,
		GitHubPRNumber: details.Number,
		GitHubPRURL:    details.HTMLURL,
		GitHubRepo:     repo.FullName,
		Title:          details.Title,
		Body:           &body,
		Status:         status,
		ReviewStatus:   models.PullRequestReviewStatusPending,
		AuthoredBy:     gitIdentitySourceForGitHubAuthor(details.User.Login, details.User.Type),
		HeadSHA:        &headSHA,
		HeadRef:        &headRef,
		BaseSHA:        &baseSHA,
	}
	if err := s.pullRequests.AssociateGitHubPullRequest(ctx, publication.OrgID, &pr); err != nil {
		return err
	}
	if err := s.completeReconciledSessionPublication(ctx, publication, pr, details.MergedAt, details.UpdatedAt, details.MergeCommitSHA); err != nil {
		return err
	}
	s.logger.Info().
		Str("publication_id", publication.ID.String()).
		Str("session_id", publication.SessionID.String()).
		Int("pr_number", details.Number).
		Msg("reconciled durable session publication")
	metrics.RecordSessionPublicationReconciliation(ctx, "adopted")
	return nil
}

func reconciliationPublicationExecutionSource(publication models.SessionPublication) (models.SessionPublicationSource, error) {
	source := publication.Source
	if source == "" {
		// Legacy rows and lightweight internal callers predate the typed source;
		// they represent explicit publication rather than agent-tool execution.
		source = models.SessionPublicationSourceUser
	}
	if len(bytes.TrimSpace(publication.RequestPayload)) > 0 {
		var payload struct {
			PublicationExecutionSource string `json:"publication_execution_source"`
		}
		if err := json.Unmarshal(publication.RequestPayload, &payload); err != nil {
			return "", fmt.Errorf("decode publication execution source: %w", err)
		}
		if payload.PublicationExecutionSource != "" {
			source = models.SessionPublicationSource(payload.PublicationExecutionSource)
		}
	}
	if err := source.Validate(); err != nil {
		return "", fmt.Errorf("validate publication execution source: %w", err)
	}
	return source, nil
}

// completeReconciledSessionPublication applies every required local
// checkpoint before making a durable publication terminal. Terminal GitHub
// states must flow through the same lifecycle transition as webhooks and
// health syncs so merged stacks, deploys, previews, and external issue state
// converge even when the original webhook was missed.
func (s *PRService) completeReconciledSessionPublication(
	ctx context.Context,
	publication models.SessionPublication,
	pr models.PullRequest,
	mergedAt *time.Time,
	lifecycleUpdatedAt *time.Time,
	mergeCommitSHA string,
) error {
	headSHA := strings.TrimSpace(stringValue(pr.HeadSHA))
	if headSHA == "" {
		return errors.New("reconciled pull request is missing its head SHA")
	}
	if err := s.publications.RecordBranchPublished(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID, headSHA); err != nil {
		return err
	}
	if publication.GitHubPRNumber == nil || *publication.GitHubPRNumber != pr.GitHubPRNumber {
		if err := s.publications.RecordPRResolved(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID, pr.GitHubPRNumber, pr.GitHubPRURL); err != nil {
			return err
		}
	}
	if err := s.publications.MarkRecorded(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID); err != nil {
		return err
	}
	if err := s.changesets.RecordPublishedHead(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID, headSHA, true); err != nil {
		return fmt.Errorf("update reconciled publication changeset: %w", err)
	}
	if err := s.sessions.UpdateStatus(ctx, publication.OrgID, publication.SessionID, models.SessionStatusPRCreated); err != nil {
		return fmt.Errorf("update reconciled publication session status: %w", err)
	}

	switch pr.Status {
	case models.PullRequestStatusOpen:
		// The ordinary open-PR checkpoints above are the complete lifecycle.
	case models.PullRequestStatusMerged:
		if _, err := s.applyClosedPRTransition(ctx, pr, true, mergedAt, lifecycleUpdatedAt, mergeCommitSHA, headSHA); err != nil {
			return fmt.Errorf("apply reconciled merged pull request transition: %w", err)
		}
	case models.PullRequestStatusClosed:
		if _, err := s.applyClosedPRTransition(ctx, pr, false, nil, lifecycleUpdatedAt, "", headSHA); err != nil {
			return fmt.Errorf("apply reconciled closed pull request transition: %w", err)
		}
	default:
		return fmt.Errorf("reconciled pull request has unsupported status %q", pr.Status)
	}

	if err := s.publications.MarkCompleted(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID); err != nil {
		return err
	}
	if !publication.RequestedAt.IsZero() {
		// The ordinary worker records this after its local completion work. A
		// crash between the GitHub side effect and that checkpoint is completed
		// here instead, so reconciliation must contribute the same time-to-PR
		// signal or recovered publications disappear from rollout telemetry.
		metrics.RecordPRPublicationLatency(ctx, time.Since(publication.RequestedAt))
	}
	return nil
}

func (s *PRService) resumeSessionPublicationCreation(ctx context.Context, publication models.SessionPublication) error {
	if reconciliationScopeFromContext(ctx).hasBlockedInstallation() {
		repo, err := s.repos.GetByID(ctx, publication.OrgID, publication.RepositoryID)
		if err != nil {
			return fmt.Errorf("load resumed publication repository: %w", err)
		}
		if err := s.reconciliationRepositoryDeferral(ctx, publication.OrgID, &repo); err != nil {
			return err
		}
	}
	if s.jobs == nil {
		return errors.New("publication reconciliation job store is unavailable")
	}
	payload, queue, err := validatedPublicationReplayIntent(publication)
	if err != nil {
		if markErr := s.publications.MarkFailed(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID, "invalid_replay_intent", err.Error(), true); markErr != nil {
			return fmt.Errorf("validate publication replay intent: %v; persist terminal failure: %w", err, markErr)
		}
		return fmt.Errorf("validate publication replay intent: %w", err)
	}
	dedupeKey := db.OpenPRDedupeKey(publication.ChangesetID)
	jobID, err := s.jobs.Enqueue(ctx, publication.OrgID, string(queue), "open_pr", payload, 5, &dedupeKey)
	if err != nil {
		return fmt.Errorf("requeue guarded publication workflow: %w", err)
	}
	if err := s.publications.RecordRequeued(ctx, publication.OrgID, publication.SessionID, publication.ChangesetID); err != nil {
		return err
	}
	s.logger.Info().
		Str("publication_id", publication.ID.String()).
		Str("session_id", publication.SessionID.String()).
		Str("changeset_id", publication.ChangesetID.String()).
		Str("queue", string(queue)).
		Str("job_id", jobID.String()).
		Msg("requeued durable publication through guarded open_pr workflow")
	metrics.RecordSessionPublicationReconciliation(ctx, "requeued")
	return nil
}

func validatedPublicationReplayIntent(publication models.SessionPublication) (json.RawMessage, models.SessionPublicationJobQueue, error) {
	queue := publication.JobQueue
	if queue == "" {
		queue = models.SessionPublicationJobQueueDefault
	}
	if err := queue.Validate(); err != nil {
		return nil, "", err
	}
	payload := bytes.TrimSpace(publication.RequestPayload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("{}")) || !json.Valid(payload) {
		return nil, "", errors.New("publication request payload is missing or invalid")
	}
	var identity struct {
		OrgID            string `json:"org_id"`
		SessionID        string `json:"session_id"`
		ChangesetID      string `json:"changeset_id"`
		PublicationQueue string `json:"publication_queue,omitempty"`
	}
	if err := json.Unmarshal(payload, &identity); err != nil {
		return nil, "", fmt.Errorf("decode publication request payload: %w", err)
	}
	orgID, orgErr := uuid.Parse(identity.OrgID)
	sessionID, sessionErr := uuid.Parse(identity.SessionID)
	changesetID, changesetErr := uuid.Parse(identity.ChangesetID)
	if orgErr != nil || sessionErr != nil || changesetErr != nil {
		return nil, "", errors.New("publication request payload contains invalid scoped IDs")
	}
	if orgID != publication.OrgID || sessionID != publication.SessionID || changesetID != publication.ChangesetID {
		return nil, "", errors.New("publication request payload scope does not match publication row")
	}
	if identity.PublicationQueue != "" && identity.PublicationQueue != string(queue) {
		return nil, "", errors.New("publication request payload queue does not match publication row")
	}
	return append(json.RawMessage(nil), payload...), queue, nil
}

func isGitHubStatus(err error, status int) bool {
	var apiErr *GitHubAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == status
}

// stuckPublishActionAfter bounds how long a PR-level action column may sit in an
// in-flight state before the reconciler force-fails it. Generous so it never
// races a legitimately slow push (snapshot hydrate + build can take minutes) or
// the worker-recovery loop that re-dispatches a lease-lost job.
const stuckPublishActionAfter = 15 * time.Minute

// reconcileStuckPublishActions is the server-side backstop for PR-level action
// buttons (create PR / push / create branch). The handlers write a terminal
// state inline on any error, so this only catches the gap where the worker died
// mid-action without writing one, leaving the column wedged at 'queued'/
// 'pushing' with no live backing job. It force-fails those columns so the
// frontend spinner resolves to a retryable error instead of spinning forever.
func (s *PRService) reconcileStuckPublishActions(ctx context.Context, orgID uuid.UUID, limit int) error {
	if s.sessions == nil {
		return nil
	}
	stuck, err := s.sessions.ListStuckPublishActionSessions(ctx, orgID, time.Now().Add(-stuckPublishActionAfter), limit)
	if err != nil {
		s.logger.Warn().Err(err).Str("org_id", orgID.String()).Msg("failed to list stuck publish-action sessions")
		return fmt.Errorf("list stuck publish-action sessions: %w", err)
	}
	var reconciliationErrs []error
	for _, sessionID := range stuck {
		changed, ferr := s.sessions.FailInFlightPublishActions(ctx, orgID, sessionID, PublishActionAbandonedMessage)
		if ferr != nil {
			s.logger.Warn().Err(ferr).Str("session_id", sessionID.String()).Msg("failed to reconcile stuck publish action")
			reconciliationErrs = append(reconciliationErrs, fmt.Errorf("reconcile stuck publish action for session %s: %w", sessionID, ferr))
			continue
		}
		if changed {
			s.logger.Info().Str("session_id", sessionID.String()).Msg("reconciled stuck PR-level action to failed: no live backing job")
		}
	}
	return errors.Join(reconciliationErrs...)
}

func (s *PRService) EnrichPullRequestHealth(ctx context.Context, orgID, pullRequestID uuid.UUID, version int64) error {
	pr, err := s.pullRequests.GetByID(ctx, orgID, pullRequestID)
	if err != nil {
		return err
	}
	snapshot, err := s.pullRequests.GetHealthSnapshot(ctx, orgID, pullRequestID, version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("get pull request health snapshot for enrichment: %w", err)
	}
	if err == nil && canReusePullRequestHealthEnrichment(pr, snapshot, version) {
		current, currentErr := s.pullRequests.GetHealthCurrent(ctx, orgID, pullRequestID)
		if errors.Is(currentErr, pgx.ErrNoRows) {
			return nil
		}
		if currentErr != nil {
			return fmt.Errorf("get current pull request health for enrichment reuse: %w", currentErr)
		}
		if current.Version != version || current.EnrichmentStatus == models.PullRequestHealthEnrichmentStatusReady {
			return nil
		}
		// A concurrent summary write can regress the current status after the
		// snapshot is enriched. Restore it from the persisted payloads; the
		// version-scoped update cannot change a newer current health row.
		return s.pullRequests.UpdateHealthEnrichment(ctx, orgID, pullRequestID, version, snapshot.ConflictPayload, snapshot.FailingTestsPayload, models.PullRequestHealthEnrichmentStatusReady)
	}
	repo, err := s.repos.GetByFullName(ctx, orgID, pr.GitHubRepo)
	if err != nil {
		return err
	}
	resolution, err := s.getInstallationResolutionForRepo(ctx, orgID, &repo)
	if err != nil {
		return err
	}
	ctx = withGitHubResolutionContext(ctx, resolution, repo.InstallationID, "pr_health_enrichment")
	token := resolution.Token
	owner, repoName := splitRepo(pr.GitHubRepo)
	details, err := s.fetchPullRequestDetails(ctx, token, owner, repoName, pr.GitHubPRNumber)
	if err != nil {
		return err
	}
	checkRuns, err := s.listCheckRunsForRef(ctx, token, owner, repoName, details.Head.SHA)
	if err != nil {
		return err
	}
	providerReadsSucceeded := true
	commitStatuses, err := s.listCommitStatusesForRef(ctx, token, owner, repoName, details.Head.SHA)
	if err != nil {
		s.logger.Warn().
			Err(err).
			Str("pull_request_id", pullRequestID.String()).
			Str("head_sha", details.Head.SHA).
			Msg("failed to fetch GitHub commit statuses during pull request health enrichment")
		providerReadsSucceeded = false
		commitStatuses = nil
	}

	conflictPayload, err := json.Marshal(map[string]any{
		"pull_request_id":  pr.ID,
		"repository":       pr.GitHubRepo,
		"pull_request_num": pr.GitHubPRNumber,
		"url":              pr.GitHubPRURL,
		"base_branch":      details.Base.Ref,
		"head_branch":      details.Head.Ref,
		"base_sha":         details.Base.SHA,
		"head_sha":         details.Head.SHA,
		"merge_state":      normalizeRepairMergeState(pr.MergeState, details.Mergeable, details.MergeableState),
		"behind_base":      normalizeRepairMergeState(pr.MergeState, details.Mergeable, details.MergeableState) == models.PullRequestMergeStateBehind,
	})
	if err != nil {
		return fmt.Errorf("marshal conflict payload: %w", err)
	}

	type failingCheckPayload struct {
		Name        string                          `json:"name"`
		Category    models.PullRequestCheckCategory `json:"category"`
		Provider    string                          `json:"provider,omitempty"`
		Summary     string                          `json:"summary,omitempty"`
		DetailsURL  string                          `json:"details_url,omitempty"`
		LogExcerpt  string                          `json:"log_excerpt,omitempty"`
		Annotations []string                        `json:"annotations,omitempty"`
	}
	payloadChecks := make([]failingCheckPayload, 0)
	for _, check := range checkRuns {
		category := classifyCheckRunCategory(check.Name)
		if normalizeCheckRunStatus(check) != models.PullRequestCheckStatusFailed {
			continue
		}
		annotations, annErr := s.fetchCheckRunAnnotations(ctx, token, owner, repoName, check.ID)
		if annErr != nil {
			providerReadsSucceeded = false
			s.logger.Warn().Err(annErr).Int64("check_run_id", check.ID).Msg("failed to fetch check run annotations")
		}
		payloadChecks = append(payloadChecks, failingCheckPayload{
			Name:        check.Name,
			Category:    category,
			Provider:    check.App.Slug,
			Summary:     firstNonEmpty(check.Output.Title, truncateText(stripWhitespace(check.Output.Summary), 240)),
			DetailsURL:  firstNonEmpty(check.DetailsURL, check.HTMLURL),
			LogExcerpt:  truncateText(stripWhitespace(firstNonEmpty(check.Output.Text, check.Output.Summary)), 1200),
			Annotations: annotations,
		})
	}
	for _, status := range commitStatuses {
		if normalizeCommitStatus(status) != models.PullRequestCheckStatusFailed {
			continue
		}
		payloadChecks = append(payloadChecks, failingCheckPayload{
			Name:       status.Context,
			Category:   classifyCheckRunCategory(status.Context),
			Provider:   commitStatusProvider(status.Context),
			Summary:    truncateText(stripWhitespace(status.Description), 240),
			DetailsURL: status.TargetURL,
		})
	}

	failingTestsPayload, err := json.Marshal(map[string]any{
		"pull_request_id":          pr.ID,
		"repository":               pr.GitHubRepo,
		"pull_request_num":         pr.GitHubPRNumber,
		"url":                      pr.GitHubPRURL,
		"head_sha":                 details.Head.SHA,
		"checks":                   payloadChecks,
		"provider_reads_succeeded": providerReadsSucceeded,
	})
	if err != nil {
		return fmt.Errorf("marshal failing tests payload: %w", err)
	}

	return s.pullRequests.UpdateHealthEnrichment(ctx, orgID, pullRequestID, version, conflictPayload, failingTestsPayload, models.PullRequestHealthEnrichmentStatusReady)
}

// canReusePullRequestHealthEnrichment only reuses the persisted result for this
// exact version after all provider reads succeeded. Legacy, empty, or incomplete
// ready payloads still take the normal fetch path, including when an earlier
// enrichment captured a different live head.
func canReusePullRequestHealthEnrichment(pr models.PullRequest, snapshot models.PullRequestHealthSnapshot, version int64) bool {
	if snapshot.EnrichmentStatus != models.PullRequestHealthEnrichmentStatusReady ||
		snapshot.OrgID != pr.OrgID || snapshot.PullRequestID != pr.ID || snapshot.Version != version ||
		snapshot.HeadSHA == "" || snapshot.BaseSHA == "" {
		return false
	}
	var conflict struct {
		PullRequestID uuid.UUID `json:"pull_request_id"`
		Repository    string    `json:"repository"`
		Number        int       `json:"pull_request_num"`
		HeadSHA       string    `json:"head_sha"`
		BaseSHA       string    `json:"base_sha"`
	}
	if err := json.Unmarshal(snapshot.ConflictPayload, &conflict); err != nil ||
		conflict.PullRequestID != pr.ID || conflict.Repository != pr.GitHubRepo || conflict.Number != pr.GitHubPRNumber ||
		conflict.HeadSHA != snapshot.HeadSHA || conflict.BaseSHA != snapshot.BaseSHA {
		return false
	}
	var failingTests struct {
		PullRequestID          uuid.UUID                       `json:"pull_request_id"`
		Repository             string                          `json:"repository"`
		Number                 int                             `json:"pull_request_num"`
		HeadSHA                string                          `json:"head_sha"`
		Checks                 []agent.PullRequestFailingCheck `json:"checks"`
		ProviderReadsSucceeded bool                            `json:"provider_reads_succeeded"`
	}
	if err := json.Unmarshal(snapshot.FailingTestsPayload, &failingTests); err != nil ||
		failingTests.PullRequestID != pr.ID || failingTests.Repository != pr.GitHubRepo || failingTests.Number != pr.GitHubPRNumber ||
		failingTests.HeadSHA != snapshot.HeadSHA || failingTests.Checks == nil || !failingTests.ProviderReadsSucceeded {
		return false
	}
	for _, check := range failingTests.Checks {
		if strings.TrimSpace(check.Name) == "" || check.Category.Validate() != nil {
			return false
		}
	}
	return true
}

type StartPullRequestRepairOptions struct {
	Action            models.PullRequestRepairActionType
	ThreadID          *uuid.UUID
	PushChanges       *bool
	SystemAuthored    bool
	AutoAttempt       bool
	TriggerReason     string
	TriggeredBySource models.PullRequestRepairTriggeredBySource
	ExpectedHeadSHA   string
}

func (s *PRService) StartPullRequestRepair(ctx context.Context, orgID, pullRequestID, userID uuid.UUID, opts StartPullRequestRepairOptions) (*models.PullRequestRepairResponse, error) {
	action := opts.Action
	if err := action.Validate(); err != nil {
		return nil, err
	}

	pr, err := s.pullRequests.GetByID(ctx, orgID, pullRequestID)
	if err != nil {
		return nil, err
	}
	current, err := s.pullRequests.GetHealthCurrent(ctx, orgID, pullRequestID)
	if err != nil {
		return nil, err
	}
	if opts.ExpectedHeadSHA != "" && current.HeadSHA != opts.ExpectedHeadSHA {
		return nil, ErrRepairHeadChanged
	}
	snapshot, err := s.pullRequests.GetHealthSnapshot(ctx, orgID, pullRequestID, current.Version)
	if err != nil {
		return nil, err
	}

	var summary models.PullRequestHealthSummary
	if err := json.Unmarshal(current.SummaryJSON, &summary); err != nil {
		return nil, fmt.Errorf("decode pull request health summary for repair: %w", err)
	}
	switch action {
	case models.PullRequestRepairActionTypeResolveConflicts:
		if !summary.HasConflicts && summary.MergeState != models.PullRequestMergeStateConflicted {
			return nil, fmt.Errorf("pull request does not currently require conflict resolution")
		}
	case models.PullRequestRepairActionTypeFixTests:
		if !healthSummaryHasRepairableFailedChecks(summary) {
			return nil, fmt.Errorf("pull request does not currently have failing tests")
		}
		if snapshot.EnrichmentStatus != models.PullRequestHealthEnrichmentStatusReady {
			if err := s.EnrichPullRequestHealth(ctx, orgID, pullRequestID, current.Version); err != nil {
				return nil, err
			}
			snapshot, err = s.pullRequests.GetHealthSnapshot(ctx, orgID, pullRequestID, current.Version)
			if err != nil {
				return nil, err
			}
		}
	}

	existing, err := s.getActiveRepairRunForCurrentHead(ctx, orgID, pullRequestID, action, current)
	if err == nil {
		session, sessionErr := s.sessions.GetByID(ctx, orgID, existing.SessionID)
		if sessionErr == nil && !isSessionTerminalStatus(session.Status) {
			// The existing repair run carries no push_changes preference, so we
			// cannot verify that the in-flight session's prompt matches the
			// caller's intent.  Return an error for all cases; the caller can
			// navigate to the active repair via active_repairs on the health response.
			return nil, ErrRepairAlreadyInProgress
		}
		if deactivateErr := s.pullRequests.DeactivateRepairRun(ctx, orgID, existing.ID); deactivateErr != nil {
			return nil, deactivateErr
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	revisionContext, err := s.buildRepairRevisionContext(pr, current, summary, snapshot, action)
	if err != nil {
		return nil, err
	}

	if pr.SessionID == nil {
		return nil, fmt.Errorf("pull request is not linked to a canonical session")
	}
	session, err := s.sessions.GetByID(ctx, orgID, *pr.SessionID)
	if err != nil {
		return nil, err
	}
	workspaceMode, reason := s.repairWorkspaceMode(session)
	if reason != "" {
		s.logger.Info().
			Str("session_id", session.ID.String()).
			Str("workspace_mode", string(workspaceMode)).
			Str("reason", reason).
			Msg("selected pull request repair workspace mode")
	}
	if workspaceMode == models.PullRequestRepairWorkspaceModeSnapshotContinuation && reason != "" {
		return nil, fmt.Errorf("%w: canonical pull request session is not ready for repair: %s", ErrRepairSessionBusy, reason)
	}
	return s.resumeRepairSession(ctx, pr, session, revisionContext, repairPromptForAction(action, repairShouldPushChanges(opts)), userID, action, current.Version, current.HeadSHA, current.BaseSHA, workspaceMode, opts)
}

func (s *PRService) getActiveRepairRunForCurrentHead(ctx context.Context, orgID, pullRequestID uuid.UUID, action models.PullRequestRepairActionType, current models.PullRequestHealthCurrent) (models.PullRequestRepairRun, error) {
	if current.HeadSHA != "" {
		return s.pullRequests.GetActiveRepairRunByHead(ctx, orgID, pullRequestID, action, current.HeadSHA)
	}
	return s.pullRequests.GetActiveRepairRun(ctx, orgID, pullRequestID, action, current.Version)
}

func repairShouldPushChanges(opts StartPullRequestRepairOptions) bool {
	if opts.PushChanges == nil {
		return true
	}
	return *opts.PushChanges
}

func (s *PRService) buildRepairRevisionContext(pr models.PullRequest, current models.PullRequestHealthCurrent, summary models.PullRequestHealthSummary, snapshot models.PullRequestHealthSnapshot, action models.PullRequestRepairActionType) ([]byte, error) {
	ctxPayload := &agent.RevisionContext{
		RepairAction: action,
		RepairContext: &agent.PullRequestRepairContext{
			PullRequestNumber: pr.GitHubPRNumber,
			Repository:        pr.GitHubRepo,
			HeadSHA:           current.HeadSHA,
			BaseSHA:           current.BaseSHA,
			MergeState:        summary.MergeState,
			HasConflicts:      summary.HasConflicts,
		},
	}

	if len(snapshot.FailingTestsPayload) > 0 {
		var payload struct {
			Checks []struct {
				Name        string                          `json:"name"`
				Category    models.PullRequestCheckCategory `json:"category"`
				Summary     string                          `json:"summary"`
				DetailsURL  string                          `json:"details_url"`
				LogExcerpt  string                          `json:"log_excerpt"`
				Annotations []string                        `json:"annotations"`
			} `json:"checks"`
		}
		if err := json.Unmarshal(snapshot.FailingTestsPayload, &payload); err == nil {
			ctxPayload.RepairContext.FailingChecks = make([]agent.PullRequestFailingCheck, 0, len(payload.Checks))
			for _, check := range payload.Checks {
				ctxPayload.RepairContext.FailingChecks = append(ctxPayload.RepairContext.FailingChecks, agent.PullRequestFailingCheck{
					Name:        check.Name,
					Category:    check.Category,
					Summary:     check.Summary,
					DetailsURL:  check.DetailsURL,
					LogExcerpt:  check.LogExcerpt,
					Annotations: check.Annotations,
				})
			}
		}
	}

	return json.Marshal(ctxPayload)
}

func (s *PRService) canResumeRepairSession(session models.Session) bool {
	mode, reason := s.repairWorkspaceMode(session)
	return mode == models.PullRequestRepairWorkspaceModeSnapshotContinuation && reason == ""
}

func (s *PRService) repairWorkspaceMode(session models.Session) (models.PullRequestRepairWorkspaceMode, string) {
	if session.PendingSnapshotKey != nil && *session.PendingSnapshotKey != "" {
		return models.PullRequestRepairWorkspaceModePRHeadReconstruction, "pending snapshot upload"
	}
	if session.SnapshotKey == nil || *session.SnapshotKey == "" {
		return models.PullRequestRepairWorkspaceModePRHeadReconstruction, "missing snapshot"
	}
	if session.SandboxState == models.SandboxStateDestroyed {
		return models.PullRequestRepairWorkspaceModePRHeadReconstruction, "destroyed sandbox"
	}
	switch session.Status {
	case models.SessionStatusIdle,
		models.SessionStatusCompleted,
		models.SessionStatusPRCreated,
		models.SessionStatusFailed,
		models.SessionStatusCancelled,
		models.SessionStatusAwaitingInput,
		models.SessionStatusNeedsHumanGuidance:
		return models.PullRequestRepairWorkspaceModeSnapshotContinuation, ""
	default:
		return models.PullRequestRepairWorkspaceModeSnapshotContinuation, "session is not resumable"
	}
}

func (s *PRService) resumeRepairSession(ctx context.Context, pr models.PullRequest, session models.Session, revisionContext []byte, shortPrompt string, userID uuid.UUID, action models.PullRequestRepairActionType, healthVersion int64, headSHA, baseSHA string, workspaceMode models.PullRequestRepairWorkspaceMode, opts StartPullRequestRepairOptions) (*models.PullRequestRepairResponse, error) {
	if s.sessionMessages == nil {
		return nil, fmt.Errorf("session message store not configured")
	}
	if workspaceMode == "" {
		workspaceMode = models.PullRequestRepairWorkspaceModeSnapshotContinuation
	}
	if err := workspaceMode.Validate(); err != nil {
		return nil, err
	}

	tx, err := s.sessions.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	txSessions := db.NewSessionStore(tx)
	txMessages := db.NewSessionMessageStore(tx)
	txThreads := db.NewSessionThreadStore(tx)
	txPRs := db.NewPullRequestStore(tx)

	claimed, claimErr := txSessions.ClaimIdle(ctx, pr.OrgID, session.ID)
	if claimErr != nil {
		claimed, claimErr = txSessions.ClaimForResume(ctx, pr.OrgID, session.ID)
		if claimErr != nil {
			return nil, claimErr
		}
	}
	if err := txSessions.UpdateRevisionContext(ctx, pr.OrgID, claimed.ID, revisionContext); err != nil {
		return nil, err
	}
	threads, err := txThreads.ListBySession(ctx, pr.OrgID, claimed.ID)
	if err != nil {
		return nil, fmt.Errorf("list session threads for repair message: %w", err)
	}
	selectedThread, err := selectRepairThread(threads, opts.ThreadID)
	if err != nil {
		return nil, err
	}
	var threadID *uuid.UUID
	turnNumber := claimed.CurrentTurn + 1
	if selectedThread != nil {
		id := selectedThread.ID
		threadID = &id
		turnNumber = selectedThread.CurrentTurn + 1
	}
	triggeredBySource := opts.TriggeredBySource
	if triggeredBySource == "" {
		triggeredBySource = models.PullRequestRepairTriggeredBySourceManual
	}
	if err := triggeredBySource.Validate(); err != nil {
		return nil, err
	}
	var msgUserID *uuid.UUID
	var triggeredByUserID *uuid.UUID
	var msgSource models.SessionMessageSource
	if opts.SystemAuthored {
		msgSource = models.SessionMessageSourceSystemAutoRepair
		if triggeredBySource == models.PullRequestRepairTriggeredBySourceManual {
			triggeredBySource = models.PullRequestRepairTriggeredBySourceSystemAutoRepair
		}
	} else {
		msgUserID = &userID
		triggeredByUserID = &userID
	}
	msg := &models.SessionMessage{
		SessionID:  claimed.ID,
		OrgID:      pr.OrgID,
		ThreadID:   threadID,
		UserID:     msgUserID,
		TurnNumber: turnNumber,
		Role:       models.MessageRoleUser,
		Content:    shortPrompt,
		Source:     msgSource,
	}
	if msg.Source != "" {
		if err := txMessages.CreateWithSource(ctx, msg); err != nil {
			return nil, err
		}
	} else {
		if err := txMessages.Create(ctx, msg); err != nil {
			return nil, err
		}
	}
	repairRun := &models.PullRequestRepairRun{
		OrgID:             pr.OrgID,
		PullRequestID:     pr.ID,
		SessionID:         claimed.ID,
		ThreadID:          threadID,
		ActionType:        action,
		HealthVersion:     healthVersion,
		HeadSHA:           headSHA,
		BaseSHA:           baseSHA,
		WorkspaceMode:     workspaceMode,
		AutoAttempt:       opts.AutoAttempt,
		TriggerReason:     opts.TriggerReason,
		TriggeredBySource: triggeredBySource,
		TriggeredByUserID: triggeredByUserID,
		Active:            true,
	}
	if err := txPRs.CreateRepairRun(ctx, repairRun); err != nil {
		if isUniqueActiveRepairRunViolation(err) {
			return nil, ErrRepairAlreadyInProgress
		}
		return nil, err
	}
	continueDedupeKey := db.ContinueSessionDedupeKey(claimed.ID)
	payload := map[string]any{
		"session_id":          claimed.ID.String(),
		"org_id":              pr.OrgID.String(),
		"pull_request_id":     pr.ID.String(),
		"repair_run_id":       repairRun.ID.String(),
		"command_type":        string(action),
		"health_version":      healthVersion,
		"head_sha":            headSHA,
		"workspace_mode":      string(workspaceMode),
		"pull_request_number": pr.GitHubPRNumber,
		"queued_message_id":   strconv.FormatInt(msg.ID, 10),
		"auto_attempt":        opts.AutoAttempt,
	}
	if threadID != nil {
		payload["thread_id"] = threadID.String()
	}
	if _, err := s.jobs.EnqueueInTxWithOpts(ctx, tx, pr.OrgID, db.EnqueueOpts{
		Queue:        "agent",
		JobType:      "continue_session",
		Payload:      payload,
		Priority:     5,
		DedupeKey:    &continueDedupeKey,
		TargetNodeID: models.SessionWorkerTarget(&claimed),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &models.PullRequestRepairResponse{
		SessionID:        claimed.ID,
		ThreadID:         threadID,
		Mode:             repairResponseMode(workspaceMode),
		ReusedInFlight:   false,
		HeadSHA:          headSHA,
		BaseSHA:          baseSHA,
		HealthVersion:    healthVersion,
		RepairActionType: action,
	}, nil
}

func (s *PRService) CompletePullRequestRepairRun(ctx context.Context, orgID, pullRequestID, repairRunID uuid.UUID) error {
	if s.pullRequests == nil {
		return nil
	}
	if repairRunID != uuid.Nil {
		if err := s.pullRequests.DeactivateRepairRun(ctx, orgID, repairRunID); err != nil {
			return fmt.Errorf("deactivate pull request repair run: %w", err)
		}
	}

	pr, err := s.pullRequests.GetByID(ctx, orgID, pullRequestID)
	if err != nil {
		return fmt.Errorf("load pull request for repair completion event: %w", err)
	}
	current, err := s.pullRequests.GetHealthCurrent(ctx, orgID, pullRequestID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("load pull request health for repair completion event: %w", err)
	}
	if err := s.clearRepairRevisionContextIfIdle(ctx, pr, current); err != nil {
		return err
	}
	s.publishPullRequestUpdated(ctx, pr, current)
	return nil
}

func (s *PRService) clearRepairRevisionContextIfIdle(ctx context.Context, pr models.PullRequest, current models.PullRequestHealthCurrent) error {
	if s.sessions == nil || s.pullRequests == nil || pr.SessionID == nil {
		return nil
	}
	activeRuns, err := s.pullRequests.ListActiveRepairRunsByHead(ctx, pr.OrgID, pr.ID, current.HeadSHA)
	if err != nil {
		return fmt.Errorf("list active repair runs before clearing revision context: %w", err)
	}
	if len(activeRuns) > 0 {
		return nil
	}
	if err := s.sessions.UpdateRevisionContext(ctx, pr.OrgID, *pr.SessionID, nil); err != nil {
		return fmt.Errorf("clear repair revision context: %w", err)
	}
	return nil
}

// ErrRepairThreadNotFound is returned when the requested thread_id is not found in the canonical PR session.
var ErrRepairThreadNotFound = errors.New("requested repair thread does not belong to the canonical pull request session")

// ErrRepairAlreadyInProgress is returned when a repair session is already running and the caller requested a
// different push behavior than the default, meaning the new preference cannot be honored.
var ErrRepairAlreadyInProgress = errors.New("a repair session is already in progress")

// ErrRepairSessionBusy is returned when the canonical PR session is doing other runtime work and cannot accept
// a new repair turn yet.
var ErrRepairSessionBusy = errors.New("canonical pull request session is busy")

// ErrRepairHeadChanged is returned when a caller bound repair launch to a
// specific PR head and the branch moved before the repair turn could start.
var ErrRepairHeadChanged = errors.New("pull request head changed before repair launch")

func selectRepairThreadID(threads []models.SessionThread, requestedThreadID *uuid.UUID) (*uuid.UUID, error) {
	thread, err := selectRepairThread(threads, requestedThreadID)
	if err != nil || thread == nil {
		return nil, err
	}
	id := thread.ID
	return &id, nil
}

func selectRepairThread(threads []models.SessionThread, requestedThreadID *uuid.UUID) (*models.SessionThread, error) {
	if requestedThreadID != nil {
		for i := range threads {
			thread := threads[i]
			if thread.ID == *requestedThreadID {
				return &thread, nil
			}
		}
		return nil, ErrRepairThreadNotFound
	}
	if len(threads) == 0 {
		return nil, nil
	}
	thread := threads[0]
	return &thread, nil
}

func repairResponseMode(workspaceMode models.PullRequestRepairWorkspaceMode) string {
	if workspaceMode == models.PullRequestRepairWorkspaceModePRHeadReconstruction {
		return "reconstructed"
	}
	return "resumed"
}

func (s *PRService) fetchPullRequestDetails(ctx context.Context, token, owner, repo string, number int) (*gitHubPullRequestDetails, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number)
	delays := s.mergeabilityBackoffDelays()
	for attempt := 0; ; attempt++ {
		body, err := s.doGitHubRequest(ctx, token, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		var details gitHubPullRequestDetails
		if err := json.Unmarshal(body, &details); err != nil {
			return nil, fmt.Errorf("decode GitHub pull request details: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(details.State), "closed") || details.Mergeable != nil || isDefinitiveNullMergeabilityState(details.MergeableState) || attempt >= len(delays) {
			return &details, nil
		}
		delay := delays[attempt]
		s.logger.Debug().
			Str("repo", owner+"/"+repo).
			Int("pull_request_number", number).
			Int("attempt", attempt+1).
			Dur("delay", delay).
			Msg("GitHub mergeability still pending; retrying pull request details")
		if err := s.waitForMergeabilityBackoff(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func (s *PRService) mergeabilityBackoffDelays() []time.Duration {
	if s.mergeabilityRetryDelays != nil {
		return s.mergeabilityRetryDelays
	}
	return defaultMergeabilityRetryDelays
}

func (s *PRService) waitForMergeabilityBackoff(ctx context.Context, delay time.Duration) error {
	if s.mergeabilityRetryWait != nil {
		return s.mergeabilityRetryWait(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *PRService) listCheckRunsForRef(ctx context.Context, token, owner, repo, ref string) ([]gitHubCheckRun, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs", owner, repo, url.PathEscape(ref))
	checks, err := listGitHubCheckPages(ctx, s, token, path, "check runs", func(page gitHubCheckRunsResponse) ([]gitHubCheckRun, int) {
		return page.CheckRuns, page.TotalCount
	}, func(check gitHubCheckRun) int64 { return check.ID })
	if err != nil {
		return nil, err
	}
	return dedupeCheckRunsByProviderAndName(checks), nil
}

func (s *PRService) listCommitStatusesForRef(ctx context.Context, token, owner, repo, ref string) ([]gitHubCommitStatus, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/status", owner, repo, url.PathEscape(ref))
	statuses, err := listGitHubCheckPages(ctx, s, token, path, "commit statuses", func(page gitHubCombinedStatusResponse) ([]gitHubCommitStatus, int) {
		return page.Statuses, page.TotalCount
	}, func(status gitHubCommitStatus) int64 { return status.ID })
	if err != nil {
		return nil, err
	}
	return dedupeCommitStatusesByContext(statuses), nil
}

const maxGitHubCheckPages = 20

var errIncompleteCheckPagination = errors.New("GitHub check inventory pagination incomplete")

func listGitHubCheckPages[Item any, Page any](ctx context.Context, s *PRService, token, path, description string, extract func(Page) ([]Item, int), itemID func(Item) int64) ([]Item, error) {
	var items []Item
	totalCount := 0
	seenIDs := make(map[int64]struct{})
	for page := 1; page <= maxGitHubCheckPages; page++ {
		pagePath := path + "?per_page=100"
		if page > 1 {
			if err := s.checkRefreshContinuation(ctx); err != nil {
				return nil, err
			}
			// A provider Link only signals that another page exists. Build
			// the request locally so it cannot select the host or endpoint.
			pagePath += "&page=" + strconv.Itoa(page)
		}
		body, header, err := s.doGitHubRequestWithResponseHeaders(ctx, token, http.MethodGet, pagePath, nil, "application/vnd.github+json")
		if err != nil {
			if page > 1 {
				err = fmt.Errorf("%w: %w", errIncompleteCheckPagination, err)
			}
			return nil, err
		}
		var decoded Page
		if err := json.Unmarshal(body, &decoded); err != nil {
			err = fmt.Errorf("decode GitHub %s: %w", description, err)
			if page > 1 {
				err = fmt.Errorf("%w: %w", errIncompleteCheckPagination, err)
			}
			return nil, err
		}
		entries, count := extract(decoded)
		totalCount = max(totalCount, count)
		for _, item := range entries {
			if id := itemID(item); id > 0 {
				if _, duplicate := seenIDs[id]; duplicate {
					return nil, fmt.Errorf("%w: repeated ID in %s", errIncompleteCheckPagination, description)
				}
				seenIDs[id] = struct{}{}
			}
		}
		items = append(items, entries...)
		hasNext := parseNextGitHubPath(strings.Join(header.Values("Link"), ",")) != ""
		if len(entries) == 0 && (page > 1 || hasNext || totalCount > len(items)) {
			return nil, fmt.Errorf("%w: empty page in %s", errIncompleteCheckPagination, description)
		}
		if !hasNext && len(items) >= totalCount {
			return items, nil
		}
	}
	return nil, fmt.Errorf("%w: %s exceeded %d pages", errIncompleteCheckPagination, description, maxGitHubCheckPages)
}

func (s *PRService) branchRequiresStatusChecks(ctx context.Context, token, owner, repo, branch string) (bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/branches/%s", owner, repo, url.PathEscape(branch))
	body, err := s.doGitHubRequest(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		return false, err
	}

	var resp gitHubBranchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("decode GitHub branch protection: %w", err)
	}
	if !resp.Protected || resp.Protection.RequiredStatusChecks == nil {
		return false, nil
	}
	return len(resp.Protection.RequiredStatusChecks.Contexts) > 0, nil
}

func (s *PRService) branchRequiresStatusChecksCached(ctx context.Context, orgKey, token, owner, repo, branch string) (bool, error) {
	key := requiredStatusChecksCacheKey(orgKey, owner+"/"+repo, branch)
	if s.redisClient != nil {
		cached, err := s.redisClient.GetBytes(ctx, key)
		switch {
		case err == nil:
			var entry requiredStatusChecksCacheEntry
			unmarshalErr := json.Unmarshal(cached, &entry)
			if unmarshalErr == nil {
				return entry.Required, nil
			}
			s.logger.Warn().Err(unmarshalErr).Str("key", key).Msg("failed to decode required status checks cache entry")
		case errors.Is(err, redis.Nil):
		default:
			s.logger.Debug().Err(err).Str("key", key).Msg("required status checks cache unavailable; falling back to GitHub")
		}
	}

	required, err := s.branchRequiresStatusChecks(ctx, token, owner, repo, branch)
	if err != nil {
		return false, err
	}
	s.cacheRequiredStatusChecks(ctx, key, required)
	return required, nil
}

func (s *PRService) cacheRequiredStatusChecks(ctx context.Context, key string, required bool) {
	if s.redisClient == nil {
		return
	}
	payload, err := json.Marshal(requiredStatusChecksCacheEntry{
		Required:  required,
		CheckedAt: time.Now().UTC(),
	})
	if err != nil {
		s.logger.Warn().Err(err).Str("key", key).Msg("failed to encode required status checks cache entry")
		return
	}
	ttl := noRequiredChecksCacheTTL
	if required {
		ttl = requiredChecksCacheTTL
	}
	if err := s.redisClient.SetBytes(ctx, key, payload, ttl); err != nil {
		s.logger.Debug().Err(err).Str("key", key).Msg("failed to cache required status checks result")
	}
}

func requiredStatusChecksCacheKey(orgKey, repoFullName, branch string) string {
	return fmt.Sprintf("github:required-checks:%s:%s:%s", orgKey, repoFullName, branch)
}

// dedupeCheckRunsByProviderAndName keeps the newest run for each provider and
// display name. Workflows triggered by both pull_request and push can report
// the same jobs on the same SHA. The highest ID wins within each provider.
func dedupeCheckRunsByProviderAndName(checkRuns []gitHubCheckRun) []gitHubCheckRun {
	if len(checkRuns) <= 1 {
		return checkRuns
	}
	bestIdx := make(map[string]int, len(checkRuns))
	for i, check := range checkRuns {
		key := projectedCheckSummaryKey(models.PullRequestCheckSummary{Provider: check.App.Slug, Name: check.Name})
		if existing, ok := bestIdx[key]; !ok || checkRuns[i].ID > checkRuns[existing].ID {
			bestIdx[key] = i
		}
	}
	deduped := make([]gitHubCheckRun, 0, len(bestIdx))
	for i, check := range checkRuns {
		key := projectedCheckSummaryKey(models.PullRequestCheckSummary{Provider: check.App.Slug, Name: check.Name})
		if bestIdx[key] == i {
			deduped = append(deduped, check)
		}
	}
	return deduped
}

func dedupeCommitStatusesByContext(statuses []gitHubCommitStatus) []gitHubCommitStatus {
	if len(statuses) <= 1 {
		return statuses
	}
	seen := make(map[string]struct{}, len(statuses))
	deduped := make([]gitHubCommitStatus, 0, len(statuses))
	for _, status := range statuses {
		key := strings.ToLower(strings.TrimSpace(status.Context))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(status.TargetURL))
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, status)
	}
	return deduped
}

func (s *PRService) fetchCheckRunAnnotations(ctx context.Context, token, owner, repo string, checkRunID int64) ([]string, error) {
	path := fmt.Sprintf("/repos/%s/%s/check-runs/%d/annotations?per_page=50", owner, repo, checkRunID)
	body, err := s.doGitHubRequest(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		var apiErr *GitHubAPIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	var annotations []gitHubCheckRunAnnotation
	if err := json.Unmarshal(body, &annotations); err != nil {
		return nil, fmt.Errorf("decode GitHub check run annotations: %w", err)
	}
	lines := make([]string, 0, len(annotations))
	for _, annotation := range annotations {
		lines = append(lines, fmt.Sprintf("%s:%d %s", annotation.Path, annotation.StartLine, stripWhitespace(annotation.Message)))
	}
	return lines, nil
}

func (s *PRService) enqueuePullRequestStateSync(ctx context.Context, pr models.PullRequest, reason PullRequestSyncReason) {
	if err := s.queuePullRequestStateSync(ctx, pr, reason); err != nil {
		s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Str("sync_reason", string(reason)).Msg("failed to enqueue pull request health sync")
	}
}

func (s *PRService) queuePullRequestStateSync(ctx context.Context, pr models.PullRequest, reason PullRequestSyncReason) error {
	return s.queuePullRequestStateSyncAfter(ctx, pr, reason, 0)
}

func (s *PRService) queuePullRequestStateSyncAfter(ctx context.Context, pr models.PullRequest, reason PullRequestSyncReason, delay time.Duration) error {
	if s.jobs == nil {
		return nil
	}
	if reason.Validate() != nil {
		reason = PullRequestSyncReasonManual
	}
	dedupeKey := pullRequestStateSyncDedupeKey(pr.ID, reason)
	opts := db.EnqueueOpts{
		Queue:   prHealthSyncQueue,
		JobType: prHealthSyncJobType,
		Payload: map[string]string{
			"org_id":          pr.OrgID.String(),
			"pull_request_id": pr.ID.String(),
			"sync_reason":     string(reason),
		},
		Priority:  6,
		DedupeKey: &dedupeKey,
	}
	var jobID uuid.UUID
	var err error
	if reason == PullRequestSyncReasonIncomplete {
		opts.Priority = 3
	}
	if reason == PullRequestSyncReasonStaleReconcile || reason == PullRequestSyncReasonMergeabilityWait {
		jobID, err = s.jobs.EnqueueWithOpts(ctx, pr.OrgID, opts)
	} else {
		runAt := time.Now().UTC().Add(delay)
		opts.RunAt = &runAt
		jobID, err = s.jobs.EnqueuePullRequestHealthWork(ctx, pr.OrgID, pr.ID, opts)
	}
	if err != nil {
		return fmt.Errorf("enqueue pull request health sync: %w", err)
	}

	event := s.logger.Info().
		Str("org_id", pr.OrgID.String()).
		Str("pull_request_id", pr.ID.String()).
		Str("sync_reason", string(reason)).
		Bool("deduplicated", jobID == uuid.Nil)
	if jobID != uuid.Nil {
		event = event.Str("job_id", jobID.String())
	}
	event.Msg("github pull request health sync requested")
	return nil
}

func (s *PRService) enqueuePullRequestHealthRebuild(ctx context.Context, pr models.PullRequest) error {
	if s.jobs == nil {
		return nil
	}
	key := fmt.Sprintf("%s:%s", prHealthRebuildJobType, pr.ID.String())
	runAt := time.Now().UTC().Add(prHealthWebhookDebounce)
	_, err := s.jobs.EnqueuePullRequestHealthWork(ctx, pr.OrgID, pr.ID, db.EnqueueOpts{
		Queue: prHealthSyncQueue, JobType: prHealthRebuildJobType,
		Payload:  map[string]string{"org_id": pr.OrgID.String(), "pull_request_id": pr.ID.String()},
		Priority: 4, DedupeKey: &key, RunAt: &runAt,
	})
	return err
}

func pullRequestStateSyncDedupeKey(pullRequestID uuid.UUID, reason PullRequestSyncReason) string {
	lane := "urgent"
	if reason == PullRequestSyncReasonIncomplete {
		lane = "checks"
	} else if reason == PullRequestSyncReasonStaleReconcile || reason == PullRequestSyncReasonMergeabilityWait {
		lane = "background"
	}
	return fmt.Sprintf("%s:%s:%s", prHealthSyncJobType, pullRequestID.String(), lane)
}

func (s *PRService) enqueuePullRequestHealthEnrichment(ctx context.Context, pr models.PullRequest, version int64) {
	if s.jobs == nil {
		return
	}
	dedupeKey := fmt.Sprintf("%s:%s:%d", prHealthEnrichJobType, pr.ID.String(), version)
	_, err := s.jobs.Enqueue(ctx, pr.OrgID, prHealthSyncQueue, prHealthEnrichJobType, map[string]string{
		"org_id":          pr.OrgID.String(),
		"pull_request_id": pr.ID.String(),
		"version":         fmt.Sprintf("%d", version),
	}, 4, &dedupeKey)
	if err != nil {
		s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("failed to enqueue pull request health enrichment")
	}
}

func (s *PRService) enqueueMergeWhenReadyProcessing(ctx context.Context, pr models.PullRequest) {
	if s.jobs == nil || !isMergeWhenReadyProcessable(pr, time.Now()) {
		return
	}
	dedupeKey := fmt.Sprintf("%s:%s", prMergeWhenReadyJobType, pr.ID.String())
	_, err := s.jobs.Enqueue(ctx, pr.OrgID, prHealthSyncQueue, prMergeWhenReadyJobType, map[string]string{
		"org_id":          pr.OrgID.String(),
		"pull_request_id": pr.ID.String(),
	}, 7, &dedupeKey)
	if err != nil {
		s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("failed to enqueue merge-when-ready processing")
	}
}

func isMergeWhenReadyProcessable(pr models.PullRequest, now time.Time) bool {
	return pr.MergeWhenReadyState == models.PullRequestMergeWhenReadyStateQueued || isStaleMergeWhenReadyMerging(pr, now)
}

// publishPullRequestTerminalState nudges SSE subscribers after a PR reaches
// merged/closed. Neither terminal path spends a GitHub readback any more — a
// dead PR has no live health to track — but the sync path used to be the only
// publisher, so without this a client watching a PR that was merged on
// github.com would sit on an open-looking snapshot until it refreshed.
// Subscribers re-read health on the event, and the status column is already
// updated by the time we get here.
func (s *PRService) publishPullRequestTerminalState(ctx context.Context, pr models.PullRequest) {
	if s.prHealthStreams == nil || s.pullRequests == nil {
		return
	}
	current, err := s.pullRequests.GetHealthCurrent(ctx, pr.OrgID, pr.ID)
	if err != nil {
		// No snapshot means nothing was ever streamed for this PR, so there is
		// no stale view to correct.
		if !errors.Is(err, pgx.ErrNoRows) {
			s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("failed to load pull request health while announcing terminal state")
		}
		return
	}
	s.publishPullRequestUpdated(ctx, pr, current)
}

func (s *PRService) publishPullRequestUpdated(ctx context.Context, pr models.PullRequest, current models.PullRequestHealthCurrent) {
	if s.prHealthStreams != nil {
		if err := s.prHealthStreams.PublishUpdated(ctx, pr.OrgID, models.PullRequestUpdatedEvent{
			PullRequestID: pr.ID,
			Version:       current.Version,
			HeadSHA:       current.HeadSHA,
			BaseSHA:       current.BaseSHA,
			SyncedAt:      current.UpdatedAt,
		}); err != nil {
			s.logger.Warn().Err(err).Str("pull_request_id", pr.ID.String()).Msg("failed to publish pull request health update")
		}
	}
	s.logger.Debug().
		Str("pull_request_id", pr.ID.String()).
		Int64("version", current.Version).
		Str("head_sha", current.HeadSHA).
		Str("base_sha", current.BaseSHA).
		Msg("pull request health updated")
}

func repairPromptForAction(action models.PullRequestRepairActionType, pushChanges bool) string {
	switch action {
	case models.PullRequestRepairActionTypeResolveConflicts:
		if pushChanges {
			return "Please resolve the conflicts and push changes to the pull request branch."
		}
		return "Please resolve the conflicts without pushing changes."
	case models.PullRequestRepairActionTypeFixTests:
		if pushChanges {
			return "Please fix these tests and push changes to the pull request branch."
		}
		return "Please fix these tests without pushing changes."
	default:
		return "Please repair this pull request."
	}
}

func normalizeRepairMergeState(existing models.PullRequestMergeState, mergeable *bool, githubState string) models.PullRequestMergeState {
	normalized, _ := normalizeMergeState(mergeable, githubState)
	if normalized != models.PullRequestMergeStateUnknown && normalized != models.PullRequestMergeStateMergeabilityPending {
		return normalized
	}
	return existing
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstNonNilString(values ...*string) *string {
	for _, value := range values {
		if value != nil && strings.TrimSpace(*value) != "" {
			return value
		}
	}
	return nil
}

func truncateText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return strings.TrimSpace(value[:limit]) + "…"
}

func stripWhitespace(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}

func isSessionTerminalStatus(status models.SessionStatus) bool {
	switch status {
	case models.SessionStatusCompleted,
		models.SessionStatusPRCreated,
		models.SessionStatusFailed,
		models.SessionStatusCancelled,
		models.SessionStatusSkipped:
		return true
	default:
		return false
	}
}

func isUniqueActiveRepairRunViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) &&
		pgErr.Code == pgerrcode.UniqueViolation &&
		(pgErr.ConstraintName == "idx_pull_request_repair_runs_active" || pgErr.ConstraintName == "idx_pull_request_repair_runs_active_head")
}
