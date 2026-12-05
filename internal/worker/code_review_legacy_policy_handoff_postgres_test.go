package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestLegacyPublicationPolicyHandoffPostgres(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 5)
	tests := []struct {
		name                                     string
		inherited, scheduled, receipt, lookupErr bool
		retirementErr                            bool
	}{
		{name: "repository edit admits replacement"},
		{name: "inherited organization edit admits scheduled replacement", inherited: true, scheduled: true},
		{name: "existing marker with no staged verdict leaves the original review intact", receipt: true},
		{name: "uncertain marker lookup retries before replacement", lookupErr: true},
		{name: "retirement retry preserves single durable starter", retirementErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := seedStrandedReview(t, pool, "idle")
			jobCtx := f.ctx()
			leaseLegacyReviewController(t, pool, f)
			f.job.TriggeringDisputeID = nil
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "fixture should represent a legacy controller without an assessment")
			parent, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, models.DefaultCodeReviewPolicyConfig(), nil)
			require.NoError(t, err, "materialize a complete baseline policy")
			f.job.PolicyID, f.job.PolicyVersion = parent.ID, parent.Version
			_, err = pool.Exec(ctx, `UPDATE code_review_session_metadata SET policy_id=$3 WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID, parent.ID)
			require.NoError(t, err, "pin the source review to its baseline policy")
			_, err = pool.Exec(ctx, `UPDATE sessions SET revision_context='{"pull_request_title":"Saved review","head_sha":"head","base_sha":"base"}'
				WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "seed the legacy controller's durable source identity")

			var currentID uuid.UUID
			if tt.inherited {
				parent := models.DefaultCodeReviewPolicyConfig()
				parent.ReviewInstructions = "New inherited guidance"
				current, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, parent, nil)
				require.NoError(t, err, "publish changed organization policy")
				currentID = current.ID
			} else {
				current, err := f.stores.CodeReviews.EditRepositoryReviewPolicy(ctx, f.job.OrgID, f.job.RepositoryID, models.CodeReviewRepositoryPolicyEdit{
					ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{OrganizationVersion: parent.Version},
					Set:              map[string]json.RawMessage{"review_instructions": json.RawMessage(`"New repository guidance"`)},
				}, nil, nil)
				require.NoError(t, err, "publish changed repository policy")
				currentID = *current.EffectivePolicyID
			}
			require.NotEqual(t, f.job.PolicyID, currentID, "the admitted snapshot should now be stale")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load original admitted review")
			pr, err := f.stores.PullRequests.GetByID(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "load source pull request")
			snapshot := ghservice.CodeReviewPullRequestSnapshot{Number: pr.GitHubPRNumber, HTMLURL: pr.GitHubPRURL, Title: pr.Title, State: "open", BaseSHA: "base", BaseRef: "main", HeadSHA: "head"}
			lifecycle := codereviewsvc.NewService(f.stores.CodeReviews, f.stores.CodeReviews, f.stores.Sessions, f.stores.Jobs, zerolog.Nop(), codereviewsvc.Config{})
			if tt.scheduled {
				lifecycle.SetScheduling(db.NewCodeReviewScheduleStore(pool), &queuedIdentitySnapshot{snapshot: snapshot})
			}
			publisher := &legacyReceiptPublisher{
				found:  tt.receipt,
				result: codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", SubmittedCommitSHA: "head"},
			}
			services := &Services{CodeReviewLifecycle: lifecycle, CodeReviews: publisher, PR: &stubPRService{
				getCodeReviewPRSnapshotFn: func(context.Context, uuid.UUID, uuid.UUID, int) (ghservice.CodeReviewPullRequestSnapshot, error) {
					return snapshot, nil
				},
			}}
			if tt.lookupErr {
				publisher.lookupErr = errors.New("synthetic receipt lookup timeout")
			}
			var retirementFault *captureRetirementFaultPool
			if tt.retirementErr {
				retirementFault = &captureRetirementFaultPool{Pool: pool}
				retirementFault.fail.Store(true)
				f.stores.CodeReviews = db.NewCodeReviewStore(retirementFault)
			}
			completion := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionCommentOnly, FinalReviewBody: "saved decision"}
			publish := func() (codeReviewSubmission, error) {
				submission, submitted, err := submitFullReviewWithAssessment(jobCtx, f.stores, services, f.job, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
				require.False(t, submitted, "obsolete work must never send a new GitHub review")
				require.Empty(t, publisher.requests, "obsolete work must never invoke the GitHub publisher")
				return submission, err
			}
			submission, err := publish()
			require.Len(t, publisher.lookups, 1, "publication should first check for an existing receipt")
			legacyCount := func() int {
				var count int
				err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE org_id=$1 AND job_type='start_code_review_reassessment'`, f.job.OrgID).Scan(&count)
				require.NoError(t, err, "count durable legacy replacement starters")
				return count
			}
			if tt.receipt {
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "stop the retry after recording its historical receipt")
				require.Nil(t, submission.GitHubReviewID, "the current verdict must not claim the historical receipt")
				historical, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "load the historical review outcome")
				require.Equal(t, models.CodeReviewSessionStatusCompleted, historical.Status, "verified publication is complete locally")
				require.Nil(t, historical.Decision, "the historical marker cannot prove the original verdict")
				require.Equal(t, &publisher.result.ID, historical.GitHubReviewID, "preserve the verified provider receipt")
				require.Zero(t, legacyCount(), "a historical receipt must not trigger replacement")
				return
			}
			if tt.lookupErr || tt.retirementErr {
				if tt.lookupErr {
					require.ErrorIs(t, err, publisher.lookupErr, "uncertain receipt lookup must retry before replacement")
					require.Zero(t, legacyCount(), "reconciliation outage must not queue a replacement")
					publisher.lookupErr = nil
				} else {
					require.ErrorIs(t, err, errCapturedIdentityReplacementAdmission, "retirement failure must retain the bounded handoff retry")
					require.Equal(t, 1, legacyCount(), "replacement intent must already be durable before retirement")
					retirementFault.fail.Store(false)
				}
				stillActive, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "read retryable source metadata")
				require.Equal(t, models.CodeReviewSessionStatusRunning, stillActive.Status, "source must remain recoverable until retirement commits")
				_, err = publish()
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "retry should finish the handoff")
			} else {
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "stale unsent analysis should be replaced")
			}
			_, err = publish()
			require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "source replay must converge on the committed handoff")
			source, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read original review after replacement handoff")
			require.Equal(t, models.CodeReviewSessionStatusStale, source.Status, "replacement must durably supersede the source")
			queued, err := f.stores.CodeReviews.HasQueuedReplacement(ctx, f.job.OrgID, f.job.PullRequestID, f.job.SessionID)
			require.NoError(t, err, "read replacement admission before session allocation")
			require.True(t, queued, "both the scheduler and legacy starter must identify their source review")
			for _, scope := range []struct{ org, pr, session uuid.UUID }{
				{uuid.New(), f.job.PullRequestID, f.job.SessionID},
				{f.job.OrgID, uuid.New(), f.job.SessionID},
				{f.job.OrgID, f.job.PullRequestID, uuid.New()},
			} {
				found, err := f.stores.CodeReviews.HasQueuedReplacement(ctx, scope.org, scope.pr, scope.session)
				require.NoError(t, err, "check replacement evidence against the supplied scope")
				require.False(t, found, "unrelated work cannot establish a replacement")
			}

			if tt.scheduled {
				var wakeID uuid.UUID
				lease := uuid.New()
				err := pool.QueryRow(ctx, `UPDATE jobs SET status='running',lock_token=$2,lease_expires_at=now()+interval '5 minutes'
					WHERE org_id=$1 AND job_type='reconcile_code_review_schedule' RETURNING id`, f.job.OrgID, lease).Scan(&wakeID)
				require.NoError(t, err, "claim the one durable replacement wake")
				err = lifecycle.ReconcileSchedule(jobctx.WithLockToken(jobctx.WithJobID(ctx, wakeID), lease), models.CodeReviewScheduleWake{OrgID: f.job.OrgID, PullRequestID: f.job.PullRequestID})
				require.NoError(t, err, "dispatch the scheduled replacement")
			} else {
				require.Equal(t, 1, legacyCount(), "lookup, retirement and source replays must deduplicate the starter")
				var starterPayload json.RawMessage
				err = pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND job_type='start_code_review_reassessment'`, f.job.OrgID).Scan(&starterPayload)
				require.NoError(t, err, "read persisted starter input")
				err = newStartCodeReviewReassessmentHandler(f.stores, services, zerolog.Nop())(ctx, "legacy-policy-replacement", starterPayload)
				require.NoError(t, err, "dispatch the durable starter")
			}
			replacement, err := f.stores.CodeReviews.GetLatestByPullRequest(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "read dispatched replacement")
			require.NotEqual(t, f.job.SessionID, replacement.SessionID, "a replacement must have its own immutable identity")
			require.Equal(t, currentID, replacement.PolicyID, "replacement must capture the current repository-effective policy")
		})
	}
}
