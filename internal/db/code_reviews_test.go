package db

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestCodeReviewStore_ResolvePolicyUsesOrganizationPolicy(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	policyID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	config := models.DefaultCodeReviewPolicyConfig()
	config.ReviewInstructions = "historic review guidance"
	config.AutomatedApprovalPolicy = "historic approval guidance"
	config.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
	descriptionPolicy, riskPolicy, agentRoster := mustCodeReviewPolicyJSON(t, config)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("FROM code_review_policies").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy",
			"description_policy", "risk_policy", "agent_roster", "inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}).AddRow(policyID, orgID, nil, true, 3, config.Enabled, config.ApprovalMode, config.ReviewInstructions, config.AutomatedApprovalPolicy, descriptionPolicy, riskPolicy, agentRoster, config.InlineCommentLimit, &userID, now, []byte("{}"), []byte("{}"), nil, nil, nil))

	resolved, err := NewCodeReviewStore(mock).ResolvePolicy(context.Background(), orgID)

	require.NoError(t, err, "ResolvePolicy should load active code review policy")
	require.Equal(t, "organization", resolved.Source, "the active organization policy should apply to every repository")
	require.NotNil(t, resolved.Policy, "resolved policy should include the backing record")
	require.Equal(t, 3, resolved.Policy.Version, "resolved policy should scan version")
	require.Equal(t, models.CodeReviewApprovalModeApproveAcceptable, resolved.Config.ApprovalMode, "resolved config should include approval mode")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ResolvePolicyUsesDefaultWhenMissing(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("FROM code_review_policies").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy",
			"description_policy", "risk_policy", "agent_roster", "inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}))

	resolved, err := NewCodeReviewStore(mock).ResolvePolicy(context.Background(), orgID)

	require.NoError(t, err, "ResolvePolicy should not error when no policy exists")
	require.Equal(t, "default", resolved.Source, "missing policy should use built-in defaults")
	require.Nil(t, resolved.Policy, "default policy should not pretend to have a DB record")
	require.Equal(t, models.DefaultCodeReviewPolicyConfig(), resolved.Config, "default resolved config should match built-in policy")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_GetPolicyByID(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	policyID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	config := models.DefaultCodeReviewPolicyConfig()
	config.ReviewInstructions = "historic review guidance"
	config.AutomatedApprovalPolicy = "historic approval guidance"
	descriptionPolicy, riskPolicy, agentRoster := mustCodeReviewPolicyJSON(t, config)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("WHERE org_id = @org_id").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy",
			"description_policy", "risk_policy", "agent_roster", "inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}).AddRow(policyID, orgID, &repoID, true, 2, config.Enabled, config.ApprovalMode, config.ReviewInstructions, config.AutomatedApprovalPolicy, descriptionPolicy, riskPolicy, agentRoster, config.InlineCommentLimit, &userID, now, []byte("{}"), []byte("{}"), nil, nil, nil))

	record, err := NewCodeReviewStore(mock).GetPolicyByID(context.Background(), orgID, policyID)

	require.NoError(t, err, "GetPolicyByID should load captured policy version")
	require.Equal(t, policyID, record.ID, "GetPolicyByID should return requested policy")
	require.Equal(t, config.ReviewInstructions, record.ReviewInstructions, "GetPolicyByID should return captured historic review instructions")
	require.Equal(t, config.AutomatedApprovalPolicy, record.AutomatedApprovalPolicy, "GetPolicyByID should return captured historic approval policy")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_SavePolicyVersionsInsertOnly(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	policyID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	config := models.DefaultCodeReviewPolicyConfig()
	config.ReviewInstructions = "new review guidance"
	config.AutomatedApprovalPolicy = "new approval guidance"
	descriptionPolicy, riskPolicy, agentRoster := mustCodeReviewPolicyJSON(t, config)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("pg_advisory_xact_lock").
		WithArgs("code_review_policy:" + orgID.String()).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT COALESCE").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(4))
	mock.ExpectQuery("FROM code_review_policies").WithArgs(pgxmock.AnyArg()).WillReturnRows(pgxmock.NewRows([]string{"id"}))
	mock.ExpectQuery("repository_id IS NOT NULL AND active").WithArgs(orgID).WillReturnRows(pgxmock.NewRows([]string{"id"}))
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy_publication:" + orgID.String()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectExec("UPDATE code_review_policies").WithArgs(orgID, (*uuid.UUID)(nil)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("INSERT INTO code_review_policies").
		WithArgs(
			orgID, (*uuid.UUID)(nil), true, 5, config.Enabled, config.ApprovalMode,
			config.ReviewInstructions, config.AutomatedApprovalPolicy,
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			nil, (*uuid.UUID)(nil), (*models.CodeReviewRepositoryPolicyChangeKind)(nil),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy",
			"description_policy", "risk_policy", "agent_roster", "inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}).AddRow(policyID, orgID, nil, true, 4, config.Enabled, config.ApprovalMode, config.ReviewInstructions, config.AutomatedApprovalPolicy, descriptionPolicy, riskPolicy, agentRoster, config.InlineCommentLimit, &userID, now, []byte("{}"), []byte("{}"), nil, nil, nil))
	mock.ExpectCommit()

	var logOutput bytes.Buffer
	store := NewCodeReviewStore(mock)
	store.SetLogger(zerolog.New(&logOutput))
	record, err := store.SavePolicy(context.Background(), orgID, config, &userID)

	require.NoError(t, err, "SavePolicy should insert a new active version")
	require.Equal(t, 4, record.Version, "SavePolicy should increment the organization policy version")
	require.Equal(t, policyID, record.ID, "SavePolicy should return inserted policy")
	require.Equal(t, config.ReviewInstructions, record.ReviewInstructions, "SavePolicy should persist the complete review instructions in the new version")
	require.Equal(t, config.AutomatedApprovalPolicy, record.AutomatedApprovalPolicy, "SavePolicy should persist the complete approval policy in the new version")
	require.Contains(t, logOutput.String(), `"review_instructions_runes":19`, "policy logs should record review-instruction rune count")
	require.Contains(t, logOutput.String(), `"automated_approval_policy_runes":21`, "policy logs should record approval-policy rune count")
	require.NotContains(t, logOutput.String(), config.ReviewInstructions, "policy logs should never contain review-instruction text")
	require.NotContains(t, logOutput.String(), config.AutomatedApprovalPolicy, "policy logs should never contain approval-policy text")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListPolicyVersionsScopesAndPaginatesHistory(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	now := time.Date(2026, 8, 18, 18, 0, 0, 0, time.UTC)
	beforeVersion := 9
	config := models.DefaultCodeReviewPolicyConfig()
	descriptionPolicy, riskPolicy, agentRoster := mustCodeReviewPolicyJSON(t, config)
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("(?s)FROM code_review_policies.+WHERE org_id = .+repository_id IS NULL.+version < .+ORDER BY version DESC LIMIT 2").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "before_version": beforeVersion}).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy", "description_policy", "risk_policy", "agent_roster",
			"inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}).AddRow(uuid.New(), orgID, nil, false, 8, config.Enabled, config.ApprovalMode,
			config.ReviewInstructions, config.AutomatedApprovalPolicy, descriptionPolicy, riskPolicy, agentRoster,
			config.InlineCommentLimit, nil, now, []byte("{}"), []byte("{}"), nil, nil, nil))

	versions, err := NewCodeReviewStore(mock).ListPolicyVersions(context.Background(), orgID, &beforeVersion, 2)

	require.NoError(t, err, "listing policy versions should succeed")
	require.Len(t, versions, 1, "listing should return the matching historical version")
	require.Equal(t, 8, versions[0].Version, "listing should preserve the stored policy version")
	require.Equal(t, orgID, versions[0].OrgID, "listing should return only the requested organization")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_RunWithGitHubPublicationLock(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	lockKey := "code_review_status_comment:" + orgID.String() + ":" + pullRequestID.String()
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout").
		WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("SET LOCAL statement_timeout").
		WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("SET LOCAL idle_in_transaction_session_timeout").
		WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("SELECT pg_advisory_xact_lock").
		WithArgs(pgx.NamedArgs{"lock_key": lockKey}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectCommit()

	called := false
	err = NewCodeReviewStore(mock).RunWithGitHubPublicationLock(context.Background(), orgID, pullRequestID, func(lockCtx context.Context, lockDB DBTX) error {
		require.NotNil(t, lockDB, "GitHub publication lock should expose its transaction-bound database handle")
		deadline, ok := lockCtx.Deadline()
		require.True(t, ok, "GitHub publication lock should bound its callback duration")
		require.LessOrEqual(t, time.Until(deadline), codeReviewPublicationLockTimeout, "GitHub publication lock deadline should not exceed its cap")
		called = true
		return nil
	})

	require.NoError(t, err, "GitHub publication lock should commit after the protected operation")
	require.True(t, called, "GitHub publication lock should execute the protected operation")
	require.NoError(t, mock.ExpectationsWereMet(), "GitHub publication lock should use one transaction-scoped advisory lock")
}

func TestCodeReviewStore_RunWithGitHubPublicationLockRetriesBusyWait(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	orgID, pullRequestID := uuid.New(), uuid.New()
	mock.ExpectBegin()
	for _, setting := range []string{"lock_timeout", "statement_timeout", "idle_in_transaction_session_timeout"} {
		mock.ExpectExec("SET LOCAL " + setting).WillReturnResult(pgxmock.NewResult("SET", 0))
	}
	mock.ExpectExec("SELECT pg_advisory_xact_lock").
		WithArgs(pgx.NamedArgs{"lock_key": "code_review_status_comment:" + orgID.String() + ":" + pullRequestID.String()}).
		WillReturnError(&pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"})
	mock.ExpectRollback()

	err = NewCodeReviewStore(mock).RunWithGitHubPublicationLock(context.Background(), orgID, pullRequestID, func(context.Context, DBTX) error {
		t.Error("publication callback should not run without the PR lock")
		return nil
	})
	require.ErrorIs(t, err, ErrCodeReviewPublicationLockBusy, "lock contention should be distinguishable from a publication failure")
	require.NoError(t, mock.ExpectationsWereMet(), "busy publication should roll back its transaction")
}

func TestCodeReviewStore_RunWithGitHubPublicationLockRetriesCallbackLockTimeout(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	orgID, pullRequestID := uuid.New(), uuid.New()
	mock.ExpectBegin()
	for _, setting := range []string{"lock_timeout", "statement_timeout", "idle_in_transaction_session_timeout"} {
		mock.ExpectExec("SET LOCAL " + setting).WillReturnResult(pgxmock.NewResult("SET", 0))
	}
	mock.ExpectExec("SELECT pg_advisory_xact_lock").
		WithArgs(pgx.NamedArgs{"lock_key": "code_review_status_comment:" + orgID.String() + ":" + pullRequestID.String()}).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectRollback()
	lockErr := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	err = NewCodeReviewStore(mock).RunWithGitHubPublicationLock(context.Background(), orgID, pullRequestID, func(context.Context, DBTX) error {
		return fmt.Errorf("update publication receipt: %w", lockErr)
	})
	require.ErrorIs(t, err, ErrCodeReviewPublicationLockBusy, "callback row-lock contention should retry without consuming an attempt")
	require.NoError(t, mock.ExpectationsWereMet(), "callback lock timeout should roll back its transaction")
}

func TestCodeReviewStore_CreatePromptRecordPreservesEffectivePrompt(t *testing.T) {
	t.Parallel()
	orgID, sessionID, recordID := uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	content := "/review\n\n<organization_review_instructions>\ncaptured guidance\n</organization_review_instructions>"
	metadata := json.RawMessage(`{"policy_version":3}`)
	record := &models.CodeReviewPromptRecord{OrgID: orgID, SessionID: sessionID, RecordKey: "prompts/reviewer", Role: "reviewer", AgentProvider: "codex", Content: content, Metadata: metadata}
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("INSERT INTO code_review_prompt_records").WithArgs(
		orgID, sessionID, record.RecordKey, record.Role, record.AgentProvider, content, metadata,
	).WillReturnRows(pgxmock.NewRows([]string{"id", "org_id", "session_id", "record_key", "role", "agent_provider", "content", "metadata", "created_at"}).
		AddRow(recordID, orgID, sessionID, record.RecordKey, record.Role, record.AgentProvider, content, metadata, now))

	err = NewCodeReviewStore(mock).CreatePromptRecord(context.Background(), record)

	require.NoError(t, err, "CreatePromptRecord should persist the exact effective prompt")
	require.Equal(t, recordID, record.ID, "CreatePromptRecord should return the persisted record identity")
	require.Equal(t, content, record.Content, "prompt record should preserve captured instructions byte-for-byte")
	require.Equal(t, metadata, record.Metadata, "prompt record should preserve captured policy-version metadata")
	require.NoError(t, mock.ExpectationsWereMet(), "all prompt record expectations should be met")
}

func TestCodeReviewStore_GetPromptRecordByKeyFiltersByOrg(t *testing.T) {
	t.Parallel()

	orgID, sessionID, recordID := uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	recordKey := "code-review-prompts/session/head/visual-evidence-v1"
	metadata := json.RawMessage(`{"version":1}`)
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("SELECT .+ FROM code_review_prompt_records").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "record_key": recordKey}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "org_id", "session_id", "record_key", "role", "agent_provider", "content", "metadata", "created_at"}).
			AddRow(recordID, orgID, sessionID, recordKey, "visual_evidence", "", "captured 2 images", metadata, now))

	record, err := NewCodeReviewStore(mock).GetPromptRecordByKey(context.Background(), orgID, recordKey)

	require.NoError(t, err, "GetPromptRecordByKey should load the immutable evidence checkpoint")
	require.Equal(t, models.CodeReviewPromptRecord{
		ID: recordID, OrgID: orgID, SessionID: sessionID, RecordKey: recordKey, Role: "visual_evidence",
		Content: "captured 2 images", Metadata: metadata, CreatedAt: now,
	}, record, "GetPromptRecordByKey should return the exact org-scoped record")
	require.NoError(t, mock.ExpectationsWereMet(), "prompt-record lookup should include the tenant boundary")
}

func TestCodeReviewStore_CreatePromptRecordIfAbsent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		conflict        bool
		expectedCreated bool
	}{
		{name: "creates the first immutable record", expectedCreated: true},
		{name: "restores the winner after a conflict", conflict: true, expectedCreated: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID, sessionID, recordID := uuid.New(), uuid.New(), uuid.New()
			now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
			recordKey := "code-review-prompts/session/head/visual-evidence-v1"
			metadata := json.RawMessage(`{"version":1}`)
			record := &models.CodeReviewPromptRecord{
				OrgID: orgID, SessionID: sessionID, RecordKey: recordKey, Role: "visual_evidence",
				Content: "captured 1 image", Metadata: metadata,
			}
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()
			insertRows := pgxmock.NewRows([]string{"id", "org_id", "session_id", "record_key", "role", "agent_provider", "content", "metadata", "created_at"})
			if !tt.conflict {
				insertRows.AddRow(recordID, orgID, sessionID, recordKey, "visual_evidence", "", record.Content, metadata, now)
			}
			mock.ExpectQuery("INSERT INTO code_review_prompt_records").
				WithArgs(orgID, sessionID, recordKey, "visual_evidence", "", record.Content, metadata).
				WillReturnRows(insertRows)
			if tt.conflict {
				mock.ExpectQuery("SELECT .+ FROM code_review_prompt_records").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "record_key": recordKey}).
					WillReturnRows(pgxmock.NewRows([]string{"id", "org_id", "session_id", "record_key", "role", "agent_provider", "content", "metadata", "created_at"}).
						AddRow(recordID, orgID, sessionID, recordKey, "visual_evidence", "", "winner content", metadata, now))
			}

			created, err := NewCodeReviewStore(mock).CreatePromptRecordIfAbsent(context.Background(), record)

			require.NoError(t, err, "CreatePromptRecordIfAbsent should preserve one immutable winner")
			require.Equal(t, tt.expectedCreated, created, "CreatePromptRecordIfAbsent should report whether this call inserted the record")
			require.Equal(t, recordID, record.ID, "CreatePromptRecordIfAbsent should return the persisted record identity")
			if tt.conflict {
				require.Equal(t, "winner content", record.Content, "a conflicting capture should restore rather than overwrite the first snapshot")
			}
			require.NoError(t, mock.ExpectationsWereMet(), "immutable prompt-record expectations should be met")
		})
	}
}

func TestCodeReviewStore_GetActiveGitHubTriggerFiltersByOrgAndRepo(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	triggerID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("FROM code_review_github_trigger_settings").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(codeReviewGitHubTriggerColumns()).AddRow(
			triggerID, orgID, repoID, int64(123), true, 2, "143-code-reviewer", "143 Code Reviewer", int64(143), "pull", &userID, now,
		))

	setting, err := NewCodeReviewStore(mock).GetActiveGitHubTrigger(context.Background(), orgID, repoID)

	require.NoError(t, err, "GetActiveGitHubTrigger should load active trigger settings")
	require.Equal(t, triggerID, setting.ID, "GetActiveGitHubTrigger should return the matching trigger")
	require.Equal(t, repoID, setting.RepositoryID, "GetActiveGitHubTrigger should scope by repository")
	require.Equal(t, "143-code-reviewer", setting.TeamSlug, "GetActiveGitHubTrigger should scan team slug")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListActiveGitHubTriggersFiltersByOrg(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	triggerID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("FROM code_review_github_trigger_settings").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(codeReviewGitHubTriggerColumns()).AddRow(
			triggerID, orgID, repoID, int64(123), true, 2, "143-code-reviewer", "143 Code Reviewer", int64(143), "pull", &userID, now,
		))

	settings, err := NewCodeReviewStore(mock).ListActiveGitHubTriggers(context.Background(), orgID)

	require.NoError(t, err, "ListActiveGitHubTriggers should load active settings for the organization")
	require.Equal(t, []models.CodeReviewGitHubTriggerSetting{{
		ID: triggerID, OrgID: orgID, RepositoryID: repoID, InstallationID: 123, Active: true, Version: 2,
		TeamSlug: "143-code-reviewer", TeamName: "143 Code Reviewer", TeamID: 143,
		RepoPermission: models.CodeReviewGitHubTriggerRepoPermissionPull, CreatedByUserID: &userID, CreatedAt: now,
	}}, settings, "ListActiveGitHubTriggers should return the exact org-scoped settings")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_SaveGitHubTriggerVersionsInsertOnly(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	triggerID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(3))
	mock.ExpectExec("UPDATE code_review_github_trigger_settings").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("INSERT INTO code_review_github_trigger_settings").
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows(codeReviewGitHubTriggerColumns()).AddRow(
			triggerID, orgID, repoID, int64(123), true, 3, "143-code-reviewer", "143 Code Reviewer", int64(143), "pull", &userID, now,
		))
	mock.ExpectCommit()

	setting, err := NewCodeReviewStore(mock).SaveGitHubTrigger(context.Background(), orgID, SaveCodeReviewGitHubTriggerParams{
		RepositoryID:    repoID,
		InstallationID:  123,
		TeamSlug:        "143-code-reviewer",
		TeamName:        "143 Code Reviewer",
		TeamID:          143,
		RepoPermission:  "pull",
		CreatedByUserID: &userID,
	})

	require.NoError(t, err, "SaveGitHubTrigger should insert a new active version")
	require.Equal(t, 3, setting.Version, "SaveGitHubTrigger should increment from the current scope max version")
	require.Equal(t, models.CodeReviewGitHubTriggerRepoPermissionPull, setting.RepoPermission, "SaveGitHubTrigger should persist pull access")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_DeactivateGitHubTriggerWritesInactiveVersion(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	triggerID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(4))
	mock.ExpectQuery("UPDATE code_review_github_trigger_settings").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(codeReviewGitHubTriggerColumns()).AddRow(
			triggerID, orgID, repoID, int64(123), false, 3, "143-code-reviewer", "143 Code Reviewer", int64(143), "pull", &userID, now,
		))
	mock.ExpectExec("INSERT INTO code_review_github_trigger_settings").
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(),
		).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectCommit()

	err = NewCodeReviewStore(mock).DeactivateGitHubTrigger(context.Background(), orgID, repoID, &userID)

	require.NoError(t, err, "DeactivateGitHubTrigger should write an inactive tombstone version")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_CreateSessionMetadataReusesOutputKey(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	repoID := uuid.New()
	prID := uuid.New()
	policyID := uuid.New()
	metadataID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO code_review_session_metadata")).
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
		}).AddRow(metadataID, orgID, sessionID, repoID, prID, policyID, "base", "head", true, models.CodeReviewTriggerSourceAppReviewer, models.CodeReviewSessionStatusQueued, nil, nil, nil, nil, nil, false, nil, nil, false, nil, "pr:head:policy", nil, nil, nil, nil, nil, nil, now))

	metadata := &models.CodeReviewSessionMetadata{
		OrgID:           orgID,
		SessionID:       sessionID,
		RepositoryID:    repoID,
		PullRequestID:   prID,
		PolicyID:        policyID,
		BaseSHA:         "base",
		HeadSHA:         "head",
		FromFork:        true,
		TriggerSource:   models.CodeReviewTriggerSourceAppReviewer,
		Status:          models.CodeReviewSessionStatusQueued,
		ReviewOutputKey: "pr:head:policy",
	}

	err = NewCodeReviewStore(mock).CreateSessionMetadata(context.Background(), metadata)

	require.NoError(t, err, "CreateSessionMetadata should upsert by stable output key")
	require.Equal(t, metadataID, metadata.ID, "CreateSessionMetadata should scan metadata id")
	require.True(t, metadata.FromFork, "CreateSessionMetadata should persist fork source evidence")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_CreateSessionMetadataClassifiesActiveHeadConflict(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	insertArgs := make([]any, 27)
	for index := range insertArgs {
		insertArgs[index] = pgxmock.AnyArg()
	}
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO code_review_session_metadata")).
		WithArgs(insertArgs...).
		WillReturnError(&pgconn.PgError{
			Code:           "23505",
			ConstraintName: codeReviewActiveHeadConstraint,
			Message:        "duplicate key value violates unique constraint",
		})
	metadata := &models.CodeReviewSessionMetadata{
		OrgID:           uuid.New(),
		SessionID:       uuid.New(),
		RepositoryID:    uuid.New(),
		PullRequestID:   uuid.New(),
		PolicyID:        uuid.New(),
		BaseSHA:         "base",
		HeadSHA:         "head",
		TriggerSource:   models.CodeReviewTriggerSourceAppReviewer,
		Status:          models.CodeReviewSessionStatusQueued,
		ReviewOutputKey: "delivery-specific-output",
	}

	err = NewCodeReviewStore(mock).CreateSessionMetadata(context.Background(), metadata)

	require.ErrorIs(t, err, ErrCodeReviewActiveHeadConflict, "active-head uniqueness races should be classified for lifecycle deferral")
	require.NoError(t, mock.ExpectationsWereMet(), "metadata insert should be attempted once")
}

func TestCodeReviewStore_SetWaitingForGitHubPersistsOperationalState(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	jobID := uuid.New()
	retryAt := time.Date(2026, 7, 21, 23, 45, 0, 0, time.UTC)
	lastErrorAt := retryAt.Add(-time.Minute)
	phase := models.CodeReviewPhaseWaitingGitHub
	statusCode := models.CodeReviewStatusCodeGitHubRateLimited
	message := "GitHub is rate-limited. The review will resume automatically when the limit resets."
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	jobError := "GitHub rate limited"
	mock.ExpectQuery("(?s)WITH scheduled_retry AS MATERIALIZED.*FROM jobs.*job_type = 'run_code_review'.*payload->>'session_id'.*status = 'pending'.*run_at = @retry_at.*last_error = @job_error.*FOR UPDATE.*UPDATE code_review_session_metadata.*phase = 'waiting_for_github'.*WHERE org_id = @org_id.*session_id = @session_id.*EXISTS \\(SELECT 1 FROM scheduled_retry\\)").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "job_id": jobID, "retry_at": retryAt, "job_error": jobError, "status_message": message, "status_code": models.CodeReviewStatusCodeGitHubRateLimited}).
		WillReturnRows(codeReviewMetadataRowsForTest().AddRow(
			uuid.New(), orgID, sessionID, uuid.New(), uuid.New(), uuid.New(),
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer,
			models.CodeReviewSessionStatusRunning, &phase, &statusCode, &message, &retryAt, &lastErrorAt, true,
			nil, nil, false, nil, "output", nil, nil, nil, nil, nil, nil, retryAt,
		))

	metadata, err := NewCodeReviewStore(mock).SetWaitingForGitHub(context.Background(), orgID, sessionID, jobID, retryAt, jobError, message)

	require.NoError(t, err, "rate-limit wait should persist")
	require.Equal(t, &phase, metadata.Phase, "wait should expose the GitHub wait phase")
	require.Equal(t, &retryAt, metadata.RetryAt, "wait should expose the worker retry time")
	require.True(t, metadata.RetryableFailure, "wait should remain eligible if automatic retries later exhaust")
	require.NoError(t, mock.ExpectationsWereMet(), "wait update should stay org and session scoped")
}

func TestCodeReviewStore_SetWaitingForGitHubRejectsStaleRetryTransition(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	jobID := uuid.New()
	retryAt := time.Date(2026, 9, 15, 12, 5, 0, 0, time.UTC)
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("(?s)WITH scheduled_retry AS MATERIALIZED.*status = 'pending'.*run_at = @retry_at.*FOR UPDATE.*UPDATE code_review_session_metadata").
		WithArgs(pgx.NamedArgs{
			"org_id": orgID, "session_id": sessionID, "job_id": jobID, "retry_at": retryAt,
			"job_error": "old throttle", "status_message": "waiting", "status_code": models.CodeReviewStatusCodeGitHubRateLimited,
		}).
		WillReturnRows(codeReviewMetadataRowsForTest())

	_, err = NewCodeReviewStore(mock).SetWaitingForGitHub(context.Background(), orgID, sessionID, jobID, retryAt, "old throttle", "waiting")

	require.ErrorIs(t, err, pgx.ErrNoRows, "a hook delayed past the exact pending transition must not overwrite newer review state")
	require.NoError(t, mock.ExpectationsWereMet(), "stale wait update should use the atomic job-row fence")
}

func TestCodeReviewStore_SetProvisionalReviewBody(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	now := time.Date(2026, 8, 5, 18, 0, 0, 0, time.UTC)
	body := "Stable policy blockers were found."
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("(?s)UPDATE code_review_session_metadata.*final_review_body = @body.*status IN \\('queued', 'running'\\)").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "body": body}).
		WillReturnRows(codeReviewMetadataRowsForTest().AddRow(
			uuid.New(), orgID, sessionID, uuid.New(), uuid.New(), uuid.New(),
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer,
			models.CodeReviewSessionStatusRunning, nil, nil, nil, nil, nil, false,
			nil, nil, false, nil, "output", nil, nil, nil, &body, nil, nil, now,
		))

	metadata, err := NewCodeReviewStore(mock).SetProvisionalReviewBody(context.Background(), orgID, sessionID, "  "+body+"  ")

	require.NoError(t, err, "running review should persist a provisional rolling-comment body")
	require.Equal(t, &body, metadata.FinalReviewBody, "provisional body should be durable until the terminal body replaces it")
	require.NoError(t, mock.ExpectationsWereMet(), "provisional update should remain org and session scoped")
}

func TestCodeReviewStore_SetProvisionalReviewBodyReportsNoRunningReview(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("(?s)UPDATE code_review_session_metadata.*final_review_body = @body").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "body": "blockers"}).
		WillReturnRows(codeReviewMetadataRowsForTest())

	_, err = NewCodeReviewStore(mock).SetProvisionalReviewBody(context.Background(), orgID, sessionID, "blockers")

	require.ErrorIs(t, err, pgx.ErrNoRows, "a session that left queued or running should be reported so callers can skip best-effort publication")
	require.NoError(t, mock.ExpectationsWereMet(), "provisional update should remain org and session scoped")
}

func TestCodeReviewStore_HasPriorDeterministicEarlyStop(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	pullRequestID := uuid.New()
	sessionID := uuid.New()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("(?s)SELECT EXISTS.*prior.org_id = @org_id.*prior.pull_request_id = @pull_request_id.*prior.session_id <> @session_id.*prior.head_sha = @head_sha.*code_review_agent_results").
		WithArgs(pgx.NamedArgs{
			"org_id": orgID, "pull_request_id": pullRequestID, "session_id": sessionID, "head_sha": "head",
			"stable_reason_codes": models.CodeReviewStableDeterministicRiskReasonStrings(),
		}).
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))

	exists, err := NewCodeReviewStore(mock).HasPriorDeterministicEarlyStop(context.Background(), orgID, pullRequestID, sessionID, " head ")

	require.NoError(t, err, "prior early-stop lookup should succeed")
	require.True(t, exists, "prior same-head early stop should let an explicit rerequest run the full review")
	require.NoError(t, mock.ExpectationsWereMet(), "early-stop lookup should remain org, pull request, session, and head scoped")
}

func TestCodeReviewStore_MarkSupersededByUsesRetryableFailureCAS(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	replacementID := uuid.New()
	now := time.Now().UTC()
	statusMessage := "A replacement attempt was started for this review."
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery("(?s)UPDATE code_review_session_metadata.*superseded_by_session_id = @replacement_session_id.*status = 'failed'.*retryable_failure = true.*superseded_by_session_id IS NULL").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID, "replacement_session_id": replacementID}).
		WillReturnRows(codeReviewMetadataRowsForTest().AddRow(
			uuid.New(), orgID, sessionID, uuid.New(), uuid.New(), uuid.New(),
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer,
			models.CodeReviewSessionStatusFailed, nil, nil, &statusMessage, nil, &now, true,
			nil, nil, false, &replacementID, "output", nil, nil, nil, nil, nil, &now, now,
		))

	metadata, err := NewCodeReviewStore(mock).MarkSupersededBy(context.Background(), orgID, sessionID, replacementID)

	require.NoError(t, err, "eligible failed attempt should link to its replacement")
	require.Equal(t, &replacementID, metadata.SupersededBySessionID, "supersession CAS should return the replacement link")
	require.Equal(t, &statusMessage, metadata.StatusMessage, "superseded attempt should stop instructing operators to retry it")
	require.NoError(t, mock.ExpectationsWereMet(), "supersession CAS should enforce org and retry eligibility")
}

func codeReviewMetadataRowsForTest() *pgxmock.Rows {
	return pgxmock.NewRows([]string{
		"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
		"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message",
		"retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale", "superseded_by_session_id",
		"review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body",
		"failure_reason", "completed_at", "created_at",
	})
}

func codeReviewStaleMetadataRowForTest(orgID, pullRequestID, sessionID uuid.UUID, headSHA string, now time.Time) []any {
	return []any{
		uuid.New(), orgID, sessionID, uuid.New(), pullRequestID, uuid.New(),
		"base", headSHA, false, models.CodeReviewTriggerSourceAppReviewer,
		models.CodeReviewSessionStatusStale, nil, nil, nil, nil, nil, false,
		nil, nil, true, nil, "output-" + sessionID.String(), nil, nil, nil, nil, nil, &now, now,
	}
}

// TestCodeReviewStore_CompleteReviewPublishesUpdate verifies the store fans a
// lifecycle event out to the org-scoped SSE stream after a status transition,
// so the live code reviews list refreshes. miniredis-backed, mirroring the
// SessionStore publish tests.
func TestCodeReviewStore_CompleteReviewPublishesUpdate(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	metadataID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	decisionApproved := models.CodeReviewDecisionApproved
	acceptableTrue := true
	finalBody := "final review body"
	completedAt := now

	mr := miniredis.RunT(t)
	client := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), nil)
	require.NotNil(t, client, "Redis client should initialize against miniredis")
	streams := cache.NewCodeReviewStreams(client, zerolog.Nop())
	sub, err := streams.Subscribe(orgID)
	require.NoError(t, err, "subscribe should succeed against miniredis")
	defer sub.Close()

	mock.ExpectQuery(`(?s)UPDATE code_review_session_metadata.*size_limit_override_applied = @size_limit_override_applied.*WHERE org_id = @org_id.*AND session_id = @session_id`).
		WithArgs(
			pgx.NamedArgs{
				"org_id":                      orgID,
				"session_id":                  sessionID,
				"decision":                    decisionApproved,
				"acceptable":                  acceptableTrue,
				"github_review_id":            (*int64)(nil),
				"github_review_url":           (*string)(nil),
				"final_review_body":           finalBody,
				"additions":                   (*int)(nil),
				"deletions":                   (*int)(nil),
				"risk_reason_details":         []byte("[]"),
				"size_limit_override_applied": false,
			},
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
		}).AddRow(
			metadataID, orgID, sessionID, uuid.New(), uuid.New(), uuid.New(),
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer, models.CodeReviewSessionStatusCompleted, nil, nil, nil, nil, nil, false, &decisionApproved, &acceptableTrue, false,
			nil, "pr:head:policy", nil, nil, nil, &finalBody, nil, &completedAt, now,
		))

	store := NewCodeReviewStore(mock)
	store.SetStreams(streams)
	store.SetLogger(zerolog.Nop())

	_, err = store.CompleteReview(context.Background(), orgID, CompleteCodeReviewParams{
		SessionID:       sessionID,
		Decision:        models.CodeReviewDecisionApproved,
		Acceptable:      true,
		FinalReviewBody: "final review body",
	})
	require.NoError(t, err, "CompleteReview should persist the completed transition")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")

	require.Eventually(t, func() bool {
		select {
		case event := <-sub.C:
			return event.SessionID != nil && *event.SessionID == sessionID && event.Status == models.CodeReviewSessionStatusCompleted
		default:
			return false
		}
	}, 2*time.Second, 20*time.Millisecond, "CompleteReview should publish a code review update event to subscribers")
}

func TestCodeReviewStore_FirstSandboxStartedAt(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, time.September, 23, 17, 58, 0, 0, time.UTC)
	started := time.Date(2026, time.September, 23, 18, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		started  *time.Time
		wantTime *time.Time
	}{
		{name: "sandbox started", started: &started, wantTime: &started},
		{name: "deterministic review never started a sandbox", started: nil, wantTime: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "create a fresh review timing database mock")
			defer mock.Close()
			orgID, sessionID := uuid.New(), uuid.New()
			mock.ExpectQuery(`SELECT MIN\(created_at\)\s+FROM container_usage_events\s+WHERE org_id = \$1 AND session_id = \$2\s+AND created_at >= \$3`).WithArgs(orgID, sessionID, created).
				WillReturnRows(pgxmock.NewRows([]string{"min"}).AddRow(tt.started))
			actual, err := NewCodeReviewStore(mock).FirstSandboxStartedAt(context.Background(), orgID, sessionID, created)
			require.NoError(t, err, "review timing query should return the tenant's first sandbox start")
			require.Equal(t, tt.wantTime, actual, "review timing should preserve the exact first sandbox start or its absence")
			require.NoError(t, mock.ExpectationsWereMet(), "review timing query should filter by organization, session and review creation")
		})
	}
}

func TestCodeReviewStore_CompleteReviewRejectsInvalidChangeBreakdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		params        func() CompleteCodeReviewParams
		expectedError string
	}{
		{
			name: "negative additions",
			params: func() CompleteCodeReviewParams {
				additions, deletions := -1, 2
				return CompleteCodeReviewParams{
					Decision:  models.CodeReviewDecisionApproved,
					Additions: &additions,
					Deletions: &deletions,
				}
			},
			expectedError: "additions must be non-negative",
		},
		{
			name: "negative deletions",
			params: func() CompleteCodeReviewParams {
				additions, deletions := 2, -1
				return CompleteCodeReviewParams{
					Decision:  models.CodeReviewDecisionApproved,
					Additions: &additions,
					Deletions: &deletions,
				}
			},
			expectedError: "deletions must be non-negative",
		},
		{
			name: "only one side of breakdown",
			params: func() CompleteCodeReviewParams {
				additions := 2
				return CompleteCodeReviewParams{
					Decision:  models.CodeReviewDecisionApproved,
					Additions: &additions,
				}
			},
			expectedError: "additions and deletions must be provided together",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()

			_, err = NewCodeReviewStore(mock).CompleteReview(context.Background(), uuid.New(), tt.params())

			require.EqualError(t, err, tt.expectedError, "CompleteReview should reject inconsistent change metrics before querying")
			require.NoError(t, mock.ExpectationsWereMet(), "invalid change metrics should not issue a database query")
		})
	}
}

// pgxmock matches on query text, so it cannot tell a real column from an
// invented one. The change breakdown persisted on completion is exactly
// additions and deletions (see
// TestCodeReviewAnalyticsMigrationStoresOnlyAuthorChangeBreakdown); writing any
// other size column would fail only against a migrated database, which the unit
// suite never reaches. Pin the written set here so that drift is caught early.
func TestCodeReviewStore_CompleteReviewWritesOnlyMigratedSizeColumns(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("code_reviews.go")
	require.NoError(t, err, "test should read the code review store")
	source := string(body)

	completion := source[strings.Index(source, "func (s *CodeReviewStore) CompleteReview("):]
	completion = completion[:strings.Index(completion, "RETURNING ")]
	require.NotEmpty(t, completion, "test should isolate the completion UPDATE")

	require.Contains(t, completion, "additions = COALESCE(@additions, additions)", "completion should persist additions or preserve the recorded value during recovery")
	require.Contains(t, completion, "deletions = COALESCE(@deletions, deletions)", "completion should persist deletions or preserve the recorded value during recovery")
	for _, column := range []string{"files_changed", "lines_changed"} {
		require.NotContainsf(
			t, completion, column,
			"completion must not write %q: no migration adds it to code_review_session_metadata", column,
		)
	}
}

// TestCodeReviewStore_MarkStaleForPullRequestExceptHeadPublishesUpdate covers
// the batch transition: it touches many rows at once, so it publishes a single
// org-scoped event with no session ID (session_id omitted) when any rows change.
func TestCodeReviewStore_MarkStaleForPullRequestExceptHeadPublishesUpdate(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	pullRequestID := uuid.New()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mr := miniredis.RunT(t)
	client := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), nil)
	require.NotNil(t, client, "Redis client should initialize against miniredis")
	streams := cache.NewCodeReviewStreams(client, zerolog.Nop())
	sub, err := streams.Subscribe(orgID)
	require.NoError(t, err, "subscribe should succeed against miniredis")
	defer sub.Close()

	now := time.Now().UTC()
	firstSessionID := uuid.New()
	secondSessionID := uuid.New()
	mock.ExpectQuery(regexp.QuoteMeta("UPDATE code_review_session_metadata")).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(codeReviewMetadataRowsForTest().
			AddRow(codeReviewStaleMetadataRowForTest(orgID, pullRequestID, firstSessionID, "old-head-1", now)...).
			AddRow(codeReviewStaleMetadataRowForTest(orgID, pullRequestID, secondSessionID, "old-head-2", now)...))

	store := NewCodeReviewStore(mock)
	store.SetStreams(streams)
	store.SetLogger(zerolog.Nop())

	stale, err := store.MarkStaleForPullRequestExceptHead(context.Background(), orgID, pullRequestID, "newhead", nil)
	require.NoError(t, err, "MarkStaleForPullRequestExceptHead should run the batch update")
	require.Equal(t, []uuid.UUID{firstSessionID, secondSessionID}, []uuid.UUID{stale[0].SessionID, stale[1].SessionID}, "stale transition should return each superseded review session")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")

	require.Eventually(t, func() bool {
		select {
		case event := <-sub.C:
			return event.SessionID == nil && event.OrgID == orgID && event.Status == models.CodeReviewSessionStatusStale
		default:
			return false
		}
	}, 2*time.Second, 20*time.Millisecond, "batch stale transition should publish one org-scoped event with no session id")
}

func TestCodeReviewStore_MarkStaleForPullRequestExceptHeadSkipsPublishWhenNoRows(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	pullRequestID := uuid.New()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mr := miniredis.RunT(t)
	client := cache.New(cache.Config{Topology: "standalone", URL: "redis://" + mr.Addr()}, zerolog.Nop(), nil)
	require.NotNil(t, client, "Redis client should initialize against miniredis")
	streams := cache.NewCodeReviewStreams(client, zerolog.Nop())
	sub, err := streams.Subscribe(orgID)
	require.NoError(t, err, "subscribe should succeed against miniredis")
	defer sub.Close()

	mock.ExpectQuery(regexp.QuoteMeta("UPDATE code_review_session_metadata")).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(codeReviewMetadataRowsForTest())

	store := NewCodeReviewStore(mock)
	store.SetStreams(streams)
	store.SetLogger(zerolog.Nop())

	stale, err := store.MarkStaleForPullRequestExceptHead(context.Background(), orgID, pullRequestID, "newhead", nil)
	require.NoError(t, err, "MarkStaleForPullRequestExceptHead should run the batch update")
	require.Empty(t, stale, "no review sessions should become stale")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")

	require.Never(t, func() bool {
		select {
		case <-sub.C:
			return true
		default:
			return false
		}
	}, 150*time.Millisecond, 20*time.Millisecond, "a no-op batch update should not publish an event")
}

func TestCodeReviewStore_GetByOutputKeyFiltersByOrg(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	repoID := uuid.New()
	prID := uuid.New()
	policyID := uuid.New()
	metadataID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	outputKey := "pr:head:policy"

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("review_output_key = @review_output_key").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
		}).AddRow(metadataID, orgID, sessionID, repoID, prID, policyID, "base", "head", false, models.CodeReviewTriggerSourceAppReviewer, models.CodeReviewSessionStatusCompleted, nil, nil, nil, nil, nil, false, nil, nil, false, nil, outputKey, nil, nil, nil, nil, nil, nil, now))

	metadata, err := NewCodeReviewStore(mock).GetByOutputKey(context.Background(), orgID, outputKey)

	require.NoError(t, err, "GetByOutputKey should load metadata by stable output key")
	require.Equal(t, metadataID, metadata.ID, "GetByOutputKey should return the matching metadata")
	require.Equal(t, orgID, metadata.OrgID, "GetByOutputKey should preserve org-scoped metadata")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_GetLatestByPullRequestHeadFiltersByOrgAndPolicy(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	repoID := uuid.New()
	prID := uuid.New()
	policyID := uuid.New()
	metadataID := uuid.New()
	now := time.Date(2026, 7, 16, 22, 55, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("pull_request_id = @pull_request_id[\\s\\S]+head_sha = @head_sha[\\s\\S]+policy_id = @policy_id[\\s\\S]+ORDER BY created_at DESC").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
		}).AddRow(metadataID, orgID, sessionID, repoID, prID, policyID, "base", "head", false, models.CodeReviewTriggerSourceTeamReviewer, models.CodeReviewSessionStatusFailed, nil, nil, nil, nil, nil, false, nil, nil, false, nil, "output", nil, nil, nil, nil, nil, &now, now))

	metadata, err := NewCodeReviewStore(mock).GetLatestByPullRequestHead(context.Background(), orgID, prID, "head", policyID)
	require.NoError(t, err, "latest review lookup should succeed")
	require.Equal(t, metadataID, metadata.ID, "latest review lookup should return the newest matching attempt")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_GetLatestByPullRequestFiltersByOrg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		query string
		load  func(context.Context, *CodeReviewStore, uuid.UUID, uuid.UUID) (models.CodeReviewSessionMetadata, error)
	}{
		{
			name:  "latest assessment",
			query: "WHERE org_id = @org_id[\\s\\S]+pull_request_id = @pull_request_id[\\s\\S]+ORDER BY created_at DESC",
			load: func(ctx context.Context, store *CodeReviewStore, orgID, prID uuid.UUID) (models.CodeReviewSessionMetadata, error) {
				return store.GetLatestByPullRequest(ctx, orgID, prID)
			},
		},
		{
			name:  "latest submitted assessment",
			query: "WHERE org_id = @org_id[\\s\\S]+pull_request_id = @pull_request_id[\\s\\S]+github_review_id IS NOT NULL[\\s\\S]+ORDER BY created_at DESC",
			load: func(ctx context.Context, store *CodeReviewStore, orgID, prID uuid.UUID) (models.CodeReviewSessionMetadata, error) {
				return store.GetLatestSubmittedByPullRequest(ctx, orgID, prID)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			sessionID := uuid.New()
			repoID := uuid.New()
			prID := uuid.New()
			policyID := uuid.New()
			metadataID := uuid.New()
			reviewID := int64(143)
			reviewURL := "https://github.com/acme/repo/pull/42#pullrequestreview-143"
			now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
			expected := models.CodeReviewSessionMetadata{
				ID: metadataID, OrgID: orgID, SessionID: sessionID, RepositoryID: repoID,
				PullRequestID: prID, PolicyID: policyID, BaseSHA: "base", HeadSHA: "head",
				TriggerSource: models.CodeReviewTriggerSourceTeamReviewer, Status: models.CodeReviewSessionStatusCompleted,
				ReviewOutputKey: "output", GitHubReviewID: &reviewID, GitHubReviewURL: &reviewURL, CreatedAt: now,
			}

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()
			mock.ExpectQuery(tt.query).
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).
				WillReturnRows(pgxmock.NewRows([]string{
					"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
					"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
					"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
				}).AddRow(metadataID, orgID, sessionID, repoID, prID, policyID, "base", "head", false,
					models.CodeReviewTriggerSourceTeamReviewer, models.CodeReviewSessionStatusCompleted, nil, nil, nil, nil, nil, false, nil, nil, false,
					nil, "output", nil, &reviewID, &reviewURL, nil, nil, nil, now))

			actual, err := tt.load(context.Background(), NewCodeReviewStore(mock), orgID, prID)

			require.NoError(t, err, "pull request review history lookup should succeed")
			require.Equal(t, expected, actual, "pull request review history lookup should return exact org-scoped metadata")
			require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
		})
	}
}

func TestCodeReviewStore_HasApprovedByPullRequestFiltersByOrg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		exists   bool
		expected bool
	}{
		{name: "has submitted approval", exists: true, expected: true},
		{name: "has no submitted approval", exists: false, expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			prID := uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()
			mock.ExpectQuery("SELECT EXISTS[\\s\\S]+org_id = @org_id[\\s\\S]+pull_request_id = @pull_request_id[\\s\\S]+decision = 'approved'[\\s\\S]+github_review_id IS NOT NULL").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": prID}).
				WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(tt.exists))

			actual, err := NewCodeReviewStore(mock).HasApprovedByPullRequest(context.Background(), orgID, prID)

			require.NoError(t, err, "approval history lookup should succeed")
			require.Equal(t, tt.expected, actual, "approval history lookup should return the exact submitted approval state")
			require.NoError(t, mock.ExpectationsWereMet(), "approval history lookup should remain org scoped")
		})
	}
}

func TestCodeReviewStore_MarkStaleForPullRequestExceptHead(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	prID := uuid.New()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	supersededBy := uuid.New()
	now := time.Now().UTC()
	firstSessionID := uuid.New()
	secondSessionID := uuid.New()
	mock.ExpectQuery("UPDATE code_review_session_metadata").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(codeReviewMetadataRowsForTest().
			AddRow(codeReviewStaleMetadataRowForTest(orgID, prID, firstSessionID, "head-old-1", now)...).
			AddRow(codeReviewStaleMetadataRowForTest(orgID, prID, secondSessionID, "head-old-2", now)...))

	stale, err := NewCodeReviewStore(mock).MarkStaleForPullRequestExceptHead(context.Background(), orgID, prID, "head-new", &supersededBy)

	require.NoError(t, err, "MarkStaleForPullRequestExceptHead should stale older queued/running reviews")
	require.Equal(t, []uuid.UUID{firstSessionID, secondSessionID}, []uuid.UUID{stale[0].SessionID, stale[1].SessionID}, "MarkStaleForPullRequestExceptHead should return affected review sessions")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_CompleteReviewStoresGitHubReviewEvidence(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	metadataID := uuid.New()
	repoID := uuid.New()
	prID := uuid.New()
	policyID := uuid.New()
	reviewID := int64(123)
	reviewURL := "https://github.com/acme/repo/pull/42#pullrequestreview-123"
	body := "143 Code Reviewer approved this PR"
	decision := models.CodeReviewDecisionApproved
	acceptable := true
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	additions := 125
	deletions := 55
	mock.ExpectQuery(`(?s)UPDATE code_review_session_metadata.*size_limit_override_applied = @size_limit_override_applied.*WHERE org_id = @org_id.*AND session_id = @session_id`).
		WithArgs(
			pgx.NamedArgs{
				"org_id":                      orgID,
				"session_id":                  sessionID,
				"decision":                    decision,
				"acceptable":                  acceptable,
				"github_review_id":            &reviewID,
				"github_review_url":           &reviewURL,
				"final_review_body":           body,
				"additions":                   &additions,
				"deletions":                   &deletions,
				"risk_reason_details":         []byte("[]"),
				"size_limit_override_applied": true,
			},
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id", "github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
		}).AddRow(metadataID, orgID, sessionID, repoID, prID, policyID, "base", "head", false, models.CodeReviewTriggerSourceAppReviewer, models.CodeReviewSessionStatusCompleted, nil, nil, nil, nil, nil, false, &decision, &acceptable, false, nil, "key", nil, &reviewID, &reviewURL, &body, nil, &now, now))

	metadata, err := NewCodeReviewStore(mock).CompleteReview(context.Background(), orgID, CompleteCodeReviewParams{
		SessionID:                sessionID,
		Decision:                 models.CodeReviewDecisionApproved,
		Acceptable:               true,
		GitHubReviewID:           &reviewID,
		GitHubReviewURL:          &reviewURL,
		FinalReviewBody:          body,
		Additions:                &additions,
		Deletions:                &deletions,
		RiskReasonDetails:        []models.CodeReviewRiskReason{},
		SizeLimitOverrideApplied: true,
	})

	require.NoError(t, err, "CompleteReview should persist final review evidence")
	require.Equal(t, models.CodeReviewSessionStatusCompleted, metadata.Status, "CompleteReview should mark review complete")
	require.Equal(t, &reviewURL, metadata.GitHubReviewURL, "CompleteReview should scan GitHub review URL")
	require.Equal(t, &body, metadata.FinalReviewBody, "CompleteReview should scan final review body")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListReviewsAppliesDesignFilters(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	sessionID := uuid.New()
	metadataID := uuid.New()
	prID := uuid.New()
	policyID := uuid.New()
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	decision := models.CodeReviewDecisionCommentOnly
	status := models.CodeReviewSessionStatusCompleted
	acceptable := false
	reason := models.CodeReviewRiskReasonBlockingFindings
	title := "Code review for acme/repo#42"
	repoName := "acme/repo"

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery("(?s)m.status = 'failed'.*pr.status = 'open'.*current_health.head_sha = m.head_sha.*FROM code_review_session_metadata newer.*approved.status = 'completed'.*policy.active = true.*AS retry_eligible.*END\\) = @decision.*risk_reason->>'code' = @reason.*LOWER\\(COALESCE\\(NULLIF\\(s.revision_context->>'pull_request_author', ''\\), 'Unknown'\\)\\) = LOWER\\(@author\\)").
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
			"github_review_url", "final_review_body", "failure_reason", "risk_reason_details", "completed_at", "created_at", "retry_eligible", "session_title", "repository_name", "github_repo",
			"github_pr_number", "github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
		}).AddRow(
			metadataID, orgID, sessionID, repoID, prID, policyID,
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer, status, nil, nil, nil, nil, nil, false, &decision, &acceptable, false,
			nil, "key", nil, nil, nil, nil, nil, []byte(`[{"code":"blocking_findings"}]`), &now, now, false, &title, &repoName, "acme/repo",
			42, "https://github.com/acme/repo/pull/42", "Fix auth bug", "devin", false,
		))

	reviews, err := NewCodeReviewStore(mock).ListReviews(context.Background(), orgID, CodeReviewListFilters{
		RepositoryID: &repoID,
		Decision:     &decision,
		Status:       &status,
		Acceptable:   &acceptable,
		Reason:       &reason,
		Author:       "Devin",
		Search:       "auth",
		Limit:        25,
	})

	require.NoError(t, err, "ListReviews should return filtered code reviews")
	require.Len(t, reviews, 1, "ListReviews should scan matching rows")
	require.Equal(t, "Fix auth bug", reviews[0].PullRequestTitle, "ListReviews should return pull request metadata")
	require.Equal(t, "devin", reviews[0].PullRequestAuthor, "ListReviews should return the GitHub pull request author")
	require.JSONEq(t, `[{"code":"blocking_findings"}]`, string(reviews[0].RiskReasonDetails), "ListReviews should return structured non-approval reasons")
	require.False(t, reviews[0].RetryEligible, "completed reviews should not expose the retry action")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListReviewsAppliesOutcomeFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		outcome         models.CodeReviewListOutcome
		expectedPattern string
	}{
		{
			name:            "automatically approved requires a completed posted approval",
			outcome:         models.CodeReviewListOutcomeAutomaticallyApproved,
			expectedPattern: `m\.status = 'completed'\s+AND .*END\) = 'approved'\s+AND .*github_review_id.* IS NOT NULL`,
		},
		{
			name:            "completed not approved includes approval decisions that were not posted",
			outcome:         models.CodeReviewListOutcomeCompletedNotApproved,
			expectedPattern: `m\.status = 'completed'\s+AND \(.*END\) IS DISTINCT FROM 'approved'\s+OR .*github_review_id.* IS NULL\)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize for each outcome filter")
			defer mock.Close()

			mock.ExpectQuery(tt.expectedPattern).
				WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{
					"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
					"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
					"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
					"github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at", "session_title",
					"repository_name", "github_repo", "github_pr_number", "github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
				}))

			reviews, err := NewCodeReviewStore(mock).ListReviews(context.Background(), orgID, CodeReviewListFilters{
				Outcome: &tt.outcome,
			})

			require.NoError(t, err, "ListReviews should accept the selected outcome filter")
			require.Equal(t, []models.CodeReviewListItem{}, reviews, "ListReviews should return the mocked empty outcome result")
			require.NoError(t, mock.ExpectationsWereMet(), "the outcome filter should add the expected SQL conditions")
		})
	}
}

func TestCodeReviewStore_SavePolicyExpectingVersionConflict(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	config := models.DefaultCodeReviewPolicyConfig()
	config.ReviewInstructions = "agent-tuned guidance"

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("pg_advisory_xact_lock").
		WithArgs("code_review_policy:" + orgID.String()).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT COALESCE").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(3))
	mock.ExpectRollback()

	_, err = NewCodeReviewStore(mock).SavePolicyExpectingVersion(context.Background(), orgID, config, 2, nil)

	require.ErrorIs(t, err, ErrCodeReviewPolicyVersionConflict, "stale expected version should return the typed conflict error")
	require.Contains(t, err.Error(), "active version is 3", "conflict error should report the current version")
	require.NoError(t, mock.ExpectationsWereMet(), "conflict should abort before deactivating or inserting")
}

func TestCodeReviewStore_SavePolicyExpectingVersionIncrementsFromCurrent(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	policyID := uuid.New()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	config := models.DefaultCodeReviewPolicyConfig()
	config.ReviewInstructions = "agent-tuned guidance"
	descriptionPolicy, riskPolicy, agentRoster := mustCodeReviewPolicyJSON(t, config)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("pg_advisory_xact_lock").
		WithArgs("code_review_policy:" + orgID.String()).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("SELECT COALESCE").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(3))
	mock.ExpectQuery("FROM code_review_policies").WithArgs(pgxmock.AnyArg()).WillReturnRows(pgxmock.NewRows([]string{"id"}))
	mock.ExpectQuery("repository_id IS NOT NULL AND active").WithArgs(orgID).WillReturnRows(pgxmock.NewRows([]string{"id"}))
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy_publication:" + orgID.String()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectExec("UPDATE code_review_policies").WithArgs(orgID, (*uuid.UUID)(nil)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectQuery("INSERT INTO code_review_policies").
		WithArgs(
			orgID, (*uuid.UUID)(nil), true, 4, config.Enabled, config.ApprovalMode,
			config.ReviewInstructions, config.AutomatedApprovalPolicy,
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			nil, (*uuid.UUID)(nil), (*models.CodeReviewRepositoryPolicyChangeKind)(nil),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "repository_id", "active", "version", "enabled", "approval_mode",
			"review_instructions", "automated_approval_policy",
			"description_policy", "risk_policy", "agent_roster", "inline_comment_limit", "created_by_user_id", "created_at", "scheduling_policy", "continuation_policy", "repository_overrides", "base_org_policy_id", "repository_change_kind",
		}).AddRow(policyID, orgID, nil, true, 4, config.Enabled, config.ApprovalMode, config.ReviewInstructions, config.AutomatedApprovalPolicy, descriptionPolicy, riskPolicy, agentRoster, config.InlineCommentLimit, nil, now, []byte("{}"), []byte("{}"), nil, nil, nil))
	mock.ExpectQuery("INSERT INTO jobs").
		WithArgs(orgID, "feedback", models.JobTypeRankCodeReviewDispute, pgxmock.AnyArg(), 2, pgxmock.AnyArg(), 6).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(uuid.New()))
	mock.ExpectCommit()

	store := NewCodeReviewStore(mock)
	store.SetJobStore(NewJobStore(mock))
	record, err := store.SavePolicyExpectingVersion(context.Background(), orgID, config, 3, nil)

	require.NoError(t, err, "matching expected version should save the next version")
	require.Equal(t, 4, record.Version, "the new version should be current+1")
	require.Nil(t, record.CreatedByUserID, "agent-authored versions have no created_by user")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListReviewsAppliesCursorAndTimeFilters(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	cursor := uuid.New()
	createdAfter := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	createdBefore := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	// Named args: org_id, limit, created_after, created_before, cursor.
	mock.ExpectQuery(`\(m\.created_at, m\.id\) < \(\s+SELECT created_at, id FROM code_review_session_metadata`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
			"github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at", "session_title",
			"repository_name", "github_repo", "github_pr_number", "github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
		}))

	reviews, err := NewCodeReviewStore(mock).ListReviews(context.Background(), orgID, CodeReviewListFilters{
		CreatedAfter:  &createdAfter,
		CreatedBefore: &createdBefore,
		Cursor:        &cursor,
	})

	require.NoError(t, err, "ListReviews should accept cursor and time filters")
	require.Empty(t, reviews, "ListReviews should return the mocked empty result")
	require.NoError(t, mock.ExpectationsWereMet(), "cursor pagination should add the keyset comparison")
}

func TestCodeReviewActivityStatusPredicate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		status    models.CodeReviewActivityStatus
		expected  string
		expectErr bool
	}{
		{
			name:     "current excludes stale and replaced attempts",
			status:   models.CodeReviewActivityStatusCurrent,
			expected: ` AND m.status <> 'stale' AND m.superseded_by_session_id IS NULL`,
		},
		{
			name:     "completed scopes current attempts to successful runs",
			status:   models.CodeReviewActivityStatusCompleted,
			expected: ` AND m.status <> 'stale' AND m.superseded_by_session_id IS NULL AND m.status = 'completed'`,
		},
		{
			name:     "in progress groups queued and running current attempts",
			status:   models.CodeReviewActivityStatusInProgress,
			expected: ` AND m.status <> 'stale' AND m.superseded_by_session_id IS NULL AND m.status IN ('queued', 'running')`,
		},
		{
			name:     "failed excludes failures that already have replacements",
			status:   models.CodeReviewActivityStatusFailed,
			expected: ` AND m.status <> 'stale' AND m.superseded_by_session_id IS NULL AND m.status = 'failed'`,
		},
		{
			name:     "superseded includes stale and explicitly replaced attempts",
			status:   models.CodeReviewActivityStatusSuperseded,
			expected: ` AND (m.status = 'stale' OR m.superseded_by_session_id IS NOT NULL)`,
		},
		{
			name:     "all preserves complete attempt history",
			status:   models.CodeReviewActivityStatusAll,
			expected: "",
		},
		{
			name:      "invalid activity status is rejected",
			status:    models.CodeReviewActivityStatus("bogus"),
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual, err := codeReviewActivityStatusPredicate(&tt.status)

			if tt.expectErr {
				require.Error(t, err, "invalid activity status should be rejected before building a query")
				return
			}
			require.NoError(t, err, "valid activity status should produce a SQL predicate")
			require.Equal(t, tt.expected, actual, "activity status should use the expected review-attempt population")
		})
	}
}

func TestCodeReviewStore_GetReviewStatsScopesToRepositoryAndTimeWindow(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repositoryID := uuid.New()
	createdAfter := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	createdBefore := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	medianTurnaround := 480.0
	decision := models.CodeReviewDecisionNeedsHumanReview
	activityStatus := models.CodeReviewActivityStatusCurrent
	status := models.CodeReviewSessionStatusCompleted
	acceptable := false
	reason := models.CodeReviewRiskReasonBlockingFindings

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`(?s)COUNT\(\*\) FILTER \(WHERE m\.status = 'completed'\).*percentile_cont\(0\.5\).*FROM code_review_session_metadata m.*WHERE m\.org_id = @org_id.*AND m\.repository_id = @repository_id.*AND m\.decision = @decision.*m\.status <> 'stale'.*m\.superseded_by_session_id IS NULL.*AND m\.status = @status.*AND m\.acceptable = @acceptable.*risk_reason->>'code' = @reason.*AND m\.created_at >= @created_after.*AND m\.created_at <= @created_before.*pr\.title ILIKE @search`).
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"reviews_completed",
			"automatically_approved",
			"needs_human_review",
			"median_turnaround_seconds",
		}).AddRow(21, 0, 21, medianTurnaround))

	stats, err := NewCodeReviewStore(mock).GetReviewStats(context.Background(), orgID, CodeReviewStatsFilters{
		RepositoryID:   &repositoryID,
		Decision:       &decision,
		ActivityStatus: &activityStatus,
		Status:         &status,
		Acceptable:     &acceptable,
		Reason:         &reason,
		Search:         "auth",
		CreatedAfter:   &createdAfter,
		CreatedBefore:  &createdBefore,
	})

	require.NoError(t, err, "GetReviewStats should return aggregate metrics for the selected scope")
	require.Equal(t, int64(21), stats.ReviewsCompleted, "GetReviewStats should return the completed review count")
	require.Equal(t, int64(0), stats.AutomaticallyApproved, "GetReviewStats should return posted automatic approvals")
	require.Equal(t, int64(21), stats.NeedsHumanReview, "GetReviewStats should return human review decisions")
	require.Equal(t, &medianTurnaround, stats.MedianTurnaroundSeconds, "GetReviewStats should return the median queue-to-completion duration")
	require.NoError(t, mock.ExpectationsWereMet(), "stats query should apply every whole-page filter")
}

func TestCodeReviewStore_GetReviewStatsAppliesOutcomeFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		outcome         models.CodeReviewListOutcome
		expectedPattern string
	}{
		{
			name:            "automatically approved requires a completed posted approval",
			outcome:         models.CodeReviewListOutcomeAutomaticallyApproved,
			expectedPattern: `m\.status = 'completed'\s+AND m\.decision = 'approved'\s+AND m\.github_review_id IS NOT NULL`,
		},
		{
			name:            "completed not approved includes approval decisions that were not posted",
			outcome:         models.CodeReviewListOutcomeCompletedNotApproved,
			expectedPattern: `m\.status = 'completed'\s+AND \(m\.decision IS DISTINCT FROM 'approved'\s+OR m\.github_review_id IS NULL\)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize for each stats outcome filter")
			defer mock.Close()

			mock.ExpectQuery(tt.expectedPattern).
				WithArgs(pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{
					"reviews_completed",
					"automatically_approved",
					"needs_human_review",
					"median_turnaround_seconds",
				}).AddRow(0, 0, 0, -1))

			stats, err := NewCodeReviewStore(mock).GetReviewStats(context.Background(), orgID, CodeReviewStatsFilters{
				Outcome: &tt.outcome,
			})

			require.NoError(t, err, "GetReviewStats should accept the selected outcome filter")
			require.Equal(t, models.CodeReviewStats{}, stats, "empty filtered stats should return zero counts and no median")
			require.NoError(t, mock.ExpectationsWereMet(), "the stats outcome filter should add the expected SQL conditions")
		})
	}
}

func TestCodeReviewStore_GetReviewAnalyticsReturnsDecisionReport(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repositoryID := uuid.New()
	createdAfter := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	medianAdditions := 70.0
	medianDeletions := 26.0
	authorMedianAdditions := 50.0
	authorMedianDeletions := 22.0

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`(?s)WITH first_attempt AS MATERIALIZED.*m\.repository_id = @repository_id.*cohort AS MATERIALIZED.*first_attempt\.first_requested_at >= @created_after.*attempt_flags AS.*completed_rounds AS.*representatives AS.*FROM summary s`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"prs_reviewed", "prs_with_completed_round", "approved_by_143", "not_approved",
			"approved_first_round", "median_rounds_to_approval", "average_rounds_to_approval", "p95_rounds_to_approval",
			"prs_with_failed_attempt", "prs_with_stale_attempt",
			"prs_with_change_breakdown", "median_additions", "median_deletions", "prs_with_findings",
			"prs_with_blocking_findings", "total_findings", "needs_human_review",
			"comment_only", "blocked", "approval_not_posted", "approval_rounds", "authors",
			"non_approval_reasons", "comment_requests_total", "comment_requests_by_user",
		}).AddRow(
			32, 28, 17, 11, 10, 2.0, 2.5, 5.0, 2, 2,
			20, medianAdditions, medianDeletions,
			9, 3, 14, 8, 2, 0, 1,
			[]byte(`[{"bucket":"round_1","prs":10},{"bucket":"round_2","prs":7},{"bucket":"round_3","prs":0},{"bucket":"round_4_plus","prs":0},{"bucket":"not_yet_approved","prs":15}]`),
			[]byte(`[{
				"author":"anya",
				"prs_reviewed":12,
				"approved_by_143":9,
				"not_approved":3,
				"approved_first_round":5,
				"median_rounds_to_approval":2,
				"median_additions":50,
				"median_deletions":22
			}]`),
			[]byte(`[
				{"code":"lines_limit_exceeded","prs":5},
				{"code":"blocking_findings","prs":3}
			]`), 5, []byte(`[
				{"github_login":"anya","requests":3},
				{"github_login":"sam","requests":2}
			]`),
		))

	analytics, err := NewCodeReviewStore(mock).GetReviewAnalytics(context.Background(), orgID, CodeReviewAnalyticsFilters{
		RepositoryID: &repositoryID,
		CreatedAfter: &createdAfter,
	})

	require.NoError(t, err, "GetReviewAnalytics should return the selected report")
	require.Equal(t, models.CodeReviewAnalytics{
		Summary: models.CodeReviewAnalyticsSummary{
			PRsReviewed:             32,
			PRsWithCompletedRound:   28,
			ApprovedBy143:           17,
			NotApproved:             11,
			ApprovedFirstRound:      10,
			MedianRoundsToApproval:  func() *float64 { value := 2.0; return &value }(),
			AverageRoundsToApproval: func() *float64 { value := 2.5; return &value }(),
			P95RoundsToApproval:     func() *float64 { value := 5.0; return &value }(),
			NeedsHumanReview:        8,
			CommentOnly:             2,
			ApprovalNotPosted:       1,
			PRsWithFailedAttempt:    2,
			PRsWithStaleAttempt:     2,
			PRsWithChangeBreakdown:  20,
			MedianAdditions:         &medianAdditions,
			MedianDeletions:         &medianDeletions,
			PRsWithFindings:         9,
			PRsWithBlockingFindings: 3,
			TotalFindings:           14,
		},
		ApprovalRounds: []models.CodeReviewApprovalRoundAnalytics{
			{Bucket: models.CodeReviewApprovalRound1, PRs: 10},
			{Bucket: models.CodeReviewApprovalRound2, PRs: 7},
			{Bucket: models.CodeReviewApprovalRound3, PRs: 0},
			{Bucket: models.CodeReviewApprovalRound4Plus, PRs: 0},
			{Bucket: models.CodeReviewApprovalRoundNotYet, PRs: 15},
		},
		Authors: []models.CodeReviewAuthorAnalytics{
			{
				Author:                 "anya",
				PRsReviewed:            12,
				ApprovedBy143:          9,
				NotApproved:            3,
				ApprovedFirstRound:     5,
				MedianRoundsToApproval: func() *float64 { value := 2.0; return &value }(),
				MedianAdditions:        &authorMedianAdditions,
				MedianDeletions:        &authorMedianDeletions,
			},
		},
		NonApprovalReasons: []models.CodeReviewNonApprovalReasonAnalytics{
			{Code: models.CodeReviewRiskReasonLinesLimitExceeded, PRs: 5},
			{Code: models.CodeReviewRiskReasonBlockingFindings, PRs: 3},
		},
		CommentRequestsTotal: 5,
		CommentRequestsByUser: []models.CodeReviewCommentRequestUserAnalytics{
			{GitHubLogin: "anya", Requests: 3},
			{GitHubLogin: "sam", Requests: 2},
		},
	}, analytics, "GetReviewAnalytics should return exact summary, author, and reason metrics")
	require.NoError(t, mock.ExpectationsWereMet(), "the single analytics query should remain org and filter scoped")
}

// The Analytics page renders one card per approval-round bucket, so a partial
// or repeated set would silently drop or double a card instead of failing.
func TestCodeReviewStore_GetReviewAnalyticsRejectsIncompleteApprovalRounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		rounds        string
		expectedError string
	}{
		{
			name:          "missing bucket",
			rounds:        `[{"bucket":"round_1","prs":1},{"bucket":"round_2","prs":0},{"bucket":"round_3","prs":0},{"bucket":"round_4_plus","prs":0}]`,
			expectedError: "approval round buckets incomplete: got 4 of 5",
		},
		{
			name:          "repeated bucket",
			rounds:        `[{"bucket":"round_1","prs":1},{"bucket":"round_1","prs":2},{"bucket":"round_2","prs":0},{"bucket":"round_3","prs":0},{"bucket":"round_4_plus","prs":0},{"bucket":"not_yet_approved","prs":0}]`,
			expectedError: `duplicate approval round bucket: "round_1"`,
		},
		{
			name:          "unknown bucket",
			rounds:        `[{"bucket":"round_9","prs":1},{"bucket":"round_2","prs":0},{"bucket":"round_3","prs":0},{"bucket":"round_4_plus","prs":0},{"bucket":"not_yet_approved","prs":0}]`,
			expectedError: `invalid CodeReviewApprovalRoundBucket: "round_9"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()

			mock.ExpectQuery(`(?s)WITH first_attempt AS MATERIALIZED`).
				WithArgs(pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{
					"prs_reviewed", "prs_with_completed_round", "approved_by_143", "not_approved",
					"approved_first_round", "median_rounds_to_approval", "average_rounds_to_approval", "p95_rounds_to_approval",
					"prs_with_failed_attempt", "prs_with_stale_attempt",
					"prs_with_change_breakdown", "median_additions", "median_deletions", "prs_with_findings",
					"prs_with_blocking_findings", "total_findings", "needs_human_review",
					"comment_only", "blocked", "approval_not_posted", "approval_rounds", "authors",
					"non_approval_reasons", "comment_requests_total", "comment_requests_by_user",
				}).AddRow(
					1, 1, 1, 0, 1, 1.0, 1.0, 1.0, 0, 0, 0, -1.0, -1.0, 0, 0, 0, 0, 0, 0, 0,
					[]byte(tt.rounds), []byte(`[]`), []byte(`[]`), 0, []byte(`[]`),
				))

			_, err = NewCodeReviewStore(mock).GetReviewAnalytics(context.Background(), uuid.New(), CodeReviewAnalyticsFilters{})

			require.EqualError(t, err, tt.expectedError, "analytics should reject an unrenderable approval-round distribution")
		})
	}
}

func TestCodeReviewListOrderBy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		sortBy    string
		sortOrder string
		expected  string
		expectErr bool
	}{
		{name: "default", expected: " ORDER BY m.created_at DESC, m.id DESC"},
		// Recency stays the secondary key so rows within one sort group keep the
		// newest-first order instead of falling back to the random UUID key, and
		// NULLS LAST appears only for the one sort that can produce a null.
		{name: "repository ascending", sortBy: "repository", sortOrder: "asc", expected: " ORDER BY r.full_name ASC, m.created_at DESC, m.id DESC"},
		{name: "completed descending", sortBy: "completed", sortOrder: "desc", expected: " ORDER BY COALESCE(ca.completed_at,m.completed_at) DESC NULLS LAST, m.created_at DESC, m.id DESC"},
		{name: "rank sorts break ties by recency", sortBy: "risk", sortOrder: "asc", expected: " ORDER BY " + codeReviewRiskRankSQL + " ASC, m.created_at DESC, m.id DESC"},
		{name: "rejects unknown column", sortBy: "created_at; DROP TABLE sessions", expectErr: true},
		{name: "rejects unknown direction", sortBy: "outcome", sortOrder: "sideways", expectErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			actual, err := codeReviewListOrderBy(tt.sortBy, tt.sortOrder)
			if tt.expectErr {
				require.Error(t, err, "invalid sort input should be rejected")
				return
			}
			require.NoError(t, err, "supported sort input should be accepted")
			require.Equal(t, tt.expected, actual, "sort input should map to the exact allowlisted SQL clause")
		})
	}
}

func TestCodeReviewSortedCursorPredicate(t *testing.T) {
	t.Parallel()

	cursorID := uuid.New()
	cursorCreatedAt := time.Date(2026, 7, 20, 9, 30, 0, 0, time.UTC)
	tests := []struct {
		name           string
		filters        CodeReviewListFilters
		expectedWhere  string
		expectedValue  any
		expectsNullArm bool
	}{
		{
			name: "ascending non-null value",
			filters: CodeReviewListFilters{
				SortBy: "repository", SortOrder: "asc", CursorSortValue: "acme/api",
			},
			expectedWhere: "r.full_name > @cursor_sort_value",
			expectedValue: "acme/api",
		},
		{
			name: "descending non-null value includes later nulls",
			filters: CodeReviewListFilters{
				SortBy: "completed", SortOrder: "desc", CursorSortValue: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			},
			expectedWhere:  "COALESCE(ca.completed_at,m.completed_at) < @cursor_sort_value",
			expectedValue:  time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			expectsNullArm: true,
		},
		{
			name: "null value remains within null partition",
			filters: CodeReviewListFilters{
				SortBy: "completed", SortOrder: "asc", CursorSortNull: true,
			},
			expectedWhere: "COALESCE(ca.completed_at,m.completed_at) IS NULL AND (m.created_at, m.id) < (@cursor_created_at, @cursor)",
		},
		{
			name: "label-derived sort anchors on the displayed rank",
			filters: CodeReviewListFilters{
				SortBy: "risk", SortOrder: "asc", CursorSortValue: 1,
			},
			expectedWhere: "WHEN " + codeReviewCurrentAcceptable + " THEN 0",
			expectedValue: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			filters := tt.filters
			filters.Cursor = &cursorID
			filters.CursorCreatedAt = &cursorCreatedAt

			where, args, err := codeReviewSortedCursorPredicate(filters)

			require.NoError(t, err, "valid sorted cursors should produce a keyset predicate")
			require.Contains(t, where, tt.expectedWhere, "keyset predicate should use the selected direction and null partition")
			require.Equal(t, cursorID, args["cursor"], "keyset predicate should retain the stable row ID tiebreaker")
			require.Equal(t, cursorCreatedAt, args["cursor_created_at"], "keyset predicate should bind the recency tiebreaker")
			if tt.expectedValue != nil {
				require.Equal(t, tt.expectedValue, args["cursor_sort_value"], "keyset predicate should bind the typed sort anchor")
				require.Contains(t, where,
					"AND (m.created_at, m.id) < (@cursor_created_at, @cursor)",
					"rows tied on the sort value should continue in the newest-first order the table shows",
				)
			}
			// Only completed_at can be null, so only it should widen the page to
			// the trailing null partition.
			require.Equal(t, tt.expectsNullArm, strings.Contains(where, "OR COALESCE(ca.completed_at,m.completed_at) IS NULL"),
				"the trailing null partition should appear only for a nullable sort")
		})
	}
}

func TestCodeReviewSortedCursorPredicateRejectsUnusableAnchors(t *testing.T) {
	t.Parallel()

	cursorID := uuid.New()
	cursorCreatedAt := time.Date(2026, 7, 20, 9, 30, 0, 0, time.UTC)

	_, _, err := codeReviewSortedCursorPredicate(CodeReviewListFilters{
		SortBy: "repository", SortOrder: "asc", Cursor: &cursorID, CursorSortValue: "acme/api",
	})
	require.Error(t, err, "a sorted cursor without its recency anchor cannot page deterministically")

	// repositories.full_name is NOT NULL behind an inner join, so a null anchor
	// would silently select a partition holding no rows.
	_, _, err = codeReviewSortedCursorPredicate(CodeReviewListFilters{
		SortBy: "repository", SortOrder: "asc", Cursor: &cursorID,
		CursorCreatedAt: &cursorCreatedAt, CursorSortNull: true,
	})
	require.Error(t, err, "a non-nullable sort should refuse a null cursor anchor")

	nullable, err := CodeReviewListSortIsNullable("completed")
	require.NoError(t, err, "an allowlisted sort should report its nullability")
	require.True(t, nullable, "completed_at is the one sort that can order a null partition")
	for _, sortBy := range []string{"pull_request", "outcome", "risk", "run_status", "repository"} {
		nullable, err := CodeReviewListSortIsNullable(sortBy)
		require.NoErrorf(t, err, "%q should be allowlisted", sortBy)
		require.Falsef(t, nullable, "%q orders a NOT NULL column or a total rank", sortBy)
	}
	_, err = CodeReviewListSortIsNullable("unsupported")
	require.Error(t, err, "an unknown sort should not report nullability")
}

func TestCodeReviewSortRankForItemGroupsRowsByDisplayedLabel(t *testing.T) {
	t.Parallel()

	supersededSession := uuid.New()
	reviewID := int64(9001)
	approved := models.CodeReviewDecisionApproved
	needsHuman := models.CodeReviewDecisionNeedsHumanReview
	blocked := models.CodeReviewDecisionBlocked
	commentOnly := models.CodeReviewDecisionCommentOnly
	acceptable, notAcceptable := true, false

	tests := []struct {
		name     string
		sortBy   string
		meta     models.CodeReviewSessionMetadata
		expected int
	}{
		// Outcome: the cell reads "Approved" only once the approval is posted,
		// and superseded rows read "No outcome" whatever the decision says.
		{
			name:   "posted approval outranks an unposted one",
			sortBy: "outcome",
			meta: models.CodeReviewSessionMetadata{
				Status: models.CodeReviewSessionStatusCompleted, Decision: &approved, GitHubReviewID: &reviewID,
			},
			expected: 0,
		},
		{
			name:     "approval that was never posted sorts apart from posted approvals",
			sortBy:   "outcome",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Decision: &approved},
			expected: 1,
		},
		{
			name:     "review needed",
			sortBy:   "outcome",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Decision: &needsHuman},
			expected: 2,
		},
		{
			name:     "blocked",
			sortBy:   "outcome",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Decision: &blocked},
			expected: 3,
		},
		{
			name:     "comment only",
			sortBy:   "outcome",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Decision: &commentOnly},
			expected: 4,
		},
		{
			name:     "an undecided review is pending",
			sortBy:   "outcome",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusRunning},
			expected: 5,
		},
		{
			name:   "a superseded approval still reads as no outcome",
			sortBy: "outcome",
			meta: models.CodeReviewSessionMetadata{
				Status: models.CodeReviewSessionStatusCompleted, Decision: &approved,
				GitHubReviewID: &reviewID, SupersededBySessionID: &supersededSession,
			},
			expected: 6,
		},
		// Risk: an unset acceptable renders "Review needed" exactly like an
		// explicit false, so the two have to share a rank.
		{
			name:     "acceptable risk",
			sortBy:   "risk",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Acceptable: &acceptable},
			expected: 0,
		},
		{
			name:     "unacceptable risk",
			sortBy:   "risk",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted, Acceptable: &notAcceptable},
			expected: 1,
		},
		{
			name:     "unset risk shares the review-needed rank",
			sortBy:   "risk",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusRunning},
			expected: 1,
		},
		{
			name:   "superseded risk is not applicable",
			sortBy: "risk",
			meta: models.CodeReviewSessionMetadata{
				Status: models.CodeReviewSessionStatusCompleted, Acceptable: &acceptable, Stale: true,
			},
			expected: 2,
		},
		// Run status: ordered by lifecycle stage rather than the status string.
		{name: "queued run", sortBy: "run_status", meta: models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusQueued}, expected: 0},
		{name: "running run", sortBy: "run_status", meta: models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusRunning}, expected: 1},
		{name: "completed run", sortBy: "run_status", meta: models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCompleted}, expected: 2},
		{name: "failed run", sortBy: "run_status", meta: models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusFailed}, expected: 3},
		{name: "cancelled run", sortBy: "run_status", meta: models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCancelled}, expected: 4},
		{
			name:     "stale run status is superseded",
			sortBy:   "run_status",
			meta:     models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusStale},
			expected: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rank, ok := CodeReviewSortRankForItem(tt.sortBy, models.CodeReviewListItem{CodeReviewSessionMetadata: tt.meta})
			require.True(t, ok, "label-derived sorts should produce a rank cursor anchor")
			require.Equal(t, tt.expected, rank, "the cursor rank should match the rank the ORDER BY assigns")
		})
	}

	for _, sortBy := range []string{"", "pull_request", "repository", "completed", "unsupported"} {
		_, ok := CodeReviewSortRankForItem(sortBy, models.CodeReviewListItem{})
		require.Falsef(t, ok, "%q anchors on a column value rather than a displayed-label rank", sortBy)
	}
}

// The rank the cursor carries and the rank the ORDER BY computes live in two
// languages, so at minimum every branch on one side must exist on the other.
func TestCodeReviewSortRankSQLCoversTheSameBranches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sortBy string
		sql    string
	}{
		{sortBy: "outcome", sql: codeReviewOutcomeRankSQL},
		{sortBy: "risk", sql: codeReviewRiskRankSQL},
		{sortBy: "run_status", sql: codeReviewRunStatusRankSQL},
	}

	statuses := []models.CodeReviewSessionStatus{
		models.CodeReviewSessionStatusQueued, models.CodeReviewSessionStatusRunning,
		models.CodeReviewSessionStatusCompleted, models.CodeReviewSessionStatusFailed,
		models.CodeReviewSessionStatusStale, models.CodeReviewSessionStatusCancelled,
		// Both sides keep a defensive fallback for a status neither knows yet.
		models.CodeReviewSessionStatus("unrecognized_future_status"),
	}
	decisions := []*models.CodeReviewDecision{nil}
	for _, decision := range []models.CodeReviewDecision{
		models.CodeReviewDecisionApproved, models.CodeReviewDecisionNeedsHumanReview,
		models.CodeReviewDecisionBlocked, models.CodeReviewDecisionCommentOnly,
	} {
		decisions = append(decisions, &decision)
	}
	reviewID := int64(1)
	acceptable, notAcceptable := true, false
	supersededSession := uuid.New()

	var items []models.CodeReviewListItem
	for _, status := range statuses {
		for _, decision := range decisions {
			for _, githubReviewID := range []*int64{nil, &reviewID} {
				for _, riskValue := range []*bool{nil, &acceptable, &notAcceptable} {
					for _, superseded := range []*uuid.UUID{nil, &supersededSession} {
						for _, stale := range []bool{false, true} {
							items = append(items, models.CodeReviewListItem{
								CodeReviewSessionMetadata: models.CodeReviewSessionMetadata{
									Status: status, Decision: decision, GitHubReviewID: githubReviewID,
									Acceptable: riskValue, SupersededBySessionID: superseded, Stale: stale,
								},
							})
						}
					}
				}
			}
		}
	}

	for _, tt := range tests {
		t.Run(tt.sortBy, func(t *testing.T) {
			t.Parallel()

			goRanks := map[int]bool{}
			for _, item := range items {
				rank, ok := CodeReviewSortRankForItem(tt.sortBy, item)
				require.True(t, ok, "every combination should rank")
				goRanks[rank] = true
			}

			sqlRanks := map[int]bool{}
			for _, match := range regexp.MustCompile(`THEN (\d+)|ELSE (\d+)`).FindAllStringSubmatch(tt.sql, -1) {
				digits := match[1]
				if digits == "" {
					digits = match[2]
				}
				rank, convErr := strconv.Atoi(digits)
				require.NoError(t, convErr, "rank branches should be integers")
				sqlRanks[rank] = true
			}

			require.Equal(t, sqlRanks, goRanks, "the Go cursor rank and the SQL ORDER BY rank should cover identical branches")
		})
	}
}

func TestCodeReviewAuthorAnalyticsOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		sortBy    string
		sortOrder string
		expectErr bool
	}{
		{name: "default"},
		{name: "author ascending", sortBy: "author", sortOrder: "asc"},
		{name: "approval rate descending", sortBy: "approval_rate", sortOrder: "desc"},
		{name: "rejects unknown column", sortBy: "unsafe", expectErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			order, err := codeReviewAuthorAnalyticsOrder(tt.sortBy, tt.sortOrder)
			if tt.expectErr {
				require.Error(t, err, "invalid analytics sort input should be rejected")
				return
			}
			require.NoError(t, err, "supported analytics sort input should be accepted")
			require.NotEmpty(t, order, "supported analytics sort input should produce an order clause")
		})
	}
}

func TestCodeReviewStore_ListReviewsPageReturnsExactCountForEmptyPage(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	activityStatus := models.CodeReviewActivityStatusCurrent
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`SELECT COUNT\(\*\).*WHERE m\.org_id = @org_id.*m\.status <> 'stale'.*m\.superseded_by_session_id IS NULL`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery(`m\.status <> 'stale'.*m\.superseded_by_session_id IS NULL.*ORDER BY m\.created_at DESC, m\.id DESC`).
		WithArgs(pgxmock.AnyArg(), 51).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code",
			"status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
			"github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
			"retry_eligible", "session_title", "repository_name", "github_repo", "github_pr_number",
			"github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
		}))

	page, err := NewCodeReviewStore(mock).ListReviewsPage(context.Background(), orgID, CodeReviewListFilters{
		ActivityStatus: &activityStatus,
	})

	require.NoError(t, err, "ListReviewsPage should return an empty first page")
	require.Equal(t, int64(0), page.TotalCount, "ListReviewsPage should return the exact zero count")
	require.Equal(t, []models.CodeReviewListItem{}, page.Items, "ListReviewsPage should normalize an empty result")
	require.Empty(t, page.NextCursor, "an empty page should not return a next cursor")
	require.NoError(t, mock.ExpectationsWereMet(), "count and page queries should both be executed")
}

func TestCodeReviewStore_ListReviewsPageUsesImmutableCursorAnchorWithMutableFilters(t *testing.T) {
	t.Parallel()

	orgID, cursor := uuid.New(), uuid.New()
	cursorCreatedAt := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	status := models.CodeReviewSessionStatusRunning
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`SELECT COUNT\(\*\).*m\.status = @status`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery(`\(m\.created_at, m\.id\) < \(@cursor_created_at, @cursor\)`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), 51).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code",
			"status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
			"github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
			"retry_eligible", "session_title", "repository_name", "github_repo", "github_pr_number",
			"github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
		}))

	page, err := NewCodeReviewStore(mock).ListReviewsPage(context.Background(), orgID, CodeReviewListFilters{
		Status:          &status,
		Cursor:          &cursor,
		CursorCreatedAt: &cursorCreatedAt,
	})

	require.NoError(t, err, "an immutable cursor anchor should not depend on the cursor row still matching mutable filters")
	require.Empty(t, page.Items, "the mocked continuation page should be empty")
	require.NoError(t, mock.ExpectationsWereMet(), "the page query should compare directly with the immutable cursor anchor")
}

func TestCodeReviewStore_ListReviewsPageAppliesOutcomeToCountAndRows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		outcome models.CodeReviewListOutcome
		pattern string
	}{
		{
			name:    "automatically approved",
			outcome: models.CodeReviewListOutcomeAutomaticallyApproved,
			pattern: `m\.status = 'completed' AND .*END\) = 'approved' AND .*github_review_id.* IS NOT NULL`,
		},
		{
			name:    "completed not approved",
			outcome: models.CodeReviewListOutcomeCompletedNotApproved,
			pattern: `m\.status = 'completed' AND \(.*END\) IS DISTINCT FROM 'approved' OR .*github_review_id.* IS NULL\)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize for each outcome")
			defer mock.Close()
			mock.ExpectQuery(`(?s)SELECT COUNT\(\*\).*` + tt.pattern).
				WithArgs(pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(0)))
			mock.ExpectQuery(tt.pattern).
				WithArgs(pgxmock.AnyArg(), 51).
				WillReturnRows(pgxmock.NewRows([]string{
					"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
					"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code",
					"status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
					"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
					"github_review_url", "final_review_body", "failure_reason", "completed_at", "created_at",
					"retry_eligible", "session_title", "repository_name", "github_repo", "github_pr_number",
					"github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
				}))

			page, err := NewCodeReviewStore(mock).ListReviewsPage(context.Background(), orgID, CodeReviewListFilters{
				Outcome: &tt.outcome,
			})

			require.NoError(t, err, "ListReviewsPage should accept the selected outcome")
			require.Equal(t, int64(0), page.TotalCount, "the filtered count should be returned")
			require.NoError(t, mock.ExpectationsWereMet(), "count and rows should use the same outcome predicate")
		})
	}
}

func TestCodeReviewStore_ListReviewsPageUsesExtraRowForNextCursor(t *testing.T) {
	t.Parallel()

	orgID, repoID, policyID, prID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	firstID, secondID := uuid.New(), uuid.New()
	firstSessionID, secondSessionID := uuid.New(), uuid.New()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	repositoryName := "acme/repo"
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	mock.ExpectQuery(`SELECT COUNT\(\*\)`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(2)))
	rows := pgxmock.NewRows([]string{
		"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
		"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code",
		"status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
		"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
		"github_review_url", "final_review_body", "failure_reason", "risk_reason_details", "completed_at", "created_at",
		"retry_eligible", "session_title", "repository_name", "github_repo", "github_pr_number",
		"github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
	})
	addRow := func(id, sessionID uuid.UUID, createdAt time.Time, number int) {
		rows.AddRow(
			id, orgID, sessionID, repoID, prID, policyID,
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer,
			models.CodeReviewSessionStatusCompleted, nil, nil, nil, nil, nil, false,
			nil, nil, false, nil, "output", nil, nil, nil, nil, nil, []byte(`[]`), &createdAt, createdAt,
			false, nil, &repositoryName, "acme/repo", number,
			fmt.Sprintf("https://github.com/acme/repo/pull/%d", number), "Review", "dev", false,
		)
	}
	addRow(firstID, firstSessionID, now, 2)
	addRow(secondID, secondSessionID, now.Add(-time.Minute), 1)
	mock.ExpectQuery(`ORDER BY m\.created_at DESC, m\.id DESC`).
		WithArgs(pgxmock.AnyArg(), 2).
		WillReturnRows(rows)

	page, err := NewCodeReviewStore(mock).ListReviewsPage(context.Background(), orgID, CodeReviewListFilters{Limit: 1})

	require.NoError(t, err, "ListReviewsPage should load one requested row plus one sentinel row")
	require.Equal(t, int64(2), page.TotalCount, "the page should retain the exact filtered total")
	require.Len(t, page.Items, 1, "the sentinel row should be removed from the response")
	require.Equal(t, firstID, page.Items[0].ID, "the newest requested row should be returned")
	require.Equal(t, firstID.String(), page.NextCursor, "the next cursor should identify the final returned row")
	require.NoError(t, mock.ExpectationsWereMet(), "the page query should request limit plus one rows")
}

func TestCodeReviewStore_GetListItemBySessionIDScopesByOrgAndSession(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	sessionID := uuid.New()
	metadataID := uuid.New()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	title := "Code review for acme/repo#42"
	repoName := "acme/repo"

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`m\.session_id = @session_id`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "repository_id", "pull_request_id", "policy_id",
			"base_sha", "head_sha", "from_fork", "trigger_source", "status", "phase", "status_code", "status_message", "retry_at", "last_error_at", "retryable_failure", "decision", "acceptable", "stale",
			"superseded_by_session_id", "review_output_key", "prompt_record_key", "github_review_id",
			"github_review_url", "final_review_body", "failure_reason", "risk_reason_details", "completed_at", "created_at", "retry_eligible", "session_title",
			"repository_name", "github_repo", "github_pr_number", "github_pr_url", "pull_request_title", "pull_request_author", "completed_assessment_outcome",
		}).AddRow(
			metadataID, orgID, sessionID, repoID, uuid.New(), uuid.New(),
			"base", "head", false, models.CodeReviewTriggerSourceAppReviewer, models.CodeReviewSessionStatusRunning, nil, nil, nil, nil, nil, false, nil, nil, false,
			nil, "key", nil, nil, nil, nil, nil, []byte(`[]`), nil, now, false, &title, &repoName, "acme/repo",
			42, "https://github.com/acme/repo/pull/42", "Fix auth bug", "devin", false,
		))

	item, err := NewCodeReviewStore(mock).GetListItemBySessionID(context.Background(), orgID, sessionID)

	require.NoError(t, err, "GetListItemBySessionID should scan the joined review row")
	require.Equal(t, sessionID, item.SessionID, "GetListItemBySessionID should return the requested review")
	require.Equal(t, "Fix auth bug", item.PullRequestTitle, "GetListItemBySessionID should include pull request context")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ListFindingsRanksSeverityExplicitly(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	// severity is a text enum; the query must rank it via CASE rather than
	// sorting alphabetically (which would put medium above critical).
	mock.ExpectQuery(`CASE severity\s+WHEN 'critical' THEN 5\s+WHEN 'high' THEN 4\s+WHEN 'medium' THEN 3\s+WHEN 'low' THEN 2\s+WHEN 'info' THEN 1\s+ELSE 0\s+END DESC`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "agent_result_id", "dedupe_key", "severity",
			"confidence", "path", "start_line", "end_line", "summary", "body", "selected_for_inline", "github_comment_id", "created_at",
		}))

	findings, err := NewCodeReviewStore(mock).ListFindings(context.Background(), orgID, sessionID, false)

	require.NoError(t, err, "ListFindings should order by explicit severity rank")
	require.Empty(t, findings, "ListFindings should return the mocked empty result")
	require.NoError(t, mock.ExpectationsWereMet(), "the severity rank ORDER BY should be present")
}

func TestCodeReviewStore_MarkFindingsSelectedForInlineFiltersByOrgAndSession(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	findingIDs := []uuid.UUID{uuid.New(), uuid.New()}

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectExec("UPDATE code_review_findings").
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 2))

	count, err := NewCodeReviewStore(mock).MarkFindingsSelectedForInline(context.Background(), orgID, sessionID, findingIDs)

	require.NoError(t, err, "MarkFindingsSelectedForInline should mark selected findings")
	require.Equal(t, int64(2), count, "MarkFindingsSelectedForInline should return affected row count")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_ReplaceFindingUpdatesConflictContent(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	sessionID := uuid.New()
	resultID := uuid.New()
	findingID := uuid.New()
	path := "internal/worker/code_review_handler.go"
	startLine := 42
	endLine := 42
	now := time.Date(2026, 6, 30, 6, 30, 0, 0, time.UTC)

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	mock.ExpectQuery(`(?s)ON CONFLICT \(org_id, session_id, dedupe_key\) DO UPDATE\s+SET\s+agent_result_id = EXCLUDED.agent_result_id.*summary = EXCLUDED.summary.*body = EXCLUDED.body.*github_comment_id = COALESCE`).
		WithArgs(
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "org_id", "session_id", "agent_result_id", "dedupe_key", "severity",
			"confidence", "path", "start_line", "end_line", "summary", "body",
			"selected_for_inline", "github_comment_id", "created_at",
		}).AddRow(findingID, orgID, sessionID, &resultID, "internal/worker/code_review_handler.go:42:42:missing coverage",
			models.CodeReviewFindingSeverityMedium, models.CodeReviewFindingConfidenceHigh,
			&path, &startLine, &endLine, "Missing coverage", "Use the orchestrator wording.", false, nil, now))

	finding := &models.CodeReviewFinding{
		OrgID:         orgID,
		SessionID:     sessionID,
		AgentResultID: &resultID,
		DedupeKey:     "internal/worker/code_review_handler.go:42:42:missing coverage",
		Severity:      models.CodeReviewFindingSeverityMedium,
		Confidence:    models.CodeReviewFindingConfidenceHigh,
		Path:          &path,
		StartLine:     &startLine,
		EndLine:       &endLine,
		Summary:       "Missing coverage",
		Body:          "Use the orchestrator wording.",
	}

	err = NewCodeReviewStore(mock).ReplaceFinding(context.Background(), finding)

	require.NoError(t, err, "ReplaceFinding should replace existing finding content on dedupe conflicts")
	require.Equal(t, findingID, finding.ID, "ReplaceFinding should scan the returned finding")
	require.Equal(t, "Use the orchestrator wording.", finding.Body, "ReplaceFinding should expose the replacement body")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func TestCodeReviewStore_GetRiskReasonsBySessionPreservesValues(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "test should create the database mock")
	defer mock.Close()
	orgID := uuid.New()
	sessionID := uuid.New()
	mock.ExpectQuery("SELECT risk_reason_details").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID}).
		WillReturnRows(pgxmock.NewRows([]string{"risk_reason_details"}).AddRow([]byte(`[
			{"code":"lines_limit_exceeded","actual":431,"limit":300},
			{"code":"retired_reason","subject":"ignored"}
		]`)))

	reasons, err := NewCodeReviewStore(mock).GetRiskReasonsBySession(context.Background(), orgID, sessionID)

	require.NoError(t, err, "risk reason details should decode")
	require.Equal(t, []models.CodeReviewRiskReason{{
		Code: models.CodeReviewRiskReasonLinesLimitExceeded, Actual: 431, Limit: 300,
	}}, reasons, "known risk reasons should retain actual and limit values while unknown historical reasons are ignored")
	require.NoError(t, mock.ExpectationsWereMet(), "all database expectations should be met")
}

func mustCodeReviewPolicyJSON(t *testing.T, config models.CodeReviewPolicyConfig) ([]byte, []byte, []byte) {
	t.Helper()
	descriptionPolicy, err := json.Marshal(config.DescriptionPolicy)
	require.NoError(t, err, "description policy should marshal")
	riskPolicy, err := json.Marshal(config.RiskPolicy)
	require.NoError(t, err, "risk policy should marshal")
	agentRoster, err := json.Marshal(config.AgentRoster)
	require.NoError(t, err, "agent roster should marshal")
	return descriptionPolicy, riskPolicy, agentRoster
}

func codeReviewGitHubTriggerColumns() []string {
	return []string{
		"id", "org_id", "repository_id", "installation_id", "active", "version",
		"team_slug", "team_name", "team_id", "repo_permission", "created_by_user_id", "created_at",
	}
}

func TestListRepositoryReviewPolicyVersionsBoundsLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		requested int
		query     int
	}{
		{name: "default", requested: 0, query: 26},
		{name: "explicit", requested: 7, query: 8},
		{name: "oversized", requested: math.MaxInt, query: 51},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "create an isolated repository history store")
			t.Cleanup(mock.Close)
			orgID, repoID := uuid.New(), uuid.New()
			mock.ExpectQuery("LIMIT").
				WithArgs(orgID, repoID, (*int)(nil), tt.query).
				WillReturnRows(pgxmock.NewRows([]string{"id"}))
			history, more, err := NewCodeReviewStore(mock).ListRepositoryReviewPolicyVersions(context.Background(), orgID, repoID, nil, tt.requested)
			require.NoError(t, err, "history should use a bounded query with one lookahead row")
			require.Empty(t, history, "an empty repository history remains empty")
			require.False(t, more, "a page with no results cannot have a cursor")
			require.NoError(t, mock.ExpectationsWereMet(), "history uses tenant and repository scope with the exact query limit")
		})
	}
}
