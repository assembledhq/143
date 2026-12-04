package worker

import (
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestFullAssessmentLegacyRollingPredecessorRepairPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, outputKey, body string
		reviewID              int64
		repair                bool
	}{
		{name: "recover the known legacy rolling summary", outputKey: "legacy-output", reviewID: 77, body: "Published legacy body", repair: true},
		{name: "a different output key stays read only", outputKey: "different-output", reviewID: 77, body: "Published legacy body"},
		{name: "a different rolling review ID stays read only", outputKey: "legacy-output", reviewID: 78, body: "Published legacy body"},
		{name: "a different body stays read only", outputKey: "legacy-output", reviewID: 77, body: "Different body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			sourceSession := uuid.New()
			_, err := pool.Exec(ctx, `INSERT INTO sessions(id,org_id,repository_id,origin,status) VALUES ($1,$2,$3,'code_review','completed')`, sourceSession, f.job.OrgID, f.job.RepositoryID)
			require.NoError(t, err, "create the original legacy controller")
			_, err = pool.Exec(ctx, `INSERT INTO code_review_session_metadata
				(org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,decision,review_output_key,github_review_id,github_review_url,final_review_body,completed_at)
				VALUES($1,$2,$3,$4,$5,'base','old-head','slash_command','completed','needs_human_review','legacy-output',77,'https://example.invalid/review/77','Published legacy body',now())`,
				f.job.OrgID, sourceSession, f.job.RepositoryID, f.job.PullRequestID, f.job.PolicyID)
			require.NoError(t, err, "record the original publication without a predecessor assessment")
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET result_origin='executed',decision='approved',acceptable=true,
			 risk_reason_details='[]',structured_outcome='{}',rendered_body='Unconfirmed approval' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "persist the full assessment's own staged approval")
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 1, f.manifest.InputDigest, f.job.HeadSHA), "reserve the staged assessment")
			require.NoError(t, f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, f.job.OrgID, f.assessment, 1, f.manifest.InputDigest), "simulate the summary update")
			require.NoError(t, f.stores.CodeReviewAssessments.NoteUncertainPublication(ctx, f.job.OrgID, f.assessment, 1, f.manifest.InputDigest, db.CodeReviewPublicationFormalApprovalNotAttempted), "retain affirmative evidence no formal approval POST ran")
			parent, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, models.DefaultCodeReviewPolicyConfig(), nil)
			require.NoError(t, err, "revoke approval permission with comment-only policy")
			before, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, err, "load the first full assessment for a legacy published PR")
			require.Nil(t, before.PreviousPublishedAssessmentID, "legacy publication has no assessment predecessor ID")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the current review attempt")
			f.job.PreviousOutputKey = tt.outputKey
			f.job.PreviousReviewBody = &tt.body
			f.job.ExistingGitHubReviewID = &tt.reviewID
			publisher := &partialAssessmentApprovalPublisher{repairResult: codereviewsvc.SubmitReviewResult{SummaryRestored: true}}
			lifecycle := &fakeRecheckLifecycle{}
			capture := &fixedRecheckCapture{result: codereviewsvc.AssessmentInputCaptureResult{Manifest: f.manifest, Policy: parent}}
			services := &Services{CodeReviews: publisher, CodeReviewInputCapture: capture, CodeReviewLifecycle: lifecycle}
			if !tt.repair {
				require.ErrorIs(t, f.stores.CodeReviewAssessments.RestoreRepairedApprovalPublication(ctx, f.job.OrgID, f.assessment, 1, f.manifest.InputDigest, tt.outputKey, tt.reviewID, tt.body),
					db.ErrCodeReviewAssessmentState, "database must also guard restoration against mismatched legacy provenance")
			}
			_, sent, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, &before, models.CodeReviewDecisionApproved,
				"Unconfirmed approval", []codereviewsvc.PullRequestFile{}, nil)
			require.False(t, sent, "receipt recovery cannot publish another approval")
			require.Empty(t, publisher.requests, "prevent new provider submissions")
			after, loadErr := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, loadErr, "read the final local assessment state")
			require.Nil(t, after.GitHubReviewID, "a restoration cannot be treated as a formal approval receipt")
			if !tt.repair {
				require.ErrorContains(t, err, "pending reconciliation", "keep unmatched predecessor recovery conservative")
				require.Empty(t, publisher.repairs, "never attempt a provider mutation without exact predecessor provenance")
				require.Len(t, publisher.reconciliations, 1, "retain read-only exact receipt lookup")
				require.Equal(t, models.CodeReviewPublicationUncertain, after.PublicationState, "retain durable uncertainty")
				return
			}
			require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "retire the attempt after verifying safe restoration")
			require.Len(t, publisher.repairs, 1, "invoke the guarded provider restoration once")
			require.Equal(t, int64(77), publisher.repairs[0].ExistingReviewID, "repair only the recorded rolling review")
			require.Equal(t, "legacy-output", publisher.repairs[0].PreviousOutputKey, "restore the recorded prior marker")
			require.Equal(t, "Published legacy body", publisher.repairs[0].PreviousPublishedBody, "restore exact owned legacy publication text")
			require.Equal(t, models.CodeReviewAssessmentSuperseded, after.Status, "release the obsolete attempt")
			require.Equal(t, []uuid.UUID{f.assessment}, lifecycle.fallbacks, "retain the existing replacement policy")
		})
	}
}
