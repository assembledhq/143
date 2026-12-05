package worker

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestFullReviewRetirementDoesNotRestartPostgres(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		oldMarker      string
		queued         bool
		settledRequest bool
	}{
		{name: "disabled before first publication"},
		{name: "legacy supervisor awaiting settlement", oldMarker: "full_review:" + fullAssessmentPolicyDisabledReason},
		{name: "legacy queued fallback wakes before the repair sweep", oldMarker: "full_review_queued:" + fullAssessmentPolicyDisabledReason, queued: true},
		{name: "settled request with a stranded legacy fallback intent", oldMarker: "full_review_queued:" + fullAssessmentPolicyDisabledReason, queued: true, settledRequest: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			org, repo, pr := f.job.OrgID, f.job.RepositoryID, f.job.PullRequestID
			_, err := pool.Exec(ctx, `UPDATE sessions SET revision_context='{}' WHERE org_id=$1 AND id=$2`, org, f.job.SessionID)
			require.NoError(t, err, "seed an existing full controller with valid captured scheduling context")
			schedules := db.NewCodeReviewScheduleStore(pool)
			lifecycle := codereviewsvc.NewService(f.stores.CodeReviews, f.stores.CodeReviews, db.NewSessionStore(pool), db.NewJobStore(pool), zerolog.Nop(), codereviewsvc.Config{})
			lifecycle.SetScheduling(schedules, fullFallbackSnapshot{})
			require.NoError(t, lifecycle.PauseSchedule(ctx, org, pr, true), "pause automatic reviews before changing policy")
			config := models.DefaultCodeReviewPolicyConfig()
			_, err = f.stores.CodeReviews.SavePolicy(ctx, org, config, nil)
			require.NoError(t, err, "seed an editable organization policy")
			edit := func(enabled string) {
				policy, err := f.stores.CodeReviews.GetRepositoryReviewPolicy(ctx, org, repo)
				require.NoError(t, err, "read current repository revision")
				_, err = f.stores.CodeReviews.EditRepositoryReviewPolicy(ctx, org, repo, models.CodeReviewRepositoryPolicyEdit{
					ExpectedRevision: policy.Revision, Set: map[string]json.RawMessage{"enabled": json.RawMessage(enabled)},
				}, nil, nil)
				require.NoError(t, err, "save the repository enablement change")
			}
			edit("false")
			row, err := f.stores.CodeReviewAssessments.GetByID(ctx, org, f.assessment)
			require.NoError(t, err, "read the unsent full assessment")
			f.stores.CodeReviewRechecks = db.NewCodeReviewRecheckStore(pool)
			services := &Services{CodeReviewLifecycle: lifecycle, CodeReviewInputCapture: &fixedRecheckCapture{}}
			var obsolete models.CodeReviewPRState
			if tt.oldMarker == "" {
				require.NoError(t, supersedeUnsentFullPublication(ctx, f.stores, services, f.job, row, codereviewsvc.ErrAssessmentPolicyDisabled), "settle the full review retired on disablement")
			} else {
				require.NoError(t, f.stores.CodeReviewAssessments.Supersede(ctx, org, row.ID, row.Generation, row.InputDigest, "full_review:inputs changed before publication"), "represent the historical fallback-shaped terminal record")
				if tt.queued {
					require.NoError(t, lifecycle.FallbackAssessmentToFull(ctx, org, row.ID, fullAssessmentPolicyDisabledReason), "seed the actual forced request and wake previously produced by the old supervisor")
					obsolete, err = schedules.Get(ctx, org, pr)
					require.NoError(t, err, "save the original pending envelope for a later wake replay")
					if tt.settledRequest {
						_, err = pool.Exec(ctx, `UPDATE code_review_requests SET status='cancelled' WHERE org_id=$1 AND source_identity=$2`, org, models.FullReviewFallbackRequestID(row.ID).String())
						require.NoError(t, err, "leave the durable fallback envelope behind a settled request")
					}
				}
				_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$3 WHERE org_id=$1 AND id=$2`, org, row.ID, tt.oldMarker)
				require.NoError(t, err, "restore the exact historical reason retained across upgrade")
			}
			_, err = pool.Exec(ctx, `UPDATE jobs SET status='succeeded' WHERE org_id=$1 AND id=$2`, org, f.jobID)
			require.NoError(t, err, "finish the original full controller")
			recheck, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: row.ID})
			require.NoError(t, err, "encode a replay of the old recheck job")
			handler := newRunCodeReviewRecheckHandler(f.stores, services, zerolog.Nop())
			claimWake := func() {
				var id uuid.UUID
				token := uuid.New()
				require.NoError(t, pool.QueryRow(ctx, `UPDATE jobs SET status='running',lock_token=$2,lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND job_type='reconcile_code_review_schedule' AND status='pending' RETURNING id`, org, token).Scan(&id), "claim the schedule wake")
				require.NoError(t, lifecycle.ReconcileSchedule(jobctx.WithLockToken(jobctx.WithJobID(ctx, id), token), models.CodeReviewScheduleWake{OrgID: org, PullRequestID: pr}), "dispatch only independently eligible review work")
			}
			edit("true")
			if tt.queued {
				claimWake()
			}
			require.NoError(t, schedules.RepairMissingWakes(ctx), "sweep after re-enablement")
			require.NoError(t, handler(ctx, models.JobTypeRunCodeReviewRecheck, recheck), "an older recheck job may only finish retirement")
			require.NoError(t, lifecycle.FallbackAssessmentToFull(ctx, org, row.ID, fullAssessmentPolicyDisabledReason), "direct fallback replay also respects terminal retirement")
			_, err = pool.Exec(ctx, `UPDATE jobs SET status='succeeded' WHERE org_id=$1 AND job_type='run_code_review_recheck'`, org)
			require.NoError(t, err, "finish the historical repair wake")
			require.NoError(t, schedules.RepairMissingWakes(ctx), "a settled retirement must not recreate a supervisor")
			require.NoError(t, schedules.RepairMissingWakes(ctx), "repeated sweeps remain quiet")
			state, err := schedules.Get(ctx, org, pr)
			require.NoError(t, err, "read paused PR after re-enablement")
			require.True(t, state.AutomaticPaused, "recovery cannot lift the PR's automatic pause")
			require.Nil(t, state.PendingInput, "retirement leaves no request to publish after re-enablement")
			var pending, sessions int
			require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM jobs WHERE org_id=$1 AND job_type='run_code_review_recheck' AND status='pending'), (SELECT count(*) FROM code_review_session_metadata WHERE org_id=$1)`, org).Scan(&pending, &sessions), "measure recovery churn and full-review admissions")
			require.Equal(t, 0, pending, "a settled retirement does not consume another wake")
			require.Equal(t, 1, sessions, "re-enabling a paused PR does not create a review")
			user := uuid.New()
			_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,name) VALUES($1,$2,'reviewer@example.test','Reviewer')`, user, org)
			require.NoError(t, err, "seed an authorized fresh requester")
			_, err = lifecycle.RequestScheduledReview(ctx, codereviewsvc.ScheduleRequestInput{OrgID: org, PullRequestID: pr, RequestID: uuid.New(), RequesterID: &user, Mode: models.CodeReviewReviewNow})
			require.NoError(t, err, "a genuine new explicit request can review a paused PR")
			claimWake()
			next, err := f.stores.CodeReviews.GetLatestByPullRequest(ctx, org, pr)
			require.NoError(t, err, "read explicitly requested review")
			require.NotEqual(t, f.job.SessionID, next.SessionID, "the new human request starts its own session")
			if tt.settledRequest {
				require.NoError(t, schedules.WithLockedPR(ctx, org, repo, pr, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
					state.PendingInput, state.PendingRequestID = obsolete.PendingInput, obsolete.PendingRequestID
					return db.UpsertCodeReviewWake(ctx, tx, org, pr, time.Now())
				}), "replay the historical fallback envelope alongside a newer active human review")
				claimWake()
				untouched, err := f.stores.CodeReviews.GetBySessionID(ctx, org, next.SessionID)
				require.NoError(t, err, "reload the newer review after stale fallback hydration")
				require.Equal(t, next.Status, untouched.Status, "prune obsolete force before it can revoke a newer controller")
				state, err := schedules.Get(ctx, org, pr)
				require.NoError(t, err, "read ownership after the stale wake")
				require.Equal(t, &next.SessionID, state.ActiveSessionID, "the newer human review retains its scheduling slot")
			}
		})
	}
}
