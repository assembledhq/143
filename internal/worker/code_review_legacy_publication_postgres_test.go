package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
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
		stale          bool
	}{
		{name: "confirmed original receipt after policy disables reviews", disablePolicy: true, observed: true},
		{name: "confirmed original receipt with unchanged policy", observed: true},
		{name: "confirmed rolling approval releases its publication hold", approval: true, observed: true},
		{name: "pushed head preserves old rolling receipt reconciliation", approval: true, observed: true, stale: true},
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
			if tt.approval {
				held, err := f.stores.CodeReviews.HasUnresolvedLegacyRollingApproval(ctx, f.job.OrgID, f.job.PullRequestID, nil, nil)
				require.NoError(t, err, "read the staged rolling approval hold")
				require.True(t, held, "an attempted rolling approval requires a verified receipt")
				if tt.observed && !tt.stale {
					_, err := pool.Exec(ctx, `UPDATE code_review_session_metadata SET status='failed',retryable_failure=false
						WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID)
					require.NoError(t, err, "retain the exhausted review while reclaiming only the original controller")
				}
				if tt.observed {
					provider.result.FormalApprovalID = new(int64(43))
				}
			}
			if tt.stale {
				err = db.NewCodeReviewScheduleStore(pool).WithLockedPR(ctx, f.job.OrgID, f.job.RepositoryID, f.job.PullRequestID,
					func(tx pgx.Tx, state *models.CodeReviewPRState) error {
						return db.RevokeScheduledCodeReviews(ctx, tx, f.job.OrgID, f.job.PullRequestID, "new-head", &f.job.SessionID, state)
					})
				require.ErrorIs(t, err, db.ErrCodeReviewPublicationPending, "a newer head cannot revoke the unresolved controller")
				_, err = f.stores.CodeReviews.MarkStale(ctx, f.job.OrgID, f.job.SessionID, "newer head superseded the review")
				require.NoError(t, err, "represent stale metadata from an older revoker or nonscheduled path")
				provider.found = false
				var pending *RetryableError
				require.ErrorAs(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), reloaded), &pending,
					"an unavailable old receipt must remain in bounded reconciliation")
				require.Len(t, provider.requests, 1, "a stale controller may never attempt another mutating send")
				provider.found = true
			}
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
			if tt.approval && !tt.observed {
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
			held, err := f.stores.CodeReviews.HasUnresolvedLegacyRollingApproval(ctx, f.job.OrgID, f.job.PullRequestID, nil, nil)
			require.NoError(t, err, "read admission after receipt recovery")
			require.False(t, held, "confirmed completion releases the original publication hold")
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

func TestLegacyPublicationRestagesOnlyProvenUnsentApprovalPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		ambiguous  bool
		loseProof  bool
		oldReceipt bool
		expired    bool
	}{
		{name: "revalidated non-approval replaces the proven unsent approval"},
		{name: "a lost non-approval response recovers the downgraded verdict", ambiguous: true},
		{name: "a stale snapshot cannot override current send proof", loseProof: true},
		{name: "an expired controller cannot restage an approval", expired: true},
		{name: "a stored receipt prevents restaging", oldReceipt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "model a legacy review admitted without an assessment")
			policy := models.DefaultCodeReviewPolicyConfig()
			policy.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
			_, err = pool.Exec(ctx, `UPDATE code_review_policies SET approval_mode=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.job.PolicyID, policy.ApprovalMode)
			require.NoError(t, err, "let the captured policy allow approvals")
			_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "give the original controller sufficient lease")
			initial := db.CompleteCodeReviewParams{
				SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true,
				FinalReviewBody: "All required checks passed.",
			}
			publisher := &legacyReceiptPublisher{}
			noWrite := errors.New("provider did not attempt a write")
			publisher.submitErr = errors.Join(codereviewsvc.ErrReviewPublicationNotAttempted, noWrite)
			services := &Services{CodeReviews: publisher}
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the active legacy review")
			_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, nil, initial.Decision, initial.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &initial)
			require.ErrorIs(t, err, noWrite, "the original approval must stop before any provider write")

			// The next controller claim loads the durable job checkpoint.
			readJob := func() runCodeReviewPayload {
				var raw json.RawMessage
				require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&raw), "load the persisted publication intent")
				var job runCodeReviewPayload
				require.NoError(t, json.Unmarshal(raw, &job), "decode the exact staged request")
				return job
			}
			job := readJob()
			require.NotNil(t, job.LegacyPublication, "the original approval should have a durable checkpoint")
			require.True(t, job.LegacyPublication.NoWriteAttempted, "the checkpoint must record affirmative no-write proof")
			if tt.expired {
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()-interval '1 second' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "expire the controller's lease after it read its payload")
			} else if tt.loseProof {
				require.NoError(t, f.stores.CodeReviews.SetLegacyCodeReviewPublicationSendProof(ctx, job.OrgID, f.jobID, f.token, job.SessionID, job.OutputKey, false, false),
					"remove the persisted no-write proof after this controller read it")
			} else if tt.oldReceipt {
				_, err := f.stores.CodeReviews.RecordGitHubReview(ctx, job.OrgID, job.SessionID, 56, "https://example.invalid/review/56", initial.FinalReviewBody)
				require.NoError(t, err, "record a receipt after this controller loaded its metadata")
			} else {
				require.ErrorIs(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), job), errLegacyPublicationRevalidate,
					"resume must revalidate before any send")
			}
			live := db.CompleteCodeReviewParams{
				SessionID: initial.SessionID, Decision: models.CodeReviewDecisionNeedsHumanReview,
				FinalReviewBody: "A required check failed.",
			}
			lostResponse := errors.New("non-approval response lost")
			publisher.submitErr = nil
			if tt.ambiguous {
				publisher.submitErr = lostResponse
				publisher.cancelSubmit = func() {
					intent := readJob().LegacyPublication
					require.NotNil(t, intent, "restaged intent must be durable before reaching GitHub")
					require.False(t, intent.NoWriteAttempted, "an attempted replacement may now have reached GitHub")
					require.Equal(t, live, intent.Completion, "the replacement verdict must already be durable")
				}
			}
			result, sent, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, job, metadata, nil, live.Decision, live.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &live)
			if tt.expired || tt.loseProof || tt.oldReceipt {
				require.Error(t, err, "restaging must require the current lease, affirmative proof, and absence of a stored receipt")
				require.False(t, sent, "a denied restage must not submit")
				require.Len(t, publisher.requests, 1, "only the initial pre-write provider call may be present")
				require.Equal(t, initial, readJob().LegacyPublication.Completion, "a denied restage must keep the original checkpoint")
				if tt.oldReceipt {
					recorded, err := f.stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
					require.NoError(t, err, "read the protected stored receipt")
					require.Equal(t, new(int64(56)), recorded.GitHubReviewID, "the old receipt should remain bound to its original conclusion")
				}
				return
			}
			require.Len(t, publisher.requests, 2, "the live non-approval should use the original publication slot after the proven no-write")
			require.Equal(t, codereviewsvc.SubmitReviewDecisionNeedsHumanReview, publisher.requests[1].Decision, "the retry must not send the old approval")
			require.Equal(t, job.OutputKey, publisher.requests[1].OutputKey, "the new request must retain the original external identity")
			require.Len(t, publisher.lookups, 1, "affirmative no-write proof bypasses an unnecessary recovery lookup")
			checkpoint := readJob()
			require.Equal(t, live, checkpoint.LegacyPublication.Completion, "persist only the live non-approval for subsequent reconciliation")
			require.Equal(t, live, job.LegacyPublication.Completion, "the live worker must complete with the same checkpoint")
			if tt.ambiguous {
				require.ErrorIs(t, err, lostResponse, "retain uncertainty if the new write could have reached GitHub")
				require.False(t, checkpoint.LegacyPublication.NoWriteAttempted, "proof from the original approval cannot authorize a second non-approval send")
				publisher.found = true
				publisher.result = codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", Body: live.FinalReviewBody}
				require.NoError(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), checkpoint), "confirmation should complete the exact downgraded verdict read-only")
				require.Equal(t, checkpoint.LegacyPublication.Request, publisher.lookups[1], "look up the new checkpoint rather than the abandoned approval")
			} else {
				require.NoError(t, err, "a proven unsent approval should publish the revalidated non-approval")
				require.True(t, sent, "report the successful live non-approval send")
				completion := job.LegacyPublication.Completion
				setCodeReviewCompletionReceipt(&completion, result)
				_, err = f.stores.CodeReviews.CompleteReview(ctx, job.OrgID, completion)
				require.NoError(t, err, "complete the original session using the revalidated result")
			}
			full, err := f.stores.CodeReviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
			require.NoError(t, err, "read the confirmed session")
			require.Equal(t, &live.Decision, full.Decision, "the confirmed session must display the current non-approval")
			require.Equal(t, &live.FinalReviewBody, full.FinalReviewBody, "the review must show why the approved verdict changed")
		})
	}
}

func TestLegacyPublicationRetainsNoSendProofOnLeaseLossPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		expireAfterIntent bool
	}{
		{name: "lease expires after staging"},
		{name: "lease expires after committing send attempt", expireAfterIntent: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=clock_timestamp()+interval '5 minutes'
				WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "start with a live claimed legacy controller")
			request := codereviewsvc.SubmitReviewRequest{Decision: codereviewsvc.SubmitReviewDecisionApproved, HeadSHA: f.job.HeadSHA, OutputKey: f.job.OutputKey}
			payload, err := json.Marshal(legacyCodeReviewPublication{Request: request, NoWriteAttempted: true})
			require.NoError(t, err, "encode an unsent approval intent")
			require.NoError(t, f.stores.CodeReviews.StageLegacyCodeReviewPublication(ctx, f.job.OrgID, f.jobID,
				f.token, f.job.SessionID, f.job.OutputKey, payload), "stage affirmative no-send proof")
			expireLease := func() {
				_, err := pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=clock_timestamp()-interval '1 second'
					WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "expire the owning lease at the selected handoff")
			}
			provider := &legacyReceiptPublisher{}
			if !tt.expireAfterIntent {
				expireLease()
			}
			err = f.stores.CodeReviews.RunWithGitHubPublicationLock(f.ctx(), f.job.OrgID, f.job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
				sendErr := db.RunWithCodeReviewPublicationPolicyFence(lockCtx, tx, f.job.OrgID, f.job.RepositoryID, func(fence db.DBTX) error {
					if tt.expireAfterIntent {
						fence = legacyPublicationLeaseExpiry{DBTX: fence, expire: expireLease}
					}
					var result codereviewsvc.SubmitReviewResult
					return sendLegacyCodeReview(lockCtx, fence, f.stores, &Services{CodeReviews: provider}, f.job,
						request, &result, f.jobID, f.token, true, false)
				})
				return recordLegacySendProof(lockCtx, f.stores, f.job, true, false, sendErr)
			})
			require.ErrorIs(t, err, pgx.ErrNoRows, "the expired controller cannot send")
			require.Empty(t, provider.requests, "no write may reach GitHub from a lost controller")
			var noWrite, sendAttempt bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT
				(payload#>>'{legacy_publication,no_write_attempted}')::boolean,
				(payload->'legacy_publication') ? 'send_attempt_token'
				FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&noWrite, &sendAttempt),
				"reload the checkpoint after the pre-send lease loss")
			require.True(t, noWrite, "the next controller can safely revalidate and downgrade the unsent approval")
			require.False(t, sendAttempt, "no still-ambiguous attempt should survive a locally aborted send")
		})
	}
}

type legacyPublicationLeaseExpiry struct {
	db.DBTX
	expire func()
}

func (f legacyPublicationLeaseExpiry) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	f.expire()
	return f.DBTX.QueryRow(ctx, query, args...)
}

func TestDismissedLegacyAttemptSettlesWithoutRecordingApprovalPostgres(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		resume bool
	}{
		{name: "staged recovery before live revalidation", resume: true},
		{name: "dismissal reached during live publication recovery"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "model a legacy review without an assessment")
			_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=clock_timestamp()+interval '5 minutes' WHERE org_id=$1 AND id=$2`,
				f.job.OrgID, f.jobID)
			require.NoError(t, err, "give historical settlement a live controller lease")
			completion := db.CompleteCodeReviewParams{
				SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, FinalReviewBody: "Original intent",
			}
			f.job.LegacyPublication = &legacyCodeReviewPublication{
				Request:    codereviewsvc.SubmitReviewRequest{Decision: codereviewsvc.SubmitReviewDecisionApproved, OutputKey: f.job.OutputKey, HeadSHA: f.job.HeadSHA, Body: completion.FinalReviewBody},
				Completion: completion,
			}
			provider := &legacyOnlyDismissedPublisher{legacyReceiptPublisher: legacyReceiptPublisher{
				result: codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", ProviderBody: "Published review", Dismissed: true}, found: true,
			}}
			services := &Services{CodeReviews: provider}
			if tt.resume {
				require.NoError(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), f.job),
					"finish the staged attempt historically without resending")
			} else {
				metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "read legacy review before active retry")
				_, sent, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, nil,
					completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "historical settlement must bypass ordinary decision completion")
				require.False(t, sent, "the dismissed review still owns publication")
			}
			require.Len(t, provider.lookups, 1, "use the historical receipt reader once")
			require.Empty(t, provider.requests, "a dismissed review must never be submitted again")
			recovered, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load settled historical publication")
			require.Equal(t, models.CodeReviewSessionStatusCompleted, recovered.Status, "the publication no longer needs action")
			require.Equal(t, new(int64(77)), recovered.GitHubReviewID, "retain the verified review link")
			require.Nil(t, recovered.Decision, "dismissal is not an approval verdict")
			require.Nil(t, recovered.Acceptable, "local acceptability remains unknown")
			approved, err := f.stores.CodeReviews.HasApprovedByPullRequest(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "read approval scheduling eligibility")
			require.False(t, approved, "dismissal cannot suppress a later review as a previous approval")
		})
	}
}

type legacyOnlyDismissedPublisher struct {
	legacyReceiptPublisher
}

func (p *legacyOnlyDismissedPublisher) ReconcileAssessmentPublication(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	return codereviewsvc.SubmitReviewResult{}, false, errors.New("use the historical legacy reader for dismissed publication")
}

func (p *legacyOnlyDismissedPublisher) ReconcileLegacyPublicationReceipt(ctx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	return p.legacyReceiptPublisher.ReconcileAssessmentPublication(ctx, request)
}

func TestLegacyRetirementRetryFinishesCleanupPostgres(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
	f := seedStrandedReview(t, pool, "idle")
	_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
	require.NoError(t, err, "model a legacy attempt without an assessment")
	completion := db.CompleteCodeReviewParams{
		SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, FinalReviewBody: "Unsent legacy approval",
	}
	f.job.LegacyPublication = &legacyCodeReviewPublication{
		Request:    codereviewsvc.SubmitReviewRequest{Decision: codereviewsvc.SubmitReviewDecisionApproved, OutputKey: f.job.OutputKey, HeadSHA: f.job.HeadSHA, Body: completion.FinalReviewBody},
		Completion: completion, NoWriteAttempted: true,
	}
	var threadID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO session_threads(org_id, session_id, agent_type, label, status)
		VALUES($1,$2,'codex','Code review: pending cleanup','running') RETURNING id`, f.job.OrgID, f.job.SessionID).Scan(&threadID),
		"seed a thread that still needs cancellation")
	_, err = pool.Exec(ctx, `CREATE FUNCTION fail_retirement_cancellation() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'cancel was interrupted'; END $$;
		CREATE TRIGGER fail_retirement_cancellation BEFORE UPDATE OF cancel_requested_at ON session_threads
		FOR EACH ROW EXECUTE FUNCTION fail_retirement_cancellation()`)
	require.NoError(t, err, "inject failure after retirement commits")
	provider := &statusCommentSubmitterStub{}
	services := &Services{CodeReviews: provider}
	err = retireIneligibleFullReview(f.ctx(), f.stores, services, f.job, nil, fullAssessmentPolicyDisabledReason)
	require.ErrorContains(t, err, "cancel was interrupted", "leave the stale metadata committed despite interrupted cleanup")
	stale, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "read the committed retirement before retry")
	require.Equal(t, models.CodeReviewSessionStatusStale, stale.Status, "the next worker must replay cleanup from terminal metadata")
	_, err = pool.Exec(ctx, `DROP TRIGGER fail_retirement_cancellation ON session_threads`)
	require.NoError(t, err, "allow cleanup to resume")

	for range 2 {
		require.NoError(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), f.job),
			"finish and safely replay terminal legacy cleanup without touching GitHub")
	}
	var cancelRequested bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT cancel_requested_at IS NOT NULL FROM session_threads WHERE org_id=$1 AND id=$2`, f.job.OrgID, threadID).Scan(&cancelRequested),
		"read the durable cancellation request")
	require.True(t, cancelRequested, "retry cancels the stranded reviewer thread")
	parent, err := f.stores.Sessions.GetByID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "read the reconciled parent")
	require.Equal(t, models.SessionStatusCompleted, parent.Status, "retirement finishes the stale review's parent")
	var statusJobs int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE org_id=$1 AND job_type='sync_code_review_status_comment'
		AND payload->>'session_id'=$2`, f.job.OrgID, f.job.SessionID.String()).Scan(&statusJobs), "count terminal status jobs")
	require.Equal(t, 1, statusJobs, "enqueue a single terminal status update across retries")
	require.Empty(t, provider.calls, "the cleanup retry only queues the status job")
}

func TestLegacyPublicationRetriesVerifiedInlineLinksPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		restage, resume bool
	}{
		{name: "fresh legacy publication"},
		{name: "legacy publication restaged after a proven unsent approval", restage: true},
		{name: "legacy receipt recovered after a lost response", resume: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, "DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2", f.job.OrgID, f.assessment)
			require.NoError(t, err, "model a legacy review admitted without an assessment")
			_, err = pool.Exec(ctx, "UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2", f.job.OrgID, f.jobID)
			require.NoError(t, err, "own the legacy publication lease during the bounded lookup")
			_, err = pool.Exec(ctx, "UPDATE code_review_policies SET approval_mode='approve_acceptable' WHERE org_id=$1 AND id=$2", f.job.OrgID, f.job.PolicyID)
			require.NoError(t, err, "authorize the unsent approval that may be restaged")
			finding := models.CodeReviewFinding{
				OrgID: f.job.OrgID, SessionID: f.job.SessionID, Path: new("file.go"), StartLine: new(351),
				Severity: models.CodeReviewFindingSeverityHigh, Confidence: models.CodeReviewFindingConfidenceHigh,
				DedupeKey: "finding", Summary: "Selected finding", Body: "Original inline finding", SelectedForInline: true,
			}
			require.NoError(t, f.stores.CodeReviews.CreateFinding(ctx, &finding), "seed the selected original inline finding")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the unpublished legacy review")
			readStagedJob := func() runCodeReviewPayload {
				var raw json.RawMessage
				require.NoError(t, pool.QueryRow(ctx, "SELECT payload FROM jobs WHERE org_id=$1 AND id=$2", f.job.OrgID, f.jobID).Scan(&raw), "read the immutable job checkpoint")
				var job runCodeReviewPayload
				require.NoError(t, json.Unmarshal(raw, &job), "decode the immutable job checkpoint")
				require.NotNil(t, job.LegacyPublication, "legacy publication must stage the immutable request")
				return job
			}
			receipt := codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", Body: "A required check failed.", InlineCommentsPending: true}
			provider := &legacyInlineLinkPublisher{result: receipt}
			lookups := 0
			provider.lookup = func(lookupCtx context.Context, lookup codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
				if lookup.HistoricalOutcome {
					return codereviewsvc.SubmitReviewResult{}, false, nil
				}
				if tt.resume && lookup.ExpectedReviewID == 0 {
					return receipt, true, nil
				}
				lookups++
				persisted, err := f.stores.CodeReviews.GetBySessionID(lookupCtx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "read the committed legacy receipt before retrying")
				require.Equal(t, new(int64(77)), persisted.GitHubReviewID, "the review receipt must survive a lookup failure")
				if tt.resume {
					require.Equal(t, models.CodeReviewSessionStatusCompleted, persisted.Status, "crash recovery must commit the completed receipt before its extra lookup")
				}
				expected := readStagedJob().LegacyPublication.Request
				expected.ExpectedReviewID = 77
				require.Len(t, expected.Comments, 1, "staged publication must retain its submitted finding")
				require.True(t, expected.RequirePublicationReceipt, "legacy intent requires verified receipts even without a full assessment")
				require.Equal(t, expected, lookup, "the extra lookup must use the exact request staged for the confirmed receipt")
				deadline, bounded := lookupCtx.Deadline()
				require.True(t, bounded, "inline reconciliation must have a deadline")
				require.LessOrEqual(t, time.Until(deadline), 5*time.Second, "the lookup must share the bounded metadata retry window")
				return codereviewsvc.SubmitReviewResult{ID: 77, Comments: []codereviewsvc.SubmitReviewPostedComment{
					{ID: 666, Path: "file.go", Line: 351, Body: expected.Comments[0].Body},
					{ID: 123, Path: "file.go", Line: 351, DedupeKey: finding.DedupeKey},
				}}, true, nil
			}
			services := &Services{CodeReviews: provider}
			files := []codereviewsvc.PullRequestFile{{Filename: "file.go", Patch: "@@ -351 +351 @@\n-old\n+new", Additions: 1, Deletions: 1}}
			decision := models.CodeReviewDecisionNeedsHumanReview
			live := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: decision, FinalReviewBody: receipt.Body}
			job := f.job
			job.PreviousOutputKey = "original-lineage"
			if tt.restage {
				original := db.CompleteCodeReviewParams{SessionID: job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, FinalReviewBody: "Current checks passed."}
				provider.submitErr = codereviewsvc.ErrReviewPublicationNotAttempted
				_, _, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, job, metadata, nil, original.Decision, original.FinalReviewBody, files, &original)
				require.ErrorIs(t, err, codereviewsvc.ErrReviewPublicationNotAttempted, "the approval must remain provably unsent before restaging")
				job = readStagedJob()
				job.PreviousOutputKey = "recomputed-lineage"
				provider.submitErr = nil
			}
			if tt.resume {
				provider.submitErr = errors.New("response lost")
			}
			_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, job, metadata, nil, live.Decision, live.FinalReviewBody, files, &live)
			if tt.resume {
				require.ErrorIs(t, err, provider.submitErr, "an ambiguous first response must remain recoverable")
				require.NoError(t, resumeLegacyCodeReviewPublication(f.ctx(), f.stores, services, zerolog.Nop(), readStagedJob()), "resume the verified receipt without sending another review")
			} else {
				require.NoError(t, err, "the initial confirmed legacy publication must succeed")
			}
			wantWrites := 1
			if tt.restage {
				wantWrites++
				require.Equal(t, codereviewsvc.SubmitReviewDecisionNeedsHumanReview, provider.requests[1].Decision, "restaging must replace the unsent approval")
				require.Equal(t, "original-lineage", provider.requests[1].PreviousOutputKey, "restaging must retain the original publication lineage")
			}
			require.Len(t, provider.requests, wantWrites, "the inline retry must never send or mutate a review")
			require.Equal(t, 1, lookups, "run exactly one extra read-only lookup")
			findings, err := f.stores.CodeReviews.ListFindings(ctx, f.job.OrgID, f.job.SessionID, true)
			require.NoError(t, err, "load persisted inline links")
			require.Equal(t, new(int64(123)), findings[0].GitHubCommentID, "only a matching immutable finding marker may link to the review")
		})
	}
}

type legacyInlineLinkPublisher struct {
	inlineRecoveryPublisher
	result codereviewsvc.SubmitReviewResult
	lookup func(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
}

func (p *legacyInlineLinkPublisher) SubmitReview(_ context.Context, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
	p.requests = append(p.requests, req)
	return p.result, p.submitErr
}

func (p *legacyInlineLinkPublisher) ReconcileAssessmentPublication(ctx context.Context, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	return p.lookup(ctx, req)
}
