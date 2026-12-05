package db

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/models"
)

func TestNormalizeSplitPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		paths    []string
		expected []string
	}{
		{name: "sorts and deduplicates", paths: []string{"z.go", " a.go ", "z.go"}, expected: []string{"a.go", "z.go"}},
		{name: "rejects paths outside workspace", paths: []string{"/etc/passwd", "../secret", "a/../secret", "ok/file.go"}, expected: []string{"ok/file.go"}},
		{name: "drops empty paths", paths: []string{"", "  "}, expected: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, normalizeSplitPaths(tt.paths), "normalization should return safe stable repository paths")
		})
	}
}

func TestSplitDiffPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		diff     string
		expected []string
	}{
		{
			name: "extracts modified added deleted and renamed destination paths",
			diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n" +
				"diff --git a/old.go b/new.go\nsimilarity index 100%\nrename from old.go\nrename to new.go\n" +
				"diff --git a/a.go b/a.go\n",
			expected: []string{"a.go", "new.go"},
		},
		{name: "extracts quoted paths", diff: "diff --git \"a/docs/file name.md\" \"b/docs/file name.md\"\n--- \"a/docs/file name.md\"\n+++ \"b/docs/file name.md\"\n", expected: []string{"docs/file name.md"}},
		{name: "ignores malformed headers", diff: "--- a/a.go\n+++ b/a.go\ndiff --git malformed\n", expected: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, splitDiffPaths(tt.diff), "diff parsing should return each source destination path once")
		})
	}
}

func TestSessionChangesetStoreGetSplitStatusRequiresMaterializedDiffs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		materialized *string
		expected     models.ChangesetSplitVerification
		complete     bool
	}{
		{name: "planned assignment is not complete", materialized: nil, expected: models.ChangesetSplitVerificationPlanned, complete: false},
		{name: "matching materialized patch is verified", materialized: stringPtr("diff --git a/api.go b/api.go\n+code\n"), expected: models.ChangesetSplitVerificationVerified, complete: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "test should create database mock")
			t.Cleanup(mock.Close)
			orgID, sessionID, snapshotID, changesetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			patch := "diff --git a/api.go b/api.go\n+code\n"
			mock.ExpectQuery("SELECT p.status, p.source_diff_snapshot_id, d.diff").WithArgs(orgID, sessionID).
				WillReturnRows(pgxmock.NewRows([]string{"status", "source_diff_snapshot_id", "diff"}).AddRow("draft", snapshotID, patch))
			mock.ExpectQuery("SELECT c.id, p.path, c.materialized_diff").WithArgs(orgID, sessionID).
				WillReturnRows(pgxmock.NewRows([]string{"id", "path", "materialized_diff"}).AddRow(changesetID, "api.go", tt.materialized))
			mock.ExpectQuery("SELECT path, reason, confirmed_by_user_id, created_at").WithArgs(orgID, sessionID).
				WillReturnRows(pgxmock.NewRows([]string{"path", "reason", "confirmed_by_user_id", "created_at"}))
			status, err := NewSessionChangesetStore(mock).GetSplitStatus(context.Background(), orgID, sessionID)
			require.NoError(t, err, "split status should be derived from the frozen source and materialized diffs")
			require.Equal(t, tt.expected, status.Verification, "verification state should reflect whether branch diffs were captured")
			require.Equal(t, tt.complete, status.Complete, "completion should require a matching materialized branch diff")
			require.NoError(t, mock.ExpectationsWereMet(), "all split status queries should remain tenant scoped")
		})
	}
}

func TestSessionChangesetStoreHasDraftSplitScopesByOrgAndSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		draft bool
	}{
		{name: "split plan still in draft", draft: true},
		{name: "no split plan or an accepted one", draft: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "test should create the database mock")
			defer mock.Close()

			orgID, sessionID := uuid.New(), uuid.New()
			mock.ExpectQuery(`(?s)SELECT EXISTS .*FROM session_changeset_split_plans\s+WHERE org_id = @org_id AND session_id = @session_id AND status = 'draft'`).
				WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID}).
				WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(tt.draft))

			draft, err := NewSessionChangesetStore(mock).HasDraftSplit(context.Background(), orgID, sessionID)
			require.NoError(t, err, "HasDraftSplit should read the split plan state")
			require.Equal(t, tt.draft, draft, "HasDraftSplit should report only an unaccepted split plan")
			require.NoError(t, mock.ExpectationsWereMet(), "the lookup should be scoped by org and session")
		})
	}
}

func TestSessionChangesetStoreGetPrimaryScopesByOrgAndSession(t *testing.T) {
	t.Parallel()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	defer mock.Close()

	orgID := uuid.New()
	sessionID := uuid.New()
	changesetID := uuid.New()
	now := time.Now()
	mock.ExpectQuery(`SELECT .+ FROM session_changesets WHERE org_id = .+ AND session_id = .+ AND is_primary`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "is_primary", "order_index", "title", "summary",
			"status", "target_branch", "base_branch", "working_branch", "stacked_on_changeset_id",
			"head_sha", "expected_remote_head_sha", "base_head_sha", "worktree_path", "materialization_error", "materialized_diff",
			"restack_delta_kind", "restack_delta_summary", "restack_confirmation_required", "pr_creation_state", "pr_creation_error", "created_at", "updated_at",
		}).AddRow(
			changesetID, orgID, sessionID, true, 0, "Primary", "", models.ChangesetStatusPlanned,
			"main", "main", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, models.PRCreationStateIdle, nil, now, now,
		))

	changeset, err := NewSessionChangesetStore(mock).GetPrimary(context.Background(), orgID, sessionID)
	require.NoError(t, err, "GetPrimary should return the org-scoped primary changeset")
	require.Equal(t, changesetID, changeset.ID, "GetPrimary should return the expected changeset")
	require.Equal(t, orgID, changeset.OrgID, "GetPrimary should preserve tenant ownership")
	require.Equal(t, sessionID, changeset.SessionID, "GetPrimary should preserve session ownership")
	require.True(t, changeset.IsPrimary, "GetPrimary should only return the primary changeset")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestSessionChangesetStoreGetByWorkingBranchScopesRepositoryAndTenant(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID, repositoryID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	workingBranch := "143/session-branch"
	expected := models.SessionChangeset{
		ID: changesetID, OrgID: orgID, SessionID: sessionID, IsPrimary: true, OrderIndex: 0,
		Title: "Primary", Summary: "", Status: models.ChangesetStatusReady,
		TargetBranch: "main", BaseBranch: "main", WorkingBranch: &workingBranch,
		PRCreationState: models.PRCreationStateIdle, CreatedAt: now, UpdatedAt: now,
	}
	mock.ExpectQuery("SELECT .*FROM session_changesets.*EXISTS.*FROM sessions").WithArgs(pgx.NamedArgs{
		"org_id": orgID, "repository_id": repositoryID, "working_branch": workingBranch,
	}).WillReturnRows(pgxmock.NewRows([]string{
		"id", "org_id", "session_id", "is_primary", "order_index", "title", "summary",
		"status", "target_branch", "base_branch", "working_branch", "stacked_on_changeset_id", "head_sha",
		"expected_remote_head_sha", "base_head_sha", "worktree_path", "materialization_error", "materialized_diff",
		"restack_delta_kind", "restack_delta_summary", "restack_confirmation_required",
		"pr_creation_state", "pr_creation_error", "created_at", "updated_at",
	}).AddRow(
		changesetID, orgID, sessionID, true, 0, "Primary", "", models.ChangesetStatusReady,
		"main", "main", &workingBranch, nil, nil, nil, nil, nil, nil, nil, nil, nil, false,
		models.PRCreationStateIdle, nil, now, now,
	))

	actual, err := NewSessionChangesetStore(mock).GetByWorkingBranch(context.Background(), orgID, repositoryID, workingBranch)
	require.NoError(t, err, "GetByWorkingBranch should find the owned branch in the requested repository")
	require.Equal(t, expected, actual, "GetByWorkingBranch should return the exact tenant-scoped changeset")
	require.NoError(t, mock.ExpectationsWereMet(), "working-branch lookup should filter by org and repository")
}

func TestSessionChangesetStoreListBySessionIncludesActiveLeaseOwnership(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	t.Cleanup(mock.Close)

	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	holderLabel := "Tab 2"
	holderType := models.ChangesetLeaseTypeAgentTurn
	workingBranch := "143/api"
	worktreePath := "/workspace/api"
	mock.ExpectQuery(`SELECT .+holder_type.+expires_at > now\(\).+holder_label.+expires_at > now\(\).+FROM session_changesets.+WHERE org_id = .+ AND session_id = .+ORDER BY`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "is_primary", "order_index", "title", "summary", "status", "target_branch", "base_branch",
			"working_branch", "stacked_on_changeset_id", "head_sha", "worktree_path", "materialization_error",
			"has_unpushed_changes", "restack_delta_kind", "restack_delta_summary", "restack_confirmation_required",
			"active_lease_holder_type", "active_lease_holder_label", "created_at", "updated_at",
		}).AddRow(
			changesetID, false, 1, "API", "", models.ChangesetStatusPROpen, "main", "143/foundation",
			&workingBranch, nil, nil, &worktreePath, nil, false, nil, nil, false,
			&holderType, &holderLabel, now, now,
		))

	changesets, err := NewSessionChangesetStore(mock).ListBySession(context.Background(), orgID, sessionID)
	require.NoError(t, err, "ListBySession should load active lease ownership")
	require.Equal(t, 1, len(changesets), "ListBySession should return the changeset")
	require.Equal(t, models.ChangesetLeaseTypeAgentTurn, *changesets[0].ActiveLeaseHolderType, "summary should identify an editing turn")
	require.Equal(t, holderLabel, *changesets[0].ActiveLeaseHolderLabel, "summary should identify the owning tab")
	require.NoError(t, mock.ExpectationsWereMet(), "the ownership query should remain tenant and session scoped")
}

func TestSessionChangesetStoreUpdatePrimaryBranchesScopesByOrgAndSession(t *testing.T) {
	t.Parallel()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	defer mock.Close()

	baseSHA := "base-sha"
	workingBranch := "143/feature"
	mock.ExpectExec(`UPDATE session_changesets SET .+ WHERE org_id = .+ AND session_id = .+ AND is_primary`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	err = NewSessionChangesetStore(mock).UpdatePrimaryBranches(
		context.Background(), uuid.New(), uuid.New(), "main", &workingBranch, &baseSHA,
	)
	require.NoError(t, err, "UpdatePrimaryBranches should update the tenant-scoped primary mirror")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestSessionChangesetStoreTryMarkPRCreationQueued(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		rows       int64
		expectTrue bool
	}{
		{name: "queues available changeset", rows: 1, expectTrue: true},
		{name: "rejects in-flight changeset", rows: 0, expectTrue: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "test should create the database mock")
			defer mock.Close()
			mock.ExpectExec(`UPDATE session_changesets SET pr_creation_state = 'queued'.+WHERE org_id = .+ AND session_id = .+ AND id =`).
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnResult(pgxmock.NewResult("UPDATE", tt.rows))

			queued, err := NewSessionChangesetStore(mock).TryMarkPRCreationQueued(
				context.Background(), uuid.New(), uuid.New(), uuid.New(),
			)
			require.NoError(t, err, "queue CAS should complete without an error")
			require.Equal(t, tt.expectTrue, queued, "queue CAS should report whether it won")
			require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
		})
	}
}

func TestSessionChangesetStoreRecordPushedHeadUpdatesBothSHAFields(t *testing.T) {
	t.Parallel()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	defer mock.Close()
	mock.ExpectExec(`UPDATE session_changesets SET head_sha = .+ expected_remote_head_sha = .+ WHERE org_id = .+ AND session_id = .+ AND id =`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	err = NewSessionChangesetStore(mock).RecordPushedHead(context.Background(), uuid.New(), uuid.New(), uuid.New(), "head-sha")
	require.NoError(t, err, "successful platform push should update local and expected remote heads")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestSessionChangesetStoreListBySessionScopesAndOrders(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID := uuid.New(), uuid.New()
	changesetID := uuid.New()
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT .+ FROM session_changesets.+WHERE org_id = .+ AND session_id = .+ORDER BY order_index`).
		WithArgs(orgID, sessionID).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "is_primary", "order_index", "title", "summary", "status", "target_branch",
			"base_branch", "working_branch", "stacked_on_changeset_id", "head_sha", "worktree_path", "materialization_error", "created_at", "updated_at",
		}).AddRow(changesetID, true, 0, "Foundation", "Base work", "planned", "main", "main", nil, nil, nil, nil, nil, now, now))

	actual, err := NewSessionChangesetStore(mock).ListBySession(context.Background(), orgID, sessionID)
	require.NoError(t, err, "listing changesets should succeed")
	require.Equal(t, []models.ChangesetSummary{{
		ID: changesetID, IsPrimary: true, OrderIndex: 0, Title: "Foundation", Summary: "Base work",
		Status: models.ChangesetStatusPlanned, TargetBranch: "main", BaseBranch: "main", CreatedAt: now, UpdatedAt: now,
	}}, actual, "changesets should retain their stable order and complete summary")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestSessionChangesetStoreUpdateMetadataScopesByTenantAndParent(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	title := "API integration"
	mock.ExpectQuery(`UPDATE session_changesets SET.+WHERE org_id = .+ AND session_id = .+ AND id = .+RETURNING`).
		WithArgs(&title, (*string)(nil), orgID, sessionID, changesetID).
		WillReturnError(pgx.ErrNoRows)

	_, err = NewSessionChangesetStore(mock).UpdateMetadata(context.Background(), orgID, sessionID, changesetID, &title, nil)
	require.ErrorIs(t, err, pgx.ErrNoRows, "missing tenant-scoped changeset should remain distinguishable")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestSessionChangesetStoreCreateRetriesConcurrentOrderConflict(t *testing.T) {
	t.Parallel()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create database mock")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	query := `INSERT INTO session_changesets .+ RETURNING`
	args := []any{orgID, sessionID, "API", "Endpoints", (*uuid.UUID)(nil)}
	mock.ExpectQuery(query).WithArgs(args...).WillReturnError(&pgconn.PgError{
		Code: "23505", ConstraintName: "session_changesets_org_id_session_id_order_index_key",
	})
	mock.ExpectQuery(query).WithArgs(args...).WillReturnRows(pgxmock.NewRows([]string{
		"id", "org_id", "session_id", "is_primary", "order_index", "title", "summary",
		"status", "target_branch", "base_branch", "working_branch", "stacked_on_changeset_id",
		"head_sha", "expected_remote_head_sha", "base_head_sha", "worktree_path", "materialization_error", "materialized_diff",
		"restack_delta_kind", "restack_delta_summary", "restack_confirmation_required", "pr_creation_state", "pr_creation_error", "created_at", "updated_at",
	}).AddRow(
		changesetID, orgID, sessionID, false, 1, "API", "Endpoints", models.ChangesetStatusPlanned,
		"main", "main", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, false, models.PRCreationStateIdle, nil, now, now,
	))

	actual, err := NewSessionChangesetStore(mock).Create(context.Background(), orgID, sessionID, "API", "Endpoints", nil)
	require.NoError(t, err, "concurrent order allocation should retry")
	require.Equal(t, changesetID, actual.ID, "retry should return the created changeset")
	require.NoError(t, mock.ExpectationsWereMet(), "create should retry only the order uniqueness conflict")
}

func TestSessionChangesetStoreAcquireLease(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		returnRow bool
		expectErr error
	}{
		{name: "acquires materialized worktree", returnRow: true},
		{name: "reports active holder", expectErr: ErrChangesetLeaseHeld},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgx mock should initialize")
			defer mock.Close()

			orgID, sessionID, changesetID, holderID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			ttl := 2 * time.Minute
			rows := pgxmock.NewRows([]string{"changeset_id", "org_id", "session_id", "holder_id", "holder_type", "holder_label", "acquired_at", "heartbeat_at", "expires_at"})
			now := time.Now().UTC()
			if tt.returnRow {
				rows.AddRow(changesetID, orgID, sessionID, holderID, models.ChangesetLeaseTypeAgentTurn, "Tab 2", now, now, now.Add(ttl))
			}
			mock.ExpectQuery(`INSERT INTO session_changeset_leases`).WithArgs(
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
				pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			).WillReturnRows(rows)

			lease, err := NewSessionChangesetStore(mock).AcquireLease(context.Background(), orgID, sessionID, changesetID, holderID, models.ChangesetLeaseTypeAgentTurn, "Tab 2", ttl, true)
			if tt.expectErr != nil {
				require.ErrorIs(t, err, tt.expectErr, "lease contention should return the typed error")
			} else {
				require.NoError(t, err, "free worktree should be leased")
				require.Equal(t, holderID, lease.HolderID, "lease should belong to the requesting holder")
			}
			require.NoError(t, mock.ExpectationsWereMet(), "lease query should remain tenant scoped")
		})
	}
}

func TestSessionChangesetStoreRecordPublishedHeadPreservesTerminalStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		hasPR      bool
		wantStatus models.ChangesetStatus
	}{
		{name: "branch publication", hasPR: false, wantStatus: models.ChangesetStatusPublishedBranch},
		{name: "pull request publication", hasPR: true, wantStatus: models.ChangesetStatusPROpen},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgx mock should initialize")
			t.Cleanup(mock.Close)
			orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
			headSHA := "0123456789abcdef0123456789abcdef01234567"
			mock.ExpectExec(`UPDATE session_changesets SET head_sha[\s\S]+status = CASE WHEN status IN \('merged', 'abandoned'\) THEN status ELSE @status END`).
				WithArgs(pgx.NamedArgs{
					"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
					"head_sha": headSHA, "status": tt.wantStatus,
				}).
				WillReturnResult(pgxmock.NewResult("UPDATE", 1))

			err = NewSessionChangesetStore(mock).RecordPublishedHead(context.Background(), orgID, sessionID, changesetID, headSHA, tt.hasPR)
			require.NoError(t, err, "published-head checkpoint should succeed")
			require.NoError(t, mock.ExpectationsWereMet(), "published-head SQL should preserve merged and abandoned lifecycle states")
		})
	}
}

func TestSessionChangesetStoreImportRemoteHeadRequiresSafeCheckpointToReconcile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		localHeadSHA   string
		remoteAncestor bool
		returnedStatus models.ChangesetStatus
	}{
		{
			name:           "matching stored local and remote heads restore publication readiness",
			localHeadSHA:   strings.Repeat("a", 40),
			returnedStatus: models.ChangesetStatusPublishedBranch,
		},
		{
			name:           "divergent heads remain blocked for reconciliation",
			localHeadSHA:   strings.Repeat("b", 40),
			returnedStatus: models.ChangesetStatusExternalUpdateDetected,
		},
		{
			name:           "a checkpoint containing the remote head restores publication readiness",
			localHeadSHA:   strings.Repeat("b", 40),
			remoteAncestor: true,
			returnedStatus: models.ChangesetStatusPublishedBranch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgx mock should initialize")
			t.Cleanup(mock.Close)
			orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
			remoteHeadSHA := strings.Repeat("a", 40)
			mock.ExpectQuery(`UPDATE session_changesets SET[\s\S]+WHEN status IN \('materializing', 'needs_restack', 'restacking', 'restack_conflict', 'pr_open', 'merged', 'abandoned'\) THEN status[\s\S]+WHEN status = 'published_branch'[\s\S]+WHEN status = 'external_update_detected'[\s\S]+AND NOT EXISTS \([\s\S]+FROM pull_requests pr[\s\S]+pr\.org_id = @org_id AND pr\.session_id = @session_id[\s\S]+pr\.changeset_id = @changeset_id[\s\S]+AND @local_head_sha <> ''[\s\S]+head_sha = @local_head_sha[\s\S]+@local_head_sha = @remote_head_sha OR @remote_is_ancestor[\s\S]+THEN 'published_branch'[\s\S]+ELSE 'external_update_detected'[\s\S]+WHERE org_id = @org_id AND session_id = @session_id AND id = @changeset_id`).
				WithArgs(pgx.NamedArgs{
					"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID,
					"remote_head_sha": remoteHeadSHA, "local_head_sha": tt.localHeadSHA,
					"remote_is_ancestor": tt.remoteAncestor,
				}).
				WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow(tt.returnedStatus))

			status, err := NewSessionChangesetStore(mock).ImportRemoteHead(
				context.Background(), orgID, sessionID, changesetID, remoteHeadSHA, tt.localHeadSHA, tt.remoteAncestor,
			)
			require.NoError(t, err, "remote-head import should return the reconciled lifecycle state")
			require.Equal(t, tt.returnedStatus, status, "remote-head import should surface the persisted lifecycle state")
			require.NoError(t, mock.ExpectationsWereMet(), "remote-head reconciliation should remain tenant scoped and require a safe local checkpoint")
		})
	}
}

func TestSessionChangesetStoreRestorePROpenAfterExternalUpdateRequiresExistingPR(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgx mock should initialize")
	t.Cleanup(mock.Close)
	orgID, sessionID, changesetID := uuid.New(), uuid.New(), uuid.New()
	mock.ExpectExec(`UPDATE session_changesets[\s\S]+SET status = 'pr_open'[\s\S]+status = 'external_update_detected'[\s\S]+EXISTS \([\s\S]+FROM pull_requests pr[\s\S]+pr\.org_id = @org_id AND pr\.session_id = @session_id[\s\S]+pr\.changeset_id = @changeset_id`).
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "changeset_id": changesetID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	err = NewSessionChangesetStore(mock).RestorePROpenAfterExternalUpdate(context.Background(), orgID, sessionID, changesetID)

	require.NoError(t, err, "verified PR metadata reconciliation should restore the open-PR lifecycle state")
	require.NoError(t, mock.ExpectationsWereMet(), "PR-state restoration should remain tenant scoped and require an existing PR")
}

func TestSessionChangesetStoreRecordLocalHeadMarksDescendantsStale(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgx mock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE session_changesets SET head_sha`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec(`WITH RECURSIVE descendants`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectCommit()

	err = NewSessionChangesetStore(mock).RecordLocalHead(context.Background(), uuid.New(), uuid.New(), uuid.New(), strings.Repeat("a", 40), "diff")
	require.NoError(t, err, "recording a lower pull request head should invalidate all descendants atomically")
	require.NoError(t, mock.ExpectationsWereMet(), "head recording should update the target and recursive descendants in one transaction")
}
