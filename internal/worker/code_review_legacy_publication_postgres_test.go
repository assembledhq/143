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
		name           string
		disablePolicy  bool
		observed       bool
		expired        bool
		approval       bool
		expiredReceipt bool
	}{
		{name: "confirmed original receipt after policy disables reviews", disablePolicy: true, observed: true},
		{name: "confirmed original receipt with unchanged policy", observed: true},
		{name: "missing receipt retries only the frozen non-approval"},
		{name: "a lost approval requires live approval to retry", approval: true},
		{name: "an expired controller cannot stage or send", expired: true},
		{name: "a verified receipt cannot be accepted by an expired controller", observed: true, expiredReceipt: true},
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
			if tt.expiredReceipt {
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()-interval '1 second' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "expire original authority before accepting confirmed provider receipt")
				_, sent, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, reloaded, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
				require.Error(t, err, "a successful lookup cannot bypass the live lease")
				require.False(t, sent, "an expired controller cannot send")
				after, readErr := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, readErr, "read the still-pending original review")
				require.Nil(t, after.GitHubReviewID, "an old worker must not bind the receipt")
				return
			}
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

type legacyPublicationHandoffRecorder struct {
	codeReviewLifecycleStub
	replacements []codereviewsvc.ReviewChangedInput
}

func (r *legacyPublicationHandoffRecorder) QueueCapturedIdentityReplacement(_ context.Context, input codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	r.replacements = append(r.replacements, input)
	return codereviewsvc.ReviewRequestedResult{Processed: true}, nil
}

func TestLegacyPublicationPersistsDefinitePreSendFailurePostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		noWrite        bool
		disable        bool
		wantHandoff    bool
		ambiguousRetry bool
	}{
		{name: "changed policy replaces an attempt with proof of no write", noWrite: true, wantHandoff: true},
		{name: "disabled policy retires an attempt with proof of no write", noWrite: true, disable: true},
		{name: "transport ambiguity remains receipt-only"},
		{name: "a later ambiguous retry cannot retain earlier no-write proof", noWrite: true, ambiguousRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "seed a legacy review")
			_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "seed a live controller lease")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the admitted legacy review")
			provider := &legacyReceiptPublisher{}
			transient := errors.New("provider temporarily unavailable")
			provider.submitErr = transient
			if tt.noWrite {
				provider.submitErr = errors.Join(codereviewsvc.ErrReviewPublicationNotAttempted, transient)
			}
			handoff := &legacyPublicationHandoffRecorder{}
			services := &Services{CodeReviews: provider, CodeReviewLifecycle: handoff}
			completion := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionNeedsHumanReview, FinalReviewBody: "Original decision."}
			_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
			require.ErrorIs(t, err, transient, "provider failure should retain its original cause")
			var payload json.RawMessage
			require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&payload), "reload staged publication on retry")
			var job runCodeReviewPayload
			require.NoError(t, json.Unmarshal(payload, &job), "read the immutable request and send proof")
			require.NotNil(t, job.LegacyPublication, "preserve the original outcome")
			require.Equal(t, tt.noWrite, job.LegacyPublication.NoWriteAttempted, "record affirmative no-write proof only when provided")
			if tt.ambiguousRetry {
				provider.submitErr = transient
				provider.cancelSubmit = func() {
					var affirmative bool
					queryErr := pool.QueryRow(ctx, `SELECT COALESCE((payload->'legacy_publication'->>'no_write_attempted')::boolean,false) FROM jobs WHERE org_id=$1 AND id=$2`, job.OrgID, f.jobID).Scan(&affirmative)
					require.NoError(t, queryErr, "observe the durable proof during the next attempt")
					require.False(t, affirmative, "clear affirmative proof before another attempt can reach GitHub")
				}
				_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, job, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
				require.ErrorIs(t, err, transient, "retain the ambiguous provider outcome")
				require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND id=$2`, job.OrgID, f.jobID).Scan(&payload), "reload after the second failure")
				require.NoError(t, json.Unmarshal(payload, &job), "read the cleared proof")
				require.False(t, job.LegacyPublication.NoWriteAttempted, "an ambiguous retry must not restore no-write proof")
			}
			config := models.DefaultCodeReviewPolicyConfig()
			config.Enabled = !tt.disable
			_, err = f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, config, nil)
			require.NoError(t, err, "change the effective policy before retry")
			err = resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), job)
			sendCount := 1
			if tt.ambiguousRetry {
				sendCount++
			}
			require.Len(t, provider.requests, sendCount, "do not resend after policy changes")
			if !tt.noWrite || tt.ambiguousRetry {
				var pending *RetryableError
				require.ErrorAs(t, err, &pending, "a possibly sent review must keep receipt recovery")
				require.Len(t, provider.lookups, 2, "read the original provider receipt")
				require.Empty(t, handoff.replacements, "never replace uncertain work")
				return
			}
			require.NoError(t, err, "settle work proven not to have reached the provider")
			require.Len(t, provider.lookups, 1, "the no-write proof makes another external lookup unnecessary")
			require.Equal(t, tt.wantHandoff, len(handoff.replacements) == 1, "replace only while repository is still enabled")
			after, err := f.stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
			require.NoError(t, err, "read the settled original legacy review")
			require.Equal(t, models.CodeReviewSessionStatusStale, after.Status, "obsolete unsent review must retire")
		})
	}
}
