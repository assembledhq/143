package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// Called by the isolated, migrated lifecycle suite. Each table case has its
// own org and PR, so it cannot reuse another case's assessment or wake.
func testRefreshUnsentEvidenceAssessment(t *testing.T, pool *pgxpool.Pool, org, repo, pr uuid.UUID, snapshot *schedulingSnapshotFixture, uncertain, intentChanged bool, disableAt string) {
	testAssessmentGenerationAdmission(t, pool, org, repo, pr, snapshot)
	ctx := context.Background()
	assessments := db.NewCodeReviewAssessmentStore(pool)
	before, err := db.NewCodeReviewScheduleStore(pool).GetLatestAssessment(ctx, org, pr)
	require.NoError(t, err, "read admitted evidence assessment")
	require.Equal(t, models.CodeReviewScopeEvidenceOnly, before.ReviewScope, "fixture should have an evidence assessment")
	manifest, err := decodeAssessmentManifest(before.InputManifest)
	require.NoError(t, err, "decode immutable evidence input")
	input := ReviewInputCapture{Code: manifest.Code, Contract: manifest.Contract, Title: manifest.Title, Description: manifest.Description,
		Visual: manifest.Visual, TextEvidence: manifest.TextEvidence, Request: manifest.Request, Gates: manifest.Gates}
	input.Visual.Images = []ReviewVisualImage{{SourceID: "later-image", SourceURL: "https://example.test/later.png", ContentDigest: strings.Repeat("d", 64)}}
	if intentChanged {
		input.Description = "A materially different purpose\n"
		for i := range input.TextEvidence.Items {
			if input.TextEvidence.Items[i].Surface == "pull_request_description" && input.TextEvidence.Items[i].Section == "full" {
				input.TextEvidence.Items[i].Content = input.Description
				input.TextEvidence.Items[i].ContentDigest = digestBytes(input.Description)
			}
		}
		snapshot.update(func(s *ghservice.CodeReviewPullRequestSnapshot) { s.Body = input.Description })
	}
	changed, err := BuildReviewInputManifest(input)
	require.NoError(t, err, "build changed evidence input")
	store := db.NewCodeReviewStore(pool)
	policy, err := store.ResolvePolicy(ctx, org)
	require.NoError(t, err, "resolve admission policy")
	require.NotNil(t, policy.Policy, "fixture needs a saved policy record")
	service := NewService(store, store, db.NewSessionStore(pool), db.NewJobStore(pool), zerolog.Nop(), Config{})
	service.SetScheduling(db.NewCodeReviewScheduleStore(pool), snapshot)
	capture := assessmentAdmissionFixture{pool: pool, manifest: changed, policy: *policy.Policy, session: before.SessionID, snapshot: snapshot.snapshot}
	service.SetAssessmentContinuation(capture, true)
	if disableAt != "" {
		verifyDisabledEvidenceRefresh(t, pool, service, store, before, capture, disableAt)
		return
	}
	if uncertain {
		_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET status='publishing',publication_state='uncertain' WHERE org_id=$1 AND id=$2`, org, before.ID)
		require.NoError(t, err, "mark publication attempt uncertain")
		err = service.RefreshUnsentEvidenceAssessment(ctx, org, before.ID, "evidence changed")
		require.ErrorIs(t, err, db.ErrCodeReviewAssessmentState, "uncertain external publication cannot be retired as unsent")
		after, err := assessments.GetByID(ctx, org, before.ID)
		require.NoError(t, err, "read protected assessment")
		require.Equal(t, models.CodeReviewAssessmentPublishing, after.Status, "uncertain assessment must remain publishing")
		return
	}
	require.NoError(t, service.RefreshUnsentEvidenceAssessment(ctx, org, before.ID, "evidence changed"), "unsent evidence turn should retire and request a fresh assessment")
	old, err := assessments.GetByID(ctx, org, before.ID)
	require.NoError(t, err, "read retired evidence assessment")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, old.Status, "old unsent assessment should be superseded")
	require.Equal(t, "evidence_recheck_queued:evidence changed", *old.FailureDetail, "durable marker should close after replacement admission")
	after, err := db.NewCodeReviewScheduleStore(pool).GetLatestAssessment(ctx, org, pr)
	require.NoError(t, err, "read replacement assessment")
	require.NotEqual(t, before.ID, after.ID, "refresh should allocate a new immutable assessment")
	require.Equal(t, models.CodeReviewScopeEvidenceOnly, after.ReviewScope, "evidence change should use a narrow turn")
	require.Equal(t, changed.InputDigest, after.InputDigest, "replacement must bind newly captured evidence")
	require.NoError(t, service.RefreshUnsentEvidenceAssessment(ctx, org, before.ID, "evidence changed"), "same refresh should replay idempotently")
	again, err := db.NewCodeReviewScheduleStore(pool).GetLatestAssessment(ctx, org, pr)
	require.NoError(t, err, "read replay result")
	require.Equal(t, after.ID, again.ID, "replay must not create another evidence assessment")
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='failed' WHERE org_id=$1 AND dedupe_key=$2`, org, "code_review_recheck:"+before.ID.String())
	require.NoError(t, err, "make retired supervisor terminal before sweep")
	require.NoError(t, db.NewCodeReviewScheduleStore(pool).RepairMissingWakes(ctx), "repair should ignore replacement that was durably queued")
	var restored int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE org_id=$1 AND dedupe_key=$2 AND status='pending'`, org, "code_review_recheck:"+before.ID.String()).Scan(&restored), "read retired supervisor wake count")
	require.Equal(t, 0, restored, "queued marker must not reawaken the obsolete assessment")
}

func verifyDisabledEvidenceRefresh(t *testing.T, pool *pgxpool.Pool, service *Service, policies *db.CodeReviewStore, before models.CodeReviewAssessment, capture assessmentAdmissionFixture, disableAt string) {
	t.Helper()
	ctx := t.Context()
	assessments := db.NewCodeReviewAssessmentStore(pool)
	schedule := db.NewCodeReviewScheduleStore(pool)
	disable := func(ctx context.Context) error {
		state, err := policies.GetRepositoryReviewPolicy(ctx, before.OrgID, before.RepositoryID)
		if err != nil {
			return err
		}
		_, err = policies.EditRepositoryReviewPolicy(ctx, before.OrgID, before.RepositoryID,
			models.CodeReviewRepositoryPolicyEdit{ExpectedRevision: state.Revision, Set: map[string]json.RawMessage{"enabled": json.RawMessage("false")}}, nil, nil)
		return err
	}
	captures := 0
	duringCapture := disableAt == "capture"
	service.SetAssessmentContinuation(recheckCaptureFunc(func(ctx context.Context, input AssessmentInputCaptureRequest) (AssessmentInputCaptureResult, error) {
		captures++
		if !duringCapture {
			return AssessmentInputCaptureResult{}, errors.New("synthetic temporarily unavailable evidence")
		}
		result, err := capture.CaptureAssessmentInputs(ctx, input)
		if err != nil {
			return result, err
		}
		return result, disable(ctx)
	}), true)

	require.NoError(t, service.RefreshUnsentEvidenceAssessment(ctx, before.OrgID, before.ID, "evidence changed"), "replacement should settle when the repository is disabled")
	first, err := assessments.GetByID(ctx, before.OrgID, before.ID)
	require.NoError(t, err, "read the terminal assessment after refresh")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, first.Status, "unsent evidence must be superseded")
	require.NotNil(t, first.FailureDetail, "replacement outcome should survive worker retries")
	require.Equal(t, 1, captures, "refresh should make exactly one initial capture")
	if duringCapture {
		require.Contains(t, *first.FailureDetail, "evidence_recheck_failed:", "late policy disablement should close replacement admission")
	} else {
		require.Contains(t, *first.FailureDetail, "evidence_recheck_queued:", "a temporary provider failure should queue the existing request")
		require.NoError(t, disable(ctx), "disable only the repository while replacement capture is pending")
		state, err := service.GetSchedule(ctx, before.OrgID, before.PullRequestID)
		require.NoError(t, err, "read queued replacement request")
		require.NotNil(t, state.PendingRequestID, "provider retry should have a persisted request identity")
		requestID := *state.PendingRequestID
		wakeToken := uuid.New()
		var wakeID uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `UPDATE jobs SET status='running', lock_token=$3, lease_expires_at=now()+interval '5 minutes'
			WHERE org_id=$1 AND job_type=$2 AND status='pending' RETURNING id`,
			before.OrgID, models.JobTypeReconcileCodeReviewSchedule, wakeToken).Scan(&wakeID), "claim the queued wake")
		wakeCtx := jobctx.WithLockToken(jobctx.WithJobID(ctx, wakeID), wakeToken)
		require.NoError(t, service.ReconcileSchedule(wakeCtx, models.CodeReviewScheduleWake{OrgID: before.OrgID, PullRequestID: before.PullRequestID}),
			"wake should settle the disabled repository's pending recheck without a retry")
		var requestStatus, wakeStatus string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM code_review_requests WHERE org_id=$1 AND id=$2`, before.OrgID, requestID).Scan(&requestStatus), "read the disabled request's terminal status")
		require.Equal(t, "cancelled", requestStatus, "only the pending request should be cancelled")
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM jobs WHERE org_id=$1 AND id=$2`, before.OrgID, wakeID).Scan(&wakeStatus), "read the retired wake")
		require.Equal(t, "succeeded", wakeStatus, "the wake should settle without consuming a retry")
	}
	parent, err := policies.ResolvePolicy(ctx, before.OrgID)
	require.NoError(t, err, "read unchanged organization defaults")
	require.True(t, parent.Config.Enabled, "the disablement should belong only to the repository")
	require.NoError(t, service.RefreshUnsentEvidenceAssessment(ctx, before.OrgID, before.ID, "evidence changed"), "a terminal refresh can be replayed safely")
	state, err := service.GetSchedule(ctx, before.OrgID, before.PullRequestID)
	require.NoError(t, err, "read the settled schedule")
	require.Nil(t, state.ActiveAssessmentID, "a disabled repository should admit no replacement")
	require.Nil(t, state.PendingRequestID, "no blocked replacement should keep retrying")
	require.Equal(t, 1, captures, "replays and disabled wakes should do no further evidence capture")
	latest, err := schedule.GetLatestAssessment(ctx, before.OrgID, before.PullRequestID)
	require.NoError(t, err, "read latest retained assessment")
	require.Equal(t, before.ID, latest.ID, "policy disablement must not produce another assessment")
}
