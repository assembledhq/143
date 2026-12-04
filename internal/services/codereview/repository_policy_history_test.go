package codereview

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type repositoryPolicyHistoryFixture struct {
	state   models.CodeReviewRepositoryPolicy
	records map[uuid.UUID]models.CodeReviewPolicyRecord
}

func (f repositoryPolicyHistoryFixture) GetRepositoryReviewPolicy(context.Context, uuid.UUID, uuid.UUID) (models.CodeReviewRepositoryPolicy, error) {
	return f.state, nil
}

func (f repositoryPolicyHistoryFixture) GetPolicyByID(_ context.Context, _ uuid.UUID, id uuid.UUID) (models.CodeReviewPolicyRecord, error) {
	record, ok := f.records[id]
	if !ok {
		return models.CodeReviewPolicyRecord{}, pgx.ErrNoRows
	}
	return record, nil
}

func (f repositoryPolicyHistoryFixture) ListRepositoryReviewPolicyVersions(context.Context, uuid.UUID, uuid.UUID, *int, int) ([]models.CodeReviewPolicyRecord, bool, error) {
	return nil, false, nil
}

func TestRepositoryPolicyRestorePreviewReappliesChoicesToCurrentParent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		pins         map[string]json.RawMessage
		useRestore   bool
		wantContinue bool
		wantErr      error
		wantKeys     []string
	}{
		{name: "reset inherits an unavailable configured continuation", wantContinue: true, wantKeys: []string{}},
		{name: "restoring reset inherits an unavailable configured continuation", useRestore: true, pins: map[string]json.RawMessage{}, wantContinue: true, wantKeys: []string{}},
		{name: "restore pins prior instructions on the latest organization config", useRestore: true, pins: map[string]json.RawMessage{"review_instructions": json.RawMessage(`"pinned instructions"`)}, wantContinue: true, wantKeys: []string{"review_instructions"}},
		{name: "restore cannot newly pin unavailable continuation on", useRestore: true, pins: map[string]json.RawMessage{"continuation_policy.enabled": json.RawMessage("true")}, wantErr: &RepositoryPolicyCapabilityError{Field: "continuation_policy.enabled"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID, baseID, historicalID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			parent := models.DefaultCodeReviewPolicyConfig()
			parent.Enabled = false
			parent.ContinuationPolicy = &models.CodeReviewContinuationPolicy{Enabled: true}
			active, err := models.ComposeCodeReviewRepositoryPolicy(parent, map[string]json.RawMessage{"continuation_policy.enabled": json.RawMessage("false")})
			require.NoError(t, err, "current override should be valid")
			revision := models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: 4, RepositoryVersion: 8}
			fixture := repositoryPolicyHistoryFixture{
				state: models.CodeReviewRepositoryPolicy{RepositoryID: repoID, Config: active, OrganizationConfig: parent, Revision: revision, OverriddenKeys: []string{"continuation_policy.enabled"}},
				records: map[uuid.UUID]models.CodeReviewPolicyRecord{
					historicalID: {ID: historicalID, RepositoryID: &repoID, BaseOrgPolicyID: &baseID, RepositoryOverrides: tt.pins},
				},
			}
			edit := models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: revision, Reset: !tt.useRestore}
			if tt.useRestore {
				edit.RestorePolicyID = &historicalID
			}
			result, err := PreviewRepositoryPolicyRestore(t.Context(), fixture, orgID, repoID, edit, RepositoryPolicyCapabilities{})
			if tt.wantErr != nil {
				require.Equal(t, tt.wantErr, err, "a newly pinned unavailable capability must fail preview")
				return
			}
			require.NoError(t, err, "release and unrelated edits must remain available")
			require.Equal(t, revision, result.Revision, "preview must bind confirmation to the examined revision")
			require.False(t, result.Config.Enabled, "preview should include today's organization setting")
			require.Equal(t, tt.wantKeys, result.OverriddenKeys, "preview should show exactly the restored ownership choices")
			require.Equal(t, tt.wantContinue, result.Config.ContinuationPolicy.Effective().Enabled, "preview should show the saved continuation choice regardless of availability")
			require.Nil(t, result.EffectivePolicyID, "an uncommitted preview should not claim a policy identity")
		})
	}
}

func TestRepositoryPolicyRestorePreviewChecksBothRevisionTokens(t *testing.T) {
	t.Parallel()
	rev := models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: 4, RepositoryVersion: 8}
	fixture := repositoryPolicyHistoryFixture{state: models.CodeReviewRepositoryPolicy{Revision: rev}}
	_, err := PreviewRepositoryPolicyRestore(t.Context(), fixture, uuid.New(), uuid.New(), models.CodeReviewRepositoryPolicyEdit{
		ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: 4, RepositoryVersion: 7}, Reset: true,
	}, RepositoryPolicyCapabilities{})
	require.Equal(t, &db.CodeReviewRepositoryPolicyConflict{Revision: rev}, err, "a stale repository token should return both current versions")
}

func TestRepositoryPolicyCompareIncludesEqualValuePin(t *testing.T) {
	t.Parallel()
	before := models.CodeReviewPolicyRecord{ReviewInstructions: "same instructions"}
	after := before
	after.RepositoryOverrides = map[string]json.RawMessage{"review_instructions": json.RawMessage(`"same instructions"`)}
	// Both rows are modern snapshots so their effective values are compared directly.
	before.RepositoryOverrides = map[string]json.RawMessage{}
	changes, err := repositoryPolicyChanges(before, after)
	require.NoError(t, err, "equal effective values should be comparable")
	require.Equal(t, []RepositoryPolicyFieldChange{{
		CodeReviewPolicyFieldChange: models.CodeReviewPolicyFieldChange{
			CodeReviewPolicyChangedField: models.CodeReviewPolicyChangedField{
				Path: "review_instructions", Label: "Review instructions", Kind: models.CodeReviewPolicyChangeKindText,
			},
			Before: json.RawMessage(`"same instructions"`), After: json.RawMessage(`"same instructions"`),
		},
		BeforeOverridden: false, AfterOverridden: true,
	}}, changes, "the diff should include the ownership change even when the effective text matches")
}

func TestLoadDecisionPolicySnapshotScopesHistoricalEvidence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		scope   models.CodeReviewDecisionPolicyScope
		sibling bool
		missing bool
	}{
		{name: "organization revision", scope: models.CodeReviewDecisionPolicyOrganization},
		{name: "legacy repository revision", scope: models.CodeReviewDecisionPolicyRepository},
		{name: "sibling revision is unavailable", sibling: true},
		{name: "missing revision is unavailable", missing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID, policyID := uuid.New(), uuid.New(), uuid.New()
			record := models.CodeReviewPolicyRecord{ID: policyID, Version: 6, ReviewInstructions: "historical guidance"}
			if tt.scope == models.CodeReviewDecisionPolicyRepository {
				record.RepositoryID = &repoID
			} else if tt.sibling {
				siblingID := uuid.New()
				record.RepositoryID = &siblingID
			}
			fixture := repositoryPolicyHistoryFixture{records: map[uuid.UUID]models.CodeReviewPolicyRecord{}}
			if !tt.missing {
				fixture.records[policyID] = record
			}
			snapshot, err := LoadDecisionPolicySnapshot(t.Context(), fixture, orgID, repoID, policyID)
			require.NoError(t, err, "missing historical evidence should be represented directly")
			expected := models.CodeReviewDecisionPolicySnapshot{PolicyID: policyID}
			if tt.scope != "" {
				config := record.Config()
				expected = models.CodeReviewDecisionPolicySnapshot{PolicyID: policyID, Available: true, Version: 6, Scope: tt.scope, Config: &config}
			}
			require.Equal(t, expected, snapshot, "details should return only the retained snapshot in the decision scope")
		})
	}
}

func TestRepositoryPolicySchedulingCapability(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, field   string
		hasCapability bool
		newPin        bool
		autoReview    bool
		wantConflict  bool
	}{
		{name: "quiet period requires scheduling", field: "scheduling_policy.quiet_period_seconds", newPin: true, wantConflict: true},
		{name: "minimum interval requires scheduling", field: "scheduling_policy.minimum_interval_seconds", newPin: true, wantConflict: true},
		{name: "zero delay available with scheduling", field: "scheduling_policy.quiet_period_seconds", hasCapability: true, newPin: true},
		{name: "disabling automatic review is allowed", field: "scheduling_policy.automatic_re_review", newPin: true},
		{name: "enabling automatic review requires scheduling", field: "scheduling_policy.automatic_re_review", autoReview: true, newPin: true, wantConflict: true},
		{name: "unchanged or released settings are left alone", field: "scheduling_policy.automatic_re_review", autoReview: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := models.DefaultCodeReviewPolicyConfig()
			zero := 0
			config.SchedulingPolicy = &models.CodeReviewSchedulingPolicy{AutomaticReReview: &tt.autoReview, QuietPeriodSeconds: &zero}
			var pins []string
			if tt.newPin {
				pins = append(pins, tt.field)
			}
			err := (RepositoryPolicyCapabilities{Scheduling: tt.hasCapability}).Validate(config, config, pins)
			if tt.wantConflict {
				require.Equal(t, &RepositoryPolicyCapabilityError{Field: tt.field}, err, "availability failure should identify the newly pinned scheduling setting")
				return
			}
			require.NoError(t, err, "the scheduling change should remain valid under the current capability")
		})
	}
}

func TestRepositoryPolicyHistoryPostgresMaximumPage(t *testing.T) {
	t.Parallel()
	pool := newScheduledSessionPostgresPool(t)
	ctx := t.Context()
	org, integration, repo := uuid.New(), uuid.New(), uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO organizations(id,name) VALUES($1,'Policy history fixture')`, org)
	require.NoError(t, err, "create an isolated organization")
	_, err = pool.Exec(ctx, `INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, integration, org)
	require.NoError(t, err, "create a synthetic integration")
	_, err = pool.Exec(ctx, `INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id)
		VALUES($1,$2,$3,123,'example/history','https://example.invalid/history.git',1)`, repo, org, integration)
	require.NoError(t, err, "create a repository for history pagination")

	store := db.NewCodeReviewStore(pool)
	var revision models.CodeReviewRepositoryPolicyRevision
	for version := 1; version <= 51; version++ {
		state, err := store.EditRepositoryReviewPolicy(ctx, org, repo, models.CodeReviewRepositoryPolicyEdit{
			ExpectedRevision: revision,
			Set:              map[string]json.RawMessage{"review_instructions": json.RawMessage(strconv.Quote(strconv.Itoa(version)))},
		}, nil, nil)
		require.NoError(t, err, "commit synthetic revision %d", version)
		revision = state.Revision
	}
	first, err := ListRepositoryPolicyHistory(ctx, store, org, repo, nil, 50)
	require.NoError(t, err, "load the largest permitted history page")
	versions := make([]int, 0, 50)
	expected := make([]int, 0, 50)
	for i, record := range first.Data {
		versions = append(versions, record.Version)
		expected = append(expected, 51-i)
	}
	require.Len(t, first.Data, 50, "the first page must contain exactly fifty records")
	require.Equal(t, expected, versions, "the first page should contain all newer records in descending order")
	require.Equal(t, "2", first.Meta.NextCursor, "the cursor must reference the oldest returned revision")
	require.Equal(t, []string{"review_instructions"}, first.Data[49].ChangedKeys, "the lookahead record must still provide the oldest returned revision's comparison baseline")
	cursor, err := strconv.Atoi(first.Meta.NextCursor)
	require.NoError(t, err, "parse the returned cursor")
	second, err := ListRepositoryPolicyHistory(ctx, store, org, repo, &cursor, 50)
	require.NoError(t, err, "load the remaining history past the cursor")
	require.Len(t, second.Data, 1, "the last revision should appear on the second page")
	require.Equal(t, 1, second.Data[0].Version, "continue exactly once into the remaining revision")
	require.Empty(t, second.Meta.NextCursor, "the last page must omit the cursor")
}
