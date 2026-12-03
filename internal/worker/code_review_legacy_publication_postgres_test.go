package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestLegacyPublicationFreezesOriginalOutcomePostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		disablePolicy bool
		observed      bool
		expired       bool
		approval      bool
	}{
		{name: "confirmed original receipt after policy disables reviews", disablePolicy: true, observed: true},
		{name: "confirmed original receipt with unchanged policy", observed: true},
		{name: "missing receipt retries only the frozen non-approval"},
		{name: "a lost approval requires live approval to retry", approval: true},
		{name: "an expired controller cannot stage or send", expired: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "model legacy review with no assessment")
			_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "give the fixture a live controller lease")
			if tt.expired {
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()-interval '1 second' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "expire the claimed controller lease")
			}
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the legacy controller metadata")
			f.job.ExistingGitHubReviewID = new(int64(42))
			f.job.PreviousOutputKey = "previous-marker"
			f.job.PreviousReviewBody = new("Previous decision")
			responseLost := errors.New("GitHub response lost")
			provider := &legacyReceiptPublisher{}
			provider.inlineRecoveryPublisher.submitErr = responseLost
			services := &Services{CodeReviews: provider}
			completion := db.CompleteCodeReviewParams{
				SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionNeedsHumanReview,
				FinalReviewBody: "A required check failed.", Additions: new(10), Deletions: new(5),
				RiskReasonDetails: []models.CodeReviewRiskReason{{Code: models.CodeReviewRiskReasonSensitivePath, Subject: "original/evidence.go"}},
			}
			if tt.approval {
				completion.Decision, completion.Acceptable = models.CodeReviewDecisionApproved, true
				completion.FinalReviewBody = "Original approval."
			}
			_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
			if tt.expired {
				require.Error(t, err, "an expired controller must lose publication authority")
				require.Empty(t, provider.requests, "an expired controller cannot publish")
				var staged bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT payload ? 'legacy_publication' FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&staged), "read the controller payload")
				require.False(t, staged, "an expired controller cannot stage a payload")
				return
			}
			require.ErrorIs(t, err, responseLost, "lose the result after staging the original send")
			require.Len(t, provider.requests, 1, "the initial send is attempted once")
			var payload json.RawMessage
			require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&payload), "reload claimed job's independently persisted payload")
			var reloaded runCodeReviewPayload
			require.NoError(t, json.Unmarshal(payload, &reloaded), "decode the retry checkpoint")
			require.NotNil(t, reloaded.LegacyPublication, "save the original completion before sending")
			require.Equal(t, completion, reloaded.LegacyPublication.Completion, "retain decision and evidence without recomputing")
			require.Equal(t, provider.requests[0], reloaded.LegacyPublication.Request, "retain the original provider request")
			if tt.disablePolicy {
				config := models.DefaultCodeReviewPolicyConfig()
				config.Enabled = false
				_, err = f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, config, nil)
				require.NoError(t, err, "disable reviews after the possible send")
			}
			provider.inlineRecoveryPublisher.submitErr = nil
			provider.result = codereviewsvc.SubmitReviewResult{ID: 42, URL: "https://example.invalid/review/42"}
			provider.found = tt.observed
			if tt.approval {
				require.ErrorIs(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), reloaded), errLegacyPublicationRevalidate, "receipt lookup alone cannot authorize an approval")
				live := completion
				live.Decision = models.CodeReviewDecisionNeedsHumanReview
				live.Acceptable = false
				live.FinalReviewBody = "Current check failed."
				_, _, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, reloaded, metadata, nil, live.Decision, live.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &live)
				var pending *RetryableError
				require.ErrorAs(t, err, &pending, "a live downgrade must keep recovery receipt-only")
				require.Len(t, provider.requests, 1, "no new approval can be sent after a live downgrade")
				_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, reloaded, metadata, nil, completion.Decision, "New live body.", []codereviewsvc.PullRequestFile{}, &completion)
				require.NoError(t, err, "a revalidated approval can retry publication")
				require.Equal(t, []codereviewsvc.SubmitReviewRequest{reloaded.LegacyPublication.Request, reloaded.LegacyPublication.Request}, provider.requests, "retested approval must reuse the original request")
				return
			}
			if !tt.observed {
				require.ErrorIs(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), reloaded), errLegacyPublicationRevalidate,
					"a missing receipt requires live head and cancellation gates before any retry")
				require.Len(t, provider.requests, 1, "early recovery never bypasses live gates by sending")
				_, _, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, reloaded, metadata, nil, models.CodeReviewDecisionApproved, "New live approval.", []codereviewsvc.PullRequestFile{}, &completion)
				require.NoError(t, err, "a currently eligible review can retry the original non-approval")
				require.Equal(t, []codereviewsvc.SubmitReviewRequest{reloaded.LegacyPublication.Request, reloaded.LegacyPublication.Request}, provider.requests, "current health must not upgrade the frozen non-approval")
				return
			}
			err = newRunCodeReviewHandler(f.stores, services, zerolog.Nop())(f.ctx(), models.JobTypeRunCodeReview, payload)
			require.NoError(t, err, "recover the exact original outcome before entering normal preflight")
			require.Equal(t, reloaded.LegacyPublication.Request, provider.lookups[len(provider.lookups)-1], "use the frozen original verdict to read the provider receipt")
			wantRequests := []codereviewsvc.SubmitReviewRequest{reloaded.LegacyPublication.Request}
			if !tt.observed {
				wantRequests = append(wantRequests, reloaded.LegacyPublication.Request)
			}
			require.Equal(t, wantRequests, provider.requests, "only the frozen request may be retried")
			completed, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the durable result")
			require.Equal(t, models.CodeReviewSessionStatusCompleted, completed.Status, "confirmed original publication should complete")
			require.Equal(t, completion.Decision, *completed.Decision, "retain the original verdict")
			require.Equal(t, completion.FinalReviewBody, *completed.FinalReviewBody, "retain the original body")
			var riskReasons []models.CodeReviewRiskReason
			var riskRaw []byte
			require.NoError(t, pool.QueryRow(ctx, `SELECT risk_reason_details FROM code_review_session_metadata WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID).Scan(&riskRaw), "read the durable completion evidence")
			require.NoError(t, json.Unmarshal(riskRaw, &riskReasons), "decode the persisted evidence")
			require.Equal(t, completion.RiskReasonDetails, riskReasons, "retain the original evidence")
		})
	}
}
