package worker

import (
	"context"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestHistoricalApprovalReceiptStopsAutomaticReviewPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, providerState                       string
		rolling, changedCommit, wrongID, approved bool
		markerProbe, conflictingReceipt           bool
		rollingApproval, formalProof, pending     bool
	}{
		{name: "standalone approval on the recorded commit stops automatic reviews", providerState: "APPROVED", approved: true},
		{name: "standalone marker before ID was recorded stops automatic reviews", providerState: "APPROVED", approved: true, markerProbe: true},
		{name: "standalone marker cannot replace a concurrently recorded different ID", providerState: "APPROVED", markerProbe: true, conflictingReceipt: true},
		{name: "standalone comment does not stop automatic reviews", providerState: "COMMENTED"},
		{name: "known rolling non-approval stays terminal despite an old approved state", providerState: "APPROVED", rolling: true, changedCommit: true},
		{name: "rolling approval without saved ID stays pending without formal receipt", providerState: "APPROVED", rolling: true, rollingApproval: true, markerProbe: true, pending: true},
		{name: "rolling approval with saved ID stays pending without formal receipt", providerState: "APPROVED", rolling: true, rollingApproval: true, pending: true},
		{name: "rolling formal approval with no saved ID stops automatic reviews", providerState: "COMMENTED", rolling: true, rollingApproval: true, markerProbe: true, formalProof: true, approved: true, changedCommit: true},
		{name: "rolling formal approval with saved ID stops automatic reviews", providerState: "COMMENTED", rolling: true, rollingApproval: true, formalProof: true, approved: true, changedCommit: true},
		{name: "different commit does not prove this attempt approved", providerState: "APPROVED", changedCommit: true},
		{name: "different provider ID does not prove this attempt approved", providerState: "APPROVED", wrongID: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			leaseLegacyReviewController(t, pool, f)
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "model a standalone legacy review instead of an assessment-backed publication")
			config := models.DefaultCodeReviewPolicyConfig()
			autoReview, quiet := true, 0
			config.SchedulingPolicy = &models.CodeReviewSchedulingPolicy{AutomaticReReview: &autoReview, QuietPeriodSeconds: &quiet}
			policy, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, config, nil)
			require.NoError(t, err, "enable immediate automatic re-review for this repository")
			f.job.PolicyID, f.job.PolicyVersion = policy.ID, policy.Version
			_, err = pool.Exec(ctx, `UPDATE code_review_session_metadata SET policy_id=$3 WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID, policy.ID)
			require.NoError(t, err, "bind the legacy review to the enabled policy")
			const receiptID = int64(77)
			if tt.rolling {
				f.job.ExistingGitHubReviewID = new(receiptID)
			}
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the pre-staging legacy session")
			if !tt.markerProbe {
				metadata, err = f.stores.CodeReviews.RecordGitHubReview(ctx, f.job.OrgID, f.job.SessionID, receiptID, "https://example.invalid/review/77", "Provider verdict")
				require.NoError(t, err, "record the receipt before the old worker could save the local verdict")
			}
			provider := &historicalApprovalPublisher{
				legacyReceiptPublisher: legacyReceiptPublisher{
					found: true,
					result: codereviewsvc.SubmitReviewResult{
						ID: receiptID, URL: "https://example.invalid/review/77", SubmittedCommitSHA: f.job.HeadSHA,
						ReviewState: tt.providerState, ProviderBody: "Provider verdict",
					},
				},
			}
			if tt.rolling {
				decision := models.CodeReviewDecisionNeedsHumanReview
				if tt.rollingApproval {
					decision = models.CodeReviewDecisionApproved
				}
				provider.result.ProviderBody = models.BuildCodeReviewFinalReviewBody(models.CodeReviewFinalReviewInput{Decision: decision})
			}
			if tt.formalProof {
				provider.result.FormalApprovalID = new(receiptID + 1)
				provider.result.FormalApprovalCommitSHA = f.job.HeadSHA
			}
			if tt.pending && tt.markerProbe {
				// The actual provider reports a present-but-unconfirmed marker
				// distinctly from a missing marker.
				provider.found, provider.lookupErr = false, codereviewsvc.ErrHistoricalRollingApprovalUnverified
			}
			if tt.changedCommit {
				provider.result.SubmittedCommitSHA = "other"
			}
			if tt.wrongID {
				provider.result.ID++
			}
			if tt.conflictingReceipt {
				provider.beforeLookup = func() {
					_, err := f.stores.CodeReviews.RecordGitHubReview(ctx, f.job.OrgID, f.job.SessionID, receiptID+1, "https://example.invalid/review/78", "Existing receipt")
					require.NoError(t, err, "represent a conflicting receipt recorded after this controller read metadata")
				}
			}
			services := &Services{CodeReviews: provider}
			if tt.markerProbe {
				completion := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionCommentOnly, FinalReviewBody: "Current verdict"}
				_, _, err = submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, nil, completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
				if tt.conflictingReceipt {
					require.ErrorIs(t, err, db.ErrCodeReviewAssessmentState, "marker recovery cannot bind a different receipt over the one now persisted")
				} else if tt.pending {
					var pending *RetryableError
					require.ErrorAs(t, err, &pending, "an observed approval summary without a formal receipt must stay pending")
				} else {
					require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "the confirmed legacy marker already owns the external review")
				}
			} else {
				err = recoverHistoricalCodeReviewReceipt(f.ctx(), f.stores, services, zerolog.Nop(), f.job, metadata)
				if tt.wrongID || tt.pending {
					var pending *RetryableError
					require.ErrorAs(t, err, &pending, "a different or incomplete receipt must stay pending verification")
				} else {
					require.NoError(t, err, "finalize verified legacy receipt without deriving an internal decision")
				}
			}
			require.Empty(t, provider.requests, "historical receipt recovery must not publish")
			require.Len(t, provider.lookups, 1, "ask the provider exactly once to verify the old receipt")
			require.True(t, provider.lookups[0].HistoricalOutcome, "both historical entry points must request unknown-outcome verification")

			if tt.markerProbe {
				require.Zero(t, provider.lookups[0].ExpectedReviewID, "the pre-staging path discovers the receipt by its exact marker")
			} else {
				require.Equal(t, receiptID, provider.lookups[0].ExpectedReviewID, "verification must target the exact saved GitHub review")
			}
			recovered, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load historical review state")
			require.Nil(t, recovered.Decision, "the provider state must not manufacture a local decision")
			require.Nil(t, recovered.Acceptable, "the local assessment remains unknown")
			approved, err := f.stores.CodeReviews.HasApprovedByPullRequest(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "load durable scheduling approval independently of the local decision")
			require.Equal(t, tt.approved, approved, "only an exact formal approval should stop another automatic review")
			if tt.conflictingReceipt {
				require.Equal(t, new(receiptID+1), recovered.GitHubReviewID, "the competing saved receipt must remain intact")
			}
			if tt.pending {
				require.Equal(t, models.CodeReviewSessionStatusRunning, recovered.Status, "an incomplete rolling approval must not be reusable as a completed review")
				var staged bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT payload ? 'legacy_publication' FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&staged),
					"inspect the original controller's durable payload")
				require.False(t, staged, "pending historical approval must not stage a replacement send")
			}
			if tt.wrongID || tt.conflictingReceipt || tt.pending {
				return
			}
			_, err = f.stores.CodeReviews.GetLatestCompletedByPullRequest(ctx, f.job.OrgID, f.job.PullRequestID)
			require.ErrorIs(t, err, pgx.ErrNoRows, "verified historical publication must not supply a reusable local verdict")
			previous, err := f.stores.CodeReviews.GetLatestPublishedReviewForStatus(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "a later in-flight review can find the historical receipt to link to")
			require.Equal(t, recovered, previous, "the status lookup should surface the recovered review even without a local verdict")
			pr, err := f.stores.PullRequests.GetByID(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "read the target for a later push")
			snapshot := &queuedIdentitySnapshot{snapshot: ghservice.CodeReviewPullRequestSnapshot{
				Number: pr.GitHubPRNumber, HTMLURL: pr.GitHubPRURL, Title: pr.Title, AuthorLogin: "author",
				State: "open", HeadSHA: "later-head", BaseSHA: "base", BaseRef: "main",
			}}
			schedules := db.NewCodeReviewScheduleStore(pool)
			lifecycle := codereviewsvc.NewService(f.stores.CodeReviews, f.stores.CodeReviews, f.stores.Sessions, f.stores.Jobs, zerolog.Nop(), codereviewsvc.Config{})
			lifecycle.SetScheduling(schedules, snapshot)
			_, err = lifecycle.QueueReviewChanged(ctx, codereviewsvc.ReviewChangedInput{OrgID: f.job.OrgID, RepositoryID: f.job.RepositoryID, PullRequestID: f.job.PullRequestID})
			require.NoError(t, err, "apply a new automatic push under an enabled policy")
			state, err := schedules.Get(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "inspect the durable automatic target")
			if tt.approved {
				require.Equal(t, models.CodeReviewWaitApproved, state.WaitReason, "the provider proof permanently suppresses automatic re-review")
				require.Empty(t, state.PendingInput, "a newer push must not leave runnable review work")
			} else {
				require.NotEmpty(t, state.PendingInput, "without exact proof the new push should stay eligible")
				wakeToken := uuid.New()
				var wakeJob uuid.UUID
				require.NoError(t, pool.QueryRow(ctx, `UPDATE jobs SET status='running',lock_token=$2,lease_expires_at=now()+interval '5 minutes'
					WHERE org_id=$1 AND job_type='reconcile_code_review_schedule' AND status='pending' RETURNING id`, f.job.OrgID, wakeToken).Scan(&wakeJob), "claim the durable automatic wake")
				owned := jobctx.WithJobID(jobctx.WithLockToken(ctx, wakeToken), wakeJob)
				require.NoError(t, lifecycle.ReconcileSchedule(owned, models.CodeReviewScheduleWake{OrgID: f.job.OrgID, PullRequestID: f.job.PullRequestID}), "run the automatic scheduler wake")
			}
			var jobs int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE org_id=$1 AND job_type='run_code_review'`, f.job.OrgID).Scan(&jobs), "count original and newly admitted jobs")
			if tt.approved {
				require.Equal(t, 1, jobs, "the verified historical approval prevents a second review job")
				assertHistoricalApprovalSuppressesRetries(t, f, pool)
				userID := uuid.New()
				_, err := pool.Exec(ctx, `INSERT INTO users(id,org_id,email,name) VALUES($1,$2,$3,'Reviewer')`, userID, f.job.OrgID, userID.String()+"@example.invalid")
				require.NoError(t, err, "seed a real UI requester for explicit review")
				_, err = lifecycle.RequestScheduledReview(ctx, codereviewsvc.ScheduleRequestInput{
					OrgID: f.job.OrgID, PullRequestID: f.job.PullRequestID, RequestID: uuid.New(), RequesterID: &userID, Mode: models.CodeReviewReviewNow,
				})
				require.NoError(t, err, "an explicit review request remains available after verified provider approval")
				requested, err := schedules.Get(ctx, f.job.OrgID, f.job.PullRequestID)
				require.NoError(t, err, "load the explicit review")
				require.NotEmpty(t, requested.PendingInput, "the provider proof suppresses only automatic scheduling")
			} else {
				require.Equal(t, 2, jobs, "the scheduling control should actually admit the automatic review")
			}
		})
	}
}

type historicalApprovalPublisher struct {
	legacyReceiptPublisher
	beforeLookup func()
}

func (p *historicalApprovalPublisher) ReconcileAssessmentPublication(ctx context.Context, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	if p.beforeLookup != nil {
		p.beforeLookup()
	}
	return p.legacyReceiptPublisher.ReconcileAssessmentPublication(ctx, req)
}

func assertHistoricalApprovalSuppressesRetries(t *testing.T, f strandedReviewFixture, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	failedSession := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO sessions(id,org_id,repository_id,origin,status,revision_context) VALUES($1,$2,$3,'code_review','failed','{}')`, failedSession, f.job.OrgID, f.job.RepositoryID)
	require.NoError(t, err, "seed a later explicitly requested review that failed")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_session_metadata(org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key,retryable_failure)
		VALUES($1,$2,$3,$4,$5,'base','later-head','slash_command','failed','failed-after-provider-approval',true)`,
		f.job.OrgID, failedSession, f.job.RepositoryID, f.job.PullRequestID, f.job.PolicyID)
	require.NoError(t, err, "make the newer attempt independently retryable")
	_, err = pool.Exec(ctx, `INSERT INTO pull_request_health_current(pull_request_id,org_id,version,head_sha,base_sha,summary_json)
		VALUES($1,$2,1,'later-head','base','{}') ON CONFLICT(pull_request_id) DO UPDATE SET head_sha=excluded.head_sha`,
		f.job.PullRequestID, f.job.OrgID)
	require.NoError(t, err, "pin the newer head so only the approval prevents retry")
	row, err := f.stores.CodeReviews.GetListItemBySessionID(ctx, f.job.OrgID, failedSession)
	require.NoError(t, err, "load the dashboard retry action")
	require.False(t, row.RetryEligible, "dashboard retry eligibility must recognize the verified provider approval")
	now := time.Now().UTC()
	rows, err := f.stores.CodeReviews.ListRetryCandidates(ctx, f.job.OrgID, models.CodeReviewRetryCandidateFilter{CreatedAfter: now.Add(-time.Hour), CreatedBefore: now.Add(time.Hour), Limit: 2})
	require.NoError(t, err, "load bulk retry candidates")
	require.Len(t, rows, 1, "show the newly failed attempt")
	require.True(t, rows[0].PullRequestApproved, "bulk retry must skip the same formal historical approval")
}
