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

type partialLegacyApprovalPublisher struct {
	legacyReceiptPublisher
	repairs []codereviewsvc.SubmitReviewRequest
}

func (p *partialLegacyApprovalPublisher) ReconcileLegacyPublication(_ context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.repairs = append(p.repairs, request)
	return codereviewsvc.SubmitReviewResult{SummaryRestored: true}, false, nil
}

func TestLegacyPartialApprovalRetiresAfterLiveDowngradePostgres(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		proof         bool
		policyRevoked bool
		policyHandoff bool
	}{
		{name: "failing live check restores a proven partial approval", proof: true},
		{name: "failing live check keeps an ambiguous approval receipt-only"},
		{name: "disabled policy restores a proven partial approval", proof: true, policyRevoked: true},
		{name: "disabled policy keeps an ambiguous approval receipt-only", policyRevoked: true},
		{name: "restored summary retries the interrupted enabled-policy handoff", proof: true, policyHandoff: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, t.Context(), 4)
			f := seedStrandedReview(t, pool, "idle")
			ctx := f.ctx()
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "model a review published with assessments disabled")
			_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "give the retry its original controller lease")
			request := codereviewsvc.SubmitReviewRequest{
				InstallationID: 1, Repository: "test/saved-review", PullNumber: 9, HeadSHA: f.job.HeadSHA,
				OutputKey: f.job.OutputKey, ExistingReviewID: 42, PreviousOutputKey: "prior-review",
				Body: "The required check passed.", PreviousBody: "Previous published verdict.",
				Decision: codereviewsvc.SubmitReviewDecisionApproved, RequirePublicationReceipt: true,
			}
			f.job.LegacyPublication = &legacyCodeReviewPublication{
				FormalApprovalNotAttempted: tt.proof,
				Request:                    request, Completion: db.CompleteCodeReviewParams{
					SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, FinalReviewBody: request.Body,
				},
			}
			staged, err := json.Marshal(f.job.LegacyPublication)
			require.NoError(t, err, "encode the original rolling approval")
			require.NoError(t, f.stores.CodeReviews.StageLegacyCodeReviewPublication(ctx, f.job.OrgID, f.jobID, f.token, f.job.SessionID, f.job.OutputKey, staged), "persist the approval before its partial send")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the active review after its summary was written")

			// GitHub has the rolling summary and no formal approval. The same head's
			// required check now fails, even though the captured policy still applies.
			publisher := &partialLegacyApprovalPublisher{}
			live := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionNeedsHumanReview, FinalReviewBody: "The required check failed."}
			expectedLookups := []codereviewsvc.SubmitReviewRequest{request}
			services := &Services{CodeReviews: publisher}
			if tt.policyRevoked || tt.policyHandoff {
				policy := models.DefaultCodeReviewPolicyConfig()
				policy.Enabled = tt.policyHandoff
				_, err = f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, policy, nil)
				require.NoError(t, err, "commit a policy that revokes the original approval")
				if tt.policyHandoff {
					failure := errors.New("temporarily unavailable snapshot")
					handoff := &legacySummaryRestoredHandoff{err: failure}
					services.CodeReviewLifecycle = handoff
					err = resumeLegacyCodeReviewPublication(ctx, f.stores, services, zerolog.Nop(), f.job)
					require.ErrorIs(t, err, failure, "the first handoff must report the transient failure")
					var raw []byte
					require.NoError(t, pool.QueryRow(ctx, `SELECT payload->'legacy_publication' FROM jobs WHERE org_id=$1 AND id=$2`,
						f.job.OrgID, f.jobID).Scan(&raw), "load the restored checkpoint after restarting")
					require.NoError(t, json.Unmarshal(raw, f.job.LegacyPublication), "reload the original controller checkpoint")
					require.True(t, f.job.LegacyPublication.SummaryRestoredForPolicyChange, "preserve the outstanding enabled-policy handoff")
					handoff.err = nil
					require.NoError(t, resumeLegacyCodeReviewPublication(ctx, f.stores, services, zerolog.Nop(), f.job),
						"resume the enabled-policy handoff after the snapshot recovers")
					require.Equal(t, 2, handoff.calls, "retry only the missing scheduler handoff")
					require.Equal(t, []codereviewsvc.SubmitReviewRequest{request}, publisher.repairs, "the restarted controller never repeats the repair")
					require.Empty(t, publisher.requests, "the restarted controller never resends the old output")
					return
				}
				err = resumeLegacyCodeReviewPublication(ctx, f.stores, services, zerolog.Nop(), f.job)
			} else {
				_, _, err = submitFullReviewWithAssessment(ctx, f.stores, services, f.job, metadata, nil, live.Decision, live.FinalReviewBody, nil, &live)
			}
			held, readErr := f.stores.CodeReviews.HasUnresolvedLegacyRollingApproval(ctx, f.job.OrgID, f.job.PullRequestID, nil, nil)
			require.NoError(t, readErr, "read the original publication hold after recovery")
			require.Equal(t, !tt.proof, held, "release only a verified repair and retain an ambiguous approval")
			if !tt.proof {
				var retry *RetryableError
				require.ErrorAs(t, err, &retry, "a potentially sent formal approval remains pending reconciliation")
				require.Empty(t, publisher.repairs, "missing receipts must not cause a rolling rewrite of ambiguous work")
				require.Empty(t, publisher.requests, "the retry cannot send a new approval")
				require.Equal(t, expectedLookups, publisher.lookups, "the retry performs only receipt verification")
				return
			}
			if tt.policyRevoked {
				require.NoError(t, err, "known missing formal approval can retire after restoration despite the policy revocation")
			} else {
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "the restored partial publication should retire its original controller")
			}
			require.Equal(t, []codereviewsvc.SubmitReviewRequest{request}, publisher.lookups, "look up the original publication before repairing it")
			require.Equal(t, []codereviewsvc.SubmitReviewRequest{request}, publisher.repairs, "repair only the rolling body for the staged approval")
			require.Empty(t, publisher.requests, "a failing check precludes submitting a new approval")
			metadata, err = f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the retired review")
			require.Equal(t, models.CodeReviewSessionStatusStale, metadata.Status, "retire the attempt after restoring the previous summary")
			if !tt.policyRevoked {
				require.Equal(t, legacyApprovalWithdrawnReason, stringPtrValue(metadata.FailureReason), "persist a live approval downgrade distinctly from policy disablement")
				status := codeReviewStatusCommentBody(metadata, nil, "", "", false)
				require.Contains(t, status, "withdrew its approval summary after rechecking the pull request", "explain why the status changed")
				require.Contains(t, status, "restored the previous GitHub review summary", "describe the corrective operation")
				require.NotContains(t, status, "A replacement review was queued.", "do not imply another review will run")
			}
			require.Nil(t, metadata.GitHubReviewID, "a summary-only approval cannot become a publication receipt")
			state, err := db.NewCodeReviewScheduleStore(pool).Get(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, err, "read scheduler state after the correction")
			require.Nil(t, state.ActiveSessionID, "release the original controller reservation")
		})
	}
}

type legacySummaryRestoredHandoff struct {
	codeReviewLifecycleStub
	err   error
	calls int
}

func (h *legacySummaryRestoredHandoff) QueueCapturedIdentityReplacement(context.Context, codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	h.calls++
	return codereviewsvc.ReviewRequestedResult{Processed: h.err == nil}, h.err
}
