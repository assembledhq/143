package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/models"
)

// bulkRetryFixture is a synthetic org with one failed review per scenario.
type bulkRetryFixture struct {
	orgID         uuid.UUID
	windowStart   time.Time
	windowEnd     time.Time
	eligible      uuid.UUID // session ids
	olderFailure  uuid.UUID
	latestFailure uuid.UUID
	newerAttempt  uuid.UUID
	closedPR      uuid.UUID
	approvedPR    uuid.UUID
	filtered      uuid.UUID
	latestRowID   uuid.UUID // metadata id of latestFailure
	latestAt      time.Time
}

func newBulkRetryPostgres(t *testing.T) (*pgx.Conn, bulkRetryFixture) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to verify code review retry candidate selection")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	require.NoError(t, err, "connect to the disposable PostgreSQL database")
	t.Cleanup(func() { require.NoError(t, conn.Close(context.Background()), "close the isolated connection") })
	schema := "test_code_review_bulk_retry_" + strings.ReplaceAll(uuid.NewString(), "-", "_")
	_, err = conn.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err, "create an isolated schema per subtest")
	t.Cleanup(func() {
		_, cleanupErr := conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		require.NoError(t, cleanupErr, "drop the isolated schema")
	})
	_, err = conn.Exec(ctx, `SET search_path TO `+schema+`, public`)
	require.NoError(t, err, "isolate fixture tables")
	_, err = conn.Exec(ctx, `
		CREATE TABLE code_review_session_metadata (
			id uuid PRIMARY KEY, org_id uuid NOT NULL, session_id uuid NOT NULL,
			repository_id uuid NOT NULL, pull_request_id uuid NOT NULL, policy_id uuid NOT NULL,
			base_sha text NOT NULL, head_sha text NOT NULL, from_fork boolean NOT NULL DEFAULT false,
			trigger_source text NOT NULL, status text NOT NULL, phase text, status_code text,
			status_message text, retry_at timestamptz, last_error_at timestamptz,
			retryable_failure boolean NOT NULL DEFAULT false, decision text, acceptable boolean,
			stale boolean NOT NULL DEFAULT false, superseded_by_session_id uuid,
			review_output_key text NOT NULL DEFAULT 'output', prompt_record_key text,
			github_review_id bigint, github_review_url text, final_review_body text,
			failure_reason text, completed_at timestamptz, created_at timestamptz NOT NULL
		);
		CREATE TABLE pull_requests (
			id uuid PRIMARY KEY, org_id uuid NOT NULL, github_repo text NOT NULL,
			github_pr_number int NOT NULL, status text NOT NULL
		);
		CREATE TABLE pull_request_health_current (
			org_id uuid NOT NULL, pull_request_id uuid NOT NULL, head_sha text NOT NULL
		);
		CREATE TABLE code_review_revision_assessments (
			org_id uuid NOT NULL, pull_request_id uuid NOT NULL, status text NOT NULL,
			decision text, publication_state text, github_review_id bigint
		);`)
	require.NoError(t, err, "create the minimal retry candidate schema")

	windowStart := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	fixture := bulkRetryFixture{orgID: uuid.New(), windowStart: windowStart, windowEnd: windowStart.Add(12 * time.Hour)}
	otherOrgID := uuid.New()
	number := 0
	addPR := func(orgID uuid.UUID, status, head string) uuid.UUID {
		number++
		id := uuid.New()
		_, err := conn.Exec(ctx, `INSERT INTO pull_requests (id, org_id, github_repo, github_pr_number, status) VALUES ($1,$2,'example-org/example-repo',$3,$4)`, id, orgID, number, status)
		require.NoError(t, err, "insert a synthetic pull request")
		_, err = conn.Exec(ctx, `INSERT INTO pull_request_health_current (org_id, pull_request_id, head_sha) VALUES ($1,$2,$3)`, orgID, id, head)
		require.NoError(t, err, "insert synthetic pull request health")
		return id
	}
	type attempt struct {
		status, triggerSource, statusCode, message, reason string
		retryable                                          bool
		at                                                 time.Time
	}
	addAttempt := func(orgID, prID uuid.UUID, a attempt) (uuid.UUID, uuid.UUID) {
		id, sessionID := uuid.New(), uuid.New()
		if a.triggerSource == "" {
			a.triggerSource = "auto_policy"
		}
		_, err := conn.Exec(ctx, `INSERT INTO code_review_session_metadata (
			id, org_id, session_id, repository_id, pull_request_id, policy_id, base_sha, head_sha,
			trigger_source, status, status_code, status_message, failure_reason, retryable_failure, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,'base','head',$7,$8,NULLIF($9,''),NULLIF($10,''),NULLIF($11,''),$12,$13)`,
			id, orgID, sessionID, uuid.New(), prID, uuid.New(), a.triggerSource, a.status, a.statusCode, a.message, a.reason, a.retryable, a.at)
		require.NoError(t, err, "insert a synthetic review attempt")
		return id, sessionID
	}
	failed := func(at time.Time) attempt {
		return attempt{status: "failed", statusCode: "reviewer_failed", message: "The reviewer did not finish.", reason: "reviewer timed out", retryable: true, at: at}
	}
	hour := func(n int) time.Time { return windowStart.Add(time.Duration(n) * time.Hour) }

	_, fixture.eligible = addAttempt(fixture.orgID, addPR(fixture.orgID, "open", "head"), failed(hour(1)))
	repeated := addPR(fixture.orgID, "open", "head")
	_, fixture.olderFailure = addAttempt(fixture.orgID, repeated, failed(hour(2)))
	fixture.latestRowID, fixture.latestFailure = addAttempt(fixture.orgID, repeated, failed(hour(3)))
	fixture.latestAt = hour(3)
	newer := addPR(fixture.orgID, "open", "head")
	_, fixture.newerAttempt = addAttempt(fixture.orgID, newer, failed(hour(4)))
	addAttempt(fixture.orgID, newer, attempt{status: "queued", at: hour(20)})
	_, fixture.closedPR = addAttempt(fixture.orgID, addPR(fixture.orgID, "closed", "other-head"), failed(hour(5)))
	approved := addPR(fixture.orgID, "open", "head")
	_, fixture.approvedPR = addAttempt(fixture.orgID, approved, failed(hour(6)))
	_, err = conn.Exec(ctx, `INSERT INTO code_review_revision_assessments (org_id, pull_request_id, status, decision, publication_state, github_review_id) VALUES ($1,$2,'completed','approved','confirmed',1)`, fixture.orgID, approved)
	require.NoError(t, err, "insert a confirmed approval for the pull request")
	_, fixture.filtered = addAttempt(fixture.orgID, addPR(fixture.orgID, "open", "head"), attempt{
		status: "failed", triggerSource: "slash_command", statusCode: "worker_failed", message: "Sandbox 50% provisioned", retryable: true, at: hour(7),
	})
	// Excluded rows: before the window, not failed, and another tenant.
	addAttempt(fixture.orgID, addPR(fixture.orgID, "open", "head"), failed(windowStart.Add(-time.Minute)))
	addAttempt(fixture.orgID, addPR(fixture.orgID, "open", "head"), attempt{status: "completed", at: hour(8)})
	addAttempt(otherOrgID, addPR(otherOrgID, "open", "head"), failed(hour(9)))
	return conn, fixture
}

type bulkRetryCandidateView struct {
	SessionID       uuid.UUID
	PRStatus        models.PullRequestStatus
	CurrentHead     string
	HasNewerAttempt bool
	Approved        bool
}

func TestCodeReviewStore_ListRetryCandidatesPostgres(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		filter   func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter
		expected func(f bulkRetryFixture) []bulkRetryCandidateView
	}{
		{
			name: "returns the latest failure per pull request in the window with mirror facts",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 10}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{
					{SessionID: f.eligible, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"},
					{SessionID: f.latestFailure, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"},
					{SessionID: f.newerAttempt, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head", HasNewerAttempt: true},
					{SessionID: f.closedPR, PRStatus: models.PullRequestStatusClosed, CurrentHead: "other-head"},
					{SessionID: f.approvedPR, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head", Approved: true},
					{SessionID: f.filtered, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"},
				}
			},
		},
		{
			name: "filters by status code",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 10,
					StatusCodes: []models.CodeReviewStatusCode{models.CodeReviewStatusCodeWorkerFailed}}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{{SessionID: f.filtered, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"}}
			},
		},
		{
			name: "filters by trigger source",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				source := models.CodeReviewTriggerSourceSlashCommand
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 10, TriggerSource: &source}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{{SessionID: f.filtered, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"}}
			},
		},
		{
			name: "matches the reason case-insensitively in the failure reason",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd.Add(-8 * time.Hour), Limit: 10, ReasonContains: "TIMED OUT"}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{
					{SessionID: f.eligible, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"},
					{SessionID: f.latestFailure, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"},
				}
			},
		},
		{
			name: "matches the reason literally in the status message",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 10, ReasonContains: "0% prov"}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{{SessionID: f.filtered, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head"}}
			},
		},
		{
			name: "escapes LIKE wildcards in the reason",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 10, ReasonContains: "5%prov"}
			},
			expected: func(bulkRetryFixture) []bulkRetryCandidateView { return []bulkRetryCandidateView{} },
		},
		{
			name: "resumes after a cursor and honors the limit",
			filter: func(f bulkRetryFixture) models.CodeReviewRetryCandidateFilter {
				return models.CodeReviewRetryCandidateFilter{CreatedAfter: f.windowStart, CreatedBefore: f.windowEnd, Limit: 2,
					AfterCreatedAt: &f.latestAt, AfterID: &f.latestRowID}
			},
			expected: func(f bulkRetryFixture) []bulkRetryCandidateView {
				return []bulkRetryCandidateView{
					{SessionID: f.newerAttempt, PRStatus: models.PullRequestStatusOpen, CurrentHead: "head", HasNewerAttempt: true},
					{SessionID: f.closedPR, PRStatus: models.PullRequestStatusClosed, CurrentHead: "other-head"},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, fixture := newBulkRetryPostgres(t)

			candidates, err := NewCodeReviewStore(conn).ListRetryCandidates(context.Background(), fixture.orgID, tt.filter(fixture))

			require.NoError(t, err, "candidate selection should succeed")
			actual := make([]bulkRetryCandidateView, 0, len(candidates))
			for _, candidate := range candidates {
				require.Equal(t, fixture.orgID, candidate.OrgID, "candidate selection must stay inside the requested org")
				require.Equal(t, models.CodeReviewSessionStatusFailed, candidate.Status, "only failed attempts should be candidates")
				head := ""
				if candidate.CurrentHeadSHA != nil {
					head = *candidate.CurrentHeadSHA
				}
				actual = append(actual, bulkRetryCandidateView{
					SessionID: candidate.SessionID, PRStatus: candidate.PullRequestStatus, CurrentHead: head,
					HasNewerAttempt: candidate.HasNewerAttempt, Approved: candidate.PullRequestApproved,
				})
			}
			require.Equal(t, tt.expected(fixture), actual, "candidate selection should return the expected attempts in failure order")
		})
	}
}
