package db

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func newRepositoryPolicyPostgres(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL for repository policy migration and concurrency proof")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err, "connect to disposable PostgreSQL")
	t.Cleanup(func() { require.NoError(t, admin.Close(context.Background()), "close admin connection") })
	schema := "repo_policy_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err, "create isolated schema")
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err, "remove isolated schema")
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err, "parse disposable PostgreSQL URL")
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["application_name"] = schema
	cfg.MaxConns = 5
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err, "create bounded connection pool")
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `
		CREATE TABLE organizations (id uuid PRIMARY KEY);
		CREATE TABLE code_review_session_metadata (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			status text NOT NULL, github_review_id bigint, decision text, acceptable boolean
		);
		CREATE TABLE repositories (id uuid PRIMARY KEY, org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE, UNIQUE (org_id,id));
		CREATE TABLE code_review_policies (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			repository_id uuid REFERENCES repositories(id) ON DELETE CASCADE,
			active boolean NOT NULL DEFAULT true,
			version int NOT NULL,
			enabled boolean NOT NULL,
			approval_mode text NOT NULL,
			review_instructions text NOT NULL DEFAULT '',
			automated_approval_policy text NOT NULL DEFAULT '',
			description_policy jsonb NOT NULL,
			risk_policy jsonb NOT NULL,
			agent_roster jsonb NOT NULL,
			inline_comment_limit int NOT NULL,
			created_by_user_id uuid,
			created_at timestamptz NOT NULL DEFAULT now(),
			scheduling_policy jsonb NOT NULL DEFAULT '{}',
			continuation_policy jsonb NOT NULL DEFAULT '{}',
			UNIQUE (org_id, id),
			CONSTRAINT chk_code_review_policies_active_org_scope CHECK (NOT active OR repository_id IS NULL)
		);
		CREATE UNIQUE INDEX policy_version ON code_review_policies (org_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), version);
		CREATE UNIQUE INDEX policy_org_active ON code_review_policies (org_id) WHERE active AND repository_id IS NULL;
		CREATE TABLE jobs(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),org_id uuid NOT NULL,queue text NOT NULL,job_type text NOT NULL,
			payload jsonb NOT NULL,priority int NOT NULL,dedupe_key text,status text NOT NULL DEFAULT 'pending',
			run_at timestamptz NOT NULL DEFAULT now(),max_attempts int NOT NULL DEFAULT 3);
		CREATE UNIQUE INDEX jobs_dedupe ON jobs (dedupe_key) WHERE dedupe_key IS NOT NULL;
	`)
	require.NoError(t, err, "create pre-migration policy schema")
	return pool, ctx
}

func repositoryPolicyMigration(t *testing.T, direction string) string {
	t.Helper()
	sql, err := os.ReadFile(filepath.Join("..", "..", "migrations", "000399_repository_code_review_policy."+direction+".sql"))
	require.NoError(t, err, "load repository policy migration")
	return string(sql)
}

func TestCodeReviewRepositoryPolicyPostgresLifecycle(t *testing.T) {
	t.Parallel()
	pool, ctx := newRepositoryPolicyPostgres(t)
	up, down := repositoryPolicyMigration(t, "up"), repositoryPolicyMigration(t, "down")
	_, err := pool.Exec(ctx, up)
	require.NoError(t, err, "apply repository policy migration")
	_, err = pool.Exec(ctx, down)
	require.NoError(t, err, "down migration should succeed with no modern revisions")
	_, err = pool.Exec(ctx, up)
	require.NoError(t, err, "reapply expanded schema")

	orgID, otherOrg, repoA, repoB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO organizations VALUES ($1),($2)`, orgID, otherOrg)
	require.NoError(t, err, "initialize tenants")
	_, err = pool.Exec(ctx, `INSERT INTO repositories VALUES ($1,$3),($2,$3)`, repoA, repoB, orgID)
	require.NoError(t, err, "initialize repository scopes")
	legacy := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO code_review_policies
		(id,org_id,repository_id,active,version,enabled,approval_mode,description_policy,risk_policy,agent_roster,inline_comment_limit) VALUES
		($1,$2,$3,false,8,true,'comment_only','{}','{}','{}',4)`, legacy, orgID, repoA)
	require.NoError(t, err, "retain retired repository version")
	_, err = pool.Exec(ctx, `UPDATE code_review_policies SET active = true WHERE id = $1`, legacy)
	require.True(t, pgConstraint(err, "23514"), "retired repository rows cannot reactivate")
	_, err = pool.Exec(ctx, `UPDATE code_review_policies SET org_id = $2 WHERE id = $1`, legacy, otherOrg)
	require.True(t, pgConstraint(err, "23503"), "repository policy tenant must match repository tenant")

	store := NewCodeReviewStore(pool)
	store.SetJobStore(NewJobStore(pool))
	state, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoA)
	require.NoError(t, err, "read legacy-only scope")
	require.Equal(t, models.CodeReviewRepositoryPolicyRevision{}, state.Revision, "legacy revision is excluded from edit token")
	require.Nil(t, state.EffectivePolicyID, "read without org version should avoid writes")
	_, err = store.GetRepositoryReviewPolicy(ctx, otherOrg, repoA)
	require.ErrorIs(t, err, pgx.ErrNoRows, "repository reads enforce tenant ownership")

	changed := map[string]json.RawMessage{
		"agent_roster.require_reviewer_quorum":   json.RawMessage(`2`),
		"automated_approval_policy":              json.RawMessage(`""`),
		"review_instructions":                    json.RawMessage(`"  repository instructions  "`),
		"risk_policy.eligible_authors":           json.RawMessage(`[]`),
		"scheduling_policy.quiet_period_seconds": json.RawMessage(`0`),
	}
	edit := models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: state.Revision, Set: changed}
	first, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoA, edit, nil, nil)
	require.NoError(t, err, "first save should materialize parent and local policy")
	require.Equal(t, models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: 1, RepositoryVersion: 9}, first.Revision, "modern version should allocate above legacy")
	require.Equal(t, "  repository instructions  ", first.Config.ReviewInstructions, "the modern snapshot must preserve exact prompt text")
	require.Equal(t, "", first.Config.AutomatedApprovalPolicy, "blank guidance should survive snapshot insertion")
	require.Equal(t, []string{}, first.Config.RiskPolicy.EligibleAuthors, "pinned empty list should survive snapshot insertion")

	read, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoA)
	require.NoError(t, err, "read stored policy")
	require.Equal(t, first.Config, read.Config, "repository GET and write response should use the same snapshot decoder")
	edit.ExpectedRevision = read.Revision
	same, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoA, edit, nil, nil)
	require.NoError(t, err, "identical edit with current token should succeed")
	require.Nil(t, same.EditPolicyID, "identical edit should avoid another version")
	require.Equal(t, read.Revision, same.Revision, "no-op should keep revision")
	sibling, err := store.ResolveRepositoryReviewPolicy(ctx, orgID, repoB)
	require.NoError(t, err, "sibling should receive materialized parent")
	require.Equal(t, 1, sibling.Policy.Version, "all inherited repositories should reuse the parent")

	parent := read.OrganizationConfig
	parent.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
	parent.AgentRoster.ReviewerCount = 1
	parent.AgentRoster.RequireReviewerQuorum = 1
	_, err = store.SavePolicyExpectingVersion(ctx, orgID, parent, 1, nil)
	var conflict *CodeReviewPolicyInheritanceConflict
	require.ErrorAs(t, err, &conflict, "parent edit with incompatible child should reject atomically")
	require.Equal(t, []CodeReviewPolicyInheritanceIssue{{repoA, "automated_approval_policy"}, {repoA, "agent_roster.require_reviewer_quorum"}}, conflict.Repositories, "conflict should identify every independently invalid setting")
	parent.AgentRoster = read.OrganizationConfig.AgentRoster
	parent.ApprovalMode = models.CodeReviewApprovalModeCommentOnly
	parent.AutomatedApprovalPolicy = "new org guidance"
	parent.RiskPolicy.EligibleAuthors = []string{"org-author"}
	updated, err := store.SavePolicyExpectingVersion(ctx, orgID, parent, 1, nil)
	require.NoError(t, err, "parent edit hidden by pins should be allowed")
	retained, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoA)
	require.NoError(t, err, "read pinned child after parent edit")
	require.Equal(t, read.EffectivePolicyID, retained.EffectivePolicyID, "pinned fields alone should not churn execution identity")
	parent.RiskPolicy.EligibleAuthorTeams = []string{"example/reviewers"}
	updated, err = store.SavePolicyExpectingVersion(ctx, orgID, parent, updated.Version, nil)
	require.NoError(t, err, "inherited fields should fan out to active customizations")
	propagated, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoA)
	require.NoError(t, err, "read propagated revision")
	require.Equal(t, models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: updated.Version, RepositoryVersion: 10}, propagated.Revision, "inherited changes should advance both tokens")
	require.Equal(t, []string{"example/reviewers"}, propagated.Config.RiskPolicy.EligibleAuthorTeams, "teams should inherit independently from authors")
	require.Equal(t, []models.CodeReviewRepositoryPolicyRevisionChange{{
		RepositoryID: repoA, PreviousPolicyID: *retained.EffectivePolicyID, PolicyID: *propagated.EffectivePolicyID,
		Version: propagated.Revision.RepositoryVersion, ChangedKeys: []string{"risk_policy.eligible_author_teams"},
	}}, updated.PropagatedRepositoryVersions, "organization audit metadata should identify the committed child transition")

	reset, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoA,
		models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: propagated.Revision, Inherit: propagated.OverriddenKeys}, nil, nil)
	require.NoError(t, err, "inheriting every remaining override should create a durable reset revision")
	require.Equal(t, &updated.ID, reset.EffectivePolicyID, "reset should immediately use the parent execution snapshot")
	_, err = store.EditRepositoryReviewPolicy(ctx, orgID, repoA,
		models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: propagated.Revision, Set: changed}, nil, nil)
	var stale *CodeReviewRepositoryPolicyConflict
	require.ErrorAs(t, err, &stale, "autosave captured before reset should conflict")
	require.Equal(t, reset.Revision, stale.Revision, "conflict should return the current revision")
	history, more, err := store.ListRepositoryReviewPolicyVersions(ctx, orgID, repoA, nil, 3)
	require.NoError(t, err, "read modern revision history")
	require.False(t, more, "exactly three modern revisions fit on a three-record page")
	require.Equal(t, []int{11, 10, 9}, []int{history[0].Version, history[1].Version, history[2].Version}, "history should contain edits, fanout and reset, excluding legacy")
	resetKind := models.CodeReviewRepositoryPolicyReset
	require.Equal(t, &resetKind, reset.EditChangeKind, "PATCH must return the committed reset kind for its audit event")
	require.Equal(t, history[0].RepositoryChangeKind, reset.EditChangeKind, "audit metadata must agree with persisted repository history")
	require.Equal(t, []string{"risk_policy.eligible_author_teams"}, history[1].ChangedKeys, "fanout history should name the inherited change")
	require.Equal(t, updated.Version, history[1].BaseOrgPolicyVersion, "fanout history should identify its origin")
	require.Equal(t, []string{"agent_roster.require_reviewer_quorum", "automated_approval_policy", "review_instructions", "risk_policy.eligible_authors", "scheduling_policy.quiet_period_seconds"}, history[2].ChangedKeys, "initial history should identify explicit choices")
	restored, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoA,
		models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: reset.Revision, RestorePolicyID: first.EditPolicyID}, nil, nil)
	require.NoError(t, err, "restore should accept original modern revision")
	require.Equal(t, propagated.Config, restored.Config, "restore should reapply only pins against today's parent")
	_, err = store.EditRepositoryReviewPolicy(ctx, orgID, repoA,
		models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: restored.Revision, RestorePolicyID: reset.EditPolicyID}, nil, nil)
	require.NoError(t, err, "restore of a reset should clear the repository's pins")
	_, err = pool.Exec(ctx, down)
	require.ErrorContains(t, err, "repository code review revisions are durable", "down migration must fail with retained modern history even after reset")
	var jobs int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE org_id = $1`, orgID).Scan(&jobs)
	require.NoError(t, err, "inspect transactional rank refreshes after downgrade failure")
	require.Equal(t, 6, jobs, "exactly one rank refresh per committed mutation")
	_, err = store.GetPolicyByID(ctx, orgID, legacy)
	require.NoError(t, err, "old decisions should still read their legacy snapshot")
	inherited, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoB)
	require.NoError(t, err, "read the inherited sibling before cascade verification")
	_, err = store.EditRepositoryReviewPolicy(ctx, orgID, repoB,
		models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: inherited.Revision, Set: changed}, nil, nil)
	require.NoError(t, err, "create an active policy alongside the inactive reset and historical rows")
	_, err = pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID)
	require.NoError(t, err, "self-referencing base restriction must preserve organization and repository cascades")
	var policies int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM code_review_policies WHERE org_id = $1`, orgID).Scan(&policies)
	require.NoError(t, err, "inspect cascade cleanup")
	require.Zero(t, policies, "organization cascade must delete all organization and repository policies")
}

func TestCodeReviewRepositoryPolicyPostgresConcurrentFirstWrite(t *testing.T) {
	t.Parallel()
	pool, ctx := newRepositoryPolicyPostgres(t)
	_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
	require.NoError(t, err, "apply repository policy migration")
	orgID, repoID := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO organizations VALUES ($1)`, orgID)
	require.NoError(t, err, "initialize tenant")
	_, err = pool.Exec(ctx, `INSERT INTO repositories VALUES ($1,$2)`, repoID, orgID)
	require.NoError(t, err, "initialize repository")
	store := NewCodeReviewStore(pool)
	// First materialization must use the caller's transaction even when a
	// concurrent editor is already waiting for the organization policy lock.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "start an admission transaction")
	defer func() { _ = tx.Rollback(ctx) }()
	pinned, err := NewCodeReviewStore(tx).EnsureRepositoryReviewPolicy(ctx, orgID, repoID)
	require.NoError(t, err, "ensure should materialize safely inside the caller transaction")
	outcomes := make(chan error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			_, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoID, models.CodeReviewRepositoryPolicyEdit{
				ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{},
				Set:              map[string]json.RawMessage{"enabled": json.RawMessage(`false`)},
			}, nil, nil)
			outcomes <- err
		})
	}
	close(start)
	require.NoError(t, tx.Commit(ctx), "commit durable admission snapshot")
	wg.Wait()
	close(outcomes)
	for err := range outcomes {
		var conflict *CodeReviewRepositoryPolicyConflict
		require.ErrorAs(t, err, &conflict, "editor with pre-materialization token should receive conflict")
		require.Equal(t, models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: 1}, conflict.Revision, "conflict should expose the materialized version")
	}
	reused, err := store.EnsureRepositoryReviewPolicy(ctx, orgID, repoID)
	require.NoError(t, err, "subsequent admission should reuse the persisted snapshot")
	require.Equal(t, pinned.Policy.ID, reused.Policy.ID, "materialization should be idempotent")
}

func TestCodeReviewRepositoryPolicyPostgresFanoutWithAdmissions(t *testing.T) {
	t.Parallel()
	pool, ctx := newRepositoryPolicyPostgres(t)
	_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
	require.NoError(t, err, "apply repository policy migration")
	orgID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO organizations VALUES ($1)`, orgID)
	require.NoError(t, err, "initialize tenant")
	store := NewCodeReviewStore(pool)
	parent := models.DefaultCodeReviewPolicyConfig()
	parent.ReviewInstructions = "initial parent instructions"
	before, err := store.SavePolicy(ctx, orgID, parent, nil)
	require.NoError(t, err, "create parent")
	const repositoryCount = 48
	repositories := make([]uuid.UUID, repositoryCount)
	initial := make([]models.CodeReviewRepositoryPolicy, repositoryCount)
	for i := range repositories {
		repoID := uuid.New()
		repositories[i] = repoID
		_, err := pool.Exec(ctx, `INSERT INTO repositories VALUES ($1,$2)`, repoID, orgID)
		require.NoError(t, err, "create repository")
		initial[i], err = store.EditRepositoryReviewPolicy(ctx, orgID, repoID, models.CodeReviewRepositoryPolicyEdit{
			ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: before.Version},
			Set:              map[string]json.RawMessage{"review_instructions": json.RawMessage(`"initial parent instructions"`)},
		}, nil, nil)
		require.NoError(t, err, "an equal-value pin should create repository ownership")
	}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "start lock-holder transaction")
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, lockCodeReviewPolicy(ctx, tx, orgID), "hold the shared policy lock")

	type parentWrite struct {
		record models.CodeReviewPolicyRecord
		err    error
	}
	written := make(chan parentWrite, 1)
	parent.InlineCommentLimit++
	start := time.Now()
	go func() {
		record, err := store.SavePolicyExpectingVersion(ctx, orgID, parent, before.Version, nil)
		written <- parentWrite{record, err}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE application_name = current_setting('application_name')
				AND wait_event = 'advisory' AND query LIKE 'SELECT pg_advisory_xact_lock%')`).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, time.Millisecond, "writer should contend on the policy lock")
	for _, repoID := range repositories[:4] {
		resolved, err := store.EnsureRepositoryReviewPolicy(ctx, orgID, repoID)
		require.NoError(t, err, "admission should read an existing snapshot while writer waits")
		require.Equal(t, parent.InlineCommentLimit-1, resolved.Config.InlineCommentLimit, "admission should observe the committed snapshot")
	}
	release := time.Now()
	require.NoError(t, tx.Commit(ctx), "release organization policy lock")
	for _, repoID := range repositories[:4] {
		policy, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID)
		require.NoError(t, err, "editor read should not block on pending fanout")
		require.Equal(t, policy.OrganizationConfig.InlineCommentLimit, policy.Config.InlineCommentLimit, "parent and inherited value should share one committed snapshot")
	}
	after := <-written
	require.NoError(t, after.err, "fanout should commit successfully")
	t.Logf("%d repository fanout: %v writer elapsed, %v through release of the intentionally held lock, %v after release",
		repositoryCount, time.Since(start), release.Sub(start), time.Since(release))
	for i, repoID := range repositories {
		policy, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID)
		require.NoError(t, err, "read refreshed repository")
		require.Equal(t, models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: after.record.Version, RepositoryVersion: 2}, policy.Revision, "fanout should advance every affected repository")
		require.NotEqual(t, initial[i].EffectivePolicyID, policy.EffectivePolicyID, "inherited change should replace execution identity")
		require.Equal(t, "initial parent instructions", policy.Config.ReviewInstructions, "equal-value pin should remain explicitly owned")
	}
}

func TestCodeReviewPublicationPolicyFencePostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		organization bool
	}{
		{name: "repository edit"},
		{name: "organization edit", organization: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, ctx := newRepositoryPolicyPostgres(t)
			_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
			require.NoError(t, err, "apply repository policy migration")
			orgID, repoA, repoB := uuid.New(), uuid.New(), uuid.New()
			_, err = pool.Exec(ctx, `INSERT INTO organizations VALUES ($1)`, orgID)
			require.NoError(t, err, "create tenant")
			_, err = pool.Exec(ctx, `INSERT INTO repositories VALUES ($1,$3),($2,$3)`, repoA, repoB, orgID)
			require.NoError(t, err, "create independent repositories")
			store := NewCodeReviewStore(pool)
			policy := models.DefaultCodeReviewPolicyConfig()
			policy.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
			before, err := store.SavePolicy(ctx, orgID, policy, nil)
			require.NoError(t, err, "enable approval before publication")
			tx, err := pool.Begin(ctx)
			require.NoError(t, err, "open the publisher transaction")
			defer func() { _ = tx.Rollback(ctx) }()
			written := make(chan error, 1)
			err = RunWithCodeReviewPublicationPolicyFence(ctx, tx, orgID, repoA, func(fence DBTX) error {
				current, readErr := NewCodeReviewStore(fence).ResolveRepositoryReviewPolicy(ctx, orgID, repoA)
				require.NoError(t, readErr, "read effective policy under the send fence")
				require.Equal(t, before.ID, current.Policy.ID, "the send must use the committed policy")
				other, beginErr := pool.Begin(ctx)
				require.NoError(t, beginErr, "open an independent publisher transaction")
				defer func() { _ = other.Rollback(ctx) }()
				require.NoError(t, RunWithCodeReviewPublicationPolicyFence(ctx, other, orgID, repoB, func(DBTX) error { return nil }), "shared policy fences must allow independent publications")
				require.NoError(t, other.Rollback(ctx), "release the second publisher connection")
				if !tt.organization {
					_, editErr := store.EditRepositoryReviewPolicy(ctx, orgID, repoB, models.CodeReviewRepositoryPolicyEdit{
						ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: before.Version},
						Set:              map[string]json.RawMessage{"approval_mode": json.RawMessage(`"comment_only"`)},
					}, nil, nil)
					require.NoError(t, editErr, "an unrelated repository edit must commit during the send")
				}
				go func() {
					if tt.organization {
						policy.ApprovalMode = models.CodeReviewApprovalModeCommentOnly
						_, err := store.SavePolicy(ctx, orgID, policy, nil)
						written <- err
						return
					}
					_, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoA, models.CodeReviewRepositoryPolicyEdit{
						ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: before.Version},
						Set:              map[string]json.RawMessage{"approval_mode": json.RawMessage(`"comment_only"`)},
					}, nil, nil)
					written <- err
				}()
				require.Eventually(t, func() bool {
					var waiting bool
					queryErr := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
						WHERE application_name = current_setting('application_name')
						AND wait_event = 'advisory' AND query LIKE 'SELECT pg_advisory_xact_lock%')`).Scan(&waiting)
					return queryErr == nil && waiting
				}, 3*time.Second, time.Millisecond, "the policy change must wait for the in-flight send")
				stillActive, readErr := store.ResolveRepositoryReviewPolicy(ctx, orgID, repoA)
				require.NoError(t, readErr, "policy reads must remain usable during publication")
				require.Equal(t, before.ID, stillActive.Policy.ID, "the writer must leave the old policy committed until the send finishes")
				return nil
			})
			require.NoError(t, err, "leave the isolated publication send fence")
			select {
			case err := <-written:
				require.NoError(t, err, "the writer must commit after send while publisher settlement remains open")
			case <-ctx.Done():
				t.Fatal("the writer did not resume after the send fence")
			}
			current, err := store.ResolveRepositoryReviewPolicy(ctx, orgID, repoA)
			require.NoError(t, err, "load the changed policy after the send")
			require.Equal(t, models.CodeReviewApprovalModeCommentOnly, current.Config.ApprovalMode, "later publishers must observe the committed approval restriction")
		})
	}
}

func TestCodeReviewPolicyPostgresWriterLockWaitIsBounded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		repositoryWrite  bool
		publicationFence bool
	}{
		{name: "organization write blocked by publication", publicationFence: true},
		{name: "repository write blocked by publication", repositoryWrite: true, publicationFence: true},
		{name: "repository write blocked by organization serialization", repositoryWrite: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, ctx := newRepositoryPolicyPostgres(t)
			_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
			require.NoError(t, err, "apply repository settings schema")
			orgID, repoID := uuid.New(), uuid.New()
			_, err = pool.Exec(ctx, `INSERT INTO organizations VALUES ($1)`, orgID)
			require.NoError(t, err, "create tenant fixture")
			_, err = pool.Exec(ctx, `INSERT INTO repositories VALUES ($1,$2)`, repoID, orgID)
			require.NoError(t, err, "create repository fixture")
			store := NewCodeReviewStore(pool)
			original, err := store.EnsureRepositoryReviewPolicy(ctx, orgID, repoID)
			require.NoError(t, err, "persist the original organization policy")
			hold, err := pool.Begin(ctx)
			require.NoError(t, err, "open competing lock transaction")
			defer func() { _ = hold.Rollback(ctx) }()
			if tt.publicationFence {
				require.NoError(t, lockCodeReviewPolicyPublication(ctx, hold, orgID, nil, true), "hold the shared organization publication fence")
				require.NoError(t, lockCodeReviewPolicyPublication(ctx, hold, orgID, &repoID, true), "hold the shared repository publication fence")
			} else {
				require.NoError(t, lockCodeReviewPolicy(ctx, hold, orgID), "hold the organization writer lock")
			}
			write := func(ctx context.Context) error {
				if tt.repositoryWrite {
					_, err := store.EditRepositoryReviewPolicy(ctx, orgID, repoID, models.CodeReviewRepositoryPolicyEdit{
						ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: original.Policy.Version},
						Set:              map[string]json.RawMessage{"enabled": json.RawMessage("false")},
					}, nil, nil)
					return err
				}
				config := original.Config
				config.Enabled = false
				_, err := store.SavePolicyExpectingVersion(ctx, orgID, config, original.Policy.Version, nil)
				return err
			}
			deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = write(deadline)
			cancel()
			require.ErrorIs(t, err, ErrCodeReviewPolicyWriteBusy, "the database must stop a waiting writer before the surrounding request deadline")
			var postgres *pgconn.PgError
			require.ErrorAs(t, err, &postgres, "contention should originate from PostgreSQL")
			require.Equal(t, "55P03", postgres.Code, "PostgreSQL lock_timeout should cancel the wait")
			unchanged, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID)
			require.NoError(t, err, "read policy after writer timeout while the competing lock is still held")
			require.Equal(t, models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: original.Policy.Version}, unchanged.Revision, "a timed-out write must leave both edit tokens unchanged")
			require.Equal(t, &original.Policy.ID, unchanged.EffectivePolicyID, "a timed-out write must not replace the execution snapshot")
			require.NoError(t, hold.Rollback(ctx), "release competing lock")
			require.NoError(t, write(ctx), "the same draft should save with the original edit token after contention passes")
			saved, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID)
			require.NoError(t, err, "read retried write")
			require.False(t, saved.Config.Enabled, "the expected change should take effect only after retry")
		})
	}
}

func TestCodeReviewPolicyPostgresNestedWritePreservesLockTimeout(t *testing.T) {
	t.Parallel()
	pool, ctx := newRepositoryPolicyPostgres(t)
	_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
	require.NoError(t, err, "apply repository settings schema")
	orgID := uuid.New()
	_, err = pool.Exec(ctx, "INSERT INTO organizations VALUES ($1)", orgID)
	require.NoError(t, err, "create a tenant with no saved policy")
	admission, err := pool.Begin(ctx)
	require.NoError(t, err, "begin the outer review admission transaction")
	defer func() { _ = admission.Rollback(ctx) }()
	_, err = admission.Exec(ctx, "SET LOCAL lock_timeout = '15s'")
	require.NoError(t, err, "set the admission transaction's existing lock timeout")
	record, err := NewCodeReviewStore(admission).SavePolicy(ctx, orgID, models.DefaultCodeReviewPolicyConfig(), nil)
	require.NoError(t, err, "materialize the first policy through the same nested write as the storage-layer scheduler")
	require.Equal(t, 1, record.Version, "the tenant's first policy must be materialized")
	var timeout string
	require.NoError(t, admission.QueryRow(ctx, "SHOW lock_timeout").Scan(&timeout), "inspect the outer lock timeout after releasing the savepoint")
	require.Equal(t, "15s", timeout, "the policy writer budget must not shorten later admission lock waits")
}

func TestRepositoryPolicyPostgresInheritedContinuationEncoding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, stored string
		want         *models.CodeReviewContinuationPolicy
	}{
		{name: "legacy empty object is omitted", stored: `{}`},
		{name: "explicitly disabled remains encoded", stored: `{"enabled":false}`, want: &models.CodeReviewContinuationPolicy{}},
		{name: "enabled remains encoded", stored: `{"enabled":true}`, want: &models.CodeReviewContinuationPolicy{Enabled: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool, ctx := newRepositoryPolicyPostgres(t)
			_, err := pool.Exec(ctx, repositoryPolicyMigration(t, "up"))
			require.NoError(t, err, "apply repository policy schema")
			org, repo := uuid.New(), uuid.New()
			_, err = pool.Exec(ctx, "INSERT INTO organizations VALUES ($1)", org)
			require.NoError(t, err, "create a tenant")
			_, err = pool.Exec(ctx, "INSERT INTO repositories VALUES ($1,$2)", repo, org)
			require.NoError(t, err, "create a fully inherited repository")
			store := NewCodeReviewStore(pool)
			_, err = store.EnsureRepositoryReviewPolicy(ctx, org, repo)
			require.NoError(t, err, "materialize the initial policy")
			_, err = pool.Exec(ctx, "UPDATE code_review_policies SET continuation_policy=$2::jsonb WHERE org_id=$1 AND repository_id IS NULL", org, tt.stored)
			require.NoError(t, err, "seed the exact stored continuation value")
			parent, err := store.ResolvePolicy(ctx, org)
			require.NoError(t, err, "resolve the legacy organization reader record")
			inherited, err := store.ResolveRepositoryReviewPolicy(ctx, org, repo)
			require.NoError(t, err, "resolve the effective policy for the inherited repository")
			require.Equal(t, parent.Policy.ID, inherited.Policy.ID, "both resolvers should identify the same policy revision")
			require.Equal(t, tt.want, parent.Policy.ContinuationPolicy, "the legacy reader defines the expected record encoding")
			require.Equal(t, tt.want, inherited.Policy.ContinuationPolicy, "the repository resolver must preserve the same omission and explicit values")
			require.Equal(t, parent.Config.ContinuationPolicy.Effective(), inherited.Config.ContinuationPolicy.Effective(), "record encoding must not change effective continuation")
		})
	}
}
