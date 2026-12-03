package db

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestRepositoryPolicyPostgresDisputeRankingSelectsOnlySupersededRepository(t *testing.T) {
	t.Parallel()
	pool := newPriorHistoryPostgres(t)
	ctx := t.Context()
	orgID, policyID := uuid.New(), uuid.New()
	type reviewFixture struct {
		repoID, prID, sessionID, disputeID uuid.UUID
	}
	reviews := []reviewFixture{
		{repoID: uuid.New(), prID: uuid.New(), sessionID: uuid.New(), disputeID: uuid.New()},
		{repoID: uuid.New(), prID: uuid.New(), sessionID: uuid.New(), disputeID: uuid.New()},
	}
	now := time.Now().UTC()
	for _, review := range reviews {
		seedPriorHistoryRound(t, pool, orgID, review.repoID, review.prID, policyID, review.sessionID, now, &now, models.CodeReviewSessionStatusCompleted)
		_, err := pool.Exec(ctx, `
			INSERT INTO code_review_decision_disputes(
				id, org_id, repository_id, pull_request_id, session_id, policy_id,
				reviewed_head_sha, decision, source, source_body_hash, body, semantic_input_hash_at_filing,
				intake_status, direction, routing, asserts_new_information, adjudication_status, queue_signals
			) VALUES ($1,$2,$3,$4,$5,$6,'head','blocked','api',$1::uuid::text,
				'Check the recorded decision.','fixture-input','triaged','should_have_approved','policy_signal_only',false,'pending',
				jsonb_build_object('computed_at', now(), 'repeat_reason_disputes_14_days', 0,
					'ranking_enabled', true, 'base_policy_superseded', false))`,
			review.disputeID, orgID, review.repoID, review.prID, review.sessionID, policyID)
		require.NoError(t, err, "seed a fresh ranking signal that recognizes the shared policy")
	}
	setRepositoryConsumerOrganizationEnabled(t, pool, orgID, policyID, true)
	policies := NewCodeReviewStore(pool)
	insights := NewCodeReviewInsightStore(pool)
	found, err := insights.ListPendingRankCandidates(ctx, orgID, 5, true)
	require.NoError(t, err, "query fresh organization policy signals")
	require.Empty(t, found, "fresh disputes should not be selected while both repos still inherit the shared policy")

	pinRepositoryPolicyEnabled(t, policies, orgID, reviews[0].repoID, false)

	found, err = insights.ListPendingRankCandidates(ctx, orgID, 5, true)
	require.NoError(t, err, "find disputes affected by a new repository policy")
	require.Len(t, found, 1, "only the overridden repository's ranking should be stale")
	require.Equal(t, reviews[0].disputeID, found[0].Dispute.ID, "the stale dispute must belong to the customized repository")
	require.False(t, found[0].BasePolicyActive, "the disputed org snapshot is superseded for the customized repository")

	_, err = pool.Exec(ctx, `UPDATE code_review_decision_disputes SET queue_signals = '{}'::jsonb WHERE org_id=$1 AND id=$2`, orgID, reviews[1].disputeID)
	require.NoError(t, err, "request signal refresh for the inherited sibling independently")
	found, err = insights.ListPendingRankCandidates(ctx, orgID, 5, true)
	require.NoError(t, err, "read both ranking candidates")
	signals := make(map[uuid.UUID]bool, len(found))
	for _, candidate := range found {
		signals[candidate.Dispute.ID] = candidate.BasePolicyActive
	}
	require.Equal(t, map[uuid.UUID]bool{reviews[0].disputeID: false, reviews[1].disputeID: true}, signals,
		"the same historical organization ID must remain effective only for the inherited sibling")
}

func TestRepositoryPolicyPostgresDashboardRetryUsesEffectiveEnablement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		organizationEnabled bool
	}{
		{name: "organization on with disabled repository", organizationEnabled: true},
		{name: "organization off with enabled repository", organizationEnabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool := newPriorHistoryPostgres(t)
			ctx := t.Context()
			orgID, policyID := uuid.New(), uuid.New()
			repoA, prA, sessionA := uuid.New(), uuid.New(), uuid.New()
			repoB, prB, sessionB := uuid.New(), uuid.New(), uuid.New()
			seedFailedReviewForPolicyRetry(t, pool, orgID, repoA, prA, policyID, sessionA)
			seedFailedReviewForPolicyRetry(t, pool, orgID, repoB, prB, policyID, sessionB)
			setRepositoryConsumerOrganizationEnabled(t, pool, orgID, policyID, tt.organizationEnabled)
			store := NewCodeReviewStore(pool)
			pinRepositoryPolicyEnabled(t, store, orgID, repoA, !tt.organizationEnabled)
			activity := models.CodeReviewActivityStatusAll
			rows, err := store.ListReviews(ctx, orgID, CodeReviewListFilters{ActivityStatus: &activity})
			require.NoError(t, err, "query dashboard retry eligibility")
			eligible := make(map[uuid.UUID]bool, len(rows))
			for _, row := range rows {
				eligible[row.SessionID] = row.RetryEligible
			}
			require.Equal(t, map[uuid.UUID]bool{sessionA: !tt.organizationEnabled, sessionB: tt.organizationEnabled}, eligible,
				"the retry action must follow each failed review repository's effective policy")
		})
	}
}

func seedFailedReviewForPolicyRetry(t *testing.T, pool *pgxpool.Pool, orgID, repoID, prID, policyID, sessionID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	seedPriorHistoryRound(t, pool, orgID, repoID, prID, policyID, sessionID, time.Now().UTC(), nil, models.CodeReviewSessionStatusFailed)
	_, err := pool.Exec(ctx, `UPDATE code_review_session_metadata SET retryable_failure=true WHERE org_id=$1 AND session_id=$2`, orgID, sessionID)
	require.NoError(t, err, "mark the current failed review as retryable")
	_, err = pool.Exec(ctx, `INSERT INTO pull_request_health_current(pull_request_id, org_id, version, head_sha, base_sha, summary_json) VALUES ($1,$2,1,'head','base','{}')`, prID, orgID)
	require.NoError(t, err, "establish the current PR head so it is eligible for retry")
}

func pinRepositoryPolicyEnabled(t *testing.T, policies *CodeReviewStore, orgID, repoID uuid.UUID, enabled bool) {
	t.Helper()
	current, err := policies.GetRepositoryReviewPolicy(t.Context(), orgID, repoID)
	require.NoError(t, err, "read the current repository and organization edit token")
	_, err = policies.EditRepositoryReviewPolicy(t.Context(), orgID, repoID, models.CodeReviewRepositoryPolicyEdit{
		ExpectedRevision: current.Revision,
		Set:              map[string]json.RawMessage{"enabled": json.RawMessage(strconv.FormatBool(enabled))},
	}, nil, nil)
	require.NoError(t, err, "pin enablement using the actual repository policy writer")
}

func setRepositoryConsumerOrganizationEnabled(t *testing.T, pool *pgxpool.Pool, orgID, policyID uuid.UUID, enabled bool) {
	t.Helper()
	// The historical fixture uses the original array roster; this parent
	// also needs to support composing a modern repository policy.
	_, err := pool.Exec(t.Context(), `UPDATE code_review_policies SET enabled=$1, agent_roster='{}' WHERE org_id=$2 AND id=$3`, enabled, orgID, policyID)
	require.NoError(t, err, "set organization policy enablement and current roster format")
}
