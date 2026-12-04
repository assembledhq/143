package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/github/ratelimit"
)

type repairJobPayloadArg struct {
	wantThreadID      uuid.UUID
	wantPullRequestID uuid.UUID
	wantAction        models.PullRequestRepairActionType
	wantHealthVersion int64
	wantQueuedMessage int64
}

func (a repairJobPayloadArg) Match(value interface{}) bool {
	var payloadBytes []byte
	switch v := value.(type) {
	case []byte:
		payloadBytes = v
	case string:
		payloadBytes = []byte(v)
	default:
		return false
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return false
	}
	return payload["thread_id"] == a.wantThreadID.String() &&
		payload["pull_request_id"] == a.wantPullRequestID.String() &&
		payload["command_type"] == string(a.wantAction) &&
		payload["health_version"] == float64(a.wantHealthVersion) &&
		(a.wantQueuedMessage == 0 || payload["queued_message_id"] == strconv.FormatInt(a.wantQueuedMessage, 10))
}

type pullRequestHealthSummaryArg struct {
	wantCheckName        string
	wantCheckStatus      models.PullRequestCheckStatus
	wantCheckCategory    models.PullRequestCheckCategory
	wantFailingTestCount int
	wantNeedsAgentAction bool
	wantChecksConfirmed  bool
}

var publicationHealthTestColumns = []string{
	"id", "org_id", "session_id", "changeset_id", "repository_id",
	"state", "source", "trigger_kind", "handoff_mode", "initiated_by_user_id",
	"automatic_pr_policy_source", "review_policy_source",
	"review_max_passes", "review_loop_id", "review_workspace_revision", "review_desired_head_sha",
	"review_gate_state", "job_queue", "request_payload", "request_generation_at",
	"base_branch", "head_branch", "desired_head_sha",
	"published_head_sha", "github_pr_number", "github_pr_url", "attempt_count",
	"last_error_code", "last_error_message", "requested_at", "last_attempt_at",
	"branch_published_at", "pr_resolved_at", "completed_at", "created_at", "updated_at",
}

func publicationHealthTestRow(publication models.SessionPublication) []any {
	return []any{
		publication.ID, publication.OrgID, publication.SessionID, publication.ChangesetID, publication.RepositoryID,
		publication.State, publication.Source, publication.TriggerKind, publication.HandoffMode, publication.InitiatedByUserID,
		publication.AutomaticPolicySource, publication.ReviewPolicySource,
		publication.ReviewMaxPasses, publication.ReviewLoopID, publication.ReviewWorkspaceRevision, publication.ReviewDesiredHeadSHA,
		publication.ReviewGateState, publication.JobQueue, publication.RequestPayload, publication.RequestGenerationAt,
		publication.BaseBranch, publication.HeadBranch, publication.DesiredHeadSHA,
		publication.PublishedHeadSHA, publication.GitHubPRNumber, publication.GitHubPRURL, publication.AttemptCount,
		publication.LastErrorCode, publication.LastErrorMessage, publication.RequestedAt, publication.LastAttemptAt,
		publication.BranchPublishedAt, publication.PRResolvedAt, publication.CompletedAt, publication.CreatedAt, publication.UpdatedAt,
	}
}

func TestPRServiceReconcileSessionPublicationDefersCompletionWhenLocalCheckpointFails(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	prRow := newPRTestRow(uuid.New(), &sessionID, orgID, "assembledhq/143", now, nil)
	prRow[12] = &headSHA
	mock.ExpectQuery("SELECT .+FROM pull_requests.+changeset_id = @changeset_id").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(prRow...))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID, "head_sha": headSHA,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"state": models.SessionPublicationStateRecorded, "error_code": (*string)(nil), "error_message": (*string)(nil), "completed": false,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE session_changesets").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"head_sha": headSHA, "status": models.ChangesetStatusPROpen,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("UPDATE sessions SET status").
		WithArgs(pgx.NamedArgs{"id": sessionID, "org_id": orgID, "status": string(models.SessionStatusPRCreated)}).
		WillReturnError(errors.New("status update unavailable"))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		publications: db.NewSessionPublicationStore(mock),
		changesets:   db.NewSessionChangesetStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
		State: models.SessionPublicationStateRequested, GitHubPRNumber: ptrInt(42),
		ReviewGateState: models.SessionPublicationReviewGateNotRequired,
	}

	err = service.reconcileSessionPublication(context.Background(), publication)
	require.ErrorContains(t, err, "update reconciled publication session status", "reconciliation should remain retryable when a required local checkpoint fails")
	require.NoError(t, mock.ExpectationsWereMet(), "failed local convergence must not write the terminal publication checkpoint")
}

func TestPRServiceReconcileSessionPublicationRequiresRecoveredHeadSHA(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	prRow := newPRTestRow(uuid.New(), &sessionID, orgID, "assembledhq/143", now, nil)
	mock.ExpectQuery("SELECT .+FROM pull_requests.+changeset_id = @changeset_id").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(prRow...))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		publications: db.NewSessionPublicationStore(mock),
		changesets:   db.NewSessionChangesetStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
		State: models.SessionPublicationStateRequested, GitHubPRNumber: ptrInt(42),
		ReviewGateState: models.SessionPublicationReviewGateNotRequired,
	}

	err = service.reconcileSessionPublication(context.Background(), publication)
	require.ErrorContains(t, err, "missing its head SHA", "reconciliation should remain retryable until the required head checkpoint can be recovered")
	require.NoError(t, mock.ExpectationsWereMet(), "missing head state must not write any terminal publication checkpoints")
}

func TestPRServiceReconcileSessionPublicationAppliesClosedLifecycle(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID, prID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	prRow := newPRTestRow(prID, &sessionID, orgID, "assembledhq/143", now, nil)
	prRow[8] = models.PullRequestStatusClosed
	prRow[12] = &headSHA
	mock.ExpectQuery("SELECT .+FROM pull_requests.+changeset_id = @changeset_id").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(prRow...))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID, "head_sha": headSHA,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"state": models.SessionPublicationStateRecorded, "error_code": (*string)(nil), "error_message": (*string)(nil), "completed": false,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE session_changesets").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"head_sha": headSHA, "status": models.ChangesetStatusPROpen,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("UPDATE sessions SET status").
		WithArgs(pgx.NamedArgs{"id": sessionID, "org_id": orgID, "status": string(models.SessionStatusPRCreated)}).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(newPRHealthSessionRow(sessionID, orgID, now, models.SessionStatusPRCreated)...))
	mock.ExpectExec("UPDATE pull_requests SET status").WithArgs(pgx.NamedArgs{
		"id": prID, "org_id": orgID, "status": models.PullRequestStatusClosed,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"state": models.SessionPublicationStateCompleted, "error_code": (*string)(nil), "error_message": (*string)(nil), "completed": true,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		publications: db.NewSessionPublicationStore(mock),
		changesets:   db.NewSessionChangesetStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
		State: models.SessionPublicationStateRecorded, GitHubPRNumber: ptrInt(42),
		ReviewGateState: models.SessionPublicationReviewGateNotRequired,
	}

	ctx := withReconciliationScope(context.Background())
	reconciliationScopeFromContext(ctx).observe(nil, &ratelimit.Deferral{InstallationID: 123, Kind: ratelimit.KindSecondary})
	err = service.reconcileSessionPublication(ctx, publication)
	require.NoError(t, err, "reconciliation should apply the closed PR lifecycle before completing the publication")
	require.NoError(t, mock.ExpectationsWereMet(), "closed PR recovery should checkpoint local state, apply the terminal transition, and then complete")
}

func TestPRServiceReconcileSessionPublicationsRotatesErroredCandidate(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID, repositoryID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID, RepositoryID: repositoryID,
		State: models.SessionPublicationStateBranchPublished, Source: models.SessionPublicationSourceAutomation,
		ReviewGateState: models.SessionPublicationReviewGatePassed,
		JobQueue:        models.SessionPublicationJobQueueDefault, RequestPayload: json.RawMessage(`{"org_id":"` + orgID.String() + `"}`),
		BaseBranch: "main", HeadBranch: "143/session", RequestedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	mock.ExpectQuery(`SELECT[\s\S]+FROM session_publications[\s\S]+ORDER BY updated_at`).
		WithArgs(pgx.NamedArgs{"org_id": orgID, "updated_before": pgxmock.AnyArg(), "limit": 10}).
		WillReturnRows(pgxmock.NewRows(publicationHealthTestColumns).AddRow(publicationHealthTestRow(publication)...))
	mock.ExpectQuery(`SELECT[\s\S]+FROM pull_requests[\s\S]+changeset_id = @changeset_id`).
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnError(errors.New("database unavailable"))
	errorCode := "reconciliation_failed"
	errorMessage := "look up publication pull request: query pull request by changeset: database unavailable"
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
		"state": models.SessionPublicationStateRetryableFailed, "error_code": &errorCode,
		"error_message": &errorMessage, "completed": false,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock), publications: db.NewSessionPublicationStore(mock),
		changesets: db.NewSessionChangesetStore(mock), sessions: db.NewSessionStore(mock),
		repos: db.NewRepositoryStore(mock), logger: zerolog.New(io.Discard),
	}
	service.reconcileSessionPublications(context.Background(), orgID, 10)
	require.NoError(t, mock.ExpectationsWereMet(), "errored reconciliation should advance updated_at through a retryable failure checkpoint")
}

func TestPRServiceReconcileSessionPublicationsDefersThrottleWithoutMarkingFailed(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID, repositoryID, integrationID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID, RepositoryID: repositoryID,
		State: models.SessionPublicationStateBranchPublished, Source: models.SessionPublicationSourceAutomation,
		ReviewGateState: models.SessionPublicationReviewGatePassed, GitHubPRNumber: ptrInt(42),
		JobQueue: models.SessionPublicationJobQueueDefault, RequestPayload: json.RawMessage(`{"org_id":"` + orgID.String() + `"}`),
		BaseBranch: "main", HeadBranch: "143/session", RequestedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	mock.ExpectQuery(`SELECT[\s\S]+FROM session_publications[\s\S]+ORDER BY updated_at`).
		WithArgs(pgx.NamedArgs{"org_id": orgID, "updated_before": pgxmock.AnyArg(), "limit": 10}).
		WillReturnRows(pgxmock.NewRows(publicationHealthTestColumns).AddRow(publicationHealthTestRow(publication)...))
	mock.ExpectQuery(`SELECT[\s\S]+FROM pull_requests[\s\S]+changeset_id = @changeset_id`).
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery("SELECT .+ FROM repositories.+WHERE id = @id AND org_id = @org_id").
		WithArgs(pgx.NamedArgs{"id": repositoryID, "org_id": orgID}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repositoryID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil,
			"https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/assembledhq/143/pulls/42", r.URL.Path, "publication reconciliation should read the checkpointed pull request")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, writeErr := w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		require.NoError(t, writeErr, "throttle response should be written")
	}))
	t.Cleanup(server.Close)

	tokenProvider := &Service{cache: map[int64]*cachedToken{123: {Token: "install-token", ExpiresAt: now.Add(time.Hour)}}}
	service := &PRService{
		tokenProvider: tokenProvider, pullRequests: db.NewPullRequestStore(mock), publications: db.NewSessionPublicationStore(mock),
		changesets: db.NewSessionChangesetStore(mock), sessions: db.NewSessionStore(mock), repos: db.NewRepositoryStore(mock),
		baseURL: server.URL, httpClient: server.Client(), logger: zerolog.New(io.Discard),
	}
	err = service.reconcileSessionPublications(context.Background(), orgID, 10)
	require.Error(t, err, "publication throttle should be returned for durable worker retry")
	require.True(t, ClassifyRetry(err, now).RateLimited, "publication throttle should retain its GitHub classification")
	require.NoError(t, mock.ExpectationsWereMet(), "throttled publication must not execute a MarkFailed rotation")
}

func TestValidatedPublicationReplayIntent(t *testing.T) {
	t.Parallel()

	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	validPayload := json.RawMessage(`{"org_id":"` + orgID.String() + `","session_id":"` + sessionID.String() + `","changeset_id":"` + changesetID.String() + `","publication_source":"user","publication_queue":"agent","draft":false,"author_mode":"user","merge_when_ready":true}`)
	tests := []struct {
		name        string
		publication models.SessionPublication
		expected    json.RawMessage
		expectedQ   models.SessionPublicationJobQueue
		wantErr     bool
	}{
		{
			name: "preserves complete agent queue intent",
			publication: models.SessionPublication{
				OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
				JobQueue: models.SessionPublicationJobQueueAgent, RequestPayload: validPayload,
			},
			expected: validPayload, expectedQ: models.SessionPublicationJobQueueAgent,
		},
		{
			name: "defaults legacy queue when payload omits queue",
			publication: models.SessionPublication{
				OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
				RequestPayload: json.RawMessage(`{"org_id":"` + orgID.String() + `","session_id":"` + sessionID.String() + `","changeset_id":"` + changesetID.String() + `","draft":true}`),
			},
			expected:  json.RawMessage(`{"org_id":"` + orgID.String() + `","session_id":"` + sessionID.String() + `","changeset_id":"` + changesetID.String() + `","draft":true}`),
			expectedQ: models.SessionPublicationJobQueueDefault,
		},
		{
			name: "rejects missing payload",
			publication: models.SessionPublication{
				OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
				JobQueue: models.SessionPublicationJobQueueDefault, RequestPayload: json.RawMessage(`{}`),
			},
			wantErr: true,
		},
		{
			name: "rejects mismatched changeset scope",
			publication: models.SessionPublication{
				OrgID: orgID, SessionID: sessionID, ChangesetID: uuid.New(),
				JobQueue: models.SessionPublicationJobQueueAgent, RequestPayload: validPayload,
			},
			wantErr: true,
		},
		{
			name: "rejects mismatched queue",
			publication: models.SessionPublication{
				OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
				JobQueue: models.SessionPublicationJobQueueDefault, RequestPayload: validPayload,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual, queue, err := validatedPublicationReplayIntent(tt.publication)
			if tt.wantErr {
				require.Error(t, err, "invalid durable replay intent should be rejected before enqueue")
				return
			}
			require.NoError(t, err, "valid durable replay intent should be accepted")
			require.Equal(t, tt.expected, actual, "replay validation should preserve the complete original open_pr payload")
			require.Equal(t, tt.expectedQ, queue, "replay validation should preserve the original worker queue")
		})
	}
}

func TestPRServiceResumeSessionPublicationCreationRequeuesGuardedWorkflow(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	payload := json.RawMessage(`{"org_id":"` + orgID.String() + `","session_id":"` + sessionID.String() + `","changeset_id":"` + changesetID.String() + `","publication_source":"automation","publication_queue":"agent","draft":false,"author_mode":"app","merge_when_ready":true}`)
	dedupeKey := db.OpenPRDedupeKey(changesetID)
	mock.ExpectQuery("INSERT INTO jobs").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "queue": string(models.SessionPublicationJobQueueAgent), "job_type": "open_pr",
		"payload": pgxmock.AnyArg(), "priority": 5, "dedupe_key": &dedupeKey,
	}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	service := &PRService{
		jobs: db.NewJobStore(mock), publications: db.NewSessionPublicationStore(mock), logger: zerolog.New(io.Discard),
	}
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
		JobQueue: models.SessionPublicationJobQueueAgent, RequestPayload: payload,
	}

	err = service.resumeSessionPublicationCreation(context.Background(), publication)
	require.NoError(t, err, "reconciliation should requeue the original guarded open_pr workflow instead of calling GitHub directly")
	require.NoError(t, mock.ExpectationsWereMet(), "reconciliation should enqueue one deduplicated job and checkpoint the requeue")
}

func TestPRServiceReconcileDraftFirstResumesFinalizationWorker(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	payload := json.RawMessage(`{"org_id":"` + orgID.String() + `","session_id":"` + sessionID.String() + `","changeset_id":"` + changesetID.String() + `","publication_source":"user","publication_queue":"agent","draft":true}`)
	dedupeKey := db.OpenPRDedupeKey(changesetID)
	mock.ExpectQuery("INSERT INTO jobs").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "queue": string(models.SessionPublicationJobQueueAgent), "job_type": "open_pr",
		"payload": pgxmock.AnyArg(), "priority": 5, "dedupe_key": &dedupeKey,
	}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectExec("UPDATE session_publications").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
	}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	service := &PRService{
		jobs: db.NewJobStore(mock), publications: db.NewSessionPublicationStore(mock), logger: zerolog.New(io.Discard),
	}
	publication := models.SessionPublication{
		ID: uuid.New(), OrgID: orgID, SessionID: sessionID, ChangesetID: changesetID,
		State: models.SessionPublicationStateRecorded, HandoffMode: models.PRHandoffModeDraftFirst,
		ReviewPolicySource: models.PublicationPolicySourceProductDefault,
		ReviewGateState:    models.SessionPublicationReviewGatePassed,
		JobQueue:           models.SessionPublicationJobQueueAgent, RequestPayload: payload,
	}

	err = service.reconcileSessionPublication(context.Background(), publication)
	require.NoError(t, err, "draft-first reconciliation should resume the guarded finalization worker")
	require.NoError(t, mock.ExpectationsWereMet(), "draft-first reconciliation should not adopt the recorded draft as completed")
}

type reconciliationExecutionPolicy struct {
	publicationEnabled bool
	reviewEnabled      bool
}

func (p reconciliationExecutionPolicy) PublicationExecutionEnabled(models.SessionPublicationSource) bool {
	return p.publicationEnabled
}

func (p reconciliationExecutionPolicy) ReviewExecutionEnabled(models.SessionPublicationSource) bool {
	return p.reviewEnabled
}

func TestPRServiceReconcileSessionPublicationHonorsExecutionPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		policy      reconciliationExecutionPolicy
		reviewState models.SessionPublicationReviewGateState
	}{
		{
			name:        "publication kill switch parks reconciliation",
			policy:      reconciliationExecutionPolicy{reviewEnabled: true},
			reviewState: models.SessionPublicationReviewGateNotRequired,
		},
		{
			name:        "review kill switch parks pending review",
			policy:      reconciliationExecutionPolicy{publicationEnabled: true},
			reviewState: models.SessionPublicationReviewGatePending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			service := &PRService{publicationPolicy: tt.policy, logger: zerolog.New(io.Discard)}
			err := service.reconcileSessionPublication(context.Background(), models.SessionPublication{
				Source: models.SessionPublicationSourceAgentTool, ReviewGateState: tt.reviewState,
			})

			require.NoError(t, err, "paused publication reconciliation should remain parked without enqueueing work")
		})
	}
}

func TestReconciliationPublicationExecutionSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		publication models.SessionPublication
		expected    models.SessionPublicationSource
		wantErr     bool
	}{
		{
			name:        "legacy empty source defaults to explicit user execution",
			publication: models.SessionPublication{},
			expected:    models.SessionPublicationSourceUser,
		},
		{
			name:        "stored source is the fallback",
			publication: models.SessionPublication{Source: models.SessionPublicationSourceAutomation},
			expected:    models.SessionPublicationSourceAutomation,
		},
		{
			name: "manual takeover execution source is restored from payload",
			publication: models.SessionPublication{
				Source:         models.SessionPublicationSourceAgentTool,
				RequestPayload: json.RawMessage(`{"publication_execution_source":"user"}`),
			},
			expected: models.SessionPublicationSourceUser,
		},
		{
			name:        "malformed payload is rejected",
			publication: models.SessionPublication{Source: models.SessionPublicationSourceUser, RequestPayload: json.RawMessage(`{`)},
			wantErr:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual, err := reconciliationPublicationExecutionSource(tt.publication)
			if tt.wantErr {
				require.Error(t, err, "invalid persisted execution policy should fail reconciliation safely")
				return
			}
			require.NoError(t, err, "valid persisted execution policy should resolve")
			require.Equal(t, tt.expected, actual, "reconciliation should use the effective persisted execution source")
		})
	}
}

func (a pullRequestHealthSummaryArg) Match(value interface{}) bool {
	var payload []byte
	switch v := value.(type) {
	case []byte:
		payload = v
	case string:
		payload = []byte(v)
	default:
		return false
	}

	var summary models.PullRequestHealthSummary
	if err := json.Unmarshal(payload, &summary); err != nil {
		return false
	}
	if summary.FailingTestCount != a.wantFailingTestCount ||
		summary.NeedsAgentAction != a.wantNeedsAgentAction ||
		summary.ChecksConfirmed != a.wantChecksConfirmed ||
		summary.CheckSetComplete == nil || !*summary.CheckSetComplete {
		return false
	}
	for _, check := range summary.Checks {
		if check.Name == a.wantCheckName &&
			check.Status == a.wantCheckStatus &&
			check.Category == a.wantCheckCategory {
			return true
		}
	}
	return false
}

// TestPRServiceBuildPullRequestHealthResponseSkipsAutoRepairAttemptState pins
// the automatic repair coordinator's cheap path: with the attempt state
// skipped, the build must not reload the organization or recount attempts.
// pgxmock fails any query beyond the expectations below, so an accidental
// reintroduction of that work fails here rather than silently doubling the
// per-webhook query load.
func TestPRServiceBuildPullRequestHealthResponseSkipsAutoRepairAttemptState(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 1,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal current health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(3), "head-skip", "base-skip", summaryJSON, summaryJSON,
			models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		orgs:         db.NewOrganizationStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:             pullRequestID,
		OrgID:          orgID,
		GitHubPRNumber: 42,
		GitHubRepo:     "assembledhq/143",
		Status:         models.PullRequestStatusOpen,
		HeadSHA:        ptrString("head-skip"),
		HealthVersion:  3,
	}, healthBuildOptions{skipAutoRepairAttemptState: true})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed without loading automatic repair attempt state")
	require.Empty(t, resp.AutoRepairExhaustedActions, "skipping attempt state should leave the exhausted-action badges unpopulated")
	require.True(t, resp.CanResolveConflicts, "skipping attempt state should not change the derived repair actions")
	require.NoError(t, mock.ExpectationsWereMet(), "no organization or attempt-count queries should run when attempt state is skipped")
}

func TestPRServiceBuildPullRequestHealthResponseUsesCurrentSummaryForRepairActions(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 2,
		NeedsAgentAction: true,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal current health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
		}).
		WillReturnRows(pgxmock.NewRows([]string{
			"pull_request_id",
			"org_id",
			"version",
			"head_sha",
			"base_sha",
			"summary_json",
			"summary_preview_json",
			"enrichment_status",
			"enriched_at",
			"check_state_version",
			"created_at",
			"updated_at",
		}).AddRow(
			pullRequestID,
			orgID,
			int64(3),
			"head-new",
			"base-new",
			summaryJSON,
			summaryJSON,
			models.PullRequestHealthEnrichmentStatusNotRequested,
			nil,
			int64(0),
			now,
			now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:               pullRequestID,
		OrgID:            orgID,
		GitHubPRNumber:   42,
		GitHubRepo:       "assembledhq/143",
		GitHubPRURL:      "https://github.com/assembledhq/143/pull/42",
		Status:           "open",
		MergeState:       models.PullRequestMergeStateUnknown,
		HasConflicts:     false,
		FailingTestCount: 0,
		NeedsAgentAction: false,
		HealthVersion:    1,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.Equal(t, models.PullRequestMergeStateConflicted, resp.MergeState, "response should use merge state from current health summary")
	require.True(t, resp.CanResolveConflicts, "response should advertise conflict repair when current summary reports conflicts")
	require.True(t, resp.CanFixTests, "response should advertise test repair when current summary reports failing tests")
	require.Equal(t, int64(3), resp.HealthVersion, "response should use health version from current summary")
	require.NoError(t, mock.ExpectationsWereMet(), "all health current queries should be executed")
}

func TestPRServiceBuildRepairRevisionContextUsesCurrentHealthSummary(t *testing.T) {
	t.Parallel()

	service := &PRService{}
	pr := models.PullRequest{
		GitHubPRNumber: 42,
		GitHubRepo:     "assembledhq/143",
		MergeState:     models.PullRequestMergeStateUnknown,
		HasConflicts:   false,
	}
	current := models.PullRequestHealthCurrent{
		HeadSHA: "head-new",
		BaseSHA: "base-new",
	}
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 1,
	}

	revisionContextJSON, err := service.buildRepairRevisionContext(
		pr,
		current,
		summary,
		models.PullRequestHealthSnapshot{},
		models.PullRequestRepairActionTypeResolveConflicts,
	)
	require.NoError(t, err, "buildRepairRevisionContext should succeed")

	var revisionContext agent.RevisionContext
	err = json.Unmarshal(revisionContextJSON, &revisionContext)
	require.NoError(t, err, "revision context JSON should decode")
	require.NotNil(t, revisionContext.RepairContext, "revision context should include repair context")
	require.Equal(t, models.PullRequestMergeStateConflicted, revisionContext.RepairContext.MergeState, "repair context should use merge state from the selected health summary")
	require.True(t, revisionContext.RepairContext.HasConflicts, "repair context should use conflict state from the selected health summary")
	require.Equal(t, "head-new", revisionContext.RepairContext.HeadSHA, "repair context should preserve the selected head SHA")
	require.Equal(t, "base-new", revisionContext.RepairContext.BaseSHA, "repair context should preserve the selected base SHA")
}

func TestPRServiceBuildPullRequestHealthResponseIncludesActiveRepairs(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	threadID := uuid.New()
	terminalSessionID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateClean,
		HasConflicts:     false,
		FailingTestCount: 1,
		NeedsAgentAction: true,
		ChecksConfirmed:  true,
		Checks: []models.PullRequestCheckSummary{
			{Name: "unit tests", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusFailed},
		},
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal current health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
		}).
		WillReturnRows(pgxmock.NewRows([]string{
			"pull_request_id",
			"org_id",
			"version",
			"head_sha",
			"base_sha",
			"summary_json",
			"summary_preview_json",
			"enrichment_status",
			"enriched_at",
			"check_state_version",
			"created_at",
			"updated_at",
		}).AddRow(
			pullRequestID,
			orgID,
			int64(7),
			"head-new",
			"base-new",
			summaryJSON,
			summaryJSON,
			models.PullRequestHealthEnrichmentStatusReady,
			nil,
			int64(0),
			now,
			now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
			"version":         int64(7),
		}).
		WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
			pullRequestID, orgID, int64(7), "head-new", "base-new", summaryJSON, nil, []byte(`{"checks":[{"name":"unit tests"}]}`), 24, models.PullRequestHealthEnrichmentStatusReady, &now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
			"head_sha":        "head-new",
		}).
		WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns).
			AddRow(uuid.New(), orgID, pullRequestID, sessionID, &threadID, models.PullRequestRepairActionTypeFixTests, int64(6), models.PullRequestRepairWorkspaceModeSnapshotContinuation, false, "", models.PullRequestRepairTriggeredBySourceManual, (*uuid.UUID)(nil), true, nil, now, now, "head-new", "base-old").
			AddRow(uuid.New(), orgID, pullRequestID, terminalSessionID, (*uuid.UUID)(nil), models.PullRequestRepairActionTypeResolveConflicts, int64(7), models.PullRequestRepairWorkspaceModePRHeadReconstruction, false, "", models.PullRequestRepairTriggeredBySourceManual, (*uuid.UUID)(nil), true, nil, now, now, "head-new", "base-new"))
	mock.ExpectQuery("SELECT .+ FROM sessions WHERE org_id = .+ AND id = ANY\\(@ids\\) AND deleted_at IS NULL").
		WithArgs(pgx.NamedArgs{
			"org_id": orgID,
			"ids":    []uuid.UUID{sessionID, terminalSessionID},
		}).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).
			AddRow(newPRHealthSessionRow(sessionID, orgID, now, "running")...).
			AddRow(newPRHealthSessionRow(terminalSessionID, orgID, now, models.SessionStatusCompleted)...))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:               pullRequestID,
		OrgID:            orgID,
		GitHubPRNumber:   42,
		GitHubRepo:       "assembledhq/143",
		GitHubPRURL:      "https://github.com/assembledhq/143/pull/42",
		Status:           "open",
		MergeState:       models.PullRequestMergeStateClean,
		HasConflicts:     false,
		FailingTestCount: 0,
		NeedsAgentAction: false,
		HealthVersion:    7,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.Len(t, resp.ActiveRepairs, 1, "buildPullRequestHealthResponse should only include active repairs whose linked sessions are still non-terminal")
	require.Equal(t, models.PullRequestRepairActionTypeFixTests, resp.ActiveRepairs[0].ActionType, "buildPullRequestHealthResponse should surface the running repair action")
	require.Equal(t, sessionID, resp.ActiveRepairs[0].SessionID, "buildPullRequestHealthResponse should surface the running repair session")
	require.Equal(t, &threadID, resp.ActiveRepairs[0].ThreadID, "buildPullRequestHealthResponse should surface the running repair thread")
	require.Equal(t, models.SessionStatusRunning, resp.ActiveRepairs[0].SessionStatus, "buildPullRequestHealthResponse should surface the linked session status")
	require.Equal(t, int64(6), resp.ActiveRepairs[0].HealthVersion, "buildPullRequestHealthResponse should preserve the repair launch health version even when current health has advanced on the same head")
	require.False(t, resp.CanMerge, "buildPullRequestHealthResponse should suppress merge while a repair is active for the current health version")
	require.NoError(t, mock.ExpectationsWereMet(), "all active repair health queries should be executed")
}

func TestPRServiceBuildPullRequestHealthResponseLoadsSnapshotDetails(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateClean,
		HasConflicts:     false,
		FailingTestCount: 1,
		NeedsAgentAction: true,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal current health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(4), "head-ready", "base-ready", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(4)}).
		WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
			pullRequestID, orgID, int64(4), "head-ready", "base-ready", summaryJSON, []byte(`{"conflict":true}`), []byte(`{"checks":[1]}`), 12, models.PullRequestHealthEnrichmentStatusReady, nil, now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	headSHA := "stale-head"
	baseSHA := "stale-base"
	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:               pullRequestID,
		OrgID:            orgID,
		GitHubPRNumber:   52,
		GitHubRepo:       "assembledhq/143",
		GitHubPRURL:      "https://github.com/assembledhq/143/pull/52",
		Status:           "open",
		MergeState:       models.PullRequestMergeStateUnknown,
		HasConflicts:     false,
		FailingTestCount: 0,
		NeedsAgentAction: false,
		HeadSHA:          &headSHA,
		BaseSHA:          &baseSHA,
		HealthVersion:    2,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.Equal(t, "head-ready", resp.HeadSHA, "response should use the current health head SHA")
	require.Equal(t, "base-ready", resp.BaseSHA, "response should use the current health base SHA")
	require.True(t, resp.EnrichmentReady, "response should mark ready enrichment")
	require.True(t, resp.ConflictDetailAvailable, "response should expose conflict detail availability from the snapshot")
	require.True(t, resp.FailingTestDetailAvailable, "response should expose failing test detail availability from the snapshot")
	require.NoError(t, mock.ExpectationsWereMet(), "all health snapshot expectations should be met")
}

func TestPRServiceBuildPullRequestHealthResponseNormalizesLegacyCheckStatuses(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	legacySummaryJSON := []byte(`{
		"merge_state":"clean",
		"has_conflicts":false,
		"failing_test_count":1,
		"needs_agent_action":true,
		"checks":[
			{"name":"unit tests","category":"test"},
			{"name":"e2e","category":"test"},
			{"name":"eslint","category":"lint"}
		]
	}`)

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(4), "head-ready", "base-ready", legacySummaryJSON, legacySummaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:             pullRequestID,
		OrgID:          orgID,
		GitHubPRNumber: 52,
		GitHubRepo:     "assembledhq/143",
		GitHubPRURL:    "https://github.com/assembledhq/143/pull/52",
		Status:         "open",
		MergeState:     models.PullRequestMergeStateUnknown,
		HealthVersion:  2,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.Len(t, resp.Checks, 3, "response should include all legacy checks")
	require.Equal(t, models.PullRequestCheckStatusFailed, resp.Checks[0].Status, "response should infer the first failing legacy test check as failed")
	require.Equal(t, models.PullRequestCheckStatusPending, resp.Checks[1].Status, "response should infer remaining legacy test checks as pending")
	require.Equal(t, models.PullRequestCheckStatusPending, resp.Checks[2].Status, "response should keep legacy non-test checks pending when no explicit failure signal exists")
	require.NoError(t, mock.ExpectationsWereMet(), "all health current queries should be executed")
}

func TestPRServiceBuildPullRequestHealthResponseRespectsStoredChecksConfirmed(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := []byte(`{
		"merge_state":"clean",
		"has_conflicts":false,
		"failing_test_count":0,
		"needs_agent_action":false,
		"checks_confirmed":false,
		"check_set_complete":false,
		"checks":[{"name":"unit tests","category":"test","status":"passed"}]
	}`)

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(2), "head-new", "base-new", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:             pullRequestID,
		OrgID:          orgID,
		GitHubPRNumber: 42,
		GitHubRepo:     "assembledhq/143",
		GitHubPRURL:    "https://github.com/assembledhq/143/pull/42",
		Status:         "open",
		MergeState:     models.PullRequestMergeStateUnknown,
		HealthVersion:  2,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.False(t, resp.ChecksConfirmed, "response should preserve an unconfirmed check state from the stored summary")
	require.False(t, resp.CanMerge, "response should keep merge disabled until checks are confirmed")
	require.Contains(t, resp.Summary, "waiting for required checks", "response summary should describe the in-flight check state")
	require.NoError(t, mock.ExpectationsWereMet(), "all health current queries should be executed")
}

func TestPRServiceBuildPullRequestHealthResponseMarksConfirmedZeroChecksMergeable(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := []byte(`{
		"merge_state":"clean",
		"has_conflicts":false,
		"failing_test_count":0,
		"needs_agent_action":false,
		"checks_confirmed":true,
		"checks":[]
	}`)

	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(4), "head-ready", "base-ready", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.buildPullRequestHealthResponse(context.Background(), models.PullRequest{
		ID:             pullRequestID,
		OrgID:          orgID,
		GitHubPRNumber: 52,
		GitHubRepo:     "assembledhq/143",
		GitHubPRURL:    "https://github.com/assembledhq/143/pull/52",
		Status:         "open",
		MergeState:     models.PullRequestMergeStateUnknown,
		HealthVersion:  2,
	}, healthBuildOptions{})
	require.NoError(t, err, "buildPullRequestHealthResponse should succeed")
	require.True(t, resp.ChecksConfirmed, "response should mark current GitHub checks as confirmed even when none are configured")
	require.True(t, resp.CanMerge, "response should allow merge when GitHub confirmed a clean PR with no checks configured")
	require.Equal(t, "PR #52 is mergeable. No CI checks are configured for this repository.", resp.Summary, "response should explain the zero-check mergeable state")
	require.NoError(t, mock.ExpectationsWereMet(), "all health current queries should be executed")
}

func TestPRServiceGetPullRequestHealthEnqueuesSyncAndEnrichment(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	stale := now.Add(-15 * time.Minute)
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateClean,
		HasConflicts:     false,
		FailingTestCount: 2,
		NeedsAgentAction: true,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, &stale, int64(2), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("INSERT INTO jobs").
		WithArgs(pgx.NamedArgs{
			"org_id":     orgID,
			"queue":      "default",
			"job_type":   "sync_pull_request_state",
			"payload":    pgxmock.AnyArg(),
			"priority":   6,
			"dedupe_key": pgxmock.AnyArg(),
		}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(3), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))
	mock.ExpectQuery("INSERT INTO jobs").
		WithArgs(pgx.NamedArgs{
			"org_id":     orgID,
			"queue":      "default",
			"job_type":   "enrich_pull_request_health",
			"payload":    pgxmock.AnyArg(),
			"priority":   4,
			"dedupe_key": pgxmock.AnyArg(),
		}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		jobs:         db.NewJobStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "GetPullRequestHealth should succeed for stale pull requests")
	require.Equal(t, 2, resp.FailingTestCount, "GetPullRequestHealth should return the current failing test count")
	require.True(t, resp.CanFixTests, "GetPullRequestHealth should advertise test repair when tests are failing")
	require.True(t, resp.EnrichmentRequested, "GetPullRequestHealth should mark enrichment as requested after enqueueing it")
	require.NoError(t, mock.ExpectationsWereMet(), "all stale health expectations should be met")
}

// getPullRequestHealth is reached from the auto-repair coordinator, which the
// sync_pull_request_state and rebuild_pull_request_health job handlers invoke.
// If that background path inherited the interactive staleness budget, every
// projected rebuild would re-request the authoritative readback that
// check projection just avoided.
func TestPRServiceGetPullRequestHealthStalenessBudgetIsPerCaller(t *testing.T) {
	t.Parallel()

	summaryJSON, err := json.Marshal(models.PullRequestHealthSummary{MergeState: models.PullRequestMergeStateClean})
	require.NoError(t, err, "should marshal health summary")

	tests := []struct {
		name        string
		opts        healthBuildOptions
		age         time.Duration
		wantEnqueue bool
	}{
		{
			name:        "interactive read refreshes past the tight budget",
			opts:        healthBuildOptions{},
			age:         5 * time.Minute,
			wantEnqueue: true,
		},
		{
			name:        "background caller tracks the reconcile budget",
			opts:        healthBuildOptions{asyncRefreshAfter: prHealthStaleAfter},
			age:         5 * time.Minute,
			wantEnqueue: false,
		},
		{
			name: "projected check repair reads stale health from the database only",
			opts: healthBuildOptions{asyncRefreshAfter: prHealthStaleAfter, skipSync: true},
			age:  time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "should create pgx mock pool")
			defer mock.Close()

			orgID := uuid.New()
			pullRequestID := uuid.New()
			now := time.Now().UTC()
			syncedAt := now.Add(-tt.age)

			mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
					pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
					"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
					models.PullRequestMergeStateUnknown, false, 0, false, &syncedAt, int64(2), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
				))
			if tt.wantEnqueue {
				mock.ExpectQuery("INSERT INTO jobs").
					WithArgs(pgx.NamedArgs{
						"org_id":     orgID,
						"queue":      prHealthSyncQueue,
						"job_type":   prHealthSyncJobType,
						"payload":    pgxmock.AnyArg(),
						"priority":   6,
						"dedupe_key": pgxmock.AnyArg(),
					}).
					WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
			}
			mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
				WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
					pullRequestID, orgID, int64(3), "head", "base", summaryJSON, summaryJSON,
					models.PullRequestHealthEnrichmentStatusReady, &now, int64(0), now, now,
				))

			service := &PRService{
				pullRequests: db.NewPullRequestStore(mock),
				jobs:         db.NewJobStore(mock),
				logger:       zerolog.New(io.Discard),
			}

			_, err = service.getPullRequestHealth(context.Background(), orgID, pullRequestID, tt.opts)
			require.NoError(t, err, "health build should succeed")
			require.NoError(t, mock.ExpectationsWereMet(),
				"the caller's health refresh policy should control whether a readback is queued")
		})
	}
}

func TestPRServicePopulateAutoRepairAttemptStateUsesPersonalOverride(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	prID := uuid.New()
	sessionID := uuid.New()
	userID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("SELECT .+ FROM organizations WHERE id = @id").
		WithArgs(pgx.NamedArgs{"id": orgID}).
		WillReturnRows(pgxmock.NewRows(prTestOrganizationColumns).AddRow(
			orgID, "Acme", []byte(`{"session_automation":{"automatic_follow_through":{"resolve_conflicts_when_idle":false,"fix_tests_when_idle":false}}}`), now, now,
		))

	sessionRow := newPRHealthSessionRow(sessionID, orgID, now, models.SessionStatusCompleted)
	for i, column := range prHealthSessionColumns {
		if column == "triggered_by_user_id" {
			sessionRow[i] = &userID
			break
		}
	}
	mock.ExpectQuery("SELECT .* FROM sessions WHERE id").
		WithArgs(pgx.NamedArgs{"id": sessionID, "org_id": orgID}).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(sessionRow...))

	mock.ExpectQuery("SELECT .+ FROM users").
		WithArgs(pgx.NamedArgs{"id": userID}).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "email", "name", "role", "github_id", "github_login", "avatar_url", "google_id", "email_verified_at", "created_at", "settings",
		}).AddRow(
			userID, orgID, "dev@example.com", "Dev", "member", (*int64)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*time.Time)(nil), now,
			[]byte(`{"automatic_pr_follow_through":{"fix_tests_when_idle":"on"}}`),
		))
	expectAutoRepairCount(mock, orgID, prID, models.PullRequestRepairActionTypeFixTests, "head-user-on", 1)

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		users:        db.NewUserStore(mock),
		orgs:         db.NewOrganizationStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	resp := &models.PullRequestHealthResponse{HeadSHA: "head-user-on"}
	pr := models.PullRequest{
		ID:        prID,
		OrgID:     orgID,
		SessionID: &sessionID,
		Status:    models.PullRequestStatusOpen,
	}

	err = service.populateAutoRepairAttemptState(context.Background(), pr, resp)
	require.NoError(t, err, "populateAutoRepairAttemptState should resolve personal automation overrides")
	require.Equal(t, []models.PullRequestRepairActionType{models.PullRequestRepairActionTypeFixTests}, resp.AutoRepairExhaustedActions, "personal override should expose exhausted automatic test repair state")
	require.NoError(t, mock.ExpectationsWereMet(), "all automatic repair state expectations should be met")
}

func TestPRServicePopulateAutoRepairAttemptStatePersonalOverrideDisablesOrgDefault(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	prID := uuid.New()
	sessionID := uuid.New()
	userID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("SELECT .+ FROM organizations WHERE id = @id").
		WithArgs(pgx.NamedArgs{"id": orgID}).
		WillReturnRows(pgxmock.NewRows(prTestOrganizationColumns).AddRow(
			orgID, "Acme", []byte(`{"session_automation":{"automatic_follow_through":{"resolve_conflicts_when_idle":true,"fix_tests_when_idle":false}}}`), now, now,
		))

	sessionRow := newPRHealthSessionRow(sessionID, orgID, now, models.SessionStatusCompleted)
	for i, column := range prHealthSessionColumns {
		if column == "triggered_by_user_id" {
			sessionRow[i] = &userID
			break
		}
	}
	mock.ExpectQuery("SELECT .* FROM sessions WHERE id").
		WithArgs(pgx.NamedArgs{"id": sessionID, "org_id": orgID}).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(sessionRow...))

	mock.ExpectQuery("SELECT .+ FROM users").
		WithArgs(pgx.NamedArgs{"id": userID}).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "email", "name", "role", "github_id", "github_login", "avatar_url", "google_id", "email_verified_at", "created_at", "settings",
		}).AddRow(
			userID, orgID, "dev@example.com", "Dev", "member", (*int64)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*time.Time)(nil), now,
			[]byte(`{"automatic_pr_follow_through":{"resolve_conflicts_when_idle":"off"}}`),
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		users:        db.NewUserStore(mock),
		orgs:         db.NewOrganizationStore(mock),
		logger:       zerolog.New(io.Discard),
	}
	resp := &models.PullRequestHealthResponse{HeadSHA: "head-user-off"}
	pr := models.PullRequest{
		ID:        prID,
		OrgID:     orgID,
		SessionID: &sessionID,
		Status:    models.PullRequestStatusOpen,
	}

	err = service.populateAutoRepairAttemptState(context.Background(), pr, resp)
	require.NoError(t, err, "populateAutoRepairAttemptState should resolve personal automation overrides")
	require.Empty(t, resp.AutoRepairExhaustedActions, "a personal override disabling the org default should suppress exhausted-action state and skip the budget query")
	require.NoError(t, mock.ExpectationsWereMet(), "all automatic repair state expectations should be met")
}

func TestPullRequestStateSyncDedupeKey(t *testing.T) {
	t.Parallel()

	prID := uuid.MustParse("11111111-1111-1111-1111-111111111111")

	require.Equal(t,
		"sync_pull_request_state:11111111-1111-1111-1111-111111111111:urgent",
		pullRequestStateSyncDedupeKey(prID, PullRequestSyncReasonManual),
		"urgent sync triggers should use their own lane for the pull request",
	)
}

func TestEnqueuePullRequestStateSyncRecordsEveryDeduplicatedReason(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	prID := uuid.New()
	dedupeKey := pullRequestStateSyncDedupeKey(prID, PullRequestSyncReasonManual)
	activeID := uuid.New()
	expectCheckSyncLaneEmpty(t, mock, orgID, prID, dedupeKey)
	mock.ExpectQuery("INSERT INTO jobs").WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(activeID))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM pull_requests").WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(prID))
	mock.ExpectQuery("SELECT j.id, j.status").WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).WillReturnRows(pgxmock.NewRows([]string{"id", "status", "awaiting_predecessor"}).AddRow(activeID, models.JobStatusPending, false))
	mock.ExpectCommit()

	var logs bytes.Buffer
	service := &PRService{
		jobs:   db.NewJobStore(mock),
		logger: zerolog.New(&logs),
	}
	pr := models.PullRequest{ID: prID, OrgID: orgID}

	service.enqueuePullRequestStateSync(context.Background(), pr, PullRequestSyncReasonManual)
	service.enqueuePullRequestStateSync(context.Background(), pr, PullRequestSyncReasonHeadChanged)

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, lines, 2, "each synchronization trigger should emit its own request event")
	var first, second map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first), "first synchronization request log should be valid JSON")
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second), "deduplicated synchronization request log should be valid JSON")
	require.Equal(t, string(PullRequestSyncReasonManual), first["sync_reason"], "first event should preserve the initiating reason")
	require.Equal(t, false, first["deduplicated"], "first event should identify the newly queued job")
	require.Equal(t, string(PullRequestSyncReasonHeadChanged), second["sync_reason"], "deduplicated event should preserve the later trigger reason")
	require.Equal(t, true, second["deduplicated"], "second event should identify that the active job absorbed it")
	require.NoError(t, mock.ExpectationsWereMet(), "both synchronization triggers should exercise durable queue deduplication")
}

func TestPullRequestSyncReasonValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		reason    PullRequestSyncReason
		expectErr bool
	}{
		{name: "initial", reason: PullRequestSyncReasonInitial},
		{name: "head changed", reason: PullRequestSyncReasonHeadChanged},
		{name: "base changed", reason: PullRequestSyncReasonBaseChanged},
		{name: "ready for review", reason: PullRequestSyncReasonReadyForReview},
		{name: "incomplete check set", reason: PullRequestSyncReasonIncomplete},
		{name: "stale reconcile", reason: PullRequestSyncReasonStaleReconcile},
		{name: "merge safety", reason: PullRequestSyncReasonMergeSafety},
		{name: "code review", reason: PullRequestSyncReasonCodeReview},
		{name: "repair", reason: PullRequestSyncReasonRepair},
		{name: "manual", reason: PullRequestSyncReasonManual},
		{name: "mergeability wait", reason: PullRequestSyncReasonMergeabilityWait},
		{name: "unknown", reason: PullRequestSyncReason("unknown"), expectErr: true},
		{name: "empty", reason: "", expectErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.reason.Validate()
			if tt.expectErr {
				require.Error(t, err, "unknown sync reasons should fail validation")
				return
			}
			require.NoError(t, err, "known sync reasons should pass validation")
		})
	}
}

func TestPullRequestSyncReasonCoalesces(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		reason PullRequestSyncReason
		want   bool
	}{
		{PullRequestSyncReasonInitial, true},
		{PullRequestSyncReasonHeadChanged, false},
		{PullRequestSyncReasonBaseChanged, false},
		{PullRequestSyncReasonReadyForReview, false},
		{PullRequestSyncReasonIncomplete, false},
		{PullRequestSyncReasonStaleReconcile, true},
		{PullRequestSyncReasonMergeSafety, false},
		{PullRequestSyncReasonCodeReview, false},
		{PullRequestSyncReasonRepair, false},
		{PullRequestSyncReasonManual, false},
		{PullRequestSyncReasonMergeabilityWait, true},
	} {
		t.Run(string(tt.reason), func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.reason.coalesces(), "only initial, stale reconciliation, and mergeability wait share ordinary flights")
		})
	}
}

func TestRebuildPullRequestHealthFromCheckStatesSchedulesVerification(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name            string
		currentHead     string
		summary         json.RawMessage
		readCheckStates bool
		wantDelay       time.Duration
	}{
		{name: "no snapshot", wantDelay: prHealthCheckBaselineDelay},
		{name: "previous head", currentHead: "old-head", summary: json.RawMessage(`{"check_set_complete":true}`), wantDelay: prHealthCheckBaselineDelay},
		{name: "corrupt snapshot", currentHead: "head", summary: json.RawMessage(`{"checks":`), wantDelay: prHealthCheckBaselineDelay},
		{name: "legacy snapshot", currentHead: "head", summary: json.RawMessage(`{}`), readCheckStates: true, wantDelay: prHealthCheckBaselineDelay},
		{name: "complete snapshot", currentHead: "head", summary: json.RawMessage(`{"check_set_complete":true}`), readCheckStates: true},
		{name: "projected incomplete snapshot", currentHead: "head", summary: json.RawMessage(`{"check_set_complete":false}`), readCheckStates: true, wantDelay: prHealthCheckBatchDelay},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			prMock, jobMock := newMockPool(t), newMockPool(t)
			orgID, prID := uuid.New(), uuid.New()
			now := time.Now().UTC()
			head := "head"
			prRow := handlerPRRow(prID, nil, orgID, "example/repo", now)
			prRow[12], prRow[19], prRow[20] = &head, &now, int64(1)
			prMock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "id": prID}).
				WillReturnRows(pgxmock.NewRows(handlerPRColumns).AddRow(prRow...))
			currentRows := pgxmock.NewRows(prHealthCurrentTestColumns)
			if tt.currentHead != "" {
				currentRows.AddRow(prID, orgID, int64(1), tt.currentHead, "base", tt.summary, tt.summary,
					models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(5), now, now)
			}
			prMock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).
				WillReturnRows(currentRows)
			if tt.readCheckStates {
				prMock.ExpectQuery("SELECT .+ FROM pull_request_check_states WHERE org_id").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID, "head_sha": head, "after_version": int64(5)}).
					WillReturnRows(pgxmock.NewRows([]string{"projection_version"}))
			}
			var runAt time.Time
			if tt.wantDelay > 0 {
				key := pullRequestStateSyncDedupeKey(prID, PullRequestSyncReasonIncomplete)
				payload, err := json.Marshal(map[string]string{"org_id": orgID.String(), "pull_request_id": prID.String(), "sync_reason": string(PullRequestSyncReasonIncomplete)})
				require.NoError(t, err, "encode the verification job payload")
				expectCheckSyncLaneEmpty(t, jobMock, orgID, prID, key)
				jobMock.ExpectQuery("INSERT INTO jobs").WithArgs(pgx.NamedArgs{
					"org_id": orgID, "queue": prHealthSyncQueue, "job_type": prHealthSyncJobType,
					"payload": payload, "priority": 3, "dedupe_key": &key, "run_at": capturedTimeArg{got: &runAt},
				}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
				jobMock.ExpectCommit()
			}

			service := &PRService{pullRequests: db.NewPullRequestStore(prMock), jobs: db.NewJobStore(jobMock), logger: zerolog.Nop()}
			before := time.Now()
			changed, err := service.RebuildPullRequestHealthFromCheckStates(context.Background(), orgID, prID)
			require.NoError(t, err, "projection should finish without a remote call")
			require.False(t, changed, "a rebuild without pending check states should preserve stored health")
			require.NoError(t, prMock.ExpectationsWereMet(), "projection should inspect only the current org's snapshot and check states")
			require.NoError(t, jobMock.ExpectationsWereMet(), "only a coverage gap should enqueue verification")
			if tt.wantDelay > 0 {
				require.False(t, runAt.Before(before.Add(tt.wantDelay)), "verification must wait the appropriate batching interval")
				require.False(t, runAt.After(time.Now().Add(tt.wantDelay)), "verification should use a bounded delay")
			}
		})
	}
}

func TestEnqueuePullRequestHealthRebuildChainsAfterRunningJob(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	prID := uuid.New()
	runningJobID := uuid.New()
	baseDedupeKey := fmt.Sprintf("%s:%s", prHealthRebuildJobType, prID.String())
	followUpDedupeKey := fmt.Sprintf("%s:after:%s", baseDedupeKey, runningJobID.String())
	payload := pgxmock.AnyArg()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM pull_requests").WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(prID))
	mock.ExpectQuery("SELECT j.id, j.status").WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).WillReturnRows(pgxmock.NewRows([]string{"id", "status", "awaiting_predecessor"}).AddRow(runningJobID, models.JobStatusRunning, false))
	mock.ExpectQuery("INSERT INTO jobs").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "queue": prHealthSyncQueue, "job_type": prHealthRebuildJobType, "payload": payload, "priority": 4, "dedupe_key": &followUpDedupeKey, "run_at": pgxmock.AnyArg(),
	}).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectCommit()

	service := &PRService{
		jobs:   db.NewJobStore(mock),
		logger: zerolog.New(io.Discard),
	}
	err = service.enqueuePullRequestHealthRebuild(context.Background(), models.PullRequest{ID: prID, OrgID: orgID})
	require.NoError(t, err, "running rebuild should receive one deduplicated successor")
	require.NoError(t, mock.ExpectationsWereMet(), "late webhook should enqueue behind the running rebuild")
}

func TestMergeProjectedCheckSummaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		existing []models.PullRequestCheckSummary
		states   []models.PullRequestCheckState
		expected []models.PullRequestCheckSummary
	}{
		{
			name: "replaces an existing check without dropping unrelated checks",
			existing: []models.PullRequestCheckSummary{
				{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPending, Provider: "github-actions"},
				{Name: "Lint", Category: models.PullRequestCheckCategoryLint, Status: models.PullRequestCheckStatusPassed},
			},
			states: []models.PullRequestCheckState{
				{Name: "backend test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusFailed, Provider: "github-actions"},
			},
			expected: []models.PullRequestCheckSummary{
				{Name: "backend test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusFailed, Provider: "github-actions"},
				{Name: "Lint", Category: models.PullRequestCheckCategoryLint, Status: models.PullRequestCheckStatusPassed},
			},
		},
		{
			name: "appends a newly observed check",
			existing: []models.PullRequestCheckSummary{
				{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed},
			},
			states: []models.PullRequestCheckState{
				{Name: "Deploy Preview", Category: models.PullRequestCheckCategoryDeploy, Status: models.PullRequestCheckStatusPending},
			},
			expected: []models.PullRequestCheckSummary{
				{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed},
				{Name: "Deploy Preview", Category: models.PullRequestCheckCategoryDeploy, Status: models.PullRequestCheckStatusPending},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := mergeProjectedCheckSummaries(tt.existing, tt.states)
			require.Equal(t, tt.expected, actual, "projected checks should update the aggregate without losing unrelated state")
		})
	}
}

func TestRebuildProjectedHealthSummary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		initial  models.PullRequestHealthSummary
		state    models.PullRequestCheckState
		expected models.PullRequestHealthSummary
	}{
		{
			name: "failed test becomes a confirmed repairable blocker",
			initial: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean,
				Checks:     []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed}},
			},
			state: models.PullRequestCheckState{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusFailed},
			expected: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, FailingTestCount: 1, NeedsAgentAction: true, ChecksConfirmed: true,
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusFailed}},
			},
		},
		{
			name: "pending test keeps checks unconfirmed",
			initial: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean,
				Checks:     []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed}},
			},
			state: models.PullRequestCheckState{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPending},
			expected: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false,
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPending}},
			},
		},
		{
			name: "new passing check invalidates authoritative membership",
			initial: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false, CheckSetComplete: boolPtr(true),
			},
			state: models.PullRequestCheckState{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed},
			expected: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false, CheckSetComplete: boolPtr(false),
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed}},
			},
		},
		{
			name: "known check can complete an authoritative set",
			initial: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false, CheckSetComplete: boolPtr(true),
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPending}},
			},
			state: models.PullRequestCheckState{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed},
			expected: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: true, CheckSetComplete: boolPtr(true),
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed}},
			},
		},
		{
			name: "partial set stays unconfirmed after known check completes",
			initial: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false, CheckSetComplete: boolPtr(false),
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPending}},
			},
			state: models.PullRequestCheckState{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed},
			expected: models.PullRequestHealthSummary{
				MergeState: models.PullRequestMergeStateClean, ChecksConfirmed: false, CheckSetComplete: boolPtr(false),
				Checks: []models.PullRequestCheckSummary{{Name: "Backend Test", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			initial, expected := tt.initial, tt.expected
			initial.GitHubSyncVersion = 17
			expected.GitHubSyncVersion = 17
			actual := rebuildProjectedHealthSummary(initial, []models.PullRequestCheckState{tt.state})
			require.Equal(t, expected, actual, "projected rebuild should derive aggregate health entirely from merged check state")
		})
	}
}

func TestLatestProjectedCheckStateVersion(t *testing.T) {
	t.Parallel()

	states := []models.PullRequestCheckState{
		{Name: "older", ProjectionVersion: 7},
		{Name: "newest", ProjectionVersion: 12},
		{Name: "middle", ProjectionVersion: 9},
	}

	require.Equal(t, int64(12), latestProjectedCheckStateVersion(states), "projected rebuild should persist the newest applied projection version")
}

func TestPRServiceGetPullRequestHealthEnqueuesFollowUpWhenInlineMergeabilityPending(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()
	headSHA := "head-pending"
	baseSHA := "base-pending"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head-pending"},"base":{"ref":"main","sha":"base-pending"}}`))
		case "/repos/assembledhq/143/commits/head-pending/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[{"id":11,"name":"unit tests","html_url":"https://example.com/tests","conclusion":"success","status":"completed","details_url":"https://example.com/tests/details","app":{"slug":"github-actions"},"output":{"title":"","summary":"","text":"","annotations_count":0,"annotations_url":""}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pendingSummary := models.PullRequestHealthSummary{
		MergeState:      models.PullRequestMergeStateMergeabilityPending,
		ChecksConfirmed: true,
		Checks: []models.PullRequestCheckSummary{
			{Name: "unit tests", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed, Provider: "github-actions", DetailsURL: "https://example.com/tests/details"},
		},
	}
	pendingSummaryJSON, err := json.Marshal(pendingSummary)
	require.NoError(t, err, "should marshal pending health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Pending mergeability", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Pending mergeability", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	expectCheckStateReconciliation(mock, orgID, pullRequestID, "head-pending", 1)
	mock.ExpectBegin()
	mock.ExpectExec("SELECT id[\\s\\S]+FROM pull_requests[\\s\\S]+FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	mock.ExpectExec("INSERT INTO pull_request_health_snapshots").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":   pullRequestID,
			"org_id":            orgID,
			"version":           int64(1),
			"head_sha":          headSHA,
			"base_sha":          baseSHA,
			"summary_json":      pgxmock.AnyArg(),
			"enrichment_status": models.PullRequestHealthEnrichmentStatusNotRequested,
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(1), "head_sha": headSHA}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	mock.ExpectExec("INSERT INTO pull_request_health_current").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":      pullRequestID,
			"org_id":               orgID,
			"version":              int64(1),
			"head_sha":             headSHA,
			"base_sha":             baseSHA,
			"summary_json":         pgxmock.AnyArg(),
			"summary_preview_json": pgxmock.AnyArg(),
			"enrichment_status":    models.PullRequestHealthEnrichmentStatusNotRequested,
			"enriched_at":          (*time.Time)(nil),
			"check_state_version":  int64(0),
			"created_at":           pgxmock.AnyArg(),
			"updated_at":           pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_requests").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":    pullRequestID,
			"org_id":             orgID,
			"head_sha":           headSHA,
			"base_sha":           baseSHA,
			"merge_state":        models.PullRequestMergeStateMergeabilityPending,
			"has_conflicts":      false,
			"failing_test_count": 0,
			"needs_agent_action": false,
			"version":            int64(1),
			"mark_github_synced": true,
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE pull_requests SET ci_status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "ci_status": models.PullRequestCIStatusSuccess}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectQuery("INSERT INTO jobs").
		WithArgs(pgx.NamedArgs{
			"org_id":     orgID,
			"queue":      "default",
			"job_type":   "sync_pull_request_state",
			"payload":    pgxmock.AnyArg(),
			"priority":   6,
			"dedupe_key": pgxmock.AnyArg(),
		}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Pending mergeability", (*string)(nil), "open", "success", "app", "", &headSHA, &baseSHA, nil,
			models.PullRequestMergeStateMergeabilityPending, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(1), headSHA, baseSHA, pendingSummaryJSON, pendingSummaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
		))

	service := &PRService{
		tokenProvider:           &Service{cache: map[int64]*cachedToken{}},
		pullRequests:            db.NewPullRequestStore(mock),
		repos:                   db.NewRepositoryStore(mock),
		jobs:                    db.NewJobStore(mock),
		logger:                  zerolog.New(io.Discard),
		baseURL:                 server.URL,
		httpClient:              server.Client(),
		mergeabilityRetryDelays: []time.Duration{},
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	resp, err := service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "GetPullRequestHealth should return pending mergeability without surfacing the retry sentinel")
	require.Equal(t, models.PullRequestMergeStateMergeabilityPending, resp.MergeState, "response should expose pending mergeability")
	require.False(t, resp.CanMerge, "response should keep merge disabled while mergeability is pending")
	require.NoError(t, mock.ExpectationsWereMet(), "all inline pending health expectations should be met")
}

func TestPRServiceSyncPullRequestState(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			require.Equal(t, "token install-token", r.Header.Get("Authorization"), "GitHub requests should use the installation token")
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":false,"mergeable_state":"dirty","head":{"ref":"feature","sha":"head-sync"},"base":{"ref":"main","sha":"base-sync"}}`))
		case "/repos/assembledhq/143/commits/head-sync/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[{"id":11,"name":"unit tests","html_url":"https://example.com/tests","conclusion":"failure","status":"completed","details_url":"https://example.com/tests/details","app":{"slug":"github-actions"},"output":{"title":"2 tests failed","summary":"something failed","text":"traceback","annotations_count":0,"annotations_url":""}},{"id":12,"name":"eslint","html_url":"https://example.com/lint","conclusion":"success","status":"completed","details_url":"https://example.com/lint/details","app":{"slug":"github-actions"},"output":{"title":"","summary":"","text":"","annotations_count":0,"annotations_url":""}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	expectCheckStateReconciliation(mock, orgID, pullRequestID, "head-sync", 2)
	mock.ExpectBegin()
	mock.ExpectExec("SELECT id[\\s\\S]+FROM pull_requests[\\s\\S]+FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	mock.ExpectExec("INSERT INTO pull_request_health_snapshots").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":   pullRequestID,
			"org_id":            orgID,
			"version":           int64(1),
			"head_sha":          "head-sync",
			"base_sha":          "base-sync",
			"summary_json":      pgxmock.AnyArg(),
			"enrichment_status": models.PullRequestHealthEnrichmentStatusNotRequested,
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(1), "head_sha": "head-sync"}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	mock.ExpectExec("INSERT INTO pull_request_health_current").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":      pullRequestID,
			"org_id":               orgID,
			"version":              int64(1),
			"head_sha":             "head-sync",
			"base_sha":             "base-sync",
			"summary_json":         pgxmock.AnyArg(),
			"summary_preview_json": pgxmock.AnyArg(),
			"enrichment_status":    models.PullRequestHealthEnrichmentStatusNotRequested,
			"enriched_at":          (*time.Time)(nil),
			"check_state_version":  int64(0),
			"created_at":           pgxmock.AnyArg(),
			"updated_at":           pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_requests").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":    pullRequestID,
			"org_id":             orgID,
			"head_sha":           "head-sync",
			"base_sha":           "base-sync",
			"merge_state":        models.PullRequestMergeStateConflicted,
			"has_conflicts":      true,
			"failing_test_count": 1,
			"needs_agent_action": true,
			"version":            int64(1),
			"mark_github_synced": true,
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE pull_requests SET ci_status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "ci_status": models.PullRequestCIStatusFailure}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "SyncPullRequestState should synchronize GitHub pull request state")
	require.NoError(t, mock.ExpectationsWereMet(), "all sync expectations should be met")
}

func TestPRServiceSyncPullRequestStateIncludesCommitStatuses(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()
	statusSummary := pullRequestHealthSummaryArg{
		wantCheckName:        "ci/circleci: frontend_lint_format_license",
		wantCheckStatus:      models.PullRequestCheckStatusFailed,
		wantCheckCategory:    models.PullRequestCheckCategoryLint,
		wantFailingTestCount: 0,
		wantNeedsAgentAction: true,
		wantChecksConfirmed:  true,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"blocked","head":{"ref":"feature","sha":"head-status"},"base":{"ref":"main","sha":"base-status"}}`))
		case "/repos/assembledhq/143/commits/head-status/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[]}`))
		case "/repos/assembledhq/143/commits/head-status/status":
			_, _ = w.Write([]byte(`{"state":"failure","total_count":2,"statuses":[{"context":"ci/circleci: frontend_lint_format_license","state":"failure","target_url":"https://circleci.com/gh/assembledhq/143/123","description":"Your tests failed on CircleCI"},{"context":"ci/circleci: frontend_build","state":"success","target_url":"https://circleci.com/gh/assembledhq/143/124","description":"Your tests passed on CircleCI!"}]}`))
		case "/repos/assembledhq/143/branches/main":
			_, _ = w.Write([]byte(`{"protected":true,"protection":{"required_status_checks":{"contexts":["ci/circleci: frontend_lint_format_license"]}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	expectCheckStateReconciliation(mock, orgID, pullRequestID, "head-status", 2)
	mock.ExpectBegin()
	mock.ExpectExec("SELECT id[\\s\\S]+FROM pull_requests[\\s\\S]+FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
	mock.ExpectExec("INSERT INTO pull_request_health_snapshots").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":   pullRequestID,
			"org_id":            orgID,
			"version":           int64(1),
			"head_sha":          "head-status",
			"base_sha":          "base-status",
			"summary_json":      statusSummary,
			"enrichment_status": models.PullRequestHealthEnrichmentStatusNotRequested,
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(1), "head_sha": "head-status"}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	mock.ExpectExec("INSERT INTO pull_request_health_current").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":      pullRequestID,
			"org_id":               orgID,
			"version":              int64(1),
			"head_sha":             "head-status",
			"base_sha":             "base-status",
			"summary_json":         statusSummary,
			"summary_preview_json": pgxmock.AnyArg(),
			"enrichment_status":    models.PullRequestHealthEnrichmentStatusNotRequested,
			"enriched_at":          (*time.Time)(nil),
			"check_state_version":  int64(0),
			"created_at":           pgxmock.AnyArg(),
			"updated_at":           pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_requests").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":    pullRequestID,
			"org_id":             orgID,
			"head_sha":           "head-status",
			"base_sha":           "base-status",
			"merge_state":        models.PullRequestMergeStateBlocked,
			"has_conflicts":      false,
			"failing_test_count": 0,
			"needs_agent_action": true,
			"version":            int64(1),
			"mark_github_synced": true,
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE pull_requests SET ci_status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "ci_status": models.PullRequestCIStatusFailure}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "SyncPullRequestState should preserve CircleCI commit statuses as repairable checks")
	require.NoError(t, mock.ExpectationsWereMet(), "all status-only sync expectations should be met")
}

func TestPRServiceSyncPullRequestStateDoesNotProjectIncompleteStatusRead(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, pullRequestID, repoID, integrationID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, writeErr := w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head-incomplete"},"base":{"ref":"main","sha":"base-incomplete"}}`))
			require.NoError(t, writeErr, "pull request details should be written")
		case "/repos/assembledhq/143/commits/head-incomplete/check-runs":
			_, writeErr := w.Write([]byte(`{"check_runs":[]}`))
			require.NoError(t, writeErr, "check runs should be written")
		case "/repos/assembledhq/143/commits/head-incomplete/status":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, writeErr := w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			require.NoError(t, writeErr, "commit-status throttle should be written")
		default:
			t.Fatalf("incomplete status sync should stop before unexpected GitHub request %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix incomplete health", (*string)(nil), "open", "success", "app", "", nil, nil, nil,
			models.PullRequestMergeStateClean, false, 0, false, &now, int64(4), models.PullRequestMergeWhenReadyStateOff,
			(*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil,
			"https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 4)
	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{123: {Token: "install-token", ExpiresAt: now.Add(time.Hour)}}},
		pullRequests:  db.NewPullRequestStore(mock), repos: db.NewRepositoryStore(mock), logger: zerolog.New(io.Discard),
		baseURL: server.URL, httpClient: server.Client(),
	}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.Error(t, err, "retryable commit-status failure should make the authoritative health read incomplete")
	require.True(t, ClassifyRetry(err, now).RateLimited, "incomplete health error should retain throttle classification")
	require.NoError(t, mock.ExpectationsWereMet(), "incomplete read must not persist a new health projection or freshness marker")
}

func TestPRServiceSyncPullRequestStateRejectsInterruptedCommitStatusResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		statusCode      int
		responseBody    string
		retryAfter      string
		rateLimited     bool
		expectedRetryAt *time.Time
	}{
		{
			name:         "truncated HTTP 200 with decoded status prefix",
			statusCode:   http.StatusOK,
			responseBody: `{"state":"failure","total_count":1,"statuses":[{"context":"existing/ci","state":"failure","target_url":"https://example.com/build","description":"existing status"}]}`,
		},
		{
			name:            "truncated HTTP 429 preserves exact throttle deadline",
			statusCode:      http.StatusTooManyRequests,
			responseBody:    `{"message":"API rate limit exceeded"}`,
			retryAfter:      "90",
			rateLimited:     true,
			expectedRetryAt: timePtr(time.Date(2026, time.September, 15, 12, 1, 30, 0, time.UTC)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "test should create the database mock")
			t.Cleanup(mock.Close)
			orgID, pullRequestID, repoID, integrationID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			now := time.Date(2026, time.September, 15, 12, 0, 0, 0, time.UTC)
			callerCtx, cancelCaller := context.WithCancel(context.Background())
			t.Cleanup(cancelCaller)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/assembledhq/143/pulls/42":
					_, writeErr := w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head-interrupted"},"base":{"ref":"main","sha":"base-interrupted"}}`))
					require.NoError(t, writeErr, "pull request details should be written")
				case "/repos/assembledhq/143/commits/head-interrupted/check-runs":
					_, writeErr := w.Write([]byte(`{"check_runs":[{"id":11,"name":"existing check","status":"completed","conclusion":"success","app":{"slug":"github-actions"}}]}`))
					require.NoError(t, writeErr, "nonempty check runs should be written before the interrupted status response")
				case "/repos/assembledhq/143/commits/head-interrupted/status":
					if tt.retryAfter != "" {
						w.Header().Set("Retry-After", tt.retryAfter)
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(tt.responseBody)+32))
					w.WriteHeader(tt.statusCode)
					_, writeErr := w.Write([]byte(tt.responseBody))
					require.NoError(t, writeErr, "partial commit-status response should be written before the body stalls")
					flusher, ok := w.(http.Flusher)
					require.True(t, ok, "test server should support flushing response headers and the partial body")
					flusher.Flush()
					<-r.Context().Done()
				default:
					t.Fatalf("interrupted status sync should stop before unexpected GitHub request %s", r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)

			mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
					pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
					"Preserve existing health", (*string)(nil), "open", "success", "app", "", nil, nil, nil,
					models.PullRequestMergeStateClean, false, 0, false, &now, int64(4), models.PullRequestMergeWhenReadyStateOff,
					(*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
				))
			mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
				WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
					repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil,
					"https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
				))
			expectReserveCheckStateVersion(mock, orgID, pullRequestID, 4)
			client := server.Client()
			client.Timeout = 250 * time.Millisecond
			service := &PRService{
				tokenProvider: &Service{cache: map[int64]*cachedToken{123: {Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}}},
				pullRequests:  db.NewPullRequestStore(mock), repos: db.NewRepositoryStore(mock), logger: zerolog.New(io.Discard),
				baseURL: server.URL, httpClient: client,
			}

			err = service.SyncPullRequestState(callerCtx, orgID, pullRequestID)
			require.Error(t, err, "interrupted commit-status response should make the authoritative health read incomplete")
			var responseReadErr *GitHubResponseReadError
			require.True(t, errors.As(err, &responseReadErr), "HTTP client body timeout should retain structured response metadata")
			require.ErrorIs(t, responseReadErr, context.DeadlineExceeded, "HTTP client body timeout should retain its timeout cause")
			require.NoError(t, callerCtx.Err(), "HTTP client timeout must not expire or cancel the caller operation context")
			require.NoError(t, responseReadErr.CallerContextErr, "structured response error should record that the caller context remained active")
			classification := ClassifyRetry(err, now)
			require.True(t, classification.Retryable, "interrupted response should use the durable GitHub recovery path")
			require.Equal(t, tt.rateLimited, classification.RateLimited, "HTTP status and headers should retain throttle classification")
			require.Equal(t, tt.expectedRetryAt, classification.RetryAt, "interrupted throttle should preserve the exact retry deadline")
			require.NoError(t, mock.ExpectationsWereMet(), "interrupted response must not replace existing statuses or persist CheckSetComplete")
		})
	}
}

// When GitHub reports a PR closed-and-merged but our DB still has it open, the
// pull_request:closed webhook never landed. The sync must reconcile by flipping
// status to "merged" itself; otherwise reconciliation just keeps refreshing
// github_state_synced_at while leaving the PR row stuck on
// status=open/merge_state=clean — surfaced as "synced just now" + a green
// "Mergeable" badge for an already-merged PR.
func TestPRServiceSyncPullRequestStateSelfHealsMergedDrift(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"closed","merged":true,"merge_commit_sha":"merge-commit-sha","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head-sync"},"base":{"ref":"main","sha":"base-sync"}}`))
		default:
			t.Fatalf("self-heal path should not call %s; closed PRs skip the check_runs and snapshot writes", r.URL.Path)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, (*uuid.UUID)(nil), orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	// The provider timestamp is absent in this fixture, so self-healing uses a
	// processing-time fallback while keeping the explicit merged_at write path.
	mock.ExpectExec("UPDATE pull_requests SET status = .+ merged_at = @merged_at").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "status": models.PullRequestStatusMerged, "merged_at": pgxmock.AnyArg()}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// Service is wired with nil sessions/issues/deploys/jobs/orgs/previews so
	// runMergedPullRequestFollowUps short-circuits — those side effects already
	// have dedicated coverage in pr_handlers_test.go. This test focuses on the
	// status-drift reconciliation that was missing before.
	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "SyncPullRequestState should succeed when self-healing merged drift")
	require.NoError(t, mock.ExpectationsWereMet(), "self-heal should issue UpdateStatus(merged) and skip the health snapshot path")
}

// driftSyncGate lets a test hold a SyncPullRequestState inside its GitHub call
// so the sync is observably in flight, and counts the round trips it made.
type driftSyncGate struct {
	fetches     atomic.Int32
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
}

// awaitInFlight returns once the sync has entered its GitHub request.
func (g *driftSyncGate) awaitInFlight() { <-g.started }

func (g *driftSyncGate) releaseNow() { g.releaseOnce.Do(func() { close(g.release) }) }

// newDriftSyncService builds the smallest service that can complete a
// SyncPullRequestState: GitHub reports the PR closed, so the sync self-heals
// the status and returns without touching the check-run or snapshot paths. The
// returned gate holds that single GitHub call open until the test releases it.
func newDriftSyncService(t *testing.T, orgID, pullRequestID uuid.UUID) (*PRService, *driftSyncGate) {
	t.Helper()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	t.Cleanup(mock.Close)

	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	gate := &driftSyncGate{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.releaseNow)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			gate.fetches.Add(1)
			gate.startedOnce.Do(func() { close(gate.started) })
			<-gate.release
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"closed","merged":false,"mergeable":false,"mergeable_state":"dirty","head":{"ref":"feature","sha":"head-sync"},"base":{"ref":"main","sha":"base-sync"}}`))
		default:
			t.Errorf("drift sync should not call %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, (*uuid.UUID)(nil), orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectExec("UPDATE pull_requests SET status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "status": models.PullRequestStatusClosed}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
		// No backoff ladder: mergeability retries would inflate the round-trip
		// count these tests assert on.
		mergeabilityRetryDelays: []time.Duration{},
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}
	return service, gate
}

// A coalescing reason occupies the shared group key, so a concurrent caller
// rides along instead of spending its own GitHub round trip.
//
// singleflight.DoChan registers the caller before it returns the channel, so
// the follower's membership is settled the moment the call returns — there is
// no window to sleep through.
func TestPRServiceSyncPullRequestStateCoalescesConcurrentRequests(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	service, gate := newDriftSyncService(t, orgID, pullRequestID)

	leaderErr := make(chan error, 1)
	go func() {
		leaderErr <- service.SyncPullRequestState(
			WithPullRequestSyncReason(context.Background(), PullRequestSyncReasonStaleReconcile),
			orgID, pullRequestID,
		)
	}()
	gate.awaitInFlight()

	var followerRan atomic.Bool
	follower := service.prHealthSyncGroup.DoChan(orgID.String()+":"+pullRequestID.String(), func() (any, error) {
		followerRan.Store(true)
		return nil, nil
	})
	gate.releaseNow()

	result := <-follower
	require.NoError(t, <-leaderErr, "the leading sync should complete")
	require.True(t, result.Shared, "a coalescing sync should hold the shared group key so concurrent callers join it")
	require.False(t, followerRan.Load(), "the joining caller should not start a second flight")
	require.Equal(t, int32(1), gate.fetches.Load(), "coalesced callers should share one GitHub round trip")
}

// mergePullRequest documents that its CanMerge gate is only meaningful against
// GitHub data fetched after the merge was requested, so a merge-safety sync
// must not occupy the coalescing group: a later caller has to be free to fetch
// for itself, and the merge itself must never inherit an earlier snapshot.
func TestPRServiceSyncPullRequestStateBypassesCoalescingForMergeSafety(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	service, gate := newDriftSyncService(t, orgID, pullRequestID)

	leaderErr := make(chan error, 1)
	go func() {
		leaderErr <- service.SyncPullRequestState(
			WithPullRequestSyncReason(context.Background(), PullRequestSyncReasonMergeSafety),
			orgID, pullRequestID,
		)
	}()
	gate.awaitInFlight()

	var followerRan atomic.Bool
	follower := service.prHealthSyncGroup.DoChan(orgID.String()+":"+pullRequestID.String(), func() (any, error) {
		followerRan.Store(true)
		return nil, nil
	})

	// The merge-safety sync is still mid-flight. Because it never registered on
	// the group, this call runs its own function immediately rather than
	// blocking on it. The timeout only bounds the failure path.
	select {
	case result := <-follower:
		require.False(t, result.Shared, "a merge-safety sync must not hold the shared group key")
		require.True(t, followerRan.Load(), "a concurrent caller should be free to start its own flight")
	case <-time.After(5 * time.Second):
		t.Fatal("merge-safety sync occupied the coalescing group; a concurrent caller was forced to wait on it")
	}

	gate.releaseNow()
	require.NoError(t, <-leaderErr, "merge safety should run its own sync to completion")
	require.Equal(t, int32(1), gate.fetches.Load(), "merge safety should read authoritative GitHub state for itself")
}

// Same drift, but the PR was closed without merging. Sync should flip status
// to "closed" and skip the snapshot path. Distinct from the merged case
// because the close branch runs different follow-ups (no deploy row).
func TestPRServiceSyncPullRequestStateSelfHealsClosedWithoutMergeDrift(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"closed","merged":false,"mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head-sync"},"base":{"ref":"main","sha":"base-sync"}}`))
		default:
			t.Fatalf("self-heal path should not call %s; closed PRs skip the check_runs and snapshot writes", r.URL.Path)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, (*uuid.UUID)(nil), orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectExec("UPDATE pull_requests SET status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "status": models.PullRequestStatusClosed}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "SyncPullRequestState should succeed when self-healing closed-without-merge drift")
	require.NoError(t, mock.ExpectationsWereMet(), "self-heal should issue UpdateStatus(closed) and skip the health snapshot path")
}

// When GitHub returns mergeable=null while it recomputes (without an explicit
// dirty/blocked label) on the same head SHA where we already know the PR is
// conflicted, persisting the new snapshot would clobber has_conflicts=true
// with false and break the "Resolve conflicts" repair button. The sync should
// skip the write and let the next sync pick up GitHub's resolved value.
func TestPRServiceSyncPullRequestStateSkipsIndeterminateMergeRegression(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head-flap"},"base":{"ref":"main","sha":"base-flap"}}`))
		case "/repos/assembledhq/143/commits/head-flap/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[]}`))
		case "/repos/assembledhq/143/branches/main":
			_, _ = w.Write([]byte(`{"protected":true,"protection":{"required_status_checks":{"contexts":["ci-build"]}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	priorSummary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 0,
		NeedsAgentAction: true,
	}
	priorJSON, err := json.Marshal(priorSummary)
	require.NoError(t, err)

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Flaky PR", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateConflicted, true, 0, true, (*time.Time)(nil), int64(3), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), &now, now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(3), "head-flap", "base-flap", priorJSON, priorJSON, models.PullRequestHealthEnrichmentStatusReady, &now, int64(0), now, now,
		))

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.ErrorIs(t, err, ErrPullRequestMergeabilityPending, "SyncPullRequestState should ask the worker to retry indeterminate mergeability")
	require.NoError(t, mock.ExpectationsWereMet(), "no snapshot upsert should have been issued")
}

func TestPRServiceSyncPullRequestStatePersistsMergeabilityPendingAndRequestsRetry(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()
	priorSummary := models.PullRequestHealthSummary{GitHubSyncVersion: 1, MergeState: models.PullRequestMergeStateBlocked, ChecksConfirmed: true, Checks: []models.PullRequestCheckSummary{{Name: "unit tests", Category: models.PullRequestCheckCategoryTest, Status: models.PullRequestCheckStatusPassed, Provider: "github-actions"}}}
	priorJSON, err := json.Marshal(priorSummary)
	require.NoError(t, err, "encode a projected baseline whose authoritative reservation is older")
	prior := models.PullRequestHealthCurrent{PullRequestID: pullRequestID, OrgID: orgID, Version: 7, HeadSHA: "head-pending", BaseSHA: "base-pending", SummaryJSON: priorJSON, SummaryPreviewJSON: priorJSON, EnrichmentStatus: models.PullRequestHealthEnrichmentStatusNotRequested, CheckStateVersion: 3, CreatedAt: now, UpdatedAt: now}
	currentRows := func() *pgxmock.Rows {
		return pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(pullRequestID, orgID, prior.Version, prior.HeadSHA, prior.BaseSHA, priorJSON, priorJSON, prior.EnrichmentStatus, nil, prior.CheckStateVersion, now, now)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head-pending"},"base":{"ref":"main","sha":"base-pending"}}`))
		case "/repos/assembledhq/143/commits/head-pending/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[{"id":11,"name":"unit tests","html_url":"https://example.com/tests","conclusion":"success","status":"completed","details_url":"https://example.com/tests/details","app":{"slug":"github-actions"},"output":{"title":"","summary":"","text":"","annotations_count":0,"annotations_url":""}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Pending mergeability", (*string)(nil), "open", "pending", "app", "success", new("head-pending"), new("feature"), new("base-pending"),
			models.PullRequestMergeStateBlocked, false, 0, false, &now, int64(7), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 2)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(currentRows())
	expectCheckStateReconciliation(mock, orgID, pullRequestID, "head-pending", 1, prior)
	mock.ExpectBegin()
	mock.ExpectExec("SELECT id[\\s\\S]+FROM pull_requests[\\s\\S]+FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(currentRows())
	mock.ExpectExec("INSERT INTO pull_request_health_snapshots").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":   pullRequestID,
			"org_id":            orgID,
			"version":           int64(8),
			"head_sha":          "head-pending",
			"base_sha":          "base-pending",
			"summary_json":      pgxmock.AnyArg(),
			"enrichment_status": models.PullRequestHealthEnrichmentStatusNotRequested,
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(8), "head_sha": "head-pending"}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	mock.ExpectExec("INSERT INTO pull_request_health_current").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":      pullRequestID,
			"org_id":               orgID,
			"version":              int64(8),
			"head_sha":             "head-pending",
			"base_sha":             "base-pending",
			"summary_json":         pgxmock.AnyArg(),
			"summary_preview_json": pgxmock.AnyArg(),
			"enrichment_status":    models.PullRequestHealthEnrichmentStatusNotRequested,
			"enriched_at":          (*time.Time)(nil),
			"check_state_version":  int64(2),
			"created_at":           pgxmock.AnyArg(),
			"updated_at":           pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec("UPDATE pull_requests").
		WithArgs(pgx.NamedArgs{
			"pull_request_id":    pullRequestID,
			"org_id":             orgID,
			"head_sha":           "head-pending",
			"base_sha":           "base-pending",
			"merge_state":        models.PullRequestMergeStateMergeabilityPending,
			"has_conflicts":      false,
			"failing_test_count": 0,
			"needs_agent_action": false,
			"version":            int64(8),
			"mark_github_synced": true,
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE pull_requests SET ci_status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "ci_status": models.PullRequestCIStatusSuccess}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()

	mock.ExpectQuery("SELECT EXISTS.*FROM pull_request_check_states").WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "head_sha": "head-pending", "after_version": int64(2)}).WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(false))

	service := &PRService{
		tokenProvider:           &Service{cache: map[int64]*cachedToken{}},
		pullRequests:            db.NewPullRequestStore(mock),
		repos:                   db.NewRepositoryStore(mock),
		logger:                  zerolog.New(io.Discard),
		baseURL:                 server.URL,
		httpClient:              server.Client(),
		mergeabilityRetryDelays: []time.Duration{},
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.ErrorIs(t, err, ErrPullRequestMergeabilityPending, "a later webhook projection cannot turn pending mergeability into a successful freshness check")
	require.NoError(t, mock.ExpectationsWereMet(), "all pending mergeability sync expectations should be met")
}

// Same fix shape for the fix-tests path: when test-category checks are still
// in_progress on the same head SHA and the apparent failing-test count would
// regress below the prior snapshot's count, skip the write so the
// "Fix tests" button keeps working until checks finish.
func TestPRServiceSyncPullRequestStateSkipsIndeterminateTestRegression(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head-rerun"},"base":{"ref":"main","sha":"base-rerun"}}`))
		case "/repos/assembledhq/143/commits/head-rerun/check-runs":
			// Rerun in progress: no conclusion yet, so it would not be counted as failing,
			// dropping FailingTestCount from the prior snapshot's value of 2 down to 0.
			_, _ = w.Write([]byte(`{"check_runs":[{"id":11,"name":"unit tests","status":"in_progress","conclusion":"","app":{"slug":"github-actions"},"output":{}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	priorSummary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateClean,
		HasConflicts:     false,
		FailingTestCount: 2,
		NeedsAgentAction: true,
	}
	priorJSON, err := json.Marshal(priorSummary)
	require.NoError(t, err)

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Tests rerun", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateClean, false, 2, true, (*time.Time)(nil), int64(4), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), &now, now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(4), "head-rerun", "base-rerun", priorJSON, priorJSON, models.PullRequestHealthEnrichmentStatusReady, &now, int64(0), now, now,
		))

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.SyncPullRequestState(context.Background(), orgID, pullRequestID)
	require.NoError(t, err, "SyncPullRequestState should not error when skipping an indeterminate test snapshot")
	require.NoError(t, mock.ExpectationsWereMet(), "no snapshot upsert should have been issued")
}

func TestPRServiceEnrichPullRequestHealth(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	repoID := uuid.New()
	integrationID := uuid.New()
	now := time.Now().UTC()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":false,"mergeable_state":"dirty","head":{"ref":"feature","sha":"head-enrich"},"base":{"ref":"main","sha":"base-enrich"}}`))
		case "/repos/assembledhq/143/commits/head-enrich/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[{"id":21,"name":"unit tests","html_url":"https://example.com/tests","conclusion":"failure","status":"completed","details_url":"https://example.com/tests/details","app":{"slug":"github-actions"},"output":{"title":"2 tests failed","summary":"something failed","text":"traceback","annotations_count":1,"annotations_url":""}}]}`))
		case "/repos/assembledhq/143/check-runs/21/annotations":
			_, _ = w.Write([]byte(`[{"path":"internal/foo_test.go","start_line":12,"end_line":12,"annotation_level":"failure","message":"expected true"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 1, true, (*time.Time)(nil), int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
		WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns))
	mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
		WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
			repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
		))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE pull_request_health_snapshots").
		WithArgs(pgx.NamedArgs{
			"org_id":                orgID,
			"pull_request_id":       pullRequestID,
			"version":               int64(5),
			"conflict_payload":      pgxmock.AnyArg(),
			"failing_tests_payload": pgxmock.AnyArg(),
			"payload_size_bytes":    pgxmock.AnyArg(),
			"enrichment_status":     models.PullRequestHealthEnrichmentStatusReady,
			"enriched_at":           pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec("UPDATE pull_request_health_current").
		WithArgs(pgx.NamedArgs{
			"org_id":            orgID,
			"pull_request_id":   pullRequestID,
			"version":           int64(5),
			"enrichment_status": models.PullRequestHealthEnrichmentStatusReady,
			"enriched_at":       pgxmock.AnyArg(),
		}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectCommit()

	service := &PRService{
		tokenProvider: &Service{cache: map[int64]*cachedToken{}},
		pullRequests:  db.NewPullRequestStore(mock),
		repos:         db.NewRepositoryStore(mock),
		logger:        zerolog.New(io.Discard),
		baseURL:       server.URL,
		httpClient:    server.Client(),
	}
	service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

	err = service.EnrichPullRequestHealth(context.Background(), orgID, pullRequestID, 5)
	require.NoError(t, err, "EnrichPullRequestHealth should persist conflict and failing-test payloads")
	require.NoError(t, mock.ExpectationsWereMet(), "all enrichment expectations should be met")
}

func TestPRServiceStartPullRequestRepairBlocksWhenInFlight(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	repairRunID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 0,
		NeedsAgentAction: true,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal health summary")

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
		WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
			pullRequestID, orgID, int64(5), "head", "base", summaryJSON, nil, nil, 0, models.PullRequestHealthEnrichmentStatusReady, nil, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
			"action_type":     models.PullRequestRepairActionTypeResolveConflicts,
			"head_sha":        "head",
		}).
		WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns).AddRow(
			repairRunID, orgID, pullRequestID, sessionID, (*uuid.UUID)(nil), models.PullRequestRepairActionTypeResolveConflicts, int64(4), models.PullRequestRepairWorkspaceModeSnapshotContinuation, false, "", models.PullRequestRepairTriggeredBySourceManual, (*uuid.UUID)(nil), true, nil, now, now, "head", "base-old",
		))
	mock.ExpectQuery("SELECT .+ FROM sessions WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(
			newPRHealthSessionRow(sessionID, orgID, now, "running")...,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.StartPullRequestRepair(context.Background(), orgID, pullRequestID, uuid.New(), StartPullRequestRepairOptions{Action: models.PullRequestRepairActionTypeResolveConflicts})
	require.Nil(t, resp, "StartPullRequestRepair should not return a session when an in-flight repair is detected")
	require.ErrorIs(t, err, ErrRepairAlreadyInProgress, "StartPullRequestRepair should return ErrRepairAlreadyInProgress when a repair session is already running")
	require.NoError(t, mock.ExpectationsWereMet(), "all repair-run in-flight detection expectations should be met")
}

func TestPRServiceStartPullRequestRepairReturnsBusyWhenCanonicalSessionRunning(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	now := time.Now().UTC()
	summary := models.PullRequestHealthSummary{
		MergeState:       models.PullRequestMergeStateBlocked,
		FailingTestCount: 1,
		NeedsAgentAction: true,
	}
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err, "should marshal health summary")
	snapshotKey := "snapshot"
	sessionRow := newPRHealthSessionRow(sessionID, orgID, now, models.SessionStatusRunning)
	setPRHealthSessionRowValue(sessionRow, "snapshot_key", &snapshotKey)

	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, &sessionID, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
		WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
			pullRequestID, orgID, int64(5), "head", "base", summaryJSON, nil, nil, 0, models.PullRequestHealthEnrichmentStatusReady, nil, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{
			"org_id":          orgID,
			"pull_request_id": pullRequestID,
			"action_type":     models.PullRequestRepairActionTypeFixTests,
			"head_sha":        "head",
		}).
		WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns))
	mock.ExpectQuery("SELECT .+ FROM sessions WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(
			sessionRow...,
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	resp, err := service.StartPullRequestRepair(context.Background(), orgID, pullRequestID, uuid.New(), StartPullRequestRepairOptions{Action: models.PullRequestRepairActionTypeFixTests})
	require.Nil(t, resp, "StartPullRequestRepair should not launch a second repair turn while the canonical session is running")
	require.ErrorIs(t, err, ErrRepairSessionBusy, "StartPullRequestRepair should return a handled busy error when the canonical session is not resumable")
	require.NoError(t, mock.ExpectationsWereMet(), "all busy repair expectations should be met")
}

// The closed webhook deliberately skips the GitHub readback, so the sync path
// is no longer around to notify SSE subscribers. Without an explicit publish, a
// client watching a PR that was merged on github.com would keep rendering the
// open snapshot until it happened to refetch.
func TestPRServiceApplyClosedPRTransitionPublishesTerminalState(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	mr := miniredis.RunT(t)
	redisMetrics, err := cache.NewMetrics()
	require.NoError(t, err, "redis metrics should initialize")
	redisClient := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), redisMetrics)
	require.NotNil(t, redisClient, "redis client should initialize")
	t.Cleanup(func() {
		require.NoError(t, redisClient.Close(), "redis client should close cleanly")
	})
	streams := cache.NewPullRequestStreams(redisClient, zerolog.Nop())

	orgID := uuid.New()
	pullRequestID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := json.RawMessage(`{"merge_state":"clean","has_conflicts":false,"failing_test_count":0,"needs_agent_action":false}`)

	sub, err := streams.Subscribe(orgID)
	require.NoError(t, err, "test should subscribe to pull request updates")
	defer sub.Close()

	mock.ExpectExec("UPDATE pull_requests SET status").
		WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "status": models.PullRequestStatusClosed}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(7), "head-closed", "base-closed", summaryJSON, summaryJSON,
			models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests:    db.NewPullRequestStore(mock),
		prHealthStreams: streams,
		logger:          zerolog.New(io.Discard),
	}
	pr := models.PullRequest{ID: pullRequestID, OrgID: orgID, GitHubRepo: "assembledhq/143", GitHubPRNumber: 42}

	applied, err := service.applyClosedPRTransition(context.Background(), pr, false, nil, nil, "", "head-closed")
	require.NoError(t, err, "closing a pull request should succeed")
	require.True(t, applied, "a current close transition should be applied")
	require.Eventually(t, func() bool {
		select {
		case event := <-sub.C:
			return event.PullRequestID == pullRequestID && event.Version == 7 && event.HeadSHA == "head-closed"
		default:
			return false
		}
	}, 2*time.Second, 20*time.Millisecond, "closing a pull request should publish an update so subscribers refetch the terminal state")
	require.NoError(t, mock.ExpectationsWereMet(), "the terminal publish should read the existing snapshot instead of calling GitHub")
}

func TestPRServiceCompletePullRequestRepairRunPublishesUpdate(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	mr := miniredis.RunT(t)
	redisMetrics, err := cache.NewMetrics()
	require.NoError(t, err, "redis metrics should initialize")
	redisClient := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), redisMetrics)
	require.NotNil(t, redisClient, "redis client should initialize")
	t.Cleanup(func() {
		require.NoError(t, redisClient.Close(), "redis client should close cleanly")
	})
	streams := cache.NewPullRequestStreams(redisClient, zerolog.Nop())

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	repairRunID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := json.RawMessage(`{"merge_state":"blocked","has_conflicts":false,"failing_test_count":1,"needs_agent_action":true}`)

	sub, err := streams.Subscribe(orgID)
	require.NoError(t, err, "test should subscribe to pull request updates")
	defer sub.Close()

	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "id": repairRunID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, &sessionID, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))

	service := &PRService{
		pullRequests:    db.NewPullRequestStore(mock),
		prHealthStreams: streams,
		logger:          zerolog.New(io.Discard),
	}

	err = service.CompletePullRequestRepairRun(context.Background(), orgID, pullRequestID, repairRunID)
	require.NoError(t, err, "CompletePullRequestRepairRun should deactivate the run and publish a pull request update")
	require.Eventually(t, func() bool {
		select {
		case event := <-sub.C:
			return event.PullRequestID == pullRequestID && event.Version == 5 && event.HeadSHA == "head"
		default:
			return false
		}
	}, 2*time.Second, 20*time.Millisecond, "CompletePullRequestRepairRun should publish a pull request update for health refetch")
	require.NoError(t, mock.ExpectationsWereMet(), "all repair completion expectations should be met")
}

func TestPRServiceCompletePullRequestRepairRunClearsRevisionContextWhenNoActiveRepair(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	repairRunID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := json.RawMessage(`{"merge_state":"clean","has_conflicts":false,"failing_test_count":0,"needs_agent_action":false}`)

	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "id": repairRunID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, &sessionID, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(6), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(6), "head-clean", "base-clean", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "head_sha": "head-clean"}).
		WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns))
	mock.ExpectExec("UPDATE sessions.+SET revision_context").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	err = service.CompletePullRequestRepairRun(context.Background(), orgID, pullRequestID, repairRunID)
	require.NoError(t, err, "CompletePullRequestRepairRun should clear stale repair revision context when no repair remains active for the head")
	require.NoError(t, mock.ExpectationsWereMet(), "all revision-context cleanup expectations should be met")
}

func TestPRServiceCompletePullRequestRepairRunKeepsRevisionContextForActiveRepair(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "should create pgx mock pool")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	repairRunID := uuid.New()
	activeRunID := uuid.New()
	now := time.Now().UTC()
	summaryJSON := json.RawMessage(`{"merge_state":"blocked","has_conflicts":false,"failing_test_count":1,"needs_agent_action":true}`)

	mock.ExpectExec("UPDATE pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "id": repairRunID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
			pullRequestID, &sessionID, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
			"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
			models.PullRequestMergeStateUnknown, false, 1, true, &now, int64(6), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
			pullRequestID, orgID, int64(6), "head-blocked", "base-blocked", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
		))
	mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "head_sha": "head-blocked"}).
		WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns).AddRow(
			activeRunID, orgID, pullRequestID, sessionID, (*uuid.UUID)(nil), models.PullRequestRepairActionTypeFixTests,
			int64(6), models.PullRequestRepairWorkspaceModeSnapshotContinuation, false, "", models.PullRequestRepairTriggeredBySourceManual, (*uuid.UUID)(nil), true, (*int64)(nil), now, now, "head-blocked", "base-blocked",
		))

	service := &PRService{
		pullRequests: db.NewPullRequestStore(mock),
		sessions:     db.NewSessionStore(mock),
		logger:       zerolog.New(io.Discard),
	}

	err = service.CompletePullRequestRepairRun(context.Background(), orgID, pullRequestID, repairRunID)
	require.NoError(t, err, "CompletePullRequestRepairRun should keep revision context while another repair remains active")
	require.NoError(t, mock.ExpectationsWereMet(), "active repair should suppress revision-context cleanup")
}

func TestPRHealthServiceHelpers(t *testing.T) {
	t.Parallel()

	resp := &models.PullRequestHealthResponse{
		MergeState:       models.PullRequestMergeStateConflicted,
		HasConflicts:     true,
		FailingTestCount: 2,
	}
	derivePullRequestRepairActions(resp)
	require.True(t, resp.CanResolveConflicts, "derivePullRequestRepairActions should enable conflict repair for conflicted PRs")
	require.True(t, resp.CanFixTests, "derivePullRequestRepairActions should enable test repair for failing checks")

	resp = &models.PullRequestHealthResponse{
		MergeState:       models.PullRequestMergeStateClean,
		FailingTestCount: 0,
		Checks: []models.PullRequestCheckSummary{
			{Name: "backend", Category: models.PullRequestCheckCategoryUnknown, Status: models.PullRequestCheckStatusFailed},
		},
	}
	derivePullRequestRepairActions(resp)
	require.True(t, resp.CanFixTests, "derivePullRequestRepairActions should enable repair for failed checks without a legacy failing-test count")

	first := "first"
	second := "second"
	require.Equal(t, "value", firstNonEmpty("", "value", "other"), "firstNonEmpty should return the first non-empty string")
	require.Nil(t, firstNonNilString(nil, nil), "firstNonNilString should return nil when all values are nil")
	require.Equal(t, &first, firstNonNilString(nil, &first, &second), "firstNonNilString should return the first non-empty pointer")
	require.Equal(t, "text", truncateText("text", 0), "truncateText should leave values unchanged for non-positive limits")
	require.Equal(t, "hello world", stripWhitespace("  hello   world \n"), "stripWhitespace should collapse repeated whitespace")
	require.Equal(t, "Please resolve the conflicts and push changes to the pull request branch.", repairPromptForAction(models.PullRequestRepairActionTypeResolveConflicts, true), "repairPromptForAction should specialize conflict repair prompts that push changes")
	require.Equal(t, "Please resolve the conflicts without pushing changes.", repairPromptForAction(models.PullRequestRepairActionTypeResolveConflicts, false), "repairPromptForAction should specialize conflict repair prompts that do not push changes")
	require.Equal(t, "Please repair this pull request.", repairPromptForAction("other", true), "repairPromptForAction should provide a default prompt")
	require.Equal(t, "Please repair this pull request.", repairPromptForAction("other", false), "repairPromptForAction default prompt should ignore the push flag")
	require.True(t, repairShouldPushChanges(StartPullRequestRepairOptions{}), "repairShouldPushChanges should default omitted options to pushing changes")
	pushTrue, pushFalse := true, false
	require.True(t, repairShouldPushChanges(StartPullRequestRepairOptions{PushChanges: &pushTrue}), "repairShouldPushChanges should honor an explicit push=true")
	require.False(t, repairShouldPushChanges(StartPullRequestRepairOptions{PushChanges: &pushFalse}), "repairShouldPushChanges should honor an explicit push=false")
	require.Equal(t, models.PullRequestMergeStateBlocked, normalizeRepairMergeState(models.PullRequestMergeStateUnknown, boolPtr(false), "blocked"), "normalizeRepairMergeState should preserve non-conflict blocked states")
	require.Equal(t, models.PullRequestMergeStateBehind, normalizeRepairMergeState(models.PullRequestMergeStateBehind, nil, ""), "normalizeRepairMergeState should fall back to the existing state when GitHub mergeability is unknown")
	require.True(t, isSessionTerminalStatus(models.SessionStatusCompleted), "isSessionTerminalStatus should recognize completed sessions")
	require.False(t, isSessionTerminalStatus(models.SessionStatusRunning), "isSessionTerminalStatus should reject active sessions")
	require.True(t, isUniqueActiveRepairRunViolation(&pgconn.PgError{Code: pgerrcode.UniqueViolation, ConstraintName: "idx_pull_request_repair_runs_active"}), "isUniqueActiveRepairRunViolation should recognize the active repair-run uniqueness constraint")
	require.False(t, isUniqueActiveRepairRunViolation(errors.New("boom")), "isUniqueActiveRepairRunViolation should reject unrelated errors")
	require.Equal(t, "Please fix these tests and push changes to the pull request branch.", repairPromptForAction(models.PullRequestRepairActionTypeFixTests, true), "repairPromptForAction should specialize test repair prompts that push changes")
	require.Equal(t, "Please fix these tests without pushing changes.", repairPromptForAction(models.PullRequestRepairActionTypeFixTests, false), "repairPromptForAction should specialize test repair prompts that do not push changes")
	require.Equal(t, "", firstNonEmpty("", "  "), "firstNonEmpty should return an empty string when every value is blank")
	require.Nil(t, firstNonNilString(strPtr("   ")), "firstNonNilString should skip blank pointed strings")
	require.Equal(t, "12345…", truncateText("123456", 5), "truncateText should append an ellipsis when trimming long strings")
}

func TestPRServiceResumeRepairSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  func(t *testing.T, mock pgxmock.PgxPoolIface, service *PRService, pr models.PullRequest, parentSession models.Session, userID uuid.UUID, now time.Time)
	}{
		{
			name: "resume repair session",
			run: func(t *testing.T, mock pgxmock.PgxPoolIface, service *PRService, pr models.PullRequest, parentSession models.Session, userID uuid.UUID, now time.Time) {
				threadID := uuid.New()
				claimedSessionRow := newPRHealthSessionRow(parentSession.ID, pr.OrgID, now, models.SessionStatusRunning)
				setPRHealthSessionRowValue(claimedSessionRow, "current_turn", 27)
				threadRow := newPRHealthSessionThreadRow(threadID, parentSession.ID, pr.OrgID, now)
				setPRHealthSessionThreadRowValue(threadRow, "current_turn", 4)
				mock.ExpectBegin()
				mock.ExpectQuery("UPDATE sessions").
					WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
					WillReturnError(pgx.ErrNoRows)
				// ClaimForResume now binds the resumable-status set as a
				// runtime parameter, so the query carries an extra @statuses
				// arg compared to the legacy hardcoded IN (...) shape.
				mock.ExpectQuery("UPDATE sessions").
					WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
					WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(claimedSessionRow...))
				mock.ExpectExec("UPDATE sessions.+SET revision_context").
					WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
					WillReturnResult(pgxmock.NewResult("UPDATE", 1))
				mock.ExpectQuery("SELECT .+ FROM session_threads WHERE org_id .+ AND session_id").
					WithArgs(pr.OrgID, parentSession.ID).
					WillReturnRows(
						pgxmock.NewRows(prHealthSessionThreadColumns).
							AddRow(threadRow...),
					)
				mock.ExpectQuery("INSERT INTO session_messages").
					WithArgs(
						parentSession.ID,
						pr.OrgID,
						uuidPtrArg{want: threadID},
						pgxmock.AnyArg(),
						5,
						models.MessageRoleUser,
						"Please resolve the conflicts.",
						pgxmock.AnyArg(),
						pgxmock.AnyArg(),
						pgxmock.AnyArg(),
						pgxmock.AnyArg(),
					).
					WillReturnRows(pgxmock.NewRows([]string{"id", "created_at"}).AddRow(int64(5127), now))
				mock.ExpectQuery("INSERT INTO pull_request_repair_runs").
					WithArgs(pgx.NamedArgs{
						"org_id":               pr.OrgID,
						"pull_request_id":      pr.ID,
						"session_id":           parentSession.ID,
						"thread_id":            &threadID,
						"action_type":          models.PullRequestRepairActionTypeResolveConflicts,
						"health_version":       int64(9),
						"workspace_mode":       models.PullRequestRepairWorkspaceModePRHeadReconstruction,
						"active":               true,
						"obsoleted_by_version": (*int64)(nil),
						"head_sha":             "head",
						"base_sha":             "base",
						"auto_attempt":         false,
						"trigger_reason":       "",
						"triggered_by_source":  models.PullRequestRepairTriggeredBySourceManual,
						"triggered_by_user_id": &userID,
					}).
					WillReturnRows(pgxmock.NewRows([]string{"id", "created_at", "updated_at"}).AddRow(uuid.New(), now, now))
				mock.ExpectQuery("INSERT INTO jobs").
					WithArgs(pgx.NamedArgs{
						"org_id":   pr.OrgID,
						"queue":    "agent",
						"job_type": "continue_session",
						"payload": repairJobPayloadArg{
							wantThreadID:      threadID,
							wantPullRequestID: pr.ID,
							wantAction:        models.PullRequestRepairActionTypeResolveConflicts,
							wantHealthVersion: 9,
							wantQueuedMessage: 5127,
						},
						"priority":   5,
						"dedupe_key": pgxmock.AnyArg(),
					}).
					WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
				mock.ExpectCommit()

				resp, err := service.resumeRepairSession(context.Background(), pr, parentSession, []byte(`{"repair":true}`), "Please resolve the conflicts.", userID, models.PullRequestRepairActionTypeResolveConflicts, 9, "head", "base", models.PullRequestRepairWorkspaceModePRHeadReconstruction, StartPullRequestRepairOptions{ThreadID: &threadID})
				require.NoError(t, err, "resumeRepairSession should continue an existing session")
				require.Equal(t, "reconstructed", resp.Mode, "resumeRepairSession should report reconstructed mode when no snapshot continuation is used")
				require.False(t, resp.ReusedInFlight, "resumeRepairSession should create a fresh active repair run for the resumed session")
				require.Equal(t, &threadID, resp.ThreadID, "resumeRepairSession should return the selected repair thread")
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "should create pgx mock pool")
			defer mock.Close()

			now := time.Now().UTC()
			parentSessionID := uuid.New()
			userID := uuid.New()
			pr := models.PullRequest{
				ID:        uuid.New(),
				OrgID:     uuid.New(),
				SessionID: &parentSessionID,
			}
			parentSession := models.Session{
				ID:    parentSessionID,
				OrgID: pr.OrgID,
				PrimaryIssueID: func() *uuid.UUID {
					id := uuid.New()
					return &id
				}(),
				AgentType:     "claude_code",
				Status:        models.SessionStatusCompleted,
				AutonomyLevel: "semi",
				TokenMode:     "low",
				Title:         strPtr("Repair PR"),
			}

			service := &PRService{
				pullRequests:    db.NewPullRequestStore(mock),
				sessions:        db.NewSessionStore(mock),
				sessionMessages: db.NewSessionMessageStore(mock),
				jobs:            db.NewJobStore(mock),
				logger:          zerolog.New(io.Discard),
			}

			tt.run(t, mock, service, pr, parentSession, userID, now)
			require.NoError(t, mock.ExpectationsWereMet(), "all repair session expectations should be met")
		})
	}
}

func TestPRServiceFetchGitHubHelpers(t *testing.T) {
	t.Parallel()

	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			attempts++
			if attempts == 1 {
				_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head"},"base":{"ref":"main","sha":"base"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head"},"base":{"ref":"main","sha":"base"}}`))
		case "/repos/assembledhq/143/check-runs/77/annotations":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	service := &PRService{
		logger:     zerolog.New(io.Discard),
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	details, err := service.fetchPullRequestDetails(context.Background(), "token", "assembledhq", "143", 42)
	require.NoError(t, err, "fetchPullRequestDetails should retry until mergeable is known")
	require.NotNil(t, details.Mergeable, "fetchPullRequestDetails should return the final mergeability")
	require.Equal(t, 2, attempts, "fetchPullRequestDetails should retry when GitHub initially returns mergeable=null")

	annotations, err := service.fetchCheckRunAnnotations(context.Background(), "token", "assembledhq", "143", 77)
	require.NoError(t, err, "fetchCheckRunAnnotations should treat 404 annotation endpoints as empty")
	require.Nil(t, annotations, "fetchCheckRunAnnotations should return nil annotations for 404 responses")
}

func TestPRServiceFetchPullRequestDetailsUsesExponentialMergeabilityBackoff(t *testing.T) {
	t.Parallel()

	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/assembledhq/143/pulls/42", r.URL.Path, "fetchPullRequestDetails should request the GitHub PR endpoint")
		attempts++
		if attempts < 4 {
			_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"ref":"feature","sha":"head"},"base":{"ref":"main","sha":"base"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":true,"mergeable_state":"clean","head":{"ref":"feature","sha":"head"},"base":{"ref":"main","sha":"base"}}`))
	}))
	defer server.Close()

	var waits []time.Duration
	service := &PRService{
		logger:                  zerolog.New(io.Discard),
		baseURL:                 server.URL,
		httpClient:              server.Client(),
		mergeabilityRetryDelays: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second},
		mergeabilityRetryWait: func(ctx context.Context, d time.Duration) error {
			waits = append(waits, d)
			return ctx.Err()
		},
	}

	details, err := service.fetchPullRequestDetails(context.Background(), "token", "assembledhq", "143", 42)
	require.NoError(t, err, "fetchPullRequestDetails should retry until GitHub reports mergeability")
	require.NotNil(t, details.Mergeable, "fetchPullRequestDetails should return the resolved mergeability")
	require.Equal(t, []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second}, waits, "fetchPullRequestDetails should use the configured exponential backoff delays")
	require.Equal(t, 4, attempts, "fetchPullRequestDetails should make one request per retry plus the initial request")
}

func TestPRServiceFetchPullRequestDetailsStopsBackoffForDefinitiveNullMergeabilityState(t *testing.T) {
	t.Parallel()

	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/assembledhq/143/pulls/42", r.URL.Path, "fetchPullRequestDetails should request the GitHub PR endpoint")
		attempts++
		_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":null,"mergeable_state":"dirty","head":{"ref":"feature","sha":"head"},"base":{"ref":"main","sha":"base"}}`))
	}))
	defer server.Close()

	service := &PRService{
		logger:                  zerolog.New(io.Discard),
		baseURL:                 server.URL,
		httpClient:              server.Client(),
		mergeabilityRetryDelays: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second},
		mergeabilityRetryWait: func(context.Context, time.Duration) error {
			require.Fail(t, "fetchPullRequestDetails should not wait when GitHub already reports a dirty merge state")
			return nil
		},
	}

	details, err := service.fetchPullRequestDetails(context.Background(), "token", "assembledhq", "143", 42)
	require.NoError(t, err, "fetchPullRequestDetails should accept dirty as a definitive mergeability state")
	require.Nil(t, details.Mergeable, "fetchPullRequestDetails should preserve GitHub's mergeable=null payload")
	require.Equal(t, 1, attempts, "fetchPullRequestDetails should not retry definitive null mergeability states")
}

func TestPRServiceBranchRequiresStatusChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		body     string
		expected bool
	}{
		{
			name:     "protected branch with required contexts",
			body:     `{"protected":true,"protection":{"required_status_checks":{"contexts":["ci-build"]}}}`,
			expected: true,
		},
		{
			name:     "protected branch without required contexts",
			body:     `{"protected":true,"protection":{"required_status_checks":{"contexts":[]}}}`,
			expected: false,
		},
		{
			name:     "unprotected branch",
			body:     `{"protected":false}`,
			expected: false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/repos/assembledhq/143/branches/main", r.URL.Path, "branchRequiresStatusChecks should query the base branch endpoint")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			service := &PRService{
				logger:     zerolog.New(io.Discard),
				baseURL:    server.URL,
				httpClient: server.Client(),
			}

			required, err := service.branchRequiresStatusChecks(context.Background(), "token", "assembledhq", "143", "main")
			require.NoError(t, err, "branchRequiresStatusChecks should decode GitHub branch protection metadata")
			require.Equal(t, tt.expected, required, "branchRequiresStatusChecks should classify required status checks correctly")
		})
	}
}

func TestPRServiceBranchRequiresStatusChecksCached(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cachedValue   string
		branchBody    string
		expected      bool
		expectGitHub  bool
		expectCached  bool
		expectedTTLAt time.Duration
	}{
		{
			name:         "uses cached required checks result",
			cachedValue:  `{"required":true,"checked_at":"2026-06-06T00:00:00Z"}`,
			expected:     true,
			expectCached: true,
		},
		{
			name:          "caches branch protection miss with shorter permissive ttl",
			branchBody:    `{"protected":false}`,
			expected:      false,
			expectGitHub:  true,
			expectCached:  true,
			expectedTTLAt: 6 * time.Hour,
		},
		{
			name:          "caches branch protection required checks with longer ttl",
			branchBody:    `{"protected":true,"protection":{"required_status_checks":{"contexts":["ci-build"]}}}`,
			expected:      true,
			expectGitHub:  true,
			expectCached:  true,
			expectedTTLAt: 24 * time.Hour,
		},
		{
			name:          "falls back to GitHub on corrupted cache entry",
			cachedValue:   `not-valid-json`,
			branchBody:    `{"protected":true,"protection":{"required_status_checks":{"contexts":["ci-build"]}}}`,
			expected:      true,
			expectGitHub:  true,
			expectCached:  true,
			expectedTTLAt: 24 * time.Hour,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			redisClient, mr := newPRHealthRedisClient(t)
			key := requiredStatusChecksCacheKey("org-1", "assembledhq/143", "main")
			if tt.cachedValue != "" {
				mr.Set(key, tt.cachedValue)
			}

			githubCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				githubCalls++
				require.Equal(t, "/repos/assembledhq/143/branches/main", r.URL.Path, "cache miss should query GitHub branch protection")
				_, _ = w.Write([]byte(tt.branchBody))
			}))
			defer server.Close()

			service := &PRService{
				redisClient: redisClient,
				logger:      zerolog.New(io.Discard),
				baseURL:     server.URL,
				httpClient:  server.Client(),
			}

			required, err := service.branchRequiresStatusChecksCached(context.Background(), "org-1", "token", "assembledhq", "143", "main")
			require.NoError(t, err, "cached branch protection lookup should succeed")
			require.Equal(t, tt.expected, required, "cached branch protection lookup should return expected required-checks result")
			if tt.expectGitHub {
				require.Equal(t, 1, githubCalls, "cache miss should query GitHub exactly once")
			} else {
				require.Equal(t, 0, githubCalls, "cache hit should not query GitHub")
			}
			if tt.expectCached {
				raw, err := mr.Get(key)
				require.NoError(t, err, "branch protection result should be cached in Redis")
				require.Contains(t, raw, `"required":`, "cached payload should include the required flag")
			}
			if tt.expectedTTLAt > 0 {
				ttl := mr.TTL(key)
				require.True(t, ttl > tt.expectedTTLAt-time.Minute && ttl <= tt.expectedTTLAt, "cached result should use the expected TTL")
			}
		})
	}
}

func TestPRServiceBranchRequiresStatusChecksCachedFallsBackWhenRedisUnavailable(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/assembledhq/143/branches/main", r.URL.Path, "Redis outage should fall back to GitHub branch protection")
		_, _ = w.Write([]byte(`{"protected":true,"protection":{"required_status_checks":{"contexts":["ci-build"]}}}`))
	}))
	defer server.Close()

	service := &PRService{
		redisClient: &cache.Client{},
		logger:      zerolog.New(io.Discard),
		baseURL:     server.URL,
		httpClient:  server.Client(),
	}

	required, err := service.branchRequiresStatusChecksCached(context.Background(), "org-1", "token", "assembledhq", "143", "main")
	require.NoError(t, err, "Redis outage should not prevent a live GitHub lookup")
	require.True(t, required, "live GitHub lookup should still report required checks")
}

func newPRHealthRedisClient(t *testing.T) (*cache.Client, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	client := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), nil)
	require.NotNil(t, client, "Redis client should initialize for PR health cache tests")
	t.Cleanup(func() {
		require.NoError(t, client.Close(), "Redis client should close cleanly")
	})
	return client, mr
}

func TestPRServiceBuildRepairRevisionContextIncludesFailingChecks(t *testing.T) {
	t.Parallel()

	service := &PRService{}
	revisionContextJSON, err := service.buildRepairRevisionContext(
		models.PullRequest{GitHubPRNumber: 42, GitHubRepo: "assembledhq/143"},
		models.PullRequestHealthCurrent{HeadSHA: "head", BaseSHA: "base"},
		models.PullRequestHealthSummary{MergeState: models.PullRequestMergeStateClean},
		models.PullRequestHealthSnapshot{
			FailingTestsPayload: []byte(`{"checks":[{"name":"unit tests","category":"test","summary":"2 tests failed","details_url":"https://example.com/check","log_excerpt":"panic: boom","annotations":["foo_test.go:12 expected true"]}]}`),
		},
		models.PullRequestRepairActionTypeFixTests,
	)
	require.NoError(t, err, "buildRepairRevisionContext should decode failing test payloads")

	var revisionContext agent.RevisionContext
	err = json.Unmarshal(revisionContextJSON, &revisionContext)
	require.NoError(t, err, "buildRepairRevisionContext should serialize a valid revision context")
	require.Len(t, revisionContext.RepairContext.FailingChecks, 1, "buildRepairRevisionContext should include failing checks from the snapshot payload")
	require.Equal(t, "unit tests", revisionContext.RepairContext.FailingChecks[0].Name, "buildRepairRevisionContext should preserve the check name")
	require.Equal(t, "panic: boom", revisionContext.RepairContext.FailingChecks[0].LogExcerpt, "buildRepairRevisionContext should preserve the log excerpt")
}

func TestPRServiceCanResumeRepairSession(t *testing.T) {
	t.Parallel()

	snapshotKey := "snapshot.tar"
	tests := []struct {
		name    string
		session models.Session
		want    bool
	}{
		{
			name:    "rejects sessions without snapshots",
			session: models.Session{Status: models.SessionStatusCompleted},
			want:    false,
		},
		{
			name: "rejects pending snapshot uploads",
			session: func() models.Session {
				pendingSnapshotKey := "snapshots/post-pr.tar.zst"
				return models.Session{Status: models.SessionStatusCompleted, SnapshotKey: &snapshotKey, PendingSnapshotKey: &pendingSnapshotKey, SandboxState: models.SandboxStateSnapshotted}
			}(),
			want: false,
		},
		{
			name:    "rejects destroyed sandboxes",
			session: models.Session{Status: models.SessionStatusCompleted, SnapshotKey: &snapshotKey, SandboxState: models.SandboxStateDestroyed},
			want:    false,
		},
		{
			name:    "accepts resumable completed session",
			session: models.Session{Status: models.SessionStatusCompleted, SnapshotKey: &snapshotKey, SandboxState: models.SandboxStateSnapshotted},
			want:    true,
		},
		{
			name:    "rejects running session",
			session: models.Session{Status: models.SessionStatusRunning, SnapshotKey: &snapshotKey, SandboxState: models.SandboxStateSnapshotted},
			want:    false,
		},
	}

	service := &PRService{}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, service.canResumeRepairSession(tt.session), "canResumeRepairSession should classify resumability correctly")
		})
	}
}

func TestPRServiceGetPullRequestHealthInlineSyncAndStartRepairErrors(t *testing.T) {
	t.Parallel()

	t.Run("disconnected repository returns blocked sync health without enqueueing", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			repos:        db.NewRepositoryStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		orgID := uuid.New()
		pullRequestID := uuid.New()
		repoID := uuid.New()
		integrationID := uuid.New()
		now := time.Now().UTC()

		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 1584, "https://github.com/assembledhq/143/pull/1584", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
			WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
				repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), models.RepositoryStatusDisconnected, nil, nil, []byte(`{}`), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))

		resp, err := service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
		require.NoError(t, err, "GetPullRequestHealth should return a blocked health response for disconnected repositories")
		require.Equal(t, models.PullRequestHealthSyncStatusBlocked, resp.SyncStatus, "health sync should be blocked")
		require.Equal(t, models.PullRequestHealthSyncBlockerRepositoryDisconnected, resp.SyncBlocker, "health sync should explain the blocker")
		require.NotNil(t, resp.RepositoryID, "health response should include a repository id when the linked row is known")
		require.Equal(t, repoID, *resp.RepositoryID, "health response should include the linked repository id")
		require.NotNil(t, resp.RepositoryStatus, "health response should include a repository status when the linked row is known")
		require.Equal(t, models.RepositoryStatusDisconnected, *resp.RepositoryStatus, "health response should include the repository status")
		require.False(t, resp.CanMerge, "blocked health should hide merge actions")
		require.Equal(t, "PR #1584 cannot be refreshed because assembledhq/143 is disconnected from GitHub. Reconnect the repository to update merge status, checks, and close/merge state.", resp.Summary, "blocked health should use disconnected repository copy")
		require.NoError(t, mock.ExpectationsWereMet(), "blocked health should not attempt a GitHub sync or enqueue a retry")
	})

	t.Run("fresh disconnected repository health still returns blocked sync health", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			repos:        db.NewRepositoryStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		orgID := uuid.New()
		pullRequestID := uuid.New()
		repoID := uuid.New()
		integrationID := uuid.New()
		now := time.Now().UTC()
		summary := models.PullRequestHealthSummary{
			MergeState:       models.PullRequestMergeStateClean,
			HasConflicts:     false,
			FailingTestCount: 0,
			NeedsAgentAction: false,
		}
		summaryJSON, err := json.Marshal(summary)
		require.NoError(t, err, "should marshal current health summary")

		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 1584, "https://github.com/assembledhq/143/pull/1584", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateClean, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
			WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
				repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), models.RepositoryStatusDisconnected, nil, nil, []byte(`{}`), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
				pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
			))

		resp, err := service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
		require.NoError(t, err, "GetPullRequestHealth should block even when the existing health snapshot is fresh")
		require.Equal(t, models.PullRequestHealthSyncStatusBlocked, resp.SyncStatus, "fresh health should still be marked blocked for disconnected repositories")
		require.Equal(t, models.PullRequestHealthSyncBlockerRepositoryDisconnected, resp.SyncBlocker, "fresh blocked health should explain the repository blocker")
		require.False(t, resp.CanMerge, "blocked fresh health should hide merge actions")
		require.NotNil(t, resp.RepositoryStatus, "blocked fresh health should include repository status metadata")
		require.Equal(t, models.RepositoryStatusDisconnected, *resp.RepositoryStatus, "blocked fresh health should expose the disconnected repository status")
		require.NoError(t, mock.ExpectationsWereMet(), "fresh blocked health should not enqueue or sync")
	})

	t.Run("inline sync for unsynced pull requests", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		orgID := uuid.New()
		pullRequestID := uuid.New()
		repoID := uuid.New()
		integrationID := uuid.New()
		now := time.Now().UTC()
		summary := models.PullRequestHealthSummary{
			MergeState:       models.PullRequestMergeStateConflicted,
			HasConflicts:     true,
			FailingTestCount: 1,
			NeedsAgentAction: true,
		}
		summaryJSON, err := json.Marshal(summary)
		require.NoError(t, err, "should marshal health summary")

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/assembledhq/143/pulls/42":
				_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/assembledhq/143/pull/42","state":"open","mergeable":false,"mergeable_state":"dirty","head":{"ref":"feature","sha":"head-inline"},"base":{"ref":"main","sha":"base-inline"}}`))
			case "/repos/assembledhq/143/commits/head-inline/check-runs":
				_, _ = w.Write([]byte(`{"check_runs":[{"id":1,"name":"unit tests","html_url":"https://example.com/tests","conclusion":"failure","status":"completed","details_url":"https://example.com/tests/details","app":{"slug":"github-actions"},"output":{"title":"tests failed","summary":"bad","text":"trace","annotations_count":0,"annotations_url":""}}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, (*time.Time)(nil), int64(0), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
			WillReturnRows(pgxmock.NewRows(prTestRepoColumns).AddRow(
				repoID, orgID, integrationID, int64(1), "assembledhq/143", "main", false, nil, nil, "https://github.com/assembledhq/143.git", int64(123), "active", nil, nil, []byte(`{}`), now, now,
			))
		expectReserveCheckStateVersion(mock, orgID, pullRequestID, 0)
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
		expectCheckStateReconciliation(mock, orgID, pullRequestID, "head-inline", 1)
		mock.ExpectBegin()
		mock.ExpectExec("SELECT id[\\s\\S]+FROM pull_requests[\\s\\S]+FOR UPDATE").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnResult(pgxmock.NewResult("SELECT", 1))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns))
		mock.ExpectExec("INSERT INTO pull_request_health_snapshots").
			WithArgs(pgx.NamedArgs{
				"pull_request_id":   pullRequestID,
				"org_id":            orgID,
				"version":           int64(1),
				"head_sha":          "head-inline",
				"base_sha":          "base-inline",
				"summary_json":      pgxmock.AnyArg(),
				"enrichment_status": models.PullRequestHealthEnrichmentStatusNotRequested,
			}).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))
		mock.ExpectExec("UPDATE pull_request_repair_runs").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(1), "head_sha": "head-inline"}).
			WillReturnResult(pgxmock.NewResult("UPDATE", 0))
		mock.ExpectExec("INSERT INTO pull_request_health_current").
			WithArgs(pgx.NamedArgs{
				"pull_request_id":      pullRequestID,
				"org_id":               orgID,
				"version":              int64(1),
				"head_sha":             "head-inline",
				"base_sha":             "base-inline",
				"summary_json":         pgxmock.AnyArg(),
				"summary_preview_json": pgxmock.AnyArg(),
				"enrichment_status":    models.PullRequestHealthEnrichmentStatusNotRequested,
				"enriched_at":          (*time.Time)(nil),
				"check_state_version":  int64(0),
				"created_at":           pgxmock.AnyArg(),
				"updated_at":           pgxmock.AnyArg(),
			}).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))
		mock.ExpectExec("UPDATE pull_requests").
			WithArgs(pgx.NamedArgs{
				"pull_request_id":    pullRequestID,
				"org_id":             orgID,
				"head_sha":           "head-inline",
				"base_sha":           "base-inline",
				"merge_state":        models.PullRequestMergeStateConflicted,
				"has_conflicts":      true,
				"failing_test_count": 1,
				"needs_agent_action": true,
				"version":            int64(1),
				"mark_github_synced": true,
			}).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		mock.ExpectCommit()
		mock.ExpectExec("UPDATE pull_requests SET ci_status").
			WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID, "ci_status": models.PullRequestCIStatusFailure}).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", strPtr("head-inline"), nil, strPtr("base-inline"),
				models.PullRequestMergeStateConflicted, true, 1, true, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
				pullRequestID, orgID, int64(1), "head-inline", "base-inline", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusNotRequested, nil, int64(0), now, now,
			))

		service := &PRService{
			tokenProvider: &Service{cache: map[int64]*cachedToken{}},
			pullRequests:  db.NewPullRequestStore(mock),
			repos:         db.NewRepositoryStore(mock),
			logger:        zerolog.New(io.Discard),
			baseURL:       server.URL,
			httpClient:    server.Client(),
		}
		service.tokenProvider.cache[123] = &cachedToken{Token: "install-token", ExpiresAt: time.Now().Add(time.Hour)}

		resp, err := service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
		require.NoError(t, err, "GetPullRequestHealth should inline-sync unsynced pull requests")
		require.Equal(t, int64(1), resp.HealthVersion, "GetPullRequestHealth should reflect the synced health version")
		require.NoError(t, mock.ExpectationsWereMet(), "all inline sync expectations should be met")
	})

	t.Run("get pull request health returns store and response errors", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		orgID := uuid.New()
		pullRequestID := uuid.New()
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnError(errors.New("load failed"))
		_, err = service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
		require.Error(t, err, "GetPullRequestHealth should return pull request load errors")

		now := time.Now().UTC()
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "closed", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnError(errors.New("current failed"))
		_, err = service.GetPullRequestHealth(context.Background(), orgID, pullRequestID)
		require.Error(t, err, "GetPullRequestHealth should return current-health lookup failures")
		require.Contains(t, err.Error(), "current failed", "GetPullRequestHealth should preserve current-health lookup errors")
	})

	t.Run("start repair returns validation and decode errors", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			sessions:     db.NewSessionStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		_, err = service.StartPullRequestRepair(context.Background(), uuid.New(), uuid.New(), uuid.New(), StartPullRequestRepairOptions{Action: models.PullRequestRepairActionType("bad")})
		require.Error(t, err, "StartPullRequestRepair should reject invalid repair actions")

		orgID := uuid.New()
		pullRequestID := uuid.New()
		now := time.Now().UTC()
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
				pullRequestID, orgID, int64(5), "head", "base", []byte(`{"merge_state":`), []byte(`{"merge_state":`), models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
			WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
				pullRequestID, orgID, int64(5), "head", "base", []byte(`{"merge_state":"clean"}`), nil, nil, 0, models.PullRequestHealthEnrichmentStatusReady, nil, now,
			))

		_, err = service.StartPullRequestRepair(context.Background(), orgID, pullRequestID, uuid.New(), StartPullRequestRepairOptions{Action: models.PullRequestRepairActionTypeResolveConflicts})
		require.Error(t, err, "StartPullRequestRepair should fail when the health summary cannot be decoded")
		require.Contains(t, err.Error(), "decode pull request health summary for repair", "StartPullRequestRepair should wrap health summary decode errors")
	})
}

func TestPRServiceReconcileAndRepairBranchCoverage(t *testing.T) {
	t.Parallel()

	t.Run("reconcile returns list errors and tolerates per-pr sync failures", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			repos:        db.NewRepositoryStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		orgID := uuid.New()
		expectHealthPopulation(mock, orgID, 0)
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE org_id").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "before": pgxmock.AnyArg(), "limit": 50}).
			WillReturnError(errors.New("list failed"))
		mock.ExpectQuery("SELECT .+ FROM pull_requests[\\s\\S]*merge_when_ready_state = 'queued'[\\s\\S]*merge_when_ready_state = 'merging'").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "stale_before": pgxmock.AnyArg(), "limit": 50}).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns))
		err = service.ReconcilePullRequestState(context.Background(), orgID, 50)
		require.Error(t, err, "ReconcilePullRequestState should return list failures")

		now := time.Now().UTC()
		prID := uuid.New()
		expectHealthPopulation(mock, orgID, 1)
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE org_id").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "before": pgxmock.AnyArg(), "limit": 10}).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				prID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				prID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
			WillReturnError(errors.New("repo failed"))
		mock.ExpectQuery("SELECT .+ FROM pull_requests[\\s\\S]*merge_when_ready_state = 'queued'[\\s\\S]*merge_when_ready_state = 'merging'").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "stale_before": pgxmock.AnyArg(), "limit": 10}).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns))

		err = service.ReconcilePullRequestState(context.Background(), orgID, 10)
		require.NoError(t, err, "ReconcilePullRequestState should continue when individual PR syncs fail")
		require.NoError(t, mock.ExpectationsWereMet(), "all reconcile expectations should be met")
	})

	t.Run("start repair validates current health state", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name    string
			action  models.PullRequestRepairActionType
			summary models.PullRequestHealthSummary
			wantErr string
		}{
			{
				name:    "resolve conflicts requires active conflicts",
				action:  models.PullRequestRepairActionTypeResolveConflicts,
				summary: models.PullRequestHealthSummary{MergeState: models.PullRequestMergeStateClean, HasConflicts: false},
				wantErr: "does not currently require conflict resolution",
			},
			{
				name:    "fix tests requires failing tests",
				action:  models.PullRequestRepairActionTypeFixTests,
				summary: models.PullRequestHealthSummary{MergeState: models.PullRequestMergeStateClean, HasConflicts: false, FailingTestCount: 0},
				wantErr: "does not currently have failing tests",
			},
		}

		for _, tt := range tests {
			tt := tt
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				mock, err := pgxmock.NewPool()
				require.NoError(t, err, "should create pgx mock pool")
				defer mock.Close()

				service := &PRService{
					pullRequests: db.NewPullRequestStore(mock),
					sessions:     db.NewSessionStore(mock),
					logger:       zerolog.New(io.Discard),
				}

				orgID := uuid.New()
				pullRequestID := uuid.New()
				now := time.Now().UTC()
				summaryJSON, err := json.Marshal(tt.summary)
				require.NoError(t, err, "should marshal health summary")

				mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
					WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
					WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
						pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
						"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
						models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
					))
				mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
					WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
						pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
					))
				mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
					WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
						pullRequestID, orgID, int64(5), "head", "base", summaryJSON, nil, nil, 0, models.PullRequestHealthEnrichmentStatusReady, nil, now,
					))

				_, err = service.StartPullRequestRepair(context.Background(), orgID, pullRequestID, uuid.New(), StartPullRequestRepairOptions{Action: tt.action})
				require.Error(t, err, "StartPullRequestRepair should reject ineligible repair actions")
				require.Contains(t, err.Error(), tt.wantErr, "StartPullRequestRepair should describe why the repair action is ineligible")
			})
		}
	})

	t.Run("start fix tests accepts failed check summaries without legacy test count", func(t *testing.T) {
		t.Parallel()

		mock, err := pgxmock.NewPool()
		require.NoError(t, err, "should create pgx mock pool")
		defer mock.Close()

		service := &PRService{
			pullRequests: db.NewPullRequestStore(mock),
			sessions:     db.NewSessionStore(mock),
			logger:       zerolog.New(io.Discard),
		}

		orgID := uuid.New()
		pullRequestID := uuid.New()
		now := time.Now().UTC()
		summary := models.PullRequestHealthSummary{
			MergeState:       models.PullRequestMergeStateClean,
			FailingTestCount: 0,
			Checks: []models.PullRequestCheckSummary{
				{Name: "backend", Category: models.PullRequestCheckCategoryUnknown, Status: models.PullRequestCheckStatusFailed},
			},
		}
		summaryJSON, err := json.Marshal(summary)
		require.NoError(t, err, "should marshal health summary")

		mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
			WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
				pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
				"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
				models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(5), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_current WHERE org_id = .+ AND pull_request_id = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
			WillReturnRows(pgxmock.NewRows(prHealthCurrentTestColumns).AddRow(
				pullRequestID, orgID, int64(5), "head", "base", summaryJSON, summaryJSON, models.PullRequestHealthEnrichmentStatusReady, nil, int64(0), now, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_health_snapshots WHERE org_id = .+ AND pull_request_id = .+ AND version = .+").
			WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "version": int64(5)}).
			WillReturnRows(pgxmock.NewRows(prHealthSnapshotTestColumns).AddRow(
				pullRequestID, orgID, int64(5), "head", "base", summaryJSON, nil, nil, 0, models.PullRequestHealthEnrichmentStatusReady, nil, now,
			))
		mock.ExpectQuery("SELECT .+ FROM pull_request_repair_runs").
			WithArgs(pgx.NamedArgs{
				"org_id":          orgID,
				"pull_request_id": pullRequestID,
				"action_type":     models.PullRequestRepairActionTypeFixTests,
				"head_sha":        "head",
			}).
			WillReturnRows(pgxmock.NewRows(prRepairRunTestColumns))

		_, err = service.StartPullRequestRepair(context.Background(), orgID, pullRequestID, uuid.New(), StartPullRequestRepairOptions{Action: models.PullRequestRepairActionTypeFixTests})
		require.Error(t, err, "StartPullRequestRepair should still require a canonical session after accepting the failed check state")
		require.Contains(t, err.Error(), "pull request is not linked to a canonical session", "StartPullRequestRepair should pass failed-check validation before requiring session context")
		require.NoError(t, mock.ExpectationsWereMet(), "all failed-check repair expectations should be met")
	})
}

func TestPRServiceReconcilePullRequestStateRunsDatabaseRecoveryAfterThrottle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		stuckRecoveryErr error
	}{
		{name: "reconciles stuck action after throttle"},
		{name: "joins throttle and stuck action errors", stuckRecoveryErr: errors.New("stuck recovery unavailable")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "test should create the database mock")
			t.Cleanup(mock.Close)
			orgID, pullRequestID, sessionID := uuid.New(), uuid.New(), uuid.New()
			now := time.Now().UTC()
			retryAt := now.Add(10 * time.Minute)
			throttle := &ratelimit.Deferral{Kind: ratelimit.KindSecondary, InstallationID: 42, RetryAt: retryAt, Generation: 3}

			expectHealthPopulation(mock, orgID, 1)
			mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE org_id").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "before": pgxmock.AnyArg(), "limit": 10}).
				WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
					pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
					"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
					models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
				))
			mock.ExpectQuery("SELECT .+ FROM pull_requests WHERE id").
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns).AddRow(
					pullRequestID, nil, orgID, 42, "https://github.com/assembledhq/143/pull/42", "assembledhq/143",
					"Fix bug", (*string)(nil), "open", "pending", "app", "", nil, nil, nil,
					models.PullRequestMergeStateUnknown, false, 0, false, &now, int64(1), models.PullRequestMergeWhenReadyStateOff, (*uuid.UUID)(nil), (*time.Time)(nil), "", (*int64)(nil), "", (*time.Time)(nil), (*time.Time)(nil), now, now,
				))
			mock.ExpectQuery("SELECT .+ FROM repositories WHERE org_id = .+ AND full_name = .+ AND status = 'active'").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "full_name": "assembledhq/143"}).
				WillReturnError(throttle)
			mock.ExpectQuery("SELECT s.id[\\s\\S]*FROM session_publish_state").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "stuck_before": pgxmock.AnyArg(), "limit": 10}).
				WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(sessionID))
			failQuery := mock.ExpectQuery("WITH updated AS[\\s\\S]*UPDATE session_publish_state").
				WithArgs(pgx.NamedArgs{
					"id": sessionID, "org_id": orgID, "err": PublishActionAbandonedMessage,
					"code": string(models.PRPushErrorCodeGeneric),
				})
			if tt.stuckRecoveryErr != nil {
				failQuery.WillReturnError(tt.stuckRecoveryErr)
			} else {
				failQuery.WillReturnRows(pgxmock.NewRows(prHealthSessionColumns).AddRow(newPRHealthSessionRow(sessionID, orgID, now, models.SessionStatusRunning)...))
			}

			mock.ExpectQuery("SELECT .+ FROM pull_requests[\\s\\S]*merge_when_ready_state = 'queued'[\\s\\S]*merge_when_ready_state = 'merging'").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "stale_before": pgxmock.AnyArg(), "limit": 10}).
				WillReturnRows(pgxmock.NewRows(prTestPullRequestColumns))

			service := &PRService{
				pullRequests: db.NewPullRequestStore(mock), repos: db.NewRepositoryStore(mock),
				sessions: db.NewSessionStore(mock), logger: zerolog.New(io.Discard),
			}
			err = service.ReconcilePullRequestState(context.Background(), orgID, 10)
			var returnedThrottle *ratelimit.Deferral
			require.True(t, errors.As(err, &returnedThrottle), "reconciliation should preserve the GitHub throttle")
			require.Equal(t, retryAt, returnedThrottle.RetryAt, "reconciliation should preserve the exact throttle deadline")
			if tt.stuckRecoveryErr != nil {
				require.ErrorIs(t, err, tt.stuckRecoveryErr, "independent database recovery failure should be joined with the throttle")
			}
			require.NoError(t, mock.ExpectationsWereMet(), "throttled sweep should still run database-only stuck-action recovery and skip merge enqueue demand")
		})
	}
}

func TestSelectRepairThreadID(t *testing.T) {
	t.Parallel()

	threadA := uuid.New()
	threadB := uuid.New()
	threads := []models.SessionThread{
		{ID: threadA},
		{ID: threadB},
	}

	t.Run("returns requested thread when found", func(t *testing.T) {
		t.Parallel()
		got, err := selectRepairThreadID(threads, &threadA)
		require.NoError(t, err)
		require.Equal(t, &threadA, got)
	})

	t.Run("returns error when requested thread not in session", func(t *testing.T) {
		t.Parallel()
		unknown := uuid.New()
		_, err := selectRepairThreadID(threads, &unknown)
		require.ErrorIs(t, err, ErrRepairThreadNotFound)
	})

	t.Run("falls back to first thread when no thread requested", func(t *testing.T) {
		t.Parallel()
		got, err := selectRepairThreadID(threads, nil)
		require.NoError(t, err)
		require.Equal(t, &threadA, got)
	})

	t.Run("returns nil when no thread requested and session has no threads", func(t *testing.T) {
		t.Parallel()
		got, err := selectRepairThreadID(nil, nil)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestPRServiceDirectErrorBranches(t *testing.T) {
	t.Parallel()

	service := &PRService{logger: zerolog.New(io.Discard)}

	_, err := service.resumeRepairSession(context.Background(), models.PullRequest{}, models.Session{}, nil, "", uuid.New(), models.PullRequestRepairActionTypeFixTests, 1, "head", "base", models.PullRequestRepairWorkspaceModeSnapshotContinuation, StartPullRequestRepairOptions{})
	require.Error(t, err, "resumeRepairSession should require a session message store")
	require.Contains(t, err.Error(), "session message store not configured", "resumeRepairSession should explain the missing dependency")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/assembledhq/143/pulls/42":
			_, _ = w.Write([]byte(`{bad json`))
		case "/repos/assembledhq/143/commits/head/check-runs":
			_, _ = w.Write([]byte(`{bad json`))
		case "/repos/assembledhq/143/commits/head/status":
			_, _ = w.Write([]byte(`{bad json`))
		case "/repos/assembledhq/143/check-runs/1/annotations":
			_, _ = w.Write([]byte(`{bad json`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	service.baseURL = server.URL
	service.httpClient = server.Client()

	_, err = service.fetchPullRequestDetails(context.Background(), "token", "assembledhq", "143", 42)
	require.Error(t, err, "fetchPullRequestDetails should reject malformed GitHub JSON")
	require.Contains(t, err.Error(), "decode GitHub pull request details", "fetchPullRequestDetails should wrap decode failures")

	_, err = service.listCheckRunsForRef(context.Background(), "token", "assembledhq", "143", "head")
	require.Error(t, err, "listCheckRunsForRef should reject malformed GitHub JSON")
	require.Contains(t, err.Error(), "decode GitHub check runs", "listCheckRunsForRef should wrap decode failures")

	_, err = service.listCommitStatusesForRef(context.Background(), "token", "assembledhq", "143", "head")
	require.Error(t, err, "listCommitStatusesForRef should reject malformed GitHub JSON")
	require.Contains(t, err.Error(), "decode GitHub commit statuses", "listCommitStatusesForRef should wrap decode failures")

	_, err = service.fetchCheckRunAnnotations(context.Background(), "token", "assembledhq", "143", 1)
	require.Error(t, err, "fetchCheckRunAnnotations should reject malformed GitHub JSON")
	require.Contains(t, err.Error(), "decode GitHub check run annotations", "fetchCheckRunAnnotations should wrap decode failures")
}

var prHealthCurrentTestColumns = []string{
	"pull_request_id", "org_id", "version", "head_sha", "base_sha", "summary_json",
	"summary_preview_json", "enrichment_status", "enriched_at", "check_state_version", "created_at", "updated_at",
}

func expectReserveCheckStateVersion(mock pgxmock.PgxPoolIface, orgID, pullRequestID uuid.UUID, version int64) {
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id[\\s\\S]+FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(pullRequestID))
	mock.ExpectQuery("SELECT nextval").
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(version))
	mock.ExpectCommit()
}

func expectCheckStateReconciliation(mock pgxmock.PgxPoolIface, orgID, pullRequestID uuid.UUID, headSHA string, stateCount int, prior ...models.PullRequestHealthCurrent) {
	currentRows := pgxmock.NewRows(prHealthCurrentTestColumns)
	baseSHA := ""
	if len(prior) > 0 {
		current := prior[0]
		baseSHA = current.BaseSHA
		currentRows.AddRow(current.PullRequestID, current.OrgID, current.Version, current.HeadSHA, current.BaseSHA, current.SummaryJSON, current.SummaryPreviewJSON, current.EnrichmentStatus, current.EnrichedAt, current.CheckStateVersion, current.CreatedAt, current.UpdatedAt)
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE.*FROM pull_requests.*WHERE org_id = @org_id AND id = @pull_request_id FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(pgxmock.NewRows([]string{"head_sha", "base_sha", "status"}).AddRow(headSHA, baseSHA, models.PullRequestStatusOpen))
	mock.ExpectQuery("SELECT .+ FROM pull_request_health_current").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(currentRows)
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM pull_request_check_states").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "head_sha": headSHA}).
		WillReturnResult(pgxmock.NewResult("DELETE", 0))
	for range stateCount {
		mock.ExpectExec("INSERT INTO pull_request_check_states").
			WithArgs(pgx.NamedArgs{
				"org_id": pgxmock.AnyArg(), "pull_request_id": pgxmock.AnyArg(), "head_sha": pgxmock.AnyArg(),
				"source": pgxmock.AnyArg(), "external_key": pgxmock.AnyArg(), "legacy_external_key": pgxmock.AnyArg(), "name": pgxmock.AnyArg(),
				"category": pgxmock.AnyArg(), "status": pgxmock.AnyArg(), "provider": pgxmock.AnyArg(),
				"details_url": pgxmock.AnyArg(), "summary": pgxmock.AnyArg(), "provider_event_id": pgxmock.AnyArg(),
				"provider_sequence": pgxmock.AnyArg(), "provider_updated_at": pgxmock.AnyArg(), "projection_version": pgxmock.AnyArg(),
			}).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))
	}
	mock.ExpectCommit()
}

var prHealthSnapshotTestColumns = []string{
	"pull_request_id", "org_id", "version", "head_sha", "base_sha", "summary_json",
	"conflict_payload", "failing_tests_payload", "payload_size_bytes", "enrichment_status", "enriched_at", "created_at",
}

var prRepairRunTestColumns = []string{
	"id", "org_id", "pull_request_id", "session_id", "thread_id", "action_type", "health_version", "workspace_mode",
	"auto_attempt", "trigger_reason", "triggered_by_source", "triggered_by_user_id",
	"active", "obsoleted_by_version", "created_at", "updated_at", "head_sha", "base_sha",
}

var prHealthSessionThreadColumns = []string{
	"id", "session_id", "org_id", "agent_type", "model_override",
	"label", "instructions", "file_scope", "status", "agent_session_id",
	"current_turn", "last_activity_at",
	"result_summary", "diff", "failure_explanation", "failure_category",
	"started_at", "completed_at", "created_at",
	"archived_at", "base_snapshot_key", "cost_cents", "pending_message_count", "cancel_requested_at",
	"runtime_stop_reason", "runtime_graceful_stop_at", "recovery_state", "recovery_reason", "recovery_event_history",
}

var prHealthSessionColumns = []string{
	"id", "primary_issue_id", "org_id", "origin", "interaction_mode", "validation_policy", "agent_type", "status", "autonomy_level", "token_mode",
	"complexity_tier",
	"container_id", "worker_node_id", "turn_holding_container", "started_at", "completed_at", "token_usage",
	"failure_explanation", "failure_category", "failure_next_steps", "failure_retry_advised",
	"parent_session_id", "revision_context", "error", "result_summary", "diff",
	"title", "execution_brief", "planning_reasoning",
	"project_task_id", "model_override", "reasoning_effort", "triggered_by_user_id",
	"agent_session_id", "current_turn", "last_activity_at", "sandbox_state", "workspace_generation", "snapshot_key", "pending_snapshot_key", "pending_snapshot_set_at",
	"runtime_soft_deadline_at", "runtime_hard_deadline_at", "runtime_last_progress_at", "runtime_last_progress_type", "runtime_last_progress_strength",
	"runtime_extension_count", "runtime_extension_seconds", "runtime_stop_reason", "runtime_graceful_stop_at",
	"checkpointed_at", "checkpoint_kind", "checkpoint_capability", "checkpoint_size_bytes", "checkpoint_error",
	"recovery_state", "recovery_queued_at", "recovery_started_at", "recovery_attempt_count",
	"target_branch", "working_branch", "base_commit_sha", "repository_id", "diff_stats", "diff_history", "input_manifest", "archived_at", "archived_by_user_id", "automation_run_id", "pr_creation_state", "pr_creation_error", "pr_push_state", "pr_push_error", "pr_push_error_code", "branch_creation_state", "branch_creation_error", "branch_url", "diff_collected_at", "latest_diff_snapshot_id", "workspace_revision", "workspace_revision_updated_at", "has_unpushed_changes",
	"linear_private", "linear_state_sync_disabled", "linear_identifier_hint", "linear_prepare_state",
	"deleted_at", "capability_snapshot", "git_identity_source", "git_identity_user_id", "created_at",
}

func newPRHealthSessionRow(sessionID, orgID uuid.UUID, now time.Time, status models.SessionStatus) []any {
	issueID := uuid.New()
	row := []any{
		sessionID, &issueID, orgID, models.SessionOriginIssueTrigger, models.SessionInteractionModeSingleRun, models.SessionValidationPolicyOnTurnComplete, "claude_code", status, "semi", "low",
		nil,
		nil, nil, false, &now, nil, nil,
		nil, nil, nil, false,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil,
		nil, 0, now, "snapshotted", int64(0), nil,
		nil, // pending_snapshot_key
		nil, // pending_snapshot_set_at
		nil, nil, nil, "", "",
		0, 0, "", nil,
		nil, "", "", int64(0), nil,
		"", nil, nil, 0,
		nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, "idle", (*string)(nil), "idle", (*string)(nil), (*string)(nil), "idle", (*string)(nil), (*string)(nil), nil, nil,
		int64(0), now,
		false, false, false, (*string)(nil), models.LinearPrepareStateNone,
		nil, nil, nil, nil, now,
	}
	// Historical fixtures included pm_plan_id before the neutral execution
	// context fields. The live projection no longer selects that column.
	return append(row[:26], row[27:]...)
}

func newPRHealthSessionThreadRow(threadID, sessionID, orgID uuid.UUID, now time.Time) []any {
	return []any{
		threadID, sessionID, orgID, "claude_code", nil,
		"Main", nil, nil, models.ThreadStatusIdle, nil,
		0, nil,
		nil, nil, nil, nil,
		nil, nil, now,
		nil, nil, float64(0), 0, nil,
		"", nil, "", "", []byte(`[]`),
	}
}

type uuidPtrArg struct {
	want uuid.UUID
}

func (a uuidPtrArg) Match(value any) bool {
	got, ok := value.(*uuid.UUID)
	return ok && got != nil && *got == a.want
}

func setPRHealthSessionRowValue(row []any, column string, value any) {
	for i, col := range prHealthSessionColumns {
		if col == column {
			row[i] = value
			return
		}
	}
	panic("unknown PR health session column: " + column)
}

func setPRHealthSessionThreadRowValue(row []any, column string, value any) {
	for i, col := range prHealthSessionThreadColumns {
		if col == column {
			row[i] = value
			return
		}
	}
	panic("unknown PR health session thread column: " + column)
}

func strPtr(value string) *string {
	return &value
}

func expectCheckSyncLaneEmpty(t *testing.T, mock pgxmock.PgxPoolIface, orgID, prID uuid.UUID, key string, jobTypes ...string) {
	t.Helper()
	jobType := prHealthSyncJobType
	if len(jobTypes) > 0 {
		jobType = jobTypes[0]
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM pull_requests.*WHERE org_id = @org_id AND id = @pull_request_id FOR UPDATE").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(prID))
	mock.ExpectQuery("SELECT j.id, j.status,.*j.org_id = @org_id.*FOR UPDATE OF j").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "queue": prHealthSyncQueue, "job_type": jobType, "dedupe_key": key, "successor_prefix": key + ":after:"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "status", "awaiting_predecessor"}))
}

func TestPRServiceSyncPullRequestStateRequiresFreshRead(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		reason PullRequestSyncReason
	}{
		{name: "initial", reason: PullRequestSyncReasonInitial},
		{name: "head change", reason: PullRequestSyncReasonHeadChanged},
		{name: "base change", reason: PullRequestSyncReasonBaseChanged},
		{name: "ready for review", reason: PullRequestSyncReasonReadyForReview},
		{name: "code review", reason: PullRequestSyncReasonCodeReview},
		{name: "repair", reason: PullRequestSyncReasonRepair},
		{name: "manual", reason: PullRequestSyncReasonManual},
		{name: "merge safety", reason: PullRequestSyncReasonMergeSafety},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, prID := uuid.New(), uuid.New()
			service, gate := newDriftSyncService(t, orgID, prID)
			blocked := make(chan struct{})
			service.prHealthSyncGroup.DoChan(orgID.String()+":"+prID.String(), func() (any, error) { <-blocked; return nil, fmt.Errorf("obsolete snapshot") })
			defer close(blocked)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = WithPullRequestSyncReason(ctx, tt.reason)
			done := make(chan error, 1)
			go func() { done <- service.SyncPullRequestState(ctx, orgID, prID) }()
			select {
			case <-gate.started:
			case <-ctx.Done():
				t.Fatal("fresh request inherited an older background read")
			}
			gate.releaseNow()
			require.NoError(t, <-done, "fresh request must read GitHub after its own start")
			require.Equal(t, int32(1), gate.fetches.Load(), "fresh request must perform its own authoritative read")
		})
	}
}

func TestEnqueuePullRequestStateSyncIsolatesImmediateLanes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		reason PullRequestSyncReason
		lane   string
	}{
		{PullRequestSyncReasonInitial, "urgent"},
		{PullRequestSyncReasonHeadChanged, "urgent"},
		{PullRequestSyncReasonBaseChanged, "urgent"},
		{PullRequestSyncReasonReadyForReview, "urgent"},
		{PullRequestSyncReasonCodeReview, "urgent"},
		{PullRequestSyncReasonMergeSafety, "urgent"},
		{PullRequestSyncReasonRepair, "urgent"},
		{PullRequestSyncReasonManual, "urgent"},
		{PullRequestSyncReasonStaleReconcile, "background"},
		{PullRequestSyncReasonMergeabilityWait, "background"},
	} {
		t.Run(string(tt.reason), func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "create isolated immediate enqueue fixture")
			defer mock.Close()
			pr := models.PullRequest{ID: uuid.New(), OrgID: uuid.New()}
			key := fmt.Sprintf("sync_pull_request_state:%s:%s", pr.ID, tt.lane)
			payload, err := json.Marshal(map[string]string{"org_id": pr.OrgID.String(), "pull_request_id": pr.ID.String(), "sync_reason": string(tt.reason)})
			require.NoError(t, err, "encode full expected immediate payload")
			args := pgx.NamedArgs{"org_id": pr.OrgID, "queue": prHealthSyncQueue, "job_type": prHealthSyncJobType, "payload": payload, "priority": 6, "dedupe_key": &key}
			if tt.lane == "urgent" {
				expectCheckSyncLaneEmpty(t, mock, pr.OrgID, pr.ID, key)
				args["run_at"] = pgxmock.AnyArg()
			}
			mock.ExpectQuery("INSERT INTO jobs").WithArgs(args).WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
			if tt.lane == "urgent" {
				mock.ExpectCommit()
			}

			service := &PRService{jobs: db.NewJobStore(mock), logger: zerolog.Nop()}
			require.NoError(t, service.queuePullRequestStateSync(context.Background(), pr, tt.reason), "immediate work cannot be absorbed by check or legacy lane jobs")
			require.NoError(t, mock.ExpectationsWereMet(), "immediate lanes must enqueue without a delayed deadline or predecessor")
		})
	}
}

func TestPRServiceInitialSyncSharesAndSurvivesViewerCancellation(t *testing.T) {
	t.Parallel()
	orgID, prID := uuid.New(), uuid.New()
	service, gate := newDriftSyncService(t, orgID, prID)
	transport := service.httpClient.Transport
	deadline := make(chan time.Time, 1)
	service.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		limit, ok := r.Context().Deadline()
		if !ok {
			return nil, fmt.Errorf("initial read lacks detached deadline")
		}
		deadline <- limit
		return transport.RoundTrip(r)
	})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leader := make(chan error, 1)
	go func() {
		leader <- service.SyncPullRequestState(WithPullRequestSyncReason(leaderCtx, PullRequestSyncReasonInitial), orgID, prID)
	}()
	gate.awaitInFlight()
	limit := <-deadline
	require.WithinDuration(t, time.Now().Add(prHealthSyncTimeout), limit, time.Second, "initial read keeps its own bounded two-minute lifetime")
	const viewers = 8
	results := make(chan error, viewers)
	for range viewers {
		waiter := &reconciliationWaiterContext{Context: context.Background(), joined: make(chan struct{})}
		go func() {
			results <- service.SyncPullRequestState(WithPullRequestSyncReason(waiter, PullRequestSyncReasonInitial), orgID, prID)
		}()
		select {
		case <-waiter.joined:
		case <-time.After(5 * time.Second):
			t.Fatal("viewer did not register on initial read")
		}
	}
	cancelLeader()
	require.ErrorIs(t, <-leader, context.Canceled, "cancelled viewer can leave while shared initialization continues")
	require.Equal(t, int32(1), gate.fetches.Load(), "simultaneous viewers must make one fresh read")
	gate.releaseNow()
	for range viewers {
		require.NoError(t, <-results, "remaining viewers observe the persisted shared result")
	}
	require.Equal(t, int32(1), gate.fetches.Load(), "cancellation must not restart or multiply initialization reads")
}
