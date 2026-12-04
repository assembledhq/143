package codereview

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func testSchedulingRestartLoop(t *testing.T, pool *pgxpool.Pool, org, repo, pr uuid.UUID, snapshot *schedulingSnapshotFixture, newHead bool) {
	ctx := context.Background()
	service, claim, _ := schedulingLifecycleService(t, pool, org, repo, pr, snapshot)
	store := db.NewCodeReviewStore(pool)
	assessments := db.NewCodeReviewAssessmentStore(pool)
	var previous *uuid.UUID
	var last models.CodeReviewAssessment
	for generation := int64(1); generation <= 3; generation++ {
		metadata, err := store.GetLatestByPullRequest(ctx, org, pr)
		require.NoError(t, err, "read the dispatched full review")
		a, _, err := assessments.Create(ctx, models.CodeReviewAssessmentCapture{
			OrgID: org, RepositoryID: repo, PullRequestID: pr, PolicyID: metadata.PolicyID, SessionID: metadata.SessionID,
			Generation: generation, PreviousAssessmentID: previous, BaseSHA: snapshot.snapshot.BaseSHA, BaseRef: snapshot.snapshot.BaseRef, HeadSHA: snapshot.snapshot.HeadSHA,
			InputVersion: 1, CodeDigest: "code", ContractDigest: "contract", IntentDigest: "intent", VisualDigest: uuid.NewString(), RequestDigest: "request", GateDigest: "gate", InputDigest: uuid.NewString(), InputManifest: json.RawMessage(`{"request":{"substantive_text":"Please verify the Copilot conversation behavior"}}`),
			ReviewScope: models.CodeReviewScopeFull, RouteReason: models.CodeReviewRouteInitialFull, PublicationKey: metadata.ReviewOutputKey,
		})
		require.NoError(t, err, "capture assessment with unstable visual identity")
		require.NoError(t, assessments.Supersede(ctx, org, a.ID, a.Generation, a.InputDigest, "full_review:inputs changed before publication"), "retire unsent full review")
		_, err = store.MarkStale(ctx, org, a.SessionID, "inputs changed before publication")
		require.NoError(t, err, "mark legacy attempt stale before fallback")
		_, err = pool.Exec(ctx, `UPDATE jobs SET status='succeeded' WHERE org_id=$1 AND job_type=$2`, org, models.JobTypeRunCodeReview)
		require.NoError(t, err, "finish old controller lease")
		require.NoError(t, service.FallbackAssessmentToFull(ctx, org, a.ID, "inputs changed before publication"), "fallback should queue or stop durably")
		state, err := service.GetSchedule(ctx, org, pr)
		require.NoError(t, err, "read scheduler after fallback")
		if generation < 3 {
			require.NotEmpty(t, state.PendingInput, "first two failures should admit one replacement")
			var pending scheduledReviewIntent
			require.NoError(t, json.Unmarshal(state.PendingInput, &pending), "read the automatic fallback input")
			require.Equal(t, &ReviewRequestContext{Source: "assessment_fallback", Body: "Please verify the Copilot conversation behavior"}, pending.Input.RequestContext, "automatic fallback must preserve the captured human request without replacing it with failure prose")
			require.NoError(t, service.ReconcileSchedule(claim(), models.CodeReviewScheduleWake{OrgID: org, PullRequestID: pr}), "dispatch replacement through normal scheduling")
		} else {
			require.Nil(t, state.PendingInput, "third failed automatic attempt must not queue a fourth")
			require.Nil(t, state.ActiveSessionID, "cancelled loop must release current session")
		}
		previous = &a.ID
		last = a
	}
	stopped, err := store.GetBySessionID(ctx, org, last.SessionID)
	require.NoError(t, err, "read stopped attempt")
	code := models.CodeReviewStatusCodeLoopDetected
	require.Equal(t, models.CodeReviewSessionStatusCancelled, stopped.Status, "loop must appear cancelled")
	require.False(t, stopped.Stale, "loop cancellation must appear as a current terminal outcome")
	require.Equal(t, &code, stopped.StatusCode, "loop must have an explicit machine-readable reason")
	require.False(t, stopped.RetryableFailure, "generic retry polling must not restart the loop")
	require.Nil(t, stopped.Decision, "unsent cancelled attempts must not fabricate a code decision")
	require.Nil(t, stopped.Acceptable, "unsent cancelled attempts must not fabricate risk acceptance")
	require.NoError(t, service.FallbackAssessmentToFull(ctx, org, last.ID, "inputs changed before publication"), "crash replay must preserve cancellation")
	var commentJobs int
	var commentPayload SyncReviewStatusCommentJobPayload
	err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE org_id=$1 AND job_type=$2 AND dedupe_key=$3`, org, models.JobTypeSyncCodeReviewStatusComment, "code_review_status_comment:"+last.SessionID.String()+":loop_stopped").Scan(&commentJobs)
	require.NoError(t, err, "read terminal comment dispatch count")
	require.Equal(t, 1, commentJobs, "loop stop and replay must persist exactly one terminal comment job")
	err = pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND job_type=$2 AND dedupe_key=$3`, org, models.JobTypeSyncCodeReviewStatusComment, "code_review_status_comment:"+last.SessionID.String()+":loop_stopped").Scan(&commentPayload)
	require.NoError(t, err, "decode terminal comment payload using the worker contract")
	require.Equal(t, SyncReviewStatusCommentJobPayload{OrgID: org, SessionID: last.SessionID, RepositoryID: repo, PullRequestID: pr}, commentPayload, "durable cancellation must target the stopped review comment")
	_, err = service.scheduleReview(ctx, ReviewChangedInput{OrgID: org, RepositoryID: repo, PullRequestID: pr}, models.CodeReviewEnsureCurrent, false, nil)
	require.NoError(t, err, "automatic observation of unchanged PR should be accepted without work")
	state, err := service.GetSchedule(ctx, org, pr)
	require.NoError(t, err, "read unchanged revision after automatic observation")
	require.Nil(t, state.PendingInput, "unchanged automatic event must not reopen the loop")
	if newHead {
		snapshot.update(func(s *ghservice.CodeReviewPullRequestSnapshot) { s.HeadSHA = "new-head" })
		_, err = service.scheduleReview(ctx, ReviewChangedInput{OrgID: org, RepositoryID: repo, PullRequestID: pr}, models.CodeReviewEnsureCurrent, false, nil)
	} else {
		_, err = service.RequestScheduledReview(ctx, ScheduleRequestInput{OrgID: org, PullRequestID: pr, RequestID: uuid.New(), Mode: models.CodeReviewReviewNow})
	}
	require.NoError(t, err, "new revision or explicit retry must reopen admission")
	require.NoError(t, service.ReconcileSchedule(claim(), models.CodeReviewScheduleWake{OrgID: org, PullRequestID: pr}), "dispatch deliberately resumed review")
	resumed, err := store.GetLatestByPullRequest(ctx, org, pr)
	require.NoError(t, err, "read resumed full review")
	require.NotEqual(t, last.SessionID, resumed.SessionID, "resuming must create a new review attempt")
	require.Equal(t, snapshot.snapshot.HeadSHA, resumed.HeadSHA, "resumed review must use the current head")
}

type policyFallbackScenario struct {
	legacyAutomatic        bool
	disableAutomaticReview bool
	sizeOverride           bool
	retarget               bool
}

func testPolicyFallback(t *testing.T, pool *pgxpool.Pool, org, repo, pr uuid.UUID, snapshot *schedulingSnapshotFixture, scenario policyFallbackScenario) {
	t.Helper()
	ctx := t.Context()
	service, claim, sessionID := schedulingLifecycleService(t, pool, org, repo, pr, snapshot)
	store := db.NewCodeReviewStore(pool)
	assessments := db.NewCodeReviewAssessmentStore(pool)
	if scenario.sizeOverride {
		const request = "Keep the original request"
		policy, err := store.ResolveRepositoryReviewPolicy(ctx, org, repo)
		require.NoError(t, err, "load the policy before the explicit override request")
		policy.Config.RiskPolicy.AllowSizeLimitOverride = true
		_, err = store.SavePolicy(ctx, org, policy.Config, nil)
		require.NoError(t, err, "allow size overrides before the request")
		_, err = pool.Exec(ctx, `UPDATE code_review_session_metadata SET status='completed' WHERE org_id=$1 AND session_id=$2`, org, sessionID)
		require.NoError(t, err, "complete the original review linked by the override")
		_, err = pool.Exec(ctx, `UPDATE jobs SET status='succeeded' WHERE org_id=$1 AND job_type=$2`, org, models.JobTypeRunCodeReview)
		require.NoError(t, err, "finish the original review job")
		_, err = service.RequestScheduledReview(ctx, ScheduleRequestInput{OrgID: org, PullRequestID: pr, RequestID: uuid.New(), Mode: models.CodeReviewReviewNow,
			Reason: request, OverrideSizeLimits: true, OverrideReviewSessionID: &sessionID})
		require.NoError(t, err, "request a review with an override bound to the original comparison")
		require.NoError(t, service.ReconcileSchedule(claim(), models.CodeReviewScheduleWake{OrgID: org, PullRequestID: pr}), "dispatch the authorized override")
		override, err := store.GetLatestByPullRequest(ctx, org, pr)
		require.NoError(t, err, "read the source of the upcoming fallback")
		require.NotEqual(t, sessionID, override.SessionID, "the explicit override starts its own review")
		sessionID = override.SessionID
	}
	if scenario.disableAutomaticReview {
		_, err := pool.Exec(ctx, `UPDATE code_review_session_metadata SET trigger_source='auto_policy' WHERE org_id=$1 AND session_id=$2`, org, sessionID)
		require.NoError(t, err, "record the original automatic-policy trigger")
	} else if scenario.legacyAutomatic {
		// Model an older automatic reassessment that inherited a human reviewer trigger.
		_, err := pool.Exec(ctx, `UPDATE sessions SET revision_context=jsonb_set(revision_context,'{change_reason}','"pull_request.synchronize"') WHERE org_id=$1 AND id=$2`, org, sessionID)
		require.NoError(t, err, "record the source session's immutable automatic provenance")
	}
	source, err := store.GetBySessionID(ctx, org, sessionID)
	require.NoError(t, err, "read the in-flight full review")
	assessment, _, err := assessments.Create(ctx, models.CodeReviewAssessmentCapture{
		OrgID: org, RepositoryID: repo, PullRequestID: pr, PolicyID: source.PolicyID, SessionID: sessionID,
		Generation: 1, BaseSHA: snapshot.snapshot.BaseSHA, BaseRef: snapshot.snapshot.BaseRef, HeadSHA: snapshot.snapshot.HeadSHA,
		InputVersion: 1, CodeDigest: "code", ContractDigest: "contract", IntentDigest: "intent", VisualDigest: "visual",
		RequestDigest: "request", GateDigest: "gate", InputDigest: "input", InputManifest: json.RawMessage(`{"request":{"substantive_text":"Keep the original request"}}`),
		ReviewScope: models.CodeReviewScopeFull, RouteReason: models.CodeReviewRouteInitialFull, PublicationKey: source.ReviewOutputKey,
	})
	require.NoError(t, err, "capture the in-flight review under the old policy")
	set := map[string]json.RawMessage{"review_instructions": json.RawMessage(`"Revised guidance"`)}
	if scenario.disableAutomaticReview {
		set["scheduling_policy.automatic_re_review"] = json.RawMessage("false")
	} else {
		require.NoError(t, service.PauseSchedule(ctx, org, pr, true), "pause automatic reviews before the repository policy edit")
	}
	policy, err := store.GetRepositoryReviewPolicy(ctx, org, repo)
	require.NoError(t, err, "load the policy editor revision")
	replacementPolicy, err := store.EditRepositoryReviewPolicy(ctx, org, repo, models.CodeReviewRepositoryPolicyEdit{
		ExpectedRevision: policy.Revision,
		Set:              set,
	}, nil, nil)
	require.NoError(t, err, "change the effective repository policy while leaving reviews enabled")
	require.NotEqual(t, source.PolicyID, *replacementPolicy.EffectivePolicyID, "the original review is pinned to a stale policy")
	const reason = "inputs changed before publication"
	require.NoError(t, assessments.Supersede(ctx, org, assessment.ID, assessment.Generation, assessment.InputDigest, "full_review:"+reason), "retire the unsent assessment")
	_, err = store.MarkStale(ctx, org, sessionID, reason)
	require.NoError(t, err, "mark the old review stale")
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='succeeded' WHERE org_id=$1 AND job_type=$2`, org, models.JobTypeRunCodeReview)
	require.NoError(t, err, "finish the old controller lease")
	require.NoError(t, service.FallbackAssessmentToFull(ctx, org, assessment.ID, reason), "admit the policy-driven replacement")
	state, err := service.GetSchedule(ctx, org, pr)
	require.NoError(t, err, "load the fallback schedule")
	var pending scheduledReviewIntent
	require.NoError(t, json.Unmarshal(state.PendingInput, &pending), "decode the durable fallback request")
	automatic := scenario.legacyAutomatic || scenario.disableAutomaticReview
	require.Equal(t, automatic, pending.Input.AutomaticRecovery, "the durable intent must preserve original authorization")
	wake := models.CodeReviewScheduleWake{OrgID: org, PullRequestID: pr}
	if automatic {
		require.Equal(t, models.CodeReviewWaitPaused, state.WaitReason, "admission must hold the automatic replacement")
		require.NoError(t, service.ReconcileSchedule(claim(), wake), "even an early wake must respect pause")
		latest, err := store.GetLatestByPullRequest(ctx, org, pr)
		require.NoError(t, err, "read the latest review after the paused wake")
		require.Equal(t, sessionID, latest.SessionID, "the automatic fallback must not start a review")
		_, err = service.RequestScheduledReview(ctx, ScheduleRequestInput{OrgID: org, PullRequestID: pr, RequestID: uuid.New(), Mode: models.CodeReviewReviewNow})
		require.NoError(t, err, "an explicit human request may still start a fresh review")
	}
	if scenario.retarget {
		snapshot.update(func(pr *ghservice.CodeReviewPullRequestSnapshot) { pr.BaseRef = "release" })
	}
	require.NoError(t, service.ReconcileSchedule(claim(), wake), "dispatch the authorized manual review")
	latest, err := store.GetLatestByPullRequest(ctx, org, pr)
	require.NoError(t, err, "read the new review")
	require.NotEqual(t, sessionID, latest.SessionID, "a manual request must get a fresh session")
	require.Equal(t, *replacementPolicy.EffectivePolicyID, latest.PolicyID, "the fresh session must use the edited policy")
	if scenario.sizeOverride {
		want := &ReviewRequestContext{Source: "assessment_fallback", Body: "Keep the original request"}
		if !scenario.retarget {
			want.OverrideSizeLimits = true
			want.OverrideSizeLimitsHeadSHA, want.OverrideSizeLimitsBaseSHA, want.OverrideSizeLimitsBaseRef = assessment.HeadSHA, assessment.BaseSHA, assessment.BaseRef
		}
		requireScheduledSizeLimitOverrideContext(t, pool, org, latest.SessionID, want)
	}
}
