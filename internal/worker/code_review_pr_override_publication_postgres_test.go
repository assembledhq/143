package worker

import (
	"context"
	"os"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/stretchr/testify/require"
)

func TestUncapturedPROverridePublicationPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify uncaptured review publication")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	reviews := db.NewCodeReviewStore(pool)
	tests := []struct {
		name         string
		restored     bool
		policyAllows bool
		receipt      bool
		replace      bool
		publish      bool
	}{
		{name: "effective grant sends", policyAllows: true, publish: true},
		{name: "restore blocks an already prepared result", policyAllows: true, restored: true},
		{name: "current policy withdraws permission and queues a replacement", replace: true},
		{name: "receipt survives restore", policyAllows: true, restored: true, receipt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := seedStrandedReview(t, pool, "running")
			f.stores.CodeReviews = reviews
			ctx := f.ctx()
			f.job.RequestContext = &codereviewsvc.ReviewRequestContext{PRSizeLimitOverride: true, OverrideSizeLimits: true}
			_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "exercise full publication without assessment capture")
			_, err = pool.Exec(ctx, `UPDATE code_review_policies SET risk_policy=jsonb_build_object('allow_size_limit_override',$2::boolean) WHERE org_id=$1`, f.job.OrgID, tt.policyAllows)
			require.NoError(t, err, "apply the current organization override policy")
			_, err = pool.Exec(ctx, `UPDATE code_review_pr_state SET size_limits_overridden=$3 WHERE org_id=$1 AND pull_request_id=$2`, f.job.OrgID, f.job.PullRequestID, !tt.restored)
			require.NoError(t, err, "establish the current PR grant")
			queued, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "keep the worker snapshot from before the restore")
			if tt.restored {
				_, err = reviews.MarkActiveReviewStale(ctx, f.job.OrgID, f.job.SessionID, "size limit override restored")
				require.NoError(t, err, "reflect the committed restore's review revocation")
			}
			if tt.receipt {
				_, err = reviews.RecordGitHubReview(ctx, f.job.OrgID, f.job.SessionID, 42, "https://example.invalid/review/42", "already published")
				require.NoError(t, err, "retain the provider receipt after release of the publication lock")
			}
			publisher := &inlineRecoveryPublisher{}
			lifecycle := &uncapturedPROverrideReplacement{}
			services := &Services{CodeReviews: publisher, CodeReviewLifecycle: lifecycle}
			submission, sent, err := submitFullReviewWithAssessment(ctx, f.stores, services, f.job, queued, nil, models.CodeReviewDecisionApproved, "computed under the PR override", nil)
			if tt.publish || tt.receipt {
				require.NoError(t, err, "allow a current grant or return an already-recorded receipt")
			} else {
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "retire the obsolete override publication")
			}
			require.Equal(t, tt.publish, sent, "only a current permitted grant can authorize a provider submission")
			require.Equal(t, tt.replace, lifecycle.request != nil, "only active revoked policy needs replacement handoff")
			if tt.replace {
				require.Equal(t, f.job.SessionID, lifecycle.request.PriorSessionID, "queue replacement for the exact obsolete attempt")
				current, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "load metadata after the replacement")
				require.Equal(t, models.CodeReviewSessionStatusStale, current.Status, "finish the old active review after durable handoff")
			}
			if tt.publish {
				require.Len(t, publisher.requests, 1, "send the permitted outcome once")
			} else {
				require.Empty(t, publisher.requests, "never resend a restored, forbidden, or confirmed outcome")
			}
			if tt.receipt {
				require.Equal(t, new(int64(42)), submission.GitHubReviewID, "return the original provider receipt")
			}
		})
	}
}

type uncapturedPROverrideReplacement struct {
	codeReviewLifecycle
	request *codereviewsvc.ReviewChangedInput
}

func (l *uncapturedPROverrideReplacement) QueueCapturedIdentityReplacement(_ context.Context, input codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	l.request = &input
	return codereviewsvc.ReviewRequestedResult{Processed: true, Deferred: true}, nil
}
