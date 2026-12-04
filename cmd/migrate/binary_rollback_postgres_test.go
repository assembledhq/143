package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/crypto"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/services/packagecredentials"
	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestInactiveBinaryRollbackPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, mutation, refusal string
		workerURL               bool
		source                  bool
		schema                  uint
	}{
		{name: "inactive schema"},
		{name: "worker pool settings", workerURL: true},
		{name: "worker pool settings dirty ledger", workerURL: true, mutation: "UPDATE schema_migrations SET dirty=true", refusal: "expected clean migration 392"},
		{name: "worker pool settings enabled participation", workerURL: true, mutation: "UPDATE caller_send_intent_control SET intents_enabled=true", refusal: "caller participation"},
		{name: "dirty ledger", mutation: "UPDATE schema_migrations SET dirty=true", refusal: "expected clean migration 392"},
		{name: "different schema", mutation: "UPDATE schema_migrations SET version=393", refusal: "expected clean migration 392"},
		{name: "missing control", mutation: "DELETE FROM caller_send_intent_control", refusal: "caller participation"},
		{name: "enabled participation", mutation: "UPDATE caller_send_intent_control SET intents_enabled=true", refusal: "caller participation"},
		{name: "incomplete readiness", mutation: "UPDATE caller_send_intent_control SET schema_ready=false", refusal: "caller participation"},
		{name: "retained unsupported status", mutation: "UPDATE code_review_session_metadata SET status_code='code_reviewer_dispatch_unresolved'", refusal: "retained caller history"},
		{name: "retained lifecycle stamp", mutation: "ALTER TABLE sessions DISABLE TRIGGER USER; UPDATE sessions SET lifecycle_version=1", refusal: "lifecycle activation"},
	}
	original := len(tests)
	for i := 0; i < original; i++ {
		binary393 := tests[i]
		binary393.name = "binary schema393 " + binary393.name
		binary393.schema = 393
		binary393.refusal = strings.ReplaceAll(binary393.refusal, "392", "393")
		if binary393.name == "binary schema393 different schema" {
			binary393.mutation = "UPDATE schema_migrations SET version=392"
		}
		tests = append(tests, binary393)
		tc := tests[i]
		tc.name = "source revert " + tc.name
		tc.source = true
		if tc.name == "source revert different schema" {
			tc.mutation = "UPDATE schema_migrations SET version=400"
		}
		tc.refusal = strings.ReplaceAll(tc.refusal, "392", "393")
		if strings.Contains(tc.name, "dirty ledger") {
			tc.refusal = "dirty migration ledger"
		}
		if tc.name == "source revert different schema" {
			tc.refusal = "schema through 399 only"
		}
		tests = append(tests, tc)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, conn := newContentMigrationPostgres(t, false)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			schema := uint(392)
			if tt.schema != 0 {
				schema = tt.schema
			}
			if tt.source {
				schema = inactiveRuntimeSchemaVersion
			}
			require.NoError(t, m.Migrate(schema), "install the historical inactive schema supported by binary rollback")
			f := seedCallerIntentMigrationLegacy(t, ctx, conn)
			seedCallerDispatchStatusMigrationMetadata(t, ctx, conn, f)
			if schema >= 393 {
				seedInactiveRollbackCredential(t, ctx, conn, f.org)
			}
			if tt.mutation != "" {
				_, err := conn.Exec(ctx, tt.mutation)
				require.NoError(t, err, "construct the isolated refusal state")
			}
			snapshot := func() string {
				var value string
				query := `SELECT jsonb_build_object('ledger',(SELECT jsonb_agg(to_jsonb(x)) FROM schema_migrations x),'control',(SELECT jsonb_agg(to_jsonb(x)) FROM caller_send_intent_control x),'sessions',(SELECT jsonb_agg(to_jsonb(x) ORDER BY id) FROM sessions x),'metadata',(SELECT jsonb_agg(to_jsonb(x) ORDER BY id) FROM code_review_session_metadata x))`
				if schema >= 393 {
					query += ` || jsonb_build_object('credentials',(SELECT jsonb_agg(to_jsonb(x) ORDER BY id) FROM package_registry_credentials x))`
				}
				err := conn.QueryRow(ctx, "SELECT ("+query+")::text").Scan(&value)
				require.NoError(t, err, "capture exact ledger, control and business state")
				return value
			}
			before := snapshot()
			rawURL := conn.Config().ConnString()
			if tt.workerURL {
				parsed, err := url.Parse(rawURL)
				require.NoError(t, err, "parse fixture URL for worker pool setting")
				query := parsed.Query()
				query.Set("pool_max_conns", "4")
				parsed.RawQuery = query.Encode()
				rawURL = parsed.String()
			}
			var err error
			if tt.source {
				err = verifyRuntimeRevertBeforeUp(ctx, m, rawURL)
				if err == nil {
					err = verifyInactiveRuntimeSchema(ctx, rawURL, inactiveRuntimeSchemaVersion)
				}
			} else {
				err = verifyInactiveBinaryRollback(ctx, rawURL, schema)
			}
			if tt.refusal == "" {
				require.NoError(t, err, "clean inactive schema should permit binary-only rollback")
			} else {
				require.ErrorContains(t, err, tt.refusal, "unsafe rollback state must be refused")
			}
			require.Equal(t, before, snapshot(), "inspection must preserve exact ledger, activation and business data")
		})
	}
}

func seedInactiveRollbackCredential(t *testing.T, ctx context.Context, conn *pgx.Conn, org uuid.UUID) {
	t.Helper()
	integration, repository := uuid.New(), uuid.New()
	_, err := conn.Exec(ctx, `INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, integration, org)
	require.NoError(t, err, "seed the synthetic credential repository integration")
	_, err = conn.Exec(ctx, `INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id) VALUES($1,$2,$3,(hashtextextended($1::uuid::text,0) & 9223372036854775807),'synthetic/rollback','https://example.invalid/rollback.git',1)`, repository, org, integration)
	require.NoError(t, err, "seed the synthetic credential repository")
	encryption, err := crypto.NewService(strings.Repeat("synthetic-key", 4))
	require.NoError(t, err, "initialize synthetic envelope encryption")
	service := packagecredentials.NewService(db.NewPackageRegistryCredentialStore(conn), encryption)
	_, err = service.Create(ctx, org, repository, "https://registry.example.test", "@synthetic", "synthetic-registry-token")
	require.NoError(t, err, "create a real encrypted credential whose exact row must survive both successful and refused inspections")
}

func TestInactiveBinaryRollbackRejectsUnreviewedSchema(t *testing.T) {
	t.Parallel()
	for _, schema := range []uint{0, 391, 394, 395, 396, 397, 398, 399} {
		t.Run(fmt.Sprint(schema), func(t *testing.T) {
			t.Parallel()
			err := verifyInactiveBinaryRollback(context.Background(), "invalid://must-not-connect", schema)
			require.EqualError(t, err, "inactive binary rollback supports only explicitly pinned schema 392 or 393", "unreviewed schema must be refused before connecting")
		})
	}
}

func TestRepositoryPolicyRuntimeRollbackPostgres(t *testing.T) {
	t.Parallel()

	migration, conn := newContentMigrationPostgres(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, migration.Migrate(repositoryPolicySchemaVersion-1), "install the actual predecessor schema 398")
	requireCallerIntentMigrationLedger(t, ctx, migration, conn, repositoryPolicySchemaVersion-1, false)

	org, integration, repo := uuid.New(), uuid.New(), uuid.New()
	_, err := conn.Exec(ctx, `INSERT INTO organizations(id,name) VALUES($1,'Synthetic rollback tenant')`, org)
	require.NoError(t, err, "seed fixture tenant")
	_, err = conn.Exec(ctx, `INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, integration, org)
	require.NoError(t, err, "seed fixture integration")
	_, err = conn.Exec(ctx, `INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id)
		VALUES($1,$2,$3,143,'synthetic/policy','https://example.invalid/policy.git',1)`, repo, org, integration)
	require.NoError(t, err, "seed fixture repository")
	legacy := uuid.New()
	_, err = conn.Exec(ctx, `INSERT INTO code_review_policies(id,org_id,repository_id,version,active,approval_mode,description_policy,risk_policy,agent_roster,review_instructions,automated_approval_policy)
		VALUES($1,$2,$3,8,false,'comment_only','{}','{}','{}','Legacy guidance','Legacy approval guidance')`, legacy, org, repo)
	require.NoError(t, err, "seed retained legacy repository history before schema 399")
	require.NoError(t, migration.Migrate(repositoryPolicySchemaVersion), "upgrade the populated schema 398")
	require.NoError(t, migration.Steps(-1), "the real migration runner may revert schema 399 before any modern revision")
	requireCallerIntentMigrationLedger(t, ctx, migration, conn, repositoryPolicySchemaVersion-1, false)
	require.NoError(t, migration.Migrate(repositoryPolicySchemaVersion), "reapply schema 399 with the real migration runner")

	var legacyVersion int
	var isLegacy bool
	err = conn.QueryRow(ctx, `SELECT version, repository_overrides IS NULL FROM code_review_policies
		WHERE org_id=$1 AND id=$2`, org, legacy).Scan(&legacyVersion, &isLegacy)
	require.NoError(t, err, "read retained legacy row after both upgrades")
	require.Equal(t, 8, legacyVersion, "historical version must survive the schema round trip")
	require.True(t, isLegacy, "historical version must remain legacy")

	// Seed the state after a reset without depending on the repository edit store.
	basePolicy := uuid.New()
	_, err = conn.Exec(ctx, `INSERT INTO code_review_policies(id,org_id,version,active,approval_mode,description_policy,risk_policy,agent_roster,review_instructions,automated_approval_policy)
		VALUES($1,$2,1,true,'comment_only','{}','{}','{}','','')`, basePolicy, org)
	require.NoError(t, err, "seed the base organization policy")
	_, err = conn.Exec(ctx, `INSERT INTO code_review_policies(org_id,repository_id,version,active,approval_mode,description_policy,risk_policy,agent_roster,
		review_instructions,automated_approval_policy,repository_overrides,base_org_policy_id,repository_change_kind)
		VALUES($1,$2,9,false,'comment_only','{}','{}','{}','','','{"enabled":false}',$3,'edit'),
		      ($1,$2,10,false,'comment_only','{}','{}','{}','','','{}',$3,'reset')`, org, repo, basePolicy)
	require.NoError(t, err, "retain the override and reset as inactive history")

	rawURL := conn.Config().ConnString()
	require.ErrorContains(t, verifyRuntimeRevertBeforeUp(ctx, migration, rawURL), "retained repository review policy revisions", "the schema-only runtime must refuse retained repository history at clean schema 399")
	require.ErrorContains(t, verifyInactiveBinaryRollback(ctx, rawURL, 393), "expected clean migration 393", "the older binary procedure must refuse schema 399")
	require.NoError(t, migration.Force(393), "simulate an inconsistent legacy ledger in the isolated fixture")
	require.ErrorContains(t, verifyInactiveBinaryRollback(ctx, rawURL, 393), "retained repository review policy revisions", "a misleading legacy ledger must not bypass the history guard")
	require.NoError(t, migration.Force(repositoryPolicySchemaVersion), "restore fixture ledger before executing the real guarded down")
	require.ErrorContains(t, migration.Steps(-1), "repository code review revisions are durable", "real down command must refuse even if all repositories inherit again")
	var count int
	err = conn.QueryRow(ctx, `SELECT count(*) FROM code_review_policies WHERE org_id=$1 AND repository_overrides IS NOT NULL`, org).Scan(&count)
	require.NoError(t, err, "guarded down should preserve the expanded schema and retained rows")
	require.Equal(t, 2, count, "both the original edit and reset should remain intact")
}

func TestHistoricalApprovalRuntimeRollbackPostgres(t *testing.T) {
	t.Parallel()
	migration, conn := newContentMigrationPostgres(t, false)
	ctx := t.Context()
	require.NoError(t, migration.Migrate(repositoryPolicySchemaVersion), "install the policy-aware schema")
	fixture := seedCallerIntentMigrationLegacy(t, ctx, conn)
	review := seedCallerDispatchStatusMigrationMetadata(t, ctx, conn, fixture)
	_, err := conn.Exec(ctx, `UPDATE code_review_session_metadata
		SET status='completed', github_review_id=42, completed_at=now(), provider_approval_verified=true
		WHERE org_id=$1 AND id=$2`, fixture.org, review)
	require.NoError(t, err, "retain a verified GitHub approval with an unknown local verdict and no repository overrides")

	require.ErrorContains(t, verifyRuntimeRevertBeforeUp(ctx, migration, conn.Config().ConnString()), "verified historical GitHub approvals",
		"the schema-only runtime must refuse retained approval evidence at clean schema 399")
	require.NoError(t, migration.Force(393), "simulate an earlier ledger on the expanded schema")
	require.ErrorContains(t, verifyInactiveBinaryRollback(ctx, conn.Config().ConnString(), 393), "verified historical GitHub approvals",
		"a binary that ignores verified approval evidence must be refused")
	require.NoError(t, migration.Force(repositoryPolicySchemaVersion), "restore the real ledger before the downgrade")
	require.ErrorContains(t, migration.Steps(-1), "verified historical code review approvals are durable",
		"the downgrade must retain prior approval evidence even when no repository was customized")
	var ledgerVersion int
	var dirty bool
	require.NoError(t, conn.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&ledgerVersion, &dirty),
		"read the committed ledger from an independent connection after the failed migration transaction")
	require.Equal(t, repositoryPolicySchemaVersion-1, ledgerVersion, "the runner records the attempted downgrade target")
	require.True(t, dirty, "the failed downgrade requires a verified ledger repair")
	var verified, unknown bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT provider_approval_verified, decision IS NULL AND acceptable IS NULL
		FROM code_review_session_metadata WHERE org_id=$1 AND id=$2`, fixture.org, review).Scan(&verified, &unknown),
		"the rollback refusal must preserve the review and its evidence")
	require.True(t, verified && unknown, "GitHub approval and the unknown local verdict must both survive")
}

func TestRepositoryPolicyDowngradeSeesApprovalCommittedDuringLockRetryPostgres(t *testing.T) {
	t.Parallel()
	migration, observer := newContentMigrationPostgres(t, false)
	require.NoError(t, migration.Migrate(repositoryPolicySchemaVersion), "install schema 399")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	fixture := seedCallerIntentMigrationLegacy(t, ctx, observer)
	review := seedCallerDispatchStatusMigrationMetadata(t, ctx, observer, fixture)
	writer, err := pgx.ConnectConfig(ctx, observer.Config())
	require.NoError(t, err, "open a separate approval recovery writer")
	t.Cleanup(func() { require.NoError(t, writer.Close(context.Background()), "close the recovery writer") })
	tx, err := writer.Begin(ctx)
	require.NoError(t, err, "begin a concurrent approval recovery")
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `UPDATE code_review_session_metadata
		SET status='completed', github_review_id=42, completed_at=now(), provider_approval_verified=true
		WHERE org_id=$1 AND id=$2`, fixture.org, review)
	require.NoError(t, err, "hold an uncommitted historical approval while the downgrade starts")

	isolated, err := contentMigrationDatabaseURL(os.Getenv("TEST_DATABASE_URL"), observer.Config().Database)
	require.NoError(t, err, "target the same disposable database for rollback")
	dsn, err := url.Parse(isolated)
	require.NoError(t, err, "parse the migration connection")
	options := dsn.Query()
	options.Set("default_transaction_isolation", "repeatable read")
	dsn.RawQuery = options.Encode()
	source, err := filepath.Abs("../../migrations")
	require.NoError(t, err, "find the actual migration SQL")
	downgrade, err := migrate.New("file://"+source, dsn.String())
	require.NoError(t, err, "open the actual migration driver with a repeatable-read default")
	t.Cleanup(func() {
		sourceErr, dbErr := downgrade.Close()
		require.NoError(t, sourceErr, "close the downgrade source")
		require.NoError(t, dbErr, "close the downgrade driver")
	})
	done := make(chan struct{})
	var downgradeErr error
	go func() {
		defer close(done)
		downgradeErr = downgrade.Steps(-1)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("downgrade did not finish after the writer unlocked")
		}
	})
	require.Eventually(t, func() bool {
		var retrying bool
		err := observer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event='PgSleep'
			  AND query LIKE '%DO $acquire_review_policy_locks$%')`).Scan(&retrying)
		return err == nil && retrying
	}, 5*time.Second, 10*time.Millisecond, "observe the downgrade retrying the table locks")
	require.NoError(t, tx.Commit(ctx), "commit historical approval after the downgrade's first lock attempt")
	select {
	case <-done:
		require.ErrorContains(t, downgradeErr, "verified historical code review approvals are durable",
			"the downgrade guard must use a snapshot that includes the writer's commit")
	case <-ctx.Done():
		t.Fatal("downgrade did not finish before the test deadline")
	}
	requireCallerIntentMigrationLedger(t, ctx, migration, observer, repositoryPolicySchemaVersion-1, true)
	var retained bool
	require.NoError(t, observer.QueryRow(ctx, `SELECT provider_approval_verified
		FROM code_review_session_metadata WHERE org_id=$1 AND id=$2`, fixture.org, review).Scan(&retained),
		"verify the approval column and row survived the refused downgrade")
	require.True(t, retained, "the concurrent approval is durable")
}

func TestRepositoryPolicyMigrationLockOrderPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		firstLock  string
		secondLock string
		start      uint
		target     uint
	}{
		{"upgrade while deleting a repository", "repositories IN ROW EXCLUSIVE MODE", "code_review_policies IN ROW EXCLUSIVE MODE", repositoryPolicySchemaVersion - 1, repositoryPolicySchemaVersion},
		{"upgrade while metadata is read first", "code_review_session_metadata IN ACCESS SHARE MODE", "code_review_policies IN ACCESS SHARE MODE", repositoryPolicySchemaVersion - 1, repositoryPolicySchemaVersion},
		{"upgrade while a wake reads policy first", "code_review_policies IN ACCESS SHARE MODE", "code_review_session_metadata IN ACCESS SHARE MODE", repositoryPolicySchemaVersion - 1, repositoryPolicySchemaVersion},
		{"downgrade while a wake reads repository ownership first", "repositories IN ACCESS SHARE MODE", "code_review_policies IN ACCESS SHARE MODE", repositoryPolicySchemaVersion, repositoryPolicySchemaVersion - 1},
		{"downgrade while deleting a repository", "repositories IN ROW EXCLUSIVE MODE", "code_review_policies IN ROW EXCLUSIVE MODE", repositoryPolicySchemaVersion, repositoryPolicySchemaVersion - 1},
		{"downgrade while metadata is read first", "code_review_session_metadata IN ACCESS SHARE MODE", "code_review_policies IN ACCESS SHARE MODE", repositoryPolicySchemaVersion, repositoryPolicySchemaVersion - 1},
		{"downgrade while a wake reads policy first", "code_review_policies IN ACCESS SHARE MODE", "code_review_session_metadata IN ACCESS SHARE MODE", repositoryPolicySchemaVersion, repositoryPolicySchemaVersion - 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			migration, observer := newContentMigrationPostgres(t, false)
			require.NoError(t, migration.Migrate(tt.start), "install the starting schema")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			serving, err := pgx.ConnectConfig(ctx, observer.Config())
			require.NoError(t, err, "open a dedicated connection for the serving transaction")
			t.Cleanup(func() { require.NoError(t, serving.Close(context.Background()), "close the serving connection") })
			tx, err := serving.Begin(ctx)
			require.NoError(t, err, "begin a serving transaction")
			defer func() { _ = tx.Rollback(context.Background()) }()
			_, err = tx.Exec(ctx, "LOCK TABLE "+tt.firstLock)
			require.NoError(t, err, "take the first lock in the serving transaction")

			done := make(chan struct{})
			var migrationErr error
			go func() {
				defer close(done)
				migrationErr = migration.Migrate(tt.target)
			}()
			t.Cleanup(func() {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("migration did not finish after releasing the serving transaction")
				}
			})

			require.Eventually(t, func() bool {
				var retrying bool
				err := observer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event='PgSleep'
					  AND query LIKE '%DO $acquire_review_policy_locks$%')`).Scan(&retrying)
				return err == nil && retrying
			}, 5*time.Second, 10*time.Millisecond, "observe the migration backing off after the lock conflict")
			// A retry can briefly acquire a partial lock after the observer sees
			// PgSleep. Allow that short retry while bounding a retained lock.
			_, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '500ms'")
			require.NoError(t, err, "bound the serving transaction's second lock wait")
			_, err = tx.Exec(ctx, "LOCK TABLE "+tt.secondLock)
			require.NoError(t, err, "the migration must release partial locks so the serving transaction can take its second lock")
			require.NoError(t, tx.Rollback(ctx), "release both locks held by the serving transaction")

			select {
			case <-done:
				require.NoError(t, migrationErr, "apply the migration once the complete lock set is available")
			case <-ctx.Done():
				t.Fatal("migration did not finish before the test deadline")
			}
			requireCallerIntentMigrationLedger(t, ctx, migration, observer, tt.target, false)
		})
	}
}
